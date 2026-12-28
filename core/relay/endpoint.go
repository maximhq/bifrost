// Package relay implements Relays: raw HTTP relays to non-LLM APIs
// (Tavily, AWS Textract, Azure Speech, ...) served at /relay/{endpoint}/{path}. Each endpoint
// carries one credential, a route list and a usage mapping. Bifrost injects the credential, strips
// the caller's, pins the upstream host, prices each counted call with the mapping and hands the
// result to the Relays hooks, where governance charges the caller's overall budgets
// and logging writes the Relay Logs row. Endpoints are not providers: there is no key
// selection, no model router and no model budget on this path.
package relay

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// endpoint is one configured endpoint with its routes, globs and clients compiled once per
// (re)build. It is immutable once built; an update swaps in a new one.
type endpoint struct {
	cfg             *schemas.RelayConfig
	client          *http.Client // unary client; Timeout bounds the whole response
	streamingClient *http.Client // streaming client; no whole-response timeout
	operatorHeaders map[string]string
	// operatorLogHeaders is operatorHeaders with every secret-backed value redacted, for the log row.
	operatorLogHeaders map[string]string
	usage              resolvedUsage // endpoint-level usage mapping
	routes             []compiledRoute
	streamGlobs        []routeGlob
	bodyOverrides      []bodyOverride            // endpoint-level forced body fields, for a request matching no route
	awsKey             *schemas.BedrockKeyConfig // aws_sigv4 credential in the shape the signer reads
	awsRegion          string
	streamIdle         int   // seconds
	hasJobs            bool  // a route starts an async job, so replies are checked for status checks
	jobOrder           []int // the job routes, most specific poll template first, ranked once here
	hasDisabled        bool  // a route is disabled, so a rewrite (even adding or removing a header) can reach it
}

// newEndpoint validates cfg and compiles it. proxy is the effective proxy (the endpoint's own, or
// the inherited global one), resolved by the caller. The endpoint keeps cfg itself and never
// changes it: an unset auth type reads as bearer through cfg.AuthType.
func newEndpoint(cfg *schemas.RelayConfig, proxy *schemas.ProxyConfig) (*endpoint, error) {
	if err := cfg.ValidateEndpoint(); err != nil {
		return nil, err
	}
	client, err := newHTTPClient(cfg.Network, proxy)
	if err != nil {
		return nil, err
	}
	usage := resolveUsage(cfg.Usage, nil)
	usage.ignoreUpstreamCost = cfg.IgnoreUpstreamCost
	usage.eventPaths = usage.collectEventPaths()
	routes := compileRoutesWithCostPolicy(cfg, cfg.IgnoreUpstreamCost)
	for i := range routes {
		routes[i].usage.ignoreUpstreamCost = cfg.IgnoreUpstreamCost
		routes[i].usage.eventPaths = routes[i].usage.collectEventPaths()
	}
	e := &endpoint{
		cfg:                cfg,
		client:             client,
		streamingClient:    providerUtils.BuildStreamingHTTPClient(client),
		operatorHeaders:    lowerHeaderValues(cfg.ExtraHeaders),
		operatorLogHeaders: loggableHeaderValues(cfg.ExtraHeaders),
		usage:              usage,
		routes:             routes,
		streamGlobs:        compileStreamGlobs(cfg),
		bodyOverrides:      compileBodyOverrides(cfg.BodyOverrides),
		streamIdle:         schemas.DefaultEndpointStreamIdleTimeoutSeconds,
	}
	if cfg.Network != nil && cfg.Network.StreamIdleTimeoutInSeconds > 0 {
		e.streamIdle = cfg.Network.StreamIdleTimeoutInSeconds
	}
	e.indexRoutes()
	if cfg.AuthType() == schemas.RelayAuthAWSSigV4 && cfg.Credential != nil && cfg.Credential.AWS != nil {
		e.awsKey = bedrockKeyConfig(cfg.Credential.AWS)
		e.awsRegion = cfg.Credential.AWS.Region.GetValue()
	}
	return e, nil
}

// indexRoutes notes the job routes, ranked once so a status check only walks the order, whether
// any route is disabled.
func (e *endpoint) indexRoutes() {
	for i := range e.routes {
		if e.routes[i].job != nil {
			e.hasJobs = true
			e.jobOrder = append(e.jobOrder, i)
		}
		if e.routes[i].disabled {
			e.hasDisabled = true
		}
	}
	slices.SortStableFunc(e.jobOrder, func(a, b int) int {
		return pollFixedText(e.routes[b].job.Poll) - pollFixedText(e.routes[a].job.Poll)
	})
}

