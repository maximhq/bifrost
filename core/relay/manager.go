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
	"github.com/maximhq/bifrost/core/callercreds"
	"github.com/maximhq/bifrost/core/schemas"
)

// PluginPipeline is the narrow view of the core plugin pipeline the relay needs, declared here so
// this package never imports the core bifrost package. It is the Relays analogue of
// agent.PluginPipeline.
type PluginPipeline interface {
	RunRelayPreHooks(ctx *schemas.BifrostContext, req *schemas.BifrostRelayRequest, entered func(int)) (*schemas.BifrostRelayRequest, *schemas.RelayPluginShortCircuit, int)
	RunRelayPostHooks(ctx *schemas.BifrostContext, resp *schemas.BifrostRelayResponse, bifrostErr *schemas.BifrostError, runFrom int) (*schemas.BifrostRelayResponse, *schemas.BifrostError)
}

// Store is the persistence the manager reads relays from and writes them to, satisfied by the
// config store. It is declared here so this package never imports the framework, as agent.Store is.
type Store interface {
	ListRelays(ctx context.Context) ([]*schemas.RelayConfig, error)
	GetRelay(ctx context.Context, name string) (*schemas.RelayConfig, error)
	CreateRelay(ctx context.Context, cfg *schemas.RelayConfig, configHash string) error
	UpdateRelay(ctx context.Context, cfg *schemas.RelayConfig, configHash string) error
	DeleteRelay(ctx context.Context, name string) error
	GetRelayGrantedVirtualKeyIDs(ctx context.Context, name string) ([]string, error)
}

var (
	// ErrStoreDisabled is returned by every store-backed method of a manager built without a store.
	ErrStoreDisabled = errors.New("config store is disabled: relays cannot be managed")
	// ErrInvalidConfig wraps a config that does not validate or compile, so a handler can answer
	// 400 without parsing the message.
	ErrInvalidConfig = errors.New("invalid relay")
)

// Manager holds the configured endpoints and relays calls to them. Reads take one atomic load;
// writes build a new map and swap it in, so a request never sees a half-updated endpoint.
// Mutations that touch the store (Create, Update, Delete, Reload, ReloadRelay) are serialized by
// mutations, so the live endpoint, the stored row and a rollback after a failed save always come
// from the same call, the way agent.Manager serializes registration changes.
type Manager struct {
	endpoints atomic.Pointer[map[string]*endpoint]
	writeMu   sync.Mutex
	mutations sync.Mutex
	store     Store

	pipelineMu      sync.RWMutex
	acquirePipeline func() PluginPipeline
	releasePipeline func(PluginPipeline)

	// globalProxy returns the proxy an endpoint without its own inherits, nil for none.
	globalProxy func() (*schemas.ProxyConfig, error)
	logger      schemas.Logger
	// knownJob reports whether a relay started a job with this id on this job route; nil (no job
	// store) relays no call as a status check.
	knownJob atomic.Pointer[JobLookup]
	// perUserCreds resolves each identity's own credential for a per-user relay; nil refuses such calls.
	perUserCreds atomic.Pointer[perUserCredentials]
}

// NewManager returns an empty manager. store may be nil, in which case endpoints can only be made
// live through Upsert and Replace and every store-backed method returns ErrStoreDisabled.
func NewManager(store Store, logger schemas.Logger) *Manager {
	m := &Manager{store: store, logger: logger}
	empty := map[string]*endpoint{}
	m.endpoints.Store(&empty)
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
// effectiveProxy). It takes effect on the next Upsert of each endpoint. An error from it refuses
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

// Upsert validates and compiles cfg and makes it live, replacing an endpoint of the same name.
func (m *Manager) Upsert(cfg *schemas.RelayConfig) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	if cfg == nil {
		return fmt.Errorf("relay config is required")
	}
	proxy, err := m.effectiveProxy(cfg.ProxyConfig)
	if err != nil {
		return fmt.Errorf("%w: global proxy: %w", ErrInvalidConfig, err)
	}
	e, err := newEndpoint(cfg, proxy)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	old := *m.endpoints.Load()
	next := make(map[string]*endpoint, len(old)+1)
	for k, v := range old {
		next[k] = v
	}
	next[cfg.Name] = e
	m.endpoints.Store(&next)
	return nil
}

