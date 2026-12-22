package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
)

// PluginPipeline is the narrow view of the core plugin pipeline the relay needs, declared here so
// this package never imports the core bifrost package. It is the Relays analogue of
// agent.PluginPipeline.
type PluginPipeline interface {
	RunRelayPreHooks(ctx *schemas.BifrostContext, req *schemas.BifrostRelayRequest, entered func(int)) (*schemas.BifrostRelayRequest, *schemas.RelayPluginShortCircuit, int)
	RunRelayPostHooks(ctx *schemas.BifrostContext, resp *schemas.BifrostRelayResponse, bifrostErr *schemas.BifrostError, runFrom int) (*schemas.BifrostRelayResponse, *schemas.BifrostError)
}

// ErrInvalidConfig wraps a config that does not validate or compile, so a handler can answer 400
// without parsing the message.
var ErrInvalidConfig = errors.New("invalid relay")

// Manager holds the endpoints compiled from the relays its account serves and relays calls to
// them. Endpoints are keyed by relay ID and found by name for a caller's call, since the name is
// the URL segment. Reads take one atomic load; writes build a new set and swap it in, so a request
// never sees a half-updated endpoint. writeMu serializes every change, each account read with the
// change it feeds, so a rebuild never installs a relay older than one a rebuild alongside it
// installed.
type Manager struct {
	endpoints atomic.Pointer[endpointSet]
	writeMu   sync.Mutex
	// account serves every relay's configuration. An endpoint keeps the value it returns, never a
	// copy, so the manager never edits it.
	account schemas.Account

	pipelineMu      sync.RWMutex
	acquirePipeline func() PluginPipeline
	releasePipeline func(PluginPipeline)

	// globalProxy returns the proxy an endpoint without its own inherits, nil for none.
	globalProxy func() (*schemas.ProxyConfig, error)
	logger      schemas.Logger
	// knownJob reports whether a relay started a job with this id on this job route; nil (no job
	// store) relays no call as a status check.
	knownJob atomic.Pointer[JobLookup]
}

// endpointSet is the endpoints one swap installs: each by its relay's ID, and by its relay's name.
type endpointSet struct {
	byID   map[string]*endpoint
	byName map[string]*endpoint
}

// with returns a copy of the set with e installed under its relay's ID and name, replacing the
// endpoint that ID had, under whichever name that one had.
func (s *endpointSet) with(e *endpoint) *endpointSet {
	next := s.without(e.cfg.ID)
	next.put(e)
	return next
}

// put adds e to a set no swap has installed yet, under its relay's ID and name.
func (s *endpointSet) put(e *endpoint) {
	s.byID[e.cfg.ID] = e
	s.byName[e.cfg.Name] = e
}

// without returns a copy of the set without the endpoint of the relay with this ID.
func (s *endpointSet) without(id string) *endpointSet {
	next := &endpointSet{byID: make(map[string]*endpoint, len(s.byID)+1), byName: make(map[string]*endpoint, len(s.byName)+1)}
	for k, v := range s.byID {
		if k != id {
			next.byID[k] = v
		}
	}
	for k, v := range s.byName {
		if v.cfg.ID != id {
			next.byName[k] = v
		}
	}
	return next
}

// NewManager returns an empty manager that builds its endpoints from the relays account serves
// (Reload, ReloadRelay). A nil account serves none, so the manager serves none.
func NewManager(account schemas.Account, logger schemas.Logger) *Manager {
	m := &Manager{account: account, logger: logger}
	m.endpoints.Store(&endpointSet{byID: map[string]*endpoint{}, byName: map[string]*endpoint{}})
	return m
}

// SetPluginPipeline wires the relay to the core plugin pipeline. With none set, calls are relayed
// without hooks (no governance, no logging).
func (m *Manager) SetPluginPipeline(acquire func() PluginPipeline, release func(PluginPipeline)) {
	m.pipelineMu.Lock()
	defer m.pipelineMu.Unlock()
	m.acquirePipeline, m.releasePipeline = acquire, release
}