// plan is the outcome of matching one request against an endpoint's routes.
type plan struct {
	allowed bool           // false when no route matched and skip_route_check is off
	route   *compiledRoute // nil when no route matched
	index   int            // index into routes, -1 for none
	usage   resolvedUsage
	billing bool
	stream  streamMode
	body    []bodyOverride // the request body fields forced on this call
	// statusJobID is the job a caller's status check names, "" for any other call. Such a call is
	// relayed free on any route but a disabled one, since the job is charged once, when it settles.
	statusJobID   string
	statusMatches []schemas.RelayJobMatch // the started jobs' routes whose templates the status check matched
	statusKey     string                  // the candidate set the job lookup ran on
	shadowIDs     []string                // routes a variant of the path matches instead; see BifrostRelayRequest.ShadowRouteIDs
}

// readsReplyBody reports whether a billable call reads something from its reply's body: a priced
// or recorded field (cost, units, tokens) or the id of the job it starts. Such a reply is read
// whole even past the large-payload response threshold, since the field can sit anywhere in it;
// a hand-off would charge the default price or lose the job.
func (p plan) readsReplyBody() bool {
	return p.billing && (len(p.usage.eventPaths) > 0 || (p.route != nil && p.route.job != nil))
}

// streamMode is how a request's reply is relayed.
type streamMode int

const (
	streamAuto streamMode = iota // the reply's Content-Type decides: text/event-stream streams, anything else is read and priced
	streamOn                     // the route or streaming.paths forces the streaming relay
	streamOff                    // buffered: a route that sets stream: false, or one that starts a job
)

// selectRoute is the route a call takes, shared by plan and the usage preview. Many upstreams read
// /a/b/ and /a//b as /a/b, so a disabled route that takes the tidied path refuses the call too; only
// a path with a trailing or doubled slash pays for the second match.
func (e *endpoint) selectRoute(method, path string, headers map[string]string) *compiledRoute {
	route := e.matchRoute(method, path, headers)
	if tidy := tidyPath(path); tidy != path && (route == nil || !route.disabled) {
		if alt := e.matchRoute(method, tidy, headers); alt != nil && alt.disabled {
			return alt
		}
	}
	return route
}

func (e *endpoint) plan(method, path string, headers map[string]string) plan {
	route := e.selectRoute(method, path, headers)
	// A disabled route still matches, so its requests are refused instead of reaching a broader route
	// (or the relay-any-path fallback) priced differently.
	p := plan{allowed: (e.cfg.SkipRouteCheck || route != nil) && (route == nil || !route.disabled), route: route, index: -1, usage: e.usage, billing: billableByDefault(method, nil), body: e.bodyOverrides}
	// A path with a dot segment (also ..;x) matches no ** route, so it must not slip past a disabled
	// one to the relay-any-path fallback; an upstream could resolve it to another path.
	if route == nil && p.allowed && hasDotSegment(path) {
		p.allowed = false
	}
	if route != nil {
		p.usage, p.billing, p.body = route.usage, route.billable, route.bodyOverrides
		p.index = route.configIndex
	}
	p.shadowIDs = e.shadowRouteIDs(method, path, headers, route)
	p.stream = e.streamMode(route, path)
	return p
}

// streamMode decides how a request's reply is relayed: a route's explicit flag, then the
// streaming.paths globs, and otherwise the reply itself. Nothing the caller sends (Accept, a
// "stream" flag) selects streaming: a reply that is not an event stream is always read and priced,
// so a caller can never route around response-side billing.
func (e *endpoint) streamMode(route *compiledRoute, path string) streamMode {
	// A job route is always buffered: only the buffered relay reads the start reply, which carries
	// the job id.
	if route != nil && route.job != nil {
		return streamOff
	}
	if route != nil && route.stream != nil {
		if *route.stream {
			return streamOn
		}
		return streamOff
	}
	for _, glob := range e.streamGlobs {
		if glob.match(path) {
			return streamOn
		}
	}
	return streamAuto
}

func isEventStream(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream")
}

// lowerHeaderValues maps the configured extra headers by lower-cased name, for the caller header
// loop and for route header matching, which must see the value that is actually sent.
func lowerHeaderValues(extra map[string]schemas.SecretVar) map[string]string {
	if len(extra) == 0 {
		return nil
	}
	out := make(map[string]string, len(extra))
	for name, value := range extra {
		out[strings.ToLower(name)] = value.GetValue()
	}
	return out
}