// RemoveRuntime takes an endpoint out of service without touching the store, after its row was
// deleted here or on another node. Calls already in flight finish on the old instance.
func (m *Manager) RemoveRuntime(name string) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	old := *m.endpoints.Load()
	if _, ok := old[name]; !ok {
		return
	}
	next := make(map[string]*endpoint, len(old))
	for k, v := range old {
		if k != name {
			next[k] = v
		}
	}
	m.endpoints.Store(&next)
}

// Replace swaps the whole set, for a resync from the config store. Endpoints that fail to compile
// are skipped and reported; the rest go live.
func (m *Manager) Replace(cfgs []*schemas.RelayConfig) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	next := make(map[string]*endpoint, len(cfgs))
	var errs []string
	for _, cfg := range cfgs {
		if cfg == nil {
			continue
		}
		proxy, err := m.effectiveProxy(cfg.ProxyConfig)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: global proxy: %v", cfg.Name, err))
			continue
		}
		e, err := newEndpoint(cfg, proxy)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", cfg.Name, err))
			continue
		}
		next[cfg.Name] = e
	}
	m.endpoints.Store(&next)
	if len(errs) > 0 {
		return fmt.Errorf("relays skipped: %s", strings.Join(errs, "; "))
	}
	return nil
}

// List returns every stored relay.
func (m *Manager) List(ctx context.Context) ([]*schemas.RelayConfig, error) {
	if m.store == nil {
		return nil, ErrStoreDisabled
	}
	return m.store.ListRelays(ctx)
}

// Get returns one stored relay; the store's not-found error passes through.
func (m *Manager) Get(ctx context.Context, name string) (*schemas.RelayConfig, error) {
	if m.store == nil {
		return nil, ErrStoreDisabled
	}
	return m.store.GetRelay(ctx, name)
}