// SetGlobalProxy sets the source of the proxy inherited by endpoints with no proxy of their own (see
// effectiveProxy). It takes effect on the next build of each endpoint. An error from it refuses
// those endpoints rather than letting them go direct around a proxy that is on but cannot be read.
func (m *Manager) SetGlobalProxy(fn func() (*schemas.ProxyConfig, error)) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	m.globalProxy = fn
}

// effectiveProxy is the proxy an endpoint dials through, by the rule providers follow: a
// proxy_config that is absent, of type "none" or of no type names no proxy of its own (the UI saves
// "none" for an untouched proxy form), so the endpoint inherits the global proxy when one is on for
// inference, and otherwise connects directly. A global proxy that is on but cannot be read is an
// error, never a silent direct connection. Callers hold writeMu.
func (m *Manager) effectiveProxy(own *schemas.ProxyConfig) (*schemas.ProxyConfig, error) {
	if hasOwnProxy(own) {
		return own, nil
	}
	if m.globalProxy != nil {
		return m.globalProxy()
	}
	return nil, nil
}

// hasOwnProxy reports whether a proxy_config names a proxy of its own, as for providers.
func hasOwnProxy(proxy *schemas.ProxyConfig) bool {
	return proxy != nil && proxy.Type != "" && proxy.Type != schemas.NoProxy
}

// compile validates cfg and builds its endpoint with the proxy it dials through. A config that does
// not validate or compile, or a global proxy that cannot be read, wraps ErrInvalidConfig. Callers
// hold writeMu.
func (m *Manager) compile(cfg *schemas.RelayConfig) (*endpoint, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: config is required", ErrInvalidConfig)
	}
	proxy, err := m.effectiveProxy(cfg.ProxyConfig)
	if err != nil {
		return nil, fmt.Errorf("%w: global proxy: %w", ErrInvalidConfig, err)
	}
	e, err := newEndpoint(cfg, proxy)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	return e, nil
}

// Validate compiles cfg as a rebuild would, with the proxy it would dial through, without making it
// live, so a caller can refuse a relay that would not serve before storing it. It also refuses a
// route that repeats an earlier one, which a rebuild tolerates in a stored relay but a write never
// stores. A failure wraps ErrInvalidConfig.
func (m *Manager) Validate(cfg *schemas.RelayConfig) error {
	if err := cfg.RepeatedRoute(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	_, err := m.compile(cfg)
	return err
}

// install compiles cfg and swaps its endpoint in under its ID and name, in place of the endpoint the
// relay had, so a renamed relay is served under its new name only. The endpoint keeps cfg itself,
// so cfg must not be changed afterwards. A failure wraps ErrInvalidConfig and leaves the live
// endpoint as it was. Callers hold writeMu.
func (m *Manager) install(cfg *schemas.RelayConfig) error {
	e, err := m.compile(cfg)
	if err != nil {
		return err
	}
	m.endpoints.Store(m.endpoints.Load().with(e))
	return nil
}

// remove swaps in the endpoints without the relay with this ID; calls already in flight finish on
// the old instance. Callers hold writeMu.
func (m *Manager) remove(id string) {
	old := m.endpoints.Load()
	if _, ok := old.byID[id]; !ok {
		return
	}
	m.endpoints.Store(old.without(id))
}

// replace swaps the whole set for cfgs, reporting the ones that fail to compile: each keeps the
// endpoint built before when one is live, and is left out otherwise. A kept endpoint has the name
// it was built with, so it is not served under that name when another relay in cfgs has it now.
// Callers hold writeMu.
func (m *Manager) replace(cfgs []*schemas.RelayConfig) error {
	live := m.endpoints.Load()
	next := &endpointSet{byID: make(map[string]*endpoint, len(cfgs)), byName: make(map[string]*endpoint, len(cfgs))}
	owners := make(map[string]string, len(cfgs))
	for _, cfg := range cfgs {
		if cfg != nil {
			owners[cfg.Name] = cfg.ID
		}
	}
	var skipped []string
	for _, cfg := range cfgs {
		if cfg == nil {
			continue
		}
		e, err := m.compile(cfg)
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("%s: %v", cfg.Name, err))
			if previous, ok := live.byID[cfg.ID]; ok {
				if owner, named := owners[previous.cfg.Name]; named && owner != cfg.ID {
					next.byID[cfg.ID] = previous
				} else {
					next.put(previous)
				}
			}
			continue
		}
		next.put(e)
	}
	m.endpoints.Store(next)
	if len(skipped) > 0 {
		return fmt.Errorf("relays skipped: %s", strings.Join(skipped, "; "))
	}
	return nil
}