// loggableHeaderValues is lowerHeaderValues for the log row: a value the relay reads from the
// environment or a vault is redacted, so a route matcher never copies an operator secret into a row.
func loggableHeaderValues(extra map[string]schemas.SecretVar) map[string]string {
	if len(extra) == 0 {
		return nil
	}
	out := make(map[string]string, len(extra))
	for name, value := range extra {
		if value.IsFromEnv() || value.IsFromVault() {
			out[strings.ToLower(name)] = schemas.RedactedAttrValue
			continue
		}
		out[strings.ToLower(name)] = value.GetValue()
	}
	return out
}

// upstreamRequest is what the relay sends: the caller's request, or a job poll.
type upstreamRequest struct {
	method   string
	path     string
	rawQuery string
	headers  map[string]string
	body     []byte
	internal bool // a job poll: the operator's own request, whose headers keep their x-amz-* names
}

// buildRequest turns a request into the upstream net/http request: host-pinned URL, caller headers
// minus credentials, operator extra headers, then the credential.
func (e *endpoint) buildRequest(ctx *schemas.BifrostContext, req upstreamRequest) (*http.Request, *schemas.BifrostError) {
	rawQuery, err := e.stripCallerQueryCredential(req.rawQuery)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}
	// The URL is built and validated from the caller's parts alone, so a malformed path or query is
	// refused with an error that carries no credential; the query credential is appended afterwards.
	requestURL, err := providerUtils.BuildPassthroughURL(e.cfg.BaseURL, req.path, rawQuery)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}
	if authQuery := e.appendAuthQuery(""); authQuery != "" {
		separator := "?"
		if rawQuery != "" {
			separator = "&"
		}
		requestURL += separator + authQuery
	}
	httpReq, err := http.NewRequestWithContext(ctx, req.method, requestURL, bytes.NewReader(req.body))
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("error creating request", err)
	}
	// A caller's x-bf-eh-* headers go first, its own headers over them, then the relay's extra headers
	// over both, so a caller can never replace one. A job poll is the operator's own request: its
	// headers name the operation and the job (X-Amz-Target, a {{job.id}} header), so they go over the
	// relay's extra headers instead. The credential is applied last either way.
	providerUtils.StripCallerAuthForInsecureURL(requestURL, req.headers)
	setExtraHeaders := func() {
		for k, v := range e.cfg.ExtraHeaders {
			httpReq.Header.Set(k, v.GetValue())
		}
	}
	if req.internal {
		setExtraHeaders()
	} else {
		for k, values := range callerExtraHeaders(ctx) {
			if e.dropsCallerHeader(k, false, true) {
				continue
			}
			for i, v := range values {
				if i == 0 {
					httpReq.Header.Set(k, v)
				} else {
					httpReq.Header.Add(k, v)
				}
			}
		}
	}
	for k, v := range req.headers {
		if e.dropsCallerHeader(k, req.internal, false) {
			continue
		}
		httpReq.Header.Set(k, v)
	}
	if !req.internal {
		setExtraHeaders()
	}
	// net/http negotiates gzip and decodes the reply itself only when the request carries no
	// Accept-Encoding of its own; one set here would hand the caller compressed bytes with
	// Content-Encoding stripped and leave usage unreadable. Removed before signing.
	httpReq.Header.Del("Accept-Encoding")
	if bifrostErr := e.applyAuth(ctx, httpReq); bifrostErr != nil {
		return nil, bifrostErr
	}
	return httpReq, nil
}

// dropsCallerHeader reports whether a caller header is kept off the upstream request. Both kinds
// lose the connection-level and framing headers net/http sets. The caller's own Authorization and
// copy of the relay's credential header are dropped, as passthrough drops the caller's key headers;
// an x-bf-eh-* header keeps them, as SetExtraHeaders does, and the credential applied after every
// caller header replaces them. Under SigV4 only the operation name of the x-amz-* headers is
// forwarded, since each one forwarded is signed with the operator's credentials: x-amz-copy-source
// would read objects outside the pinned bucket and x-amz-acl would publish them. A job poll keeps
// its own x-amz-* names.
func (e *endpoint) dropsCallerHeader(name string, internal, extra bool) bool {
	lower := strings.ToLower(name)
	if _, hop := relayHopByHopHeaders[lower]; hop || lower == "content-length" {
		return true
	}
	if !extra {
		if lower == "authorization" {
			return true
		}
		if authHeader := e.authHeader(); authHeader != "" && strings.EqualFold(lower, authHeader) {
			return true
		}
	}
	// A method override would run a call as a method the relay neither routed nor priced it as (a GET
	// sent on as a POST is never charged), so a caller's is dropped. A job poll's is the operator's
	// own configuration (an API that reads its status with an override), so it is kept.
	if _, override := relayMethodOverrideHeaders[lower]; override && !internal {
		return true
	}
	return !internal && e.cfg.AuthType() == schemas.RelayAuthAWSSigV4 && strings.HasPrefix(lower, "x-amz-") && lower != "x-amz-target"
}