// Create validates cfg, stores it (so the vault and encryption hooks see the credential) and makes
// the stored row live. A row that cannot be read back or compiled is removed again, so a retry
// never meets a conflict for a relay that never served. It returns the stored, resolved config.
func (m *Manager) Create(ctx context.Context, cfg *schemas.RelayConfig) (*schemas.RelayConfig, error) {
	if m.store == nil {
		return nil, ErrStoreDisabled
	}
	if cfg == nil {
		return nil, fmt.Errorf("%w: config is required", ErrInvalidConfig)
	}
	cfg.Name = strings.TrimSpace(cfg.Name)
	if err := cfg.ValidateEndpoint(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	if err := cfg.RepeatedRoute(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	schemas.FillRelayRouteIDs(cfg.Routes)
	m.mutations.Lock()
	defer m.mutations.Unlock()
	if err := m.store.CreateRelay(ctx, cfg, ""); err != nil {
		return nil, err
	}
	stored, err := m.store.GetRelay(ctx, cfg.Name)
	if err != nil {
		m.rollbackCreate(cfg.Name)
		return nil, err
	}
	if err := m.Upsert(stored); err != nil {
		// The row is valid by construction; a compile failure here (a bad CA, a proxy that does not
		// parse) is reported, and the stored row is rolled back so the two never disagree.
		m.rollbackCreate(cfg.Name)
		return nil, err
	}
	return stored, nil
}

// rollbackCreate removes a just-created row that could not go live. It runs under its own bounded
// context, since the caller's may be what timed out, and logs a failure rather than hide it: the
// row would then stay stored but unserved until it is deleted.
func (m *Manager) rollbackCreate(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := m.store.DeleteRelay(ctx, name); err != nil && m.logger != nil {
		m.logger.Error("relay %s: create failed and removing the stored row also failed: %v", name, err)
	}
}

// Update replaces the relay named with cfg. A secret sent back in its redacted form keeps the
// stored value, so a client can save an edit without ever holding the credential. The new config
// goes live before the row is written, so a config that does not compile is refused without a
// write; a write that fails restores the previous config.
func (m *Manager) Update(ctx context.Context, name string, cfg *schemas.RelayConfig) (*schemas.RelayConfig, error) {
	if m.store == nil {
		return nil, ErrStoreDisabled
	}
	if cfg == nil {
		return nil, fmt.Errorf("%w: config is required", ErrInvalidConfig)
	}
	if cfg.Name != "" && cfg.Name != name {
		return nil, fmt.Errorf("%w: a relay's name cannot be changed", ErrInvalidConfig)
	}
	m.mutations.Lock()
	defer m.mutations.Unlock()
	previous, err := m.store.GetRelay(ctx, name)
	if err != nil {
		return nil, err
	}
	cfg.Name = name
	cfg.MergeRedacted(previous)
	// IDs are settled before the config goes live, so the live routes and the stored rows agree. A
	// route sent without an ID takes the stored route's with the same method, path and headers, as on
	// a config.json reload, so a client that predates route IDs does not drop every grant.
	if err := schemas.ValidateRelayRouteIDs(cfg.Routes); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	if err := schemas.CheckRelayRouteIDsExist(previous.Routes, cfg.Routes); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	schemas.MatchRelayRouteIDs(previous.Routes, cfg.Routes)
	sortRoutesAsStored(previous.Routes, cfg.Routes)
	if err := cfg.ValidateEndpoint(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	if err := cfg.RepeatedRoute(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	if err := m.Upsert(cfg); err != nil {
		return nil, err
	}
	if err := m.store.UpdateRelay(ctx, cfg, ""); err != nil {
		if rbErr := m.Upsert(previous); rbErr != nil && m.logger != nil {
			m.logger.Error("relay %s: save failed and restoring the previous live config also failed: %v", name, rbErr)
		}
		return nil, err
	}
	return cfg, nil
}

// sortRoutesAsStored puts routes in the order the store keeps them: routes that already existed in
// their previous order, then new ones in the order sent. Equal-rank routes break ties on this
// order, so the live relay matches what peers load from the database.
func sortRoutesAsStored(prev, routes []schemas.RelayRouteConfig) {
	pos := make(map[string]int, len(prev))
	for i, route := range prev {
		pos[route.ID] = i
	}
	rank := func(route schemas.RelayRouteConfig) int {
		if i, ok := pos[route.ID]; ok {
			return i
		}
		return len(prev)
	}
	sort.SliceStable(routes, func(i, j int) bool { return rank(routes[i]) < rank(routes[j]) })
}

// Delete removes the stored row and takes the relay out of service. It returns the ids of the
// virtual keys whose grants the delete cascaded away, so the caller can refresh their in-memory
// copies; the store's not-found error passes through when there is no such relay.
func (m *Manager) Delete(ctx context.Context, name string) ([]string, error) {
	if m.store == nil {
		return nil, ErrStoreDisabled
	}
	m.mutations.Lock()
	defer m.mutations.Unlock()
	if _, err := m.store.GetRelay(ctx, name); err != nil {
		return nil, err
	}
	// Read the grants before deleting, since the cascade removes them.
	granted, err := m.store.GetRelayGrantedVirtualKeyIDs(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("read relay grants: %w", err)
	}
	if err := m.store.DeleteRelay(ctx, name); err != nil {
		return nil, err
	}
	m.RemoveRuntime(name)
	return granted, nil
}

// GrantedVirtualKeyIDs returns the ids of the virtual keys granted the relay named, so a caller can
// refresh them after an edit that takes routes away.
func (m *Manager) GrantedVirtualKeyIDs(ctx context.Context, name string) ([]string, error) {
	if m.store == nil {
		return nil, ErrStoreDisabled
	}
	return m.store.GetRelayGrantedVirtualKeyIDs(ctx, name)
}

// Reload recompiles every relay from the store, under the same lock as the other mutations so a
// rebuild never installs a snapshot older than a save that ran alongside it. It runs at startup
// and after the global proxy changes, since a relay without its own proxy resolved the inherited
// one when built.
func (m *Manager) Reload(ctx context.Context) error {
	if m.store == nil {
		return ErrStoreDisabled
	}
	m.mutations.Lock()
	defer m.mutations.Unlock()
	cfgs, err := m.store.ListRelays(ctx)
	if err != nil {
		return err
	}
	return m.Replace(cfgs)
}

// ReloadRelay brings one live relay in line with its stored row, which is what another node
// does when told the relay was created or updated here. A relay deleted elsewhere is removed
// with RemoveRuntime.
func (m *Manager) ReloadRelay(ctx context.Context, name string) (*schemas.RelayConfig, error) {
	if m.store == nil {
		return nil, ErrStoreDisabled
	}
	m.mutations.Lock()
	defer m.mutations.Unlock()
	stored, err := m.store.GetRelay(ctx, name)
	if err != nil {
		return nil, err
	}
	if err := m.Upsert(stored); err != nil {
		return nil, err
	}
	return stored, nil
}

// Names lists the live endpoints, sorted.
func (m *Manager) Names() []string {
	current := *m.endpoints.Load()
	names := make([]string, 0, len(current))
	for name := range current {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// JobLookup reports whether relayName started a job, open or settled, read by the status check
// routeKey names, with this upstream id.
// A lookup that could not answer (the store failed) returns its error, never a plain false, so a
// real status check is not charged or refused over a blip.
type JobLookup func(ctx context.Context, relayName, routeKey, jobID string) (bool, error)

// errJobLookupFailed is a status check whose job could not be confirmed because the lookup failed.
var errJobLookupFailed = errors.New("could not confirm the job this status check names; try again")

// HasJobLookup reports whether status checks can be confirmed, and so relayed free.
func (m *Manager) HasJobLookup() bool {
	return m.knownJob.Load() != nil
}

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
		known, lookupErr := (*lookup)(ctx, e.cfg.Name, c.match.RouteKey, c.id)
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

func (m *Manager) get(name string) *endpoint {
	return (*m.endpoints.Load())[name]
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
	if e.cfg.Auth.Type.IsPerUser() {
		perUserAuth, credErr := m.perUserCredential(ctx, e, true)
		if credErr != nil {
			return recovered(runPost(nil, credErr))
		}
		upstream.perUserAuth = perUserAuth
	}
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
		if bErr == nil && retriesWithRefreshedToken(e, reply.status) {
			var retry bool
			if upstream.perUserAuth, retry, bErr = m.refreshedPerUserCredential(ctx, e, true); retry {
				reply, bErr = e.doBuffered(ctx, upstream)
			}
		}
	} else {
		resp, start, releaseOpen, openErr := e.openStream(ctx, upstream)
		if openErr == nil && retriesWithRefreshedToken(e, resp.StatusCode) {
			perUserAuth, retry, refreshErr := m.refreshedPerUserCredential(ctx, e, true)
			switch {
			case refreshErr != nil:
				releaseOpen()
				_ = resp.Body.Close()
				return recovered(runPost(nil, refreshErr))
			case retry:
				releaseOpen()
				_ = resp.Body.Close()
				upstream.perUserAuth = perUserAuth
				resp, start, releaseOpen, openErr = e.openStream(ctx, upstream)
			}
		}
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

// RelayNotFoundError is the error PollJob returns for a relay that is not loaded.
func RelayNotFoundError(name string) *schemas.BifrostError {
	bErr := statusError(http.StatusNotFound, fmt.Sprintf("relay %q not found", name))
	bErr.Error.Error = ErrRelayNotFound
	return bErr
}

// JobPollResponse is the upstream reply to a job poll.
type JobPollResponse struct {
	StatusCode  int
	ContentType string
	Body        []byte
}

// PollJob sends a job poll for the sweeper with the endpoint's credential. It skips the hooks and
// the route check: the poll is the operator's own configured request, not a caller's, and is not
// billed by itself. On a per-user relay the poll carries the credential of the job's owner, the
// identity on ctx; an owner with none usable sends nothing (PerUserNotConnected tells that error
// apart), and a poll never starts a flow to connect one.
func (m *Manager) PollJob(ctx *schemas.BifrostContext, endpointName string, poll JobPollRequest) (*JobPollResponse, *schemas.BifrostError) {
	e := m.get(endpointName)
	if e == nil {
		return nil, RelayNotFoundError(endpointName)
	}
	headers := make(map[string]string, len(poll.Headers))
	for k, v := range poll.Headers {
		headers[k] = v
	}
	upstream := upstreamRequest{method: poll.Method, path: poll.Path, rawQuery: poll.RawQuery, headers: headers, body: poll.Body, internal: true}
	if e.cfg.Auth.Type.IsPerUser() {
		perUserAuth, credErr := m.perUserCredential(ctx, e, false)
		if credErr != nil {
			return nil, credErr
		}
		upstream.perUserAuth = perUserAuth
	}
	reply, bErr := e.doBuffered(ctx, upstream)
	if bErr == nil && retriesWithRefreshedToken(e, reply.status) {
		var retry bool
		if upstream.perUserAuth, retry, bErr = m.refreshedPerUserCredential(ctx, e, false); retry {
			reply, bErr = e.doBuffered(ctx, upstream)
		}
	}
	if bErr != nil {
		return nil, bErr
	}
	return &JobPollResponse{StatusCode: reply.status, ContentType: reply.contentType, Body: reply.body}, nil
}

// PerUserNotConnected reports whether PollJob sent nothing because the job's owner holds no usable
// credential of their own for the relay.
func PerUserNotConnected(bErr *schemas.BifrostError) bool {
	return bErr != nil && bErr.Error != nil && (errors.Is(bErr.Error.Error, callercreds.ErrNotConnected) || errors.Is(bErr.Error.Error, callercreds.ErrNoIdentity))
}