// Reload rebuilds every endpoint from the relays the account serves, replacing the whole set. It
// runs when the manager is built and after the global proxy changes, since an endpoint without its
// own proxy resolved the inherited one when it was built. A relay that does not compile is reported
// and keeps the endpoint built before, if any; one the account lists but no longer serves is left
// out; the rest go live.
func (m *Manager) Reload() error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	var ids []string
	if m.account != nil {
		var err error
		if ids, err = m.account.GetConfiguredRelays(); err != nil {
			return err
		}
	}
	cfgs := make([]*schemas.RelayConfig, 0, len(ids))
	for _, id := range ids {
		if cfg := m.served(id); cfg != nil {
			cfgs = append(cfgs, cfg)
		}
	}
	return m.replace(cfgs)
}

// ReloadRelay rebuilds the endpoint of the relay with this ID from the account, once the relay's
// configuration there changed: the account's relay goes live under its current name, and with none
// the endpoint is removed. A relay that does not compile wraps ErrInvalidConfig and leaves the live
// endpoint as it was.
func (m *Manager) ReloadRelay(id string) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	cfg := m.served(id)
	if cfg == nil {
		m.remove(id)
		return nil
	}
	return m.install(cfg)
}

// served returns the relay with this ID as the account serves it, nil when it serves none. Callers
// hold writeMu.
func (m *Manager) served(id string) *schemas.RelayConfig {
	if m.account == nil {
		return nil
	}
	cfg, err := m.account.GetConfigForRelay(id)
	if err != nil {
		return nil
	}
	return cfg
}