// relayMethodOverrideHeaders are the headers some APIs (Google's among them) read to run a call as
// another method than the one it was sent with.
var relayMethodOverrideHeaders = map[string]struct{}{
	"x-http-method-override": {}, "x-http-method": {}, "x-method-override": {},
}

// relayHopByHopHeaders are the connection-level names SetExtraHeaders filters out of a passthrough
// call's x-bf-eh-* headers; the transport already drops the caller's own copies.
var relayHopByHopHeaders = map[string]struct{}{
	"connection": {}, "proxy-connection": {}, "keep-alive": {}, "proxy-authenticate": {}, "proxy-authorization": {},
	"te": {}, "trailer": {}, "transfer-encoding": {}, "upgrade": {}, "host": {},
}

// callerExtraHeaders returns the caller's x-bf-eh-* headers the transport admitted (its security
// denylist and header_filter_config applied), prefix stripped and names lower-cased, as a provider
// passthrough reads them.
func callerExtraHeaders(ctx context.Context) map[string][]string {
	if ctx == nil {
		return nil
	}
	extra, _ := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
	return extra
}

// routeHeaders returns the caller's headers as the upstream will see them for routing and model
// reading: each x-bf-eh-* header the caller did not also send itself is added beneath them, as a
// passthrough call's caller header replaces its x-bf-eh-* copy, and a header buildRequest keeps
// off the upstream request is left out (a caller's x-amz-* on a SigV4 relay, its Authorization,
// an x-bf-eh-* copy of the credential header), so no route is selected by a header the upstream
// never receives. The caller's map is returned as is when there are no x-bf-eh-* headers and
// none of its own is dropped, so the common case allocates nothing.
func (e *endpoint) routeHeaders(headers map[string]string, extra map[string][]string) map[string]string {
	if len(extra) == 0 && !e.dropsAnyCallerHeader(headers) {
		return headers
	}
	authHeader := e.authHeader()
	merged := make(map[string]string, len(headers)+len(extra))
	for name, values := range extra {
		// The credential is applied after every caller header, so an x-bf-eh-* copy of its header
		// is never what the upstream reads.
		if len(values) == 0 || e.dropsCallerHeader(name, false, true) || (authHeader != "" && strings.EqualFold(name, authHeader)) {
			continue
		}
		merged[strings.ToLower(name)] = strings.Join(values, ", ")
	}
	// Names are lowercased so a caller header replaces its x-bf-eh-* copy whatever the spelling (a Go
	// SDK caller may send X-Amz-Target), as buildRequest applies the caller's value last.
	for name, value := range headers {
		if !e.dropsCallerHeader(name, false, false) {
			merged[strings.ToLower(name)] = value
		}
	}
	return merged
}

// dropsAnyCallerHeader reports whether buildRequest keeps any of the caller's own headers off the
// upstream request.
func (e *endpoint) dropsAnyCallerHeader(headers map[string]string) bool {
	for name := range headers {
		if e.dropsCallerHeader(name, false, false) {
			return true
		}
	}
	return false
}

// responseHeaders returns the upstream headers the caller may see, with the query credential
// redacted (an upstream that redirects echoes the request query in Location).
func (e *endpoint) responseHeaders(resp *http.Response) map[string]string {
	headers := providerUtils.ExtractPassthroughProviderResponseHeadersFromHTTP(resp)
	redactKeyFromHeaders(headers, e.authQuery(), e.secret())
	return headers
}

// bufferedResult is one relayed call's reply, read in full.
type bufferedResult struct {
	status      int
	headers     map[string]string
	contentType string
	body        []byte
	latency     time.Duration
}

// doBuffered sends one request and reads the reply in full.
func (e *endpoint) doBuffered(ctx *schemas.BifrostContext, req upstreamRequest) (*bufferedResult, *schemas.BifrostError) {
	httpReq, bifrostErr := e.buildRequest(ctx, req)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	start := time.Now()
	resp, err := providerUtils.DoHTTPRequest(e.client, httpReq)
	if err != nil {
		return nil, transportError(err, time.Since(start), e.timeouts().withCaller(ctx))
	}
	return e.readBuffered(resp, start, false)
}

// maxBufferedReplyBytes is the most of a reply the relay reads whole: 64 MiB of the bytes it reads
// (decoded when the transport decoded them). A larger reply on a path that reads replies whole (a
// route that does not stream, an auto route whose reply is not an event stream, a job poll) is
// refused with a 502; a route marked streaming forwards a reply of any size.
const maxBufferedReplyBytes = 64 << 20

// replyTooLarge is the error for a reply past maxBufferedReplyBytes on a path that reads it whole.
func replyTooLarge(latency time.Duration) *schemas.BifrostError {
	return providerUtils.SetErrorLatency(statusError(http.StatusBadGateway, "the upstream reply is larger than 64 MiB, the most the relay reads whole; mark the route as streaming to relay larger replies"), latency)
}

// replyHasBody reports whether resp can carry a body: not a reply to HEAD, and not a 1xx, 204 or
// 304. A reply without one may still declare the length of the representation it describes.
func replyHasBody(resp *http.Response) bool {
	if resp.Request != nil && resp.Request.Method == http.MethodHead {
		return false
	}
	code := resp.StatusCode
	return code >= 200 && code != http.StatusNoContent && code != http.StatusNotModified
}

// readBuffered reads an open reply in full, up to maxBufferedReplyBytes: a reply that announces a
// larger length for a body it carries is refused before it is read (a reply without a body, such
// as one to HEAD, is answered whatever length it declares), and one that grows past the bound is
// refused once the bound is passed, so no more than the bound and one byte is ever held. bounded
// applies the endpoint timeout to the read, for a reply opened on the streaming client, which has
// none.
func (e *endpoint) readBuffered(resp *http.Response, start time.Time, bounded bool) (*bufferedResult, *schemas.BifrostError) {
	defer resp.Body.Close()
	if resp.ContentLength > maxBufferedReplyBytes && replyHasBody(resp) {
		return nil, replyTooLarge(time.Since(start))
	}
	var timedOut atomic.Bool
	if bounded {
		timer := time.AfterFunc(max(e.client.Timeout-time.Since(start), 0), func() {
			timedOut.Store(true)
			_ = resp.Body.Close()
		})
		defer timer.Stop()
	}
	// DoHTTPRequest wraps the body so time blocked reading it counts as upstream time too. A known
	// length (checked above) already ends the body there, so only an unknown one takes a limiter.
	var reader io.Reader = resp.Body
	if resp.ContentLength < 0 {
		reader = io.LimitReader(resp.Body, maxBufferedReplyBytes+1)
	}
	body, err := io.ReadAll(reader)
	latency := time.Since(start)
	if timedOut.Load() {
		return nil, transportError(context.DeadlineExceeded, latency, e.timeouts())
	}
	if err != nil {
		return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError("error reading response body", err), latency)
	}
	if len(body) > maxBufferedReplyBytes {
		return nil, replyTooLarge(latency)
	}
	return &bufferedResult{
		status:      resp.StatusCode,
		headers:     e.responseHeaders(resp),
		contentType: resp.Header.Get("Content-Type"),
		body:        body,
		latency:     time.Since(start),
	}, nil
}

// largeResponseThreshold is the large-payload response threshold on the request (enterprise
// large_payload_optimization.response_threshold_bytes, set by its middleware for inference and relay
// routes alike), 0 when the optimization is off or the caller sent X-Bifrost-Force-Buffering.
func largeResponseThreshold(ctx context.Context) int64 {
	threshold, _ := ctx.Value(schemas.BifrostContextKeyLargeResponseThreshold).(int64)
	return threshold
}