// Names lists the names of the live endpoints, sorted.
func (m *Manager) Names() []string {
	current := m.endpoints.Load()
	names := make([]string, 0, len(current.byName))
	for name := range current.byName {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// JobLookup reports whether the relay with this ID started a job, open or settled, read by the
// status check routeKey names, with this upstream id.
// A lookup that could not answer (the store failed) returns its error, never a plain false, so a
// real status check is not charged or refused over a blip.
type JobLookup func(ctx context.Context, relayID, routeKey, jobID string) (bool, error)

// errJobLookupFailed is a status check whose job could not be confirmed because the lookup failed.
var errJobLookupFailed = errors.New("could not confirm the job this status check names; try again")

// SetJobLookup sets how the gateway confirms a status check names a job it started, so only such a
// call is relayed free and can settle it.
func (m *Manager) SetJobLookup(lookup JobLookup) {
	if lookup == nil {
		m.knownJob.Store(nil)
		return
	}
	m.knownJob.Store(&lookup)
}

// knownStatusCheck confirms a status check against the jobs the relay started: the candidates are
// tried most specific first, the first whose id names a started job wins, and every candidate
// reading that same id that also names a started job is kept for settlement. A made-up id (or a
// deeper path read as one) is never a status check. It costs one job lookup per candidate, and only
// for a call that fits a poll template. key names the candidate set, so a rewrite can be told apart.
func (m *Manager) knownStatusCheck(ctx context.Context, e *endpoint, req *schemas.BifrostRelayRequest) (id string, matches []schemas.RelayJobMatch, key string, err error) {
	candidates := e.statusCheckCandidates(ctx, req)
	key = statusCandidatesKey(candidates)
	lookup := m.knownJob.Load()
	if len(candidates) == 0 || lookup == nil {
		return "", nil, key, nil
	}
	failed := false
	for _, c := range candidates {
		if id != "" && c.id != id {
			continue
		}
		known, lookupErr := (*lookup)(ctx, e.cfg.ID, c.match.RouteKey, c.id)
		if lookupErr != nil {
			failed = true
			continue
		}
		if known {
			id = c.id
			matches = append(matches, c.match)
		}
	}
	// No candidate confirmed while one could not be checked: neither free nor priced, retry later.
	if id == "" && failed {
		return "", nil, key, errJobLookupFailed
	}
	return id, matches, key, nil
}

// get returns the live endpoint of the relay named name, nil for none.
func (m *Manager) get(name string) *endpoint {
	return m.endpoints.Load().byName[name]
}

// Request is one caller request to /relay/{Endpoint}{Path}. Headers are lower-cased with the
// caller's credentials and gateway headers already stripped.
type Request struct {
	Endpoint string
	Method   string
	Path     string // decoded, rooted
	RawQuery string
	Headers  map[string]string
	Body     []byte
}

// Result is a relayed call. Exactly one of Response (buffered, post-hooks done) and Stream
// (post-hooks run when the stream ends) is set.
type Result struct {
	Response *schemas.BifrostRelayResponse
	Stream   *Stream
}

func statusError(status int, message string) *schemas.BifrostError {
	return &schemas.BifrostError{
		IsBifrostError: true,
		StatusCode:     schemas.Ptr(status),
		Error:          &schemas.ErrorField{Message: message},
	}
}

// Serve relays one caller request: it matches the route, runs the Relays pre-hooks
// (which may refuse the call), sends the request, prices the reply and runs the post-hooks. A
// refusal before the hooks (unknown endpoint, no route, unmeasurable body) is returned as an error
// with its status and reaches no hook.
func (m *Manager) Serve(ctx *schemas.BifrostContext, in Request) (*Result, *schemas.BifrostError) {
	e := m.get(in.Endpoint)
	if e == nil {
		return nil, statusError(http.StatusNotFound, fmt.Sprintf("relay %q not found", in.Endpoint))
	}
	if name, dup := ambiguousHeader(in.Headers); dup {
		return nil, statusError(http.StatusBadRequest, fmt.Sprintf("header %s is set under two spellings; send it once", name))
	}
	// Routes match, and the model is read, on the headers the upstream receives: the caller's, its
	// x-bf-eh-* headers beneath them, then the operator's (see buildRequest).
	headers := e.routeHeaders(in.Headers, callerExtraHeaders(ctx))
	contentType, _ := headerValue("content-type", headers, e.operatorHeaders)
	p := e.plan(in.Method, in.Path, headers)
	noRoute := func() *schemas.BifrostError {
		return statusError(http.StatusNotFound, fmt.Sprintf("no route for %s %s on relay %q", in.Method, in.Path, in.Endpoint))
	}
	if !p.allowed && p.route != nil {
		return nil, statusError(http.StatusNotFound, fmt.Sprintf("route %s %s on relay %q is disabled", in.Method, in.Path, in.Endpoint))
	}
	// Only a relay with async jobs can let an unrouted call through, as a caller's status check.
	if !p.allowed && !e.hasJobs {
		return nil, noRoute()
	}
	// Forced fields go in first, so pricing, logs, status check matching and the upstream all see the sent body.
	body, created, err := applyBodyOverrides(p.body, in.Method, contentType, in.Body)
	if err != nil {
		if !p.allowed {
			return nil, noRoute()
		}
		return nil, statusError(http.StatusBadRequest, err.Error())
	}
	// A created body keeps a JSON content type the caller or operator already set (application/x-amz-json-1.1).
	// Set before the status check test, so it sees the content type that is sent with the body.
	if created && !isJSONBodyType(contentType) {
		// The relay's own Content-Type wins on the wire, so a JSON body created under a non-JSON one
		// would reach the API mislabelled; it is refused rather than sent.
		if relayType, set := e.operatorHeaders["content-type"]; set {
			if !p.allowed {
				return nil, noRoute()
			}
			return nil, statusError(http.StatusBadRequest, fmt.Sprintf("this route creates a JSON body for its forced fields, but the relay's extra headers set Content-Type to %q", relayType))
		}
		in.Headers = withJSONContentType(in.Headers)
		contentType = "application/json"
	}
	// A caller's status check for one of the relay's jobs is relayed free, whatever route it reaches
	// (a disabled one was refused above): the job is charged once, when it settles.
	if e.hasJobs && !hasDotSegment(in.Path) {
		probe := &schemas.BifrostRelayRequest{Method: strings.ToUpper(in.Method), Path: in.Path, RawQuery: in.RawQuery, Headers: in.Headers, Body: body}
		id, matches, key, lookupErr := m.knownStatusCheck(ctx, e, probe)
		if lookupErr != nil {
			return nil, statusError(http.StatusServiceUnavailable, lookupErr.Error())
		}
		p.statusKey = key
		if id != "" {
			p.statusJobID, p.statusMatches, p.allowed, p.billing = id, matches, true, false
		}
	}
	if !p.allowed {
		return nil, noRoute()
	}
	model, err := ReadRequestModel(p.usage.modelSource, body, contentType, in.RawQuery, p.usage.effectiveModelPath())
	if err != nil {
		return nil, statusError(http.StatusBadRequest, err.Error())
	}
	if p.billing {
		if err := p.usage.requestBodyError(body); err != nil {
			return nil, statusError(http.StatusBadRequest, err.Error())
		}
	}
	req := &schemas.BifrostRelayRequest{
		RelayID:    e.cfg.ID,
		RelayName:  e.cfg.Name,
		Method:     strings.ToUpper(in.Method),
		Path:       in.Path,
		RawQuery:   in.RawQuery,
		Headers:    in.Headers,
		Body:       body,
		Model:      model,
		RouteIndex: p.index,
		Billable:   p.billing,
		Streams:    p.stream == streamOn,
	}
	req.ShadowRouteIDs = p.shadowIDs
	if p.statusJobID != "" {
		req.StatusJob = e.statusJob(p.statusJobID, p.statusMatches)
	}
	if p.route != nil {
		req.RouteID = p.route.id
		req.RoutePath = e.cfg.Routes[p.index].Path
		req.RouteHeaders = p.route.matchedHeaders(headers, e.operatorLogHeaders)
	}
	if requestID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string); requestID == "" {
		ctx.SetValue(schemas.BifrostContextKeyRequestID, uuid.New().String())
	}
	return m.run(ctx, e, p, req)
}

// run is the hook gate: pre-hooks, the relay, then post-hooks for exactly the plugins whose
// pre-hooks ran. A streamed call keeps the pipeline until the stream ends.
func (m *Manager) run(ctx *schemas.BifrostContext, e *endpoint, p plan, req *schemas.BifrostRelayRequest) (result *Result, finalErr *schemas.BifrostError) {
	// Latency is the wall-clock the call spends in Bifrost, from the pre-hooks to the end of the
	// reply, and the upstream socket time accumulates on the context as it does for an LLM call
	// (DoHTTPRequest adds to it), so the row and the trace can split the two. A call the pre-hooks
	// answer (an access denial) never reaches the upstream and still records the time it took.
	start := time.Now()
	ctx.SetValue(schemas.BifrostContextKeyRequestStartTime, start)
	ctx.ResetUpstreamLatency()
	entrySpanID := ctx.Value(schemas.BifrostContextKeySpanID)
	var span *relaySpan
	m.pipelineMu.RLock()
	acquire, release := m.acquirePipeline, m.releasePipeline
	m.pipelineMu.RUnlock()
	var pipeline PluginPipeline
	if acquire != nil {
		pipeline = acquire()
	}
	released := false
	releaseOnce := func() {
		if !released && pipeline != nil && release != nil {
			released = true
			release(pipeline)
		}
	}

	preCount := 0
	postRun := false
	runPost := func(resp *schemas.BifrostRelayResponse, bErr *schemas.BifrostError) (*schemas.BifrostRelayResponse, *schemas.BifrostError) {
		if postRun {
			return resp, bErr
		}
		postRun = true
		if resp != nil {
			resp.Latency = time.Since(start).Milliseconds()
			if upstream, ok := schemas.GetUpstreamLatency(ctx); ok {
				resp.UpstreamLatency = upstream.Milliseconds()
			}
		}
		if bErr != nil {
			// An error carries the whole call's time, as a reply does, not only the upstream
			// attempt the transport timed; and it names its request type for the error headers,
			// the span and the error classification.
			bErr.ExtraFields.Latency = time.Since(start).Milliseconds()
			if bErr.ExtraFields.RequestType == "" {
				bErr.ExtraFields.RequestType = schemas.RelayRequest
			}
		}
		// The call is timed and its span ended whether or not hooks run: a manager with no plugin
		// pipeline still traces. The operation span ends before the post-hooks, as for MCP tools,
		// so its duration is the call and the hooks nest after it under the same parent.
		span.end(ctx, resp, bErr)
		if entrySpanID != nil {
			// The post-hooks' spans are siblings of the ended relay span, not its children.
			ctx.SetValue(schemas.BifrostContextKeySpanID, entrySpanID)
		}
		// The root span takes the upstream figure so the tracer can stamp Bifrost's overhead and
		// the logging plugin can backfill the row from the trace, as it does for LLM rows.
		ctx.StampUpstreamLatency()
		ctx.StampStreamOverhead()
		if pipeline == nil {
			return resp, bErr
		}
		return pipeline.RunRelayPostHooks(ctx, resp, bErr, preCount)
	}
	streaming := false
	defer func() {
		if r := recover(); r != nil {
			if m.logger != nil {
				m.logger.Error("recovered from panic in relay %s: %v", req.RelayName, r)
			}
			bErr := statusError(http.StatusInternalServerError, fmt.Sprintf("panic in relay: %v", r))
			bErr.ExtraFields.Latency = time.Since(start).Milliseconds()
			_, postErr := runPost(nil, bErr)
			if postErr == nil {
				postErr = bErr
			}
			result, finalErr = nil, postErr
			streaming = false
		}
		if !streaming {
			releaseOnce()
		}
	}()

	if pipeline != nil {
		var shortCircuit *schemas.RelayPluginShortCircuit
		var preReq *schemas.BifrostRelayRequest
		sentMethod, sentPath := req.Method, req.Path
		preReq, shortCircuit, preCount = pipeline.RunRelayPreHooks(ctx, req, func(entered int) { preCount = entered })
		if shortCircuit != nil {
			if shortCircuit.Response != nil {
				shortCircuit.Response.RelayName = req.RelayName
			}
			if shortCircuit.Error != nil && shortCircuit.Error.ExtraFields.Latency == 0 {
				shortCircuit.Error.ExtraFields.Latency = time.Since(start).Milliseconds()
			}
			// A refused call still gets its operation span, so the relay metrics derived from it
			// count denied grants, exhausted budgets and rate limits in the request and error
			// totals, as the MCP post-hook counts a refused tool call.
			span = startRelaySpan(ctx, entrySpanID, req, start)
			resp, bErr := runPost(shortCircuit.Response, shortCircuit.Error)
			if bErr != nil {
				return nil, bErr
			}
			if resp == nil {
				return nil, statusError(http.StatusInternalServerError, "relay short-circuit carried no response")
			}
			return &Result{Response: resp}, nil
		}
		if preReq != nil {
			req = preReq
		}
		// The call as sent is checked against the routes again: a disabled route answers 404 whatever the
		// call was admitted as, a status check included. Adding or removing a header can change which
		// route matches, so any relay with a disabled route looks again; one with none skips it when
		// method and path are unchanged.
		if req.Method != sentMethod || req.Path != sentPath || e.hasDisabled {
			// The headers as the first check saw them, the caller's x-bf-eh-* ones included, so an
			// unchanged call always lands on the same route.
			if route := e.selectRoute(req.Method, req.Path, e.routeHeaders(req.Headers, callerExtraHeaders(ctx))); route != nil && route.disabled {
				// The span starts first, so the refusal counts in relay metrics as a short-circuit does.
				span = startRelaySpan(ctx, entrySpanID, req, start)
				return recovered(runPost(nil, statusError(http.StatusNotFound, fmt.Sprintf("no route for %s %s on relay %q", req.Method, req.Path, req.RelayName))))
			}
		}
		// A pre-hook may rewrite the call, in place or with a new request, so the call that is sent
		// is matched again for settlement; its price was already decided on the call as received.
		if e.hasJobs {
			// An unchanged call keeps its lookup; a rewrite that changes which templates fit (or how they
			// read the id) is confirmed again, so a newly matched route reaches settlement too.
			if statusCandidatesKey(e.statusCheckCandidates(ctx, req)) != p.statusKey {
				wasStatusCheck := p.statusJobID != ""
				var lookupErr error
				p.statusJobID, p.statusMatches, p.statusKey, lookupErr = m.knownStatusCheck(ctx, e, req)
				if lookupErr != nil {
					span = startRelaySpan(ctx, entrySpanID, req, start)
					return recovered(runPost(nil, statusError(http.StatusServiceUnavailable, lookupErr.Error())))
				}
				// Rewritten into something that is no longer a status check: refused. It was admitted, logged
				// and checked as a free status check, so it is never sent as another, priced call.
				if wasStatusCheck && p.statusJobID == "" {
					span = startRelaySpan(ctx, entrySpanID, req, start)
					return recovered(runPost(nil, statusError(http.StatusNotFound, fmt.Sprintf("no route for %s %s on relay %q", req.Method, req.Path, req.RelayName))))
				}
			}
		}
	}

	span = startRelaySpan(ctx, entrySpanID, req, start)
	upstream := upstreamRequest{method: req.Method, path: req.Path, rawQuery: req.RawQuery, headers: req.Headers, body: req.Body}
	requestUnits := p.usage.requestUnits(req.Body)

	var reply *bufferedResult
	var bErr *schemas.BifrostError
	// With large-payload optimization on, a reply the relay would buffer is opened on the streaming
	// client so one past the response threshold can be forwarded as a stream instead of held, as an
	// LLM reply is, unless the route reads its usage or job from the body (readsReplyBody).
	threshold := largeResponseThreshold(ctx)
	// A caller's status check is read the way any reply is, as batch and video settle from what the
	// normal path read: one read whole can settle its job at once, one handed off as a stream (past
	// the threshold, or an event stream) is settled by the sweeper, at the same price.
	statusJobID := p.statusJobID
	if p.readsReplyBody() {
		threshold = 0
	}
	if p.stream == streamOff && threshold <= 0 {
		reply, bErr = e.doBuffered(ctx, upstream)
	} else {
		resp, start, releaseOpen, openErr := e.openStream(ctx, upstream)
		if openErr != nil {
			return recovered(runPost(nil, openErr))
		}
		// Until a stream owns the reply, it is released here, whatever happens below (a panic
		// included): the header bound and the upstream connection are never left open.
		handedOff := false
		defer func() {
			if !handedOff {
				releaseOpen()
				_ = resp.Body.Close()
			}
		}()
		finish := func(final *schemas.BifrostRelayResponse, bErr *schemas.BifrostError) {
			// Released whatever the post-hooks do, a panic included, so the pooled pipeline and
			// the open reply are never lost.
			defer releaseOnce()
			defer releaseOpen()
			final.RelayName = req.RelayName
			runPost(final, bErr)
		}
		// Any status is streamed as the upstream sent it, an error reply included, as a passthrough
		// stream is; the stream reports the status and its post-hooks log it as an error.
		if p.stream != streamOff && (p.stream == streamOn || isEventStream(resp.Header.Get("Content-Type"))) {
			streaming = true
			// A streamed reply is accounted the way an LLM stream is: event parsing and the time spent
			// blocked writing to the caller are measured, so the overhead is Bifrost's own work rather
			// than the whole wall clock minus the upstream. Only a stream pays for the accumulator, as
			// only handleStreamRequest resets it on the LLM path.
			ctx.ResetStreamOverhead()
			stream := newStream(ctx, e, resp, start, p.usage, p.billing, requestUnits, finish)
			handedOff = true
			return &Result{Stream: stream}, nil
		}
		// Not an event stream: read and price it as a buffered reply, whatever the caller asked for,
		// unless it is past the large-payload response threshold.
		if threshold > 0 {
			var ahead []byte
			var large bool
			reply, ahead, large, bErr = e.readOrHandOff(resp, start, threshold)
			if large {
				streaming = true
				ctx.ResetStreamOverhead()
				stream := newStream(ctx, e, resp, start, p.usage, p.billing, requestUnits, finish)
				stream.handOffLarge(ahead)
				handedOff = true
				return &Result{Stream: stream}, nil
			}
		} else {
			reply, bErr = e.readBuffered(resp, start, true)
		}
	}
	if bErr != nil {
		return recovered(runPost(nil, bErr))
	}
	resp := &schemas.BifrostRelayResponse{
		RelayID:    req.RelayID,
		RelayName:  req.RelayName,
		StatusCode: reply.status,
		Headers:    reply.headers,
		Body:       reply.body,
		BytesOut:   int64(len(reply.body)),
		Latency:    reply.latency.Milliseconds(),
	}
	if p.billing && reply.status >= 200 && reply.status < 300 {
		resp.Usage = extractUsage(p.usage, reply.contentType, reply.body, requestUnits)
		// A route that starts a job hands the job id and its settlement snapshot to the logging
		// plugin, which records it for the sweeper. The start call is still counted here.
		// A status check never starts a job, even when its reply carries an id at the job's id path.
		if statusJobID == "" {
			job, err := p.route.jobHandle(reply.contentType, reply.body)
			if err != nil {
				resp.Usage.JobUntracked = err.Error()
				if m.logger != nil {
					m.logger.Warn("relay %s: %v; the call is billed without settling a job", req.RelayName, err)
				}
			}
			resp.Usage.Job = job
		}
	}
	if statusJobID != "" && reply.status >= 200 && reply.status < 300 {
		resp.JobStatusCheck = &schemas.RelayJobStatusCheck{JobID: statusJobID, ContentType: reply.contentType, Matches: p.statusMatches}
	}
	// A post-hook that clears the response without an error is refused like an empty recovery.
	return recovered(runPost(resp, nil))
}

// recovered turns a post-hook outcome into a result: a post-hook may replace an error with a
// response, which is then returned as a buffered reply, and an outcome with neither is refused.
func recovered(resp *schemas.BifrostRelayResponse, bErr *schemas.BifrostError) (*Result, *schemas.BifrostError) {
	if bErr != nil {
		return nil, bErr
	}
	if resp == nil {
		return nil, statusError(http.StatusBadGateway, "relay post-hooks returned neither a response nor an error")
	}
	return &Result{Response: resp}, nil
}

// ErrRelayNotFound marks a poll for a relay that is not loaded, as opposed to an upstream 404.
var ErrRelayNotFound = errors.New("relay not found")

// RelayNotFoundError is the error PollJob returns for a relay that is not loaded, naming it by ID.
func RelayNotFoundError(id string) *schemas.BifrostError {
	bErr := statusError(http.StatusNotFound, fmt.Sprintf("relay %q not found", id))
	bErr.Error.Error = ErrRelayNotFound
	return bErr
}

// JobPollResponse is the upstream reply to a job poll, with the name of the relay that sent it.
type JobPollResponse struct {
	RelayName   string
	StatusCode  int
	ContentType string
	Body        []byte
}

// PollJob sends a job poll for the sweeper to the relay with this ID, with the endpoint's
// credential, and answers with the relay's current name. It skips the hooks and the route check: the
// poll is the operator's own configured request, not a caller's, and is not billed by itself.
func (m *Manager) PollJob(ctx *schemas.BifrostContext, relayID string, poll JobPollRequest) (*JobPollResponse, *schemas.BifrostError) {
	e := m.endpoints.Load().byID[relayID]
	if e == nil {
		return nil, RelayNotFoundError(relayID)
	}
	headers := make(map[string]string, len(poll.Headers))
	for k, v := range poll.Headers {
		headers[k] = v
	}
	reply, bErr := e.doBuffered(ctx, upstreamRequest{method: poll.Method, path: poll.Path, rawQuery: poll.RawQuery, headers: headers, body: poll.Body, internal: true})
	if bErr != nil {
		return nil, bErr
	}
	return &JobPollResponse{RelayName: e.cfg.Name, StatusCode: reply.status, ContentType: reply.contentType, Body: reply.body}, nil
}