// readOrHandOff reads a reply opened on the streaming client as readBuffered does, unless it is
// larger than threshold, in which case it is not held: large is true and ahead holds what was read
// while deciding, the reply's body still open for the caller to forward. A known length decides at
// once; an unknown one (chunked, or decompressed by the transport) is read up to the threshold or
// maxBufferedReplyBytes, whichever is smaller, as FinalizeResponseWithLargeDetection classifies an
// LLM reply, and handed off as a stream past that, so it is never buffered beyond the bound.
func (e *endpoint) readOrHandOff(resp *http.Response, start time.Time, threshold int64) (reply *bufferedResult, ahead []byte, large bool, bErr *schemas.BifrostError) {
	// A reply is held whole only up to the threshold and the relay's own bound, whichever
	// is smaller, whether its length is known or not; past that it is handed off.
	probe := min(threshold, maxBufferedReplyBytes)
	// A reply without a body is read whole whatever length it declares: there is nothing to hand off.
	if !replyHasBody(resp) || (resp.ContentLength >= 0 && resp.ContentLength <= probe) {
		reply, bErr = e.readBuffered(resp, start, true)
		return reply, nil, false, bErr
	}
	if resp.ContentLength > probe {
		return nil, nil, true, nil
	}
	var timedOut atomic.Bool
	timer := time.AfterFunc(max(e.client.Timeout-time.Since(start), 0), func() {
		timedOut.Store(true)
		_ = resp.Body.Close()
	})
	ahead, err := io.ReadAll(io.LimitReader(resp.Body, probe+1))
	stopped := timer.Stop()
	latency := time.Since(start)
	if err != nil {
		_ = resp.Body.Close()
		if timedOut.Load() {
			return nil, nil, false, transportError(context.DeadlineExceeded, latency, e.timeouts())
		}
		return nil, nil, false, providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError("error reading response body", err), latency)
	}
	if int64(len(ahead)) > probe {
		if !stopped {
			// The deadline fired as the read ended and closed the body the stream would forward.
			return nil, nil, false, transportError(context.DeadlineExceeded, latency, e.timeouts())
		}
		return nil, ahead, true, nil
	}
	_ = resp.Body.Close()
	return &bufferedResult{
		status:      resp.StatusCode,
		headers:     e.responseHeaders(resp),
		contentType: resp.Header.Get("Content-Type"),
		body:        ahead,
		latency:     latency,
	}, nil, false, nil
}

// openStream sends one request and returns the open reply for the streaming relay. The streaming
// client has no whole-response deadline, so the wait to connect, send the request and receive the
// headers is bounded here by the endpoint timeout instead; once the reply is open the body is
// governed by the idle-timeout reader. The returned release frees that bound and must be called
// once the reply has been consumed.
func (e *endpoint) openStream(ctx *schemas.BifrostContext, req upstreamRequest) (*http.Response, time.Time, func(), *schemas.BifrostError) {
	httpReq, bifrostErr := e.buildRequest(ctx, req)
	if bifrostErr != nil {
		return nil, time.Time{}, nil, bifrostErr
	}
	release := func() {}
	var timer *time.Timer
	if e.client.Timeout > 0 {
		headerCtx, cancel := context.WithCancelCause(httpReq.Context())
		httpReq = httpReq.WithContext(headerCtx)
		timer = time.AfterFunc(e.client.Timeout, func() { cancel(context.DeadlineExceeded) })
		release = func() {
			timer.Stop()
			cancel(nil)
		}
	}
	start := time.Now()
	resp, err := providerUtils.DoHTTPRequest(e.streamingClient, httpReq)
	if timer != nil && !timer.Stop() && err == nil {
		// The bound fired as the headers arrived: the request context is already cancelled, so
		// the first read would fail. It is the timeout it is, not a cancellation.
		_ = resp.Body.Close()
		release()
		return nil, start, nil, transportError(context.DeadlineExceeded, time.Since(start), e.timeouts())
	}
	if err != nil {
		if errors.Is(context.Cause(httpReq.Context()), context.DeadlineExceeded) {
			err = context.DeadlineExceeded
		}
		release()
		return nil, start, nil, transportError(err, time.Since(start), e.timeouts().withCaller(ctx))
	}
	return resp, start, release, nil
}

// timeouts are the relay's own timeouts, for timeout errors.
func (e *endpoint) timeouts() relayTimeouts {
	whole := schemas.DefaultEndpointTimeoutSeconds
	if e.cfg.Network != nil && e.cfg.Network.TimeoutSeconds > 0 {
		whole = e.cfg.Network.TimeoutSeconds
	}
	return relayTimeouts{relay: e.cfg.Name, wholeSeconds: whole, streamSeconds: e.streamIdle}
}

// streamTimeouts are the relay's timeouts for a streamed reply's body, which timeout_seconds no
// longer bounds once the stream has started.
func (e *endpoint) streamTimeouts() relayTimeouts {
	t := e.timeouts()
	t.streaming = true
	return t
}
