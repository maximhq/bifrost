package traceingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/logstore"
)

var (
	// ErrUnauthorized is returned when dashboard auth is on and a request carries no valid credential.
	ErrUnauthorized = errors.New("dashboard credentials are missing or not valid")
	// ErrForbidden is returned when a scoped credential names a project it may not write to.
	ErrForbidden = errors.New("this credential cannot write to this project")
	// ErrRateLimited is returned when spans arrive faster than the configured cap.
	ErrRateLimited = errors.New("trace ingest is over its span rate limit")
	// ErrBatchOverRateLimit is returned when one request holds more spans than the per-second cap
	// allows at all. Retrying it cannot succeed: the SDK must send smaller batches.
	ErrBatchOverRateLimit = errors.New("request holds more spans than the per-second span cap")
	// ErrProjectGone is returned when the request's project was deleted after the request resolved
	// it. Nothing was stored; retrying cannot succeed.
	ErrProjectGone = errors.New("trace project was deleted")
	// ErrInvalidSpan marks a span part the trace store cannot hold, such as one with an ID wider
	// than its column. No retry changes the answer, so a transport reports it as a bad request.
	ErrInvalidSpan = errors.New("invalid span")
	// ErrClosed is returned once the service has been closed.
	ErrClosed = errors.New("trace ingest is closed")
	// ErrProjectNotFound is returned by FindProject when the request names no existing project.
	ErrProjectNotFound = errors.New("trace project does not exist")
	// ErrPartIdentityUnavailable is returned while part hooks are registered and the shared part
	// identity key could not be loaded. The request is not stored, and the SDK retries it.
	ErrPartIdentityUnavailable = errors.New("the trace part identity key is not available")
)

// ConfigStore is the part of the config store the ingest path reads and writes.
type ConfigStore interface {
	GetTraceProject(ctx context.Context, id string) (*tables.TableTraceProject, error)
	GetTraceProjectByName(ctx context.Context, name string) (*tables.TableTraceProject, error)
	CreateTraceProject(ctx context.Context, project *tables.TableTraceProject) error
}

// Config tunes the ingest path. The zero value is usable.
type Config struct {
	// CommitWindow is an extra wait for more requests before a batch is written (see commitLoop).
	CommitWindow time.Duration
	// MaxBatchParts caps one commit. A request is never split across commits.
	MaxBatchParts int
	// RollupInterval is how often traces marked dirty get their rollup rebuilt.
	RollupInterval time.Duration
	// PartRetention is how long a received part is kept for refolds. A span outlives its parts.
	PartRetention time.Duration
	// MaxSpansPerSecond caps ingest across all callers. Zero means no cap.
	MaxSpansPerSecond int
	// Live is the live store the service keeps its caches in and reads the client settings from on
	// each use: the log retention default, for projects that set none (zero keeps forever), and the
	// global content switch, which stores no span content when on. Without one the service keeps its
	// caches in a store of its own and reads no settings.
	Live                *livestore.Store
	PartIdentityKey     []byte                                    // keys part ids while part hooks are registered (see partIdentityKey)
	LoadPartIdentityKey func(ctx context.Context) ([]byte, error) // loads that key on first use when PartIdentityKey is not set
	DefaultProjectName  string                                    // the project a request that names none goes to, created on first use
	// Pricer estimates the cost of spans whose SDK sent none. Nil leaves them unpriced.
	Pricer Pricer
	// Now is the clock the per-key rate windows count by. Nil means time.Now.
	Now func() time.Time
}

func (c Config) withDefaults() Config {
	if c.MaxBatchParts <= 0 {
		c.MaxBatchParts = 2000
	}
	if c.RollupInterval <= 0 {
		c.RollupInterval = 250 * time.Millisecond
	}
	if c.PartRetention <= 0 {
		c.PartRetention = 7 * 24 * time.Hour
	}
	if c.DefaultProjectName == "" {
		c.DefaultProjectName = DefaultProjectName
	}
	return c
}

// DefaultProjectName is the project traces go to when the SDK names none.
const DefaultProjectName = "default"

// Principal is who an ingest request acts as. SDKs authenticate with the dashboard's own
// credentials, which act as the admin: every project, created on first use. Enterprise can narrow a
// principal to some projects, for a scoped API key: ProjectIDs lists them, and is ignored when
// AllProjects is set.
type Principal struct {
	ProjectIDs        []string
	LogContent        bool
	CanCreateProjects bool
	AllProjects       bool
}

// AdminPrincipal is the principal of a request that passed dashboard auth, or of any request when
// dashboard auth is off.
func AdminPrincipal() *Principal {
	return &Principal{LogContent: true, CanCreateProjects: true, AllProjects: true}
}

// Allows reports whether the principal may read and write the project.
func (p *Principal) Allows(projectID string) bool { return p.allows(projectID) }

func (p *Principal) allows(projectID string) bool {
	if p.AllProjects {
		return true
	}
	for _, id := range p.ProjectIDs {
		if id == projectID {
			return true
		}
	}
	return false
}

// SpanHook runs on every folded span before it is stored. The gateway matcher and the cost
// resolver are hooks.
type SpanHook func(ctx context.Context, span *logstore.TraceSpan)

// Service is the ingest path shared by every vendor adapter.
type Service struct {
	store  logstore.TraceStore
	config ConfigStore
	cfg    Config
	logger schemas.Logger
	hooks  []SpanHook
	pricer Pricer
	// partHooks run on each received part before it is stored; traceHooks on each completed trace.
	partHooks  []PartHook
	traceHooks []TraceHook
	export     *exportState
	// partKey is the part identity key in use: Config.PartIdentityKey, or the one loaded on demand.
	partKey atomic.Pointer[[]byte]

	requests chan *commitRequest
	done     chan struct{}
	exited   chan struct{} // closed when the committer has drained and returned
	wg       sync.WaitGroup
	closing  sync.Once
	// admitMu guards closed. StartRollups checks closed under it too, so no worker starts after
	// Close. A sender checks closed and joins inflight under it, then sends with
	// no lock held, so a sender blocked on a full queue never holds up Close or a later Barrier.
	admitMu sync.Mutex
	closed  bool
	// inflight counts the senders admitted before Close. Close waits for them before it closes
	// done, so every request accepted before Close is in the channel when the committer drains it.
	inflight sync.WaitGroup
	// rollupStart starts the rollup worker once; see StartRollups.
	rollupStart sync.Once

	live     *livestore.Store
	ownsLive bool
	projects *livestore.Cache[*tables.TableTraceProject] // by project id or name
	rate     rateWindow                                  // the current second's count of spans
	rateMu   sync.Mutex                                  // orders the count of the rate window
	// now is the clock the rate window counts by; tests replace it to hold a window still.
	now func() time.Time

	// spanWriteMu serializes the fold commit with enrichment writes. See write and updateEnrichment.
	spanWriteMu sync.Mutex
	// retries schedules another look at traces whose calls are not all linked yet, by trace.
	retries *livestore.Table[logstore.TraceKey, matchRetry]
	retryMu sync.Mutex // orders the read and write of one retry entry
}

// matchRetry is a trace's place in the retry schedule. pending holds the spans the last pass left
// unsettled, sorted: a span missing from it restarts the schedule, so a call first seen late still
// gets every retry, while passes that see the same spans spend the attempts.
type matchRetry struct {
	attempt int
	at      time.Time
	final   bool     // the last refresh after every link was final, not a retry for an unlinked call
	pending []string // the spans the last pass left unlinked or waiting for a final gateway row
	// export is set on a pass booked by scheduleExportRetry for an export only, not the matching
	// schedule's last refresh.
	export bool
}

type rateWindow struct {
	second int64
	count  int
}

type commitRequest struct {
	parts   []*logstore.TraceSpanPart
	spans   []*SpanPart               // same order as parts
	scores  []*logstore.TraceScore    // written with the parts, in the same commit
	keys    []logstore.TraceKey       // the trace of each score, for the rollup
	project *tables.TableTraceProject // the project the request was resolved against
	hidden  bool
	// spanExpiry is the expiry read at admission, the one that caps the request's parts, so a new
	// span and its parts expire together even when retention changes before the fold. A new span
	// several requests of one batch touch takes the earliest of theirs, and every part of it in
	// the batch is capped at that one.
	spanExpiry *time.Time
	result     chan error
}

const (
	projectCacheTTL = 30 * time.Second
	// projectReadAttempts and projectReadWait bound how long a new project's read-back is retried.
	projectReadAttempts = 3
	projectReadWait     = 25 * time.Millisecond
)

// NewService builds the ingest service and starts its committer. The rollup worker starts with
// StartRollups, so hooks and the exporter registered before it see every trace.
func NewService(store logstore.TraceStore, config ConfigStore, cfg Config, logger schemas.Logger) *Service {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	s := &Service{
		store: store, config: config, cfg: cfg.withDefaults(), logger: logger, pricer: cfg.Pricer,
		requests: make(chan *commitRequest, 1024), done: make(chan struct{}), exited: make(chan struct{}),
		live: cfg.Live, now: now,
	}
	s.initLive()
	s.requeueRecentTraces()
	if len(s.cfg.PartIdentityKey) > 0 {
		s.partKey.Store(&s.cfg.PartIdentityKey)
	}
	s.wg.Add(1)
	go s.commitLoop()
	return s
}

// initLive builds the service's caches and tables in the live store. A store of its own is made
// when the config names none; the names are the service's, so a second service needs a store of
// its own.
func (s *Service) initLive() {
	if s.live == nil {
		live, err := livestore.New()
		if err != nil {
			panic(fmt.Sprintf("traceingest: live store: %v", err))
		}
		s.live, s.ownsLive = live, true
	}
	ctx := context.Background()
	var err error
	s.projects, err = s.live.NewCache[*tables.TableTraceProject](ctx, "traceingest_projects",
		livestore.WithCacheTTL(func(*tables.TableTraceProject) time.Duration { return projectCacheTTL }))
	s.must(err)
	s.retries, err = s.live.NewTable[logstore.TraceKey, matchRetry](ctx, "traceingest_retries")
	s.must(err)
}

func (s *Service) must(err error) {
	if err != nil {
		panic(fmt.Sprintf("traceingest: live store table: %v", err))
	}
}

// clientSettings returns the client settings the live store holds, nil when it holds none.
func (s *Service) clientSettings() *configstore.ClientConfig {
	if s.live == nil {
		return nil
	}
	return s.live.Singletons.ClientSettings.Get()
}

// recentTraceLimit caps how many recently touched traces a new service queues again.
const recentTraceLimit = 1000

// requeueRecentTraces queues again every trace touched within the retry schedule's span. The
// schedule lives in memory, so after a restart a span that arrived before its gateway row, or a
// cost that was still to be refreshed, would otherwise never be looked at again. A trace that is
// already settled is looked at once and forgotten.
func (s *Service) requeueRecentTraces() {
	if s.store == nil {
		return
	}
	var window time.Duration
	for _, delay := range matchRetryDelays {
		window += delay
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	keys, err := s.store.ListRecentTraceKeys(ctx, time.Now().Add(-window), recentTraceLimit)
	if err == nil {
		err = s.store.MarkTracesDirty(ctx, keys)
	}
	if err != nil && s.logger != nil {
		s.logger.Warn("traceingest: failed to queue recent traces after start: %v", err)
	}
}

// partIdentityKey returns the key part ids are keyed with, loading it when it is loaded on demand.
// Nil with no error means ids are not keyed.
//
// While part hooks are registered, each part's id is an HMAC of the part as received, before the
// hooks rewrite it: a retried part keeps its id when the hooks' output changes, and the id is no
// plain hash of content the hooks removed. Config.PartIdentityKey sets the key; otherwise
// Config.LoadPartIdentityKey loads it on the first request that runs part hooks. Until a load
// succeeds those requests are refused with ErrPartIdentityUnavailable, so no part is stored under an
// id other nodes would not give it. Each refused request tries the load again; the first key loaded
// is kept.
func (s *Service) partIdentityKey(ctx context.Context) ([]byte, error) {
	if key := s.partKey.Load(); key != nil {
		return *key, nil
	}
	if s.cfg.LoadPartIdentityKey == nil {
		return nil, nil
	}
	key, err := s.cfg.LoadPartIdentityKey(ctx)
	if err == nil && len(key) == 0 {
		err = errors.New("the loaded key is empty")
	}
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("traceingest: refusing hooked ingest until the part identity key loads: %v", err)
		}
		return nil, fmt.Errorf("%w: %v", ErrPartIdentityUnavailable, err)
	}
	// Concurrent first loads read the same stored key; the first one stored is kept.
	s.partKey.CompareAndSwap(nil, &key)
	return *s.partKey.Load(), nil
}

// StartRollups starts the rollup worker, once. Call it when boot has registered its hooks and the
// exporter, which the worker reads without a lock: a trace waiting for a rollup when the service was
// built (marked dirty before a restart) then reaches every hook, and no registration runs beside the
// worker. The first request starts it too, for a caller that never calls it.
func (s *Service) StartRollups() {
	s.rollupStart.Do(func() {
		s.admitMu.Lock()
		defer s.admitMu.Unlock()
		if s.closed {
			return
		}
		s.wg.Add(1)
		go s.rollupLoop()
	})
}

// AddSpanHook registers a hook. Call it before the first request.
func (s *Service) AddSpanHook(hook SpanHook) {
	s.hooks = append(s.hooks, hook)
}

// PartHook runs on every received span part before anything of it is stored, the kept raw part
// included. It may rewrite the part's content: the enterprise build masks content this way. On a
// request whose content is not stored, it runs after the input, output and expected value are cleared,
// so it still rewrites the metadata that is kept.
type PartHook func(ctx context.Context, project *tables.TableTraceProject, part *SpanPart)

// AddPartHook registers a part hook. Call it before StartRollups and the first request.
func (s *Service) AddPartHook(hook PartHook) {
	s.partHooks = append(s.partHooks, hook)
}

// TraceHook runs each time the rollup of a completed trace is rebuilt: once when the trace
// completes, and again when a late part changes it. It runs on the rollup loop, so a hook that does
// slow work (the enterprise build runs evaluators) hands it off.
type TraceHook func(ctx context.Context, trace *logstore.Trace)

// AddTraceHook registers a trace hook. Call it before StartRollups and the first request.
func (s *Service) AddTraceHook(hook TraceHook) {
	s.traceHooks = append(s.traceHooks, hook)
}

// traceRolledUp runs the trace hooks and the connector export on a trace whose rollup was rebuilt.
// A trace still arriving is left until it completes. It reports whether the export could not start,
// so the caller books another pass.
func (s *Service) traceRolledUp(ctx context.Context, trace *logstore.Trace) (exportPending bool) {
	if trace == nil || trace.InProgress {
		return false
	}
	for _, hook := range s.traceHooks {
		hook(ctx, trace)
	}
	return s.exportTrace(ctx, trace)
}

// Store returns the trace store the service writes to.
func (s *Service) Store() logstore.TraceStore { return s.store }

// Close stops the workers after the queued requests are written, and waits for every admitted
// connector export. No request is accepted once it has started.
func (s *Service) Close() {
	s.CloseContext(context.Background())
}

// CloseContext is Close with the wait for admitted connector exports bounded by ctx: the exports
// still pending when ctx ends are given up (see TraceExporter). The queued requests are written
// whatever ctx says, before the stores close.
func (s *Service) CloseContext(ctx context.Context) {
	s.closing.Do(func() {
		s.admitMu.Lock()
		s.closed = true
		s.admitMu.Unlock()
		// The committer keeps reading requests until done closes, so every admitted send lands
		// or gives up on its own context, and this wait ends.
		s.inflight.Wait()
		close(s.done)
	})
	s.wg.Wait()
	if s.ownsLive {
		s.live.Close()
	}
	s.closeExports(ctx)
}

// enqueue hands a request to the committer. It returns ErrClosed once Close has started; a request
// it accepted is always answered, by a commit or by the drain at shutdown. It holds no lock while
// it waits on a full queue, so a closing service still refuses new callers at once.
func (s *Service) enqueue(ctx context.Context, request *commitRequest) error {
	if err := s.admit(); err != nil {
		return err
	}
	return s.send(ctx, request)
}

// admit registers a sender with the service, or returns ErrClosed once Close has started. Every
// successful admit is paired with one send, which releases the registration.
func (s *Service) admit() error {
	s.admitMu.Lock()
	defer s.admitMu.Unlock()
	if s.closed {
		return ErrClosed
	}
	s.inflight.Add(1)
	return nil
}

// send queues a request for a sender that admit registered and releases that registration when it
// returns, whether the request was queued or the context ended first.
func (s *Service) send(ctx context.Context, request *commitRequest) error {
	defer s.inflight.Done()
	select {
	case s.requests <- request:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// InvalidateProjects drops every cached project and mask, so an edit in the dashboard takes effect now.
func (s *Service) InvalidateProjects() {
	s.projects.Flush()
}

// ResolveProject finds the project a request names, by id or by name. An empty ref means the
// default project. A name that does not exist is created when the principal may create projects,
// which is how SDKs register a project on first use.
func (s *Service) ResolveProject(ctx context.Context, principal *Principal, ref string) (*tables.TableTraceProject, error) {
	return s.resolveProject(ctx, principal, ref, true)
}

// CheckProjectLive returns ErrProjectGone when the project's row is gone. It reads the config store,
// not the project cache, so a write that must not outlive a project delete can confirm after it
// wrote. A failed lookup is not read as gone, as in liveProjects.
func (s *Service) CheckProjectLive(ctx context.Context, projectID string) error {
	_, err := s.config.GetTraceProject(ctx, projectID)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, configstore.ErrNotFound):
		return ErrProjectGone
	default:
		return fmt.Errorf("failed to look up trace project: %w", err)
	}
}

// FindProject is ResolveProject for a read: it creates nothing and binds the key to nothing, and a
// project that does not exist is ErrProjectNotFound.
func (s *Service) FindProject(ctx context.Context, principal *Principal, ref string) (*tables.TableTraceProject, error) {
	return s.resolveProject(ctx, principal, ref, false)
}

func (s *Service) resolveProject(ctx context.Context, principal *Principal, ref string, create bool) (*tables.TableTraceProject, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" && !principal.AllProjects && len(principal.ProjectIDs) == 1 {
		ref = principal.ProjectIDs[0]
	}
	if ref == "" {
		ref = s.cfg.DefaultProjectName
	}
	project, ok := s.projects.Get(ref)
	if !ok {
		var err error
		project, err = s.projects.Fill(ctx, ref, func() (*tables.TableTraceProject, string, error) {
			found, err := s.config.GetTraceProject(ctx, ref)
			if errors.Is(err, configstore.ErrNotFound) {
				found, err = s.config.GetTraceProjectByName(ctx, ref)
			}
			return found, "", err
		})
		if errors.Is(err, configstore.ErrNotFound) {
			if !create {
				return nil, fmt.Errorf("%w: %q", ErrProjectNotFound, ref)
			}
			return s.createProject(ctx, principal, ref)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to look up trace project: %w", err)
		}
	}
	if !principal.allows(project.ID) {
		return nil, ErrForbidden
	}
	return project, nil
}

type projectCreatedKey struct{}

// WithProjectCreatedHook returns a context whose project creations are reported to hook. A request
// handler uses it to record the creation as soon as the row is committed, before any later step of
// the request can fail.
func WithProjectCreatedHook(ctx context.Context, hook func(project *tables.TableTraceProject)) context.Context {
	return context.WithValue(ctx, projectCreatedKey{}, hook)
}

// cachedProject loads a project by id through the short-lived project cache.
func (s *Service) cachedProject(ctx context.Context, id string) (*tables.TableTraceProject, error) {
	return s.projects.Fill(ctx, id, func() (*tables.TableTraceProject, string, error) {
		project, err := s.config.GetTraceProject(ctx, id)
		return project, "", err
	})
}

// createProject makes the project a request named.
func (s *Service) createProject(ctx context.Context, principal *Principal, name string) (*tables.TableTraceProject, error) {
	// A principal scoped to some projects could never use one it creates, so it creates none.
	if !principal.CanCreateProjects || !principal.AllProjects {
		return nil, fmt.Errorf("%w: project %q does not exist", ErrForbidden, name)
	}
	project := &tables.TableTraceProject{Name: name}
	if err := s.config.CreateTraceProject(ctx, project); err != nil {
		if !errors.Is(err, configstore.ErrTraceProjectExists) {
			return nil, fmt.Errorf("failed to create trace project: %w", err)
		}
		// Another request created it first.
		existing, findErr := s.config.GetTraceProjectByName(ctx, name)
		if findErr != nil {
			return nil, fmt.Errorf("failed to look up trace project: %w", findErr)
		}
		project = existing
	} else if hook, ok := ctx.Value(projectCreatedKey{}).(func(*tables.TableTraceProject)); ok {
		hook(project)
	}
	project, err := s.readBackProject(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	if !principal.allows(project.ID) {
		return nil, ErrForbidden
	}
	return project, nil
}

// ErrProjectNotLoaded is returned when a project was saved but could not be read back, so the
// service holds no record of it. The project exists; the request can be retried.
var ErrProjectNotLoaded = errors.New("trace project was saved but not loaded")

// readBackProject reads the saved project by id, retrying a failed or missing read a few times,
// and files it in the project cache under its id and name. When every read fails the cache keeps
// what it held.
func (s *Service) readBackProject(ctx context.Context, id string) (*tables.TableTraceProject, error) {
	var lastErr error
	for attempt := 0; attempt < projectReadAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(projectReadWait):
			case <-ctx.Done():
				return nil, fmt.Errorf("%w: %w", ErrProjectNotLoaded, ctx.Err())
			}
		}
		project, err := s.projects.Fill(ctx, id, func() (*tables.TableTraceProject, string, error) {
			read, err := s.config.GetTraceProject(ctx, id)
			return read, "", err
		})
		if err == nil {
			_, err = s.projects.Fill(ctx, project.Name, func() (*tables.TableTraceProject, string, error) { return project, "", nil })
		}
		if err == nil {
			return project, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("%w: %w", ErrProjectNotLoaded, lastErr)
}

// allowRate counts spans against the per-second cap. A batch larger than the cap is refused
// outright, even in an empty window, since no wait would let it through.
func (s *Service) allowRate(spans int) error {
	if s.cfg.MaxSpansPerSecond <= 0 {
		return nil
	}
	if spans > s.cfg.MaxSpansPerSecond {
		return ErrBatchOverRateLimit
	}
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	// The clock is read under the lock: a request that waited for it counts in the second it runs
	// in, so it cannot reset a newer window to an older second.
	second := s.now().Unix()
	if s.rate.second != second {
		s.rate = rateWindow{second: second}
	}
	if s.rate.count+spans > s.cfg.MaxSpansPerSecond {
		return ErrRateLimited
	}
	s.rate.count += spans
	return nil
}

// Ingest stores span parts for one project and returns once they are committed. A nil error means
// the caller may acknowledge the SDK's request: the parts survive a restart.
func (s *Service) Ingest(ctx context.Context, principal *Principal, project *tables.TableTraceProject, source string, spans []*SpanPart) error {
	if len(spans) == 0 {
		return nil
	}
	if !principal.allows(project.ID) {
		return ErrForbidden
	}
	// A span that can never be stored is refused before it counts against the span cap, so a
	// retry of the same request does not spend admission again.
	for _, span := range spans {
		if err := span.Validate(); err != nil {
			return err
		}
	}
	if err := s.allowRate(len(spans)); err != nil {
		return err
	}
	return s.ingest(ctx, principal, project, source, spans, nil)
}

// Admit charges spans against the principal's rate limit once, for a request that then stores them
// in several groups with IngestAdmitted. Charging each group would let a retried request store the
// first group again and be refused on the next, every time.
func (s *Service) Admit(principal *Principal, spans int) error {
	if spans <= 0 {
		return nil
	}
	return s.allowRate(spans)
}

// IngestAdmitted is Ingest for spans already charged with Admit.
func (s *Service) IngestAdmitted(ctx context.Context, principal *Principal, project *tables.TableTraceProject, source string, spans []*SpanPart) error {
	if len(spans) == 0 {
		return nil
	}
	if !principal.allows(project.ID) {
		return ErrForbidden
	}
	return s.ingest(ctx, principal, project, source, spans, nil)
}

// IngestWithScores is Ingest for a request that also carries scores, as a Langfuse batch does. The
// scores are written by the commit that writes the spans, so a Barrier queued meanwhile covers both:
// storing them in a second step lets a barrier answer between the two.
func (s *Service) IngestWithScores(ctx context.Context, principal *Principal, project *tables.TableTraceProject, source string, spans []*SpanPart, scores []*logstore.TraceScore) error {
	if len(scores) == 0 {
		return s.Ingest(ctx, principal, project, source, spans)
	}
	if !principal.allows(project.ID) {
		return ErrForbidden
	}
	// As in Ingest, a span that can never be stored is refused before it counts against the cap.
	for _, span := range spans {
		if err := span.Validate(); err != nil {
			return err
		}
	}
	if len(spans) > 0 {
		if err := s.allowRate(len(spans)); err != nil {
			return err
		}
	}
	return s.ingest(ctx, principal, project, source, spans, scores)
}

func (s *Service) ingest(ctx context.Context, principal *Principal, project *tables.TableTraceProject, source string, spans []*SpanPart, scores []*logstore.TraceScore) error {
	s.StartRollups()
	settings := s.clientSettings()
	hidden := !principal.LogContent || (settings != nil && settings.DisableContentLogging)
	now := time.Now().UTC()
	partExpiry := now.Add(s.cfg.PartRetention)
	// A part keeps raw content, so it never outlives the project's own retention. A span that
	// expires with its parts is not refolded after that.
	spanExpiry := s.spanExpiry(project, now)
	if spanExpiry != nil && spanExpiry.Before(partExpiry) {
		partExpiry = *spanExpiry
	}
	request := &commitRequest{project: project, hidden: hidden, spanExpiry: spanExpiry, result: make(chan error, 1)}
	var partKey []byte
	if len(s.partHooks) > 0 {
		var err error
		if partKey, err = s.partIdentityKey(ctx); err != nil {
			return err
		}
	}
	// Parts of one span in one request are a microsecond apart, in request order: the fold orders
	// a span's parts by receive time, and the request's own order is the order the SDK meant.
	perSpan := make(map[spanRef]int, len(spans))
	occurrences := make(map[string]int, len(spans))
	for _, span := range spans {
		if err := span.Validate(); err != nil {
			return err
		}
		ref := spanRef{project.ID, span.TraceID, span.SpanID}
		received := now.Add(time.Duration(perSpan[ref]) * time.Microsecond)
		perSpan[ref]++
		if hidden {
			span.hideContent()
		}
		var identity string
		if len(partKey) > 0 {
			var err error
			if identity, err = span.keyedIdentity(project.ID, partKey); err != nil {
				return err
			}
		}
		// The hooks also run on a request whose content is not stored: its metadata is still kept.
		for _, hook := range s.partHooks {
			hook(ctx, project, span)
		}
		// A hook can write content into a field that was cleared, so a request that hides content
		// clears it again before the part is stored.
		if hidden {
			span.hideContent()
		}
		stored, err := span.toStoredPart(project.ID, source, received, &partExpiry)
		if err != nil {
			return err
		}
		if identity != "" {
			stored.ID = identity
		}
		// The same content twice in one request is two updates in order, so the repeat gets an
		// identity of its own, derived from the request's order and stable across a retry.
		contentID := stored.ID
		if repeat := occurrences[contentID]; repeat > 0 {
			stored.ID = repeatedPartID(contentID, repeat)
		}
		occurrences[contentID]++
		span.ReceivedAt, span.ID = received, stored.ID
		request.parts = append(request.parts, stored)
		request.spans = append(request.spans, span)
	}
	if len(scores) > 0 {
		request.scores, request.keys = s.prepareScores(project, scores)
	}
	if err := s.enqueue(ctx, request); err != nil {
		return err
	}
	select {
	case err := <-request.result:
		return err
	case <-ctx.Done():
		// The commit may still land. The SDK retries, and a resent part is stored once.
		return ctx.Err()
	}
}

// repeatedPartID is the identity of the repeat-th occurrence (from 1) of a part's content within one request.
func repeatedPartID(contentID string, repeat int) string {
	sum := sha256.Sum256([]byte(contentID + ":" + strconv.Itoa(repeat)))
	return hex.EncodeToString(sum[:])
}

// Expiry is when a row of the project written at from stops being kept, nil for never: the
// project's own retention, or the global one when it sets none. Spans and uploads both use it.
func (s *Service) Expiry(project *tables.TableTraceProject, from time.Time) *time.Time {
	return s.spanExpiry(project, from)
}

// Barrier waits until every request queued before it is written. It queues an empty request:
// the committer writes batches one at a time in arrival order, so once the empty request is
// answered every earlier one has been written.
func (s *Service) Barrier(ctx context.Context) error {
	request := &commitRequest{result: make(chan error, 1)}
	if err := s.enqueue(ctx, request); err != nil {
		if !errors.Is(err, ErrClosed) {
			return err
		}
		// The service is closing: ErrClosed is returned once the committer has written every
		// request accepted before Close, so it too means that everything earlier is written.
		select {
		case <-s.exited:
			return ErrClosed
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case err := <-request.result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// DeleteTraces removes the traces with their spans, parts, scores and comments, waiting for the
// enrichment write that holds a span copy, so that write cannot insert the copy again after the
// delete. A caller waits for the queued commits first (Barrier).
func (s *Service) DeleteTraces(ctx context.Context, keys []logstore.TraceKey) error {
	s.spanWriteMu.Lock()
	defer s.spanWriteMu.Unlock()
	return s.store.DeleteTraces(ctx, keys)
}

// spanExpiry is when a span of the project stops being kept, nil for never.
func (s *Service) spanExpiry(project *tables.TableTraceProject, from time.Time) *time.Time {
	days := 0
	if project != nil && project.RetentionDays != nil {
		days = *project.RetentionDays
	} else if settings := s.clientSettings(); settings != nil {
		days = settings.LogRetentionDays
	}
	if days <= 0 {
		return nil
	}
	return new(from.AddDate(0, 0, days))
}

// commitLoop is the group commit: requests that arrive within one commit window share one write.
// With a zero CommitWindow, the default, a batch is written as soon as nothing more is queued: a
// lone request is written at once, and requests that arrive during a write share the next one. A
// non-zero window is meant only for a store that is slow per write.
// size is what the request adds toward MaxBatchParts: each span part and each score is one unit, so
// a request of scores alone cannot grow a batch past the cap.
func (r *commitRequest) size() int {
	return len(r.parts) + len(r.scores)
}

func (s *Service) commitLoop() {
	defer s.wg.Done()
	defer close(s.exited)
	for {
		var batch []*commitRequest
		select {
		case request := <-s.requests:
			batch = append(batch, request)
		case <-s.done:
			s.drain()
			return
		}
		parts := batch[0].size()
		// Take what is already queued. Requests that arrived while the last batch was being written
		// are waiting here, so batches grow with load by themselves and an idle service adds no wait.
	queued:
		for parts < s.cfg.MaxBatchParts {
			select {
			case request := <-s.requests:
				batch = append(batch, request)
				parts += request.size()
			default:
				break queued
			}
		}
		if s.cfg.CommitWindow > 0 {
			timer := time.NewTimer(s.cfg.CommitWindow)
		collect:
			for parts < s.cfg.MaxBatchParts {
				select {
				case request := <-s.requests:
					batch = append(batch, request)
					parts += request.size()
				case <-timer.C:
					break collect
				}
			}
			timer.Stop()
		}
		s.commit(batch)
	}
}

// drain writes whatever was queued when the service closed.
func (s *Service) drain() {
	for {
		select {
		case request := <-s.requests:
			s.commit([]*commitRequest{request})
		default:
			return
		}
	}
}

func (s *Service) commit(batch []*commitRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	kept, dropped := s.liveProjects(ctx, batch)
	for _, request := range dropped {
		request.result <- ErrProjectGone
	}
	if len(kept) == 0 {
		return
	}
	err := s.write(ctx, kept)
	if err != nil && s.logger != nil {
		s.logger.Error("traceingest: failed to commit %d requests: %v", len(kept), err)
	}
	for _, request := range kept {
		// A request with nothing to store, such as a barrier, wrote nothing that could fail.
		if len(request.parts) == 0 && len(request.scores) == 0 {
			request.result <- nil
			continue
		}
		request.result <- err
	}
}

// liveProjects splits off the requests whose project row is gone. A project delete removes its row
// before it waits for the queue, so a request that resolved the project earlier and reaches the
// committer afterwards is dropped here instead of recreating rows the delete cleared; the caller
// answers it with ErrProjectGone. A failed lookup keeps the request: a config store outage does
// not stop ingest, and only a project known to be gone is dropped.
func (s *Service) liveProjects(ctx context.Context, batch []*commitRequest) (kept, dropped []*commitRequest) {
	alive := make(map[string]bool)
	for _, request := range batch {
		if (len(request.parts) == 0 && len(request.scores) == 0) || request.project == nil {
			kept = append(kept, request)
			continue
		}
		id := request.project.ID
		ok, seen := alive[id]
		if !seen {
			_, err := s.config.GetTraceProject(ctx, id)
			switch {
			case err == nil:
				ok = true
			case errors.Is(err, configstore.ErrNotFound):
				ok = false
			default:
				ok = true
			}
			alive[id] = ok
		}
		if ok {
			kept = append(kept, request)
		} else {
			dropped = append(dropped, request)
		}
	}
	return kept, dropped
}

type spanRef struct {
	projectID, traceID, spanID string
}

// write stores a batch of requests whose projects are live: the parts first, then every span they touch, refolded.
func (s *Service) write(ctx context.Context, batch []*commitRequest) error {
	// Enrichment patches spans this commit may also write; see updateEnrichment.
	s.spanWriteMu.Lock()
	defer s.spanWriteMu.Unlock()
	var parts []*logstore.TraceSpanPart
	fresh := make(map[spanRef][]*SpanPart)
	meta := make(map[spanRef]*commitRequest)
	hidden := make(map[spanRef]bool) // a span is hidden when any request of the batch hid its content
	source := make(map[spanRef]string)
	expiry := make(map[spanRef]*time.Time) // the earliest admission expiry of the requests touching a span; nil when none has one
	// held maps a part id to the part this batch already holds decoded.
	held := make(map[string]*SpanPart)
	for _, request := range batch {
		parts = append(parts, request.parts...)
		for i, span := range request.spans {
			ref := spanRef{request.parts[i].ProjectID, span.TraceID, span.SpanID}
			held[span.ID] = span
			fresh[ref] = append(fresh[ref], span)
			meta[ref] = request
			hidden[ref] = hidden[ref] || request.hidden
			if source[ref] == "" {
				source[ref] = request.parts[i].Source
			}
			if e := request.spanExpiry; e != nil && (expiry[ref] == nil || e.Before(*expiry[ref])) {
				expiry[ref] = e
			}
		}
	}
	// A new span expires at the earliest expiry of the requests that touch it, so no part of it in
	// the batch may outlive that. A request's parts share one expiry value, so a capped part gets
	// a value of its own.
	for _, request := range batch {
		for i, span := range request.spans {
			part := request.parts[i]
			e := expiry[spanRef{part.ProjectID, span.TraceID, span.SpanID}]
			if e != nil && (part.ExpiresAt == nil || part.ExpiresAt.After(*e)) {
				part.ExpiresAt = new(*e)
			}
		}
	}
	var direct []*logstore.TraceScore
	var directKeys []logstore.TraceKey
	for _, request := range batch {
		direct = append(direct, request.scores...)
		directKeys = append(directKeys, request.keys...)
	}
	// A batch of barriers only has to be answered.
	if len(parts) == 0 && len(direct) == 0 {
		return nil
	}
	if len(parts) > 0 {
		inserted, err := s.store.BatchCreateTraceSpanParts(ctx, parts)
		if err != nil {
			return fmt.Errorf("failed to store span parts: %w", err)
		}
		// Some ids were stored already: a retried part. Its payload can differ from the one stored when
		// the id is keyed and the part hooks' output changed, and the store kept the first one.
		if inserted < len(parts) {
			if err := s.foldKeptPayloads(ctx, parts, held); err != nil {
				return err
			}
		}
	}

	byTrace := make(map[logstore.TraceKey][]string)
	for ref := range fresh {
		key := logstore.TraceKey{ProjectID: ref.projectID, TraceID: ref.traceID}
		byTrace[key] = append(byTrace[key], ref.spanID)
	}
	// Another server sharing the log store may store parts of the same spans while this one folds, so
	// a fold is checked against the parts stored after it was written. A fold that missed a part is
	// folded and written again, which converges: the last writer of a span has read every part
	// stored before its own read, and a part stored later belongs to a writer that folds after it.
	pending := byTrace
	for attempt := 0; len(pending) > 0; attempt++ {
		if attempt == maxFoldAttempts {
			return fmt.Errorf("failed to store spans: parts of the same spans kept arriving from another writer")
		}
		var folded []*logstore.TraceSpan
		var scores []*logstore.TraceScore
		var comments []*logstore.TraceComment
		seen := make(map[logstore.TraceKey]string, len(pending))
		for key, spanIDs := range pending {
			result, err := s.foldTrace(ctx, key, spanIDs, held, fresh, meta, hidden, source, expiry)
			if err != nil {
				return err
			}
			folded = append(folded, result.spans...)
			scores = append(scores, result.scores...)
			comments = append(comments, result.comments...)
			seen[key] = result.partIDs
		}
		if err := s.store.UpsertTraceSpans(ctx, folded); err != nil {
			return fmt.Errorf("failed to store spans: %w", err)
		}
		// The rollups are queued as soon as the spans are stored, so a later write of this commit
		// that fails leaves the traces queued rather than stored with no mark.
		queued := make([]logstore.TraceKey, 0, len(pending))
		for key := range pending {
			queued = append(queued, key)
		}
		if err := s.store.MarkTracesDirty(ctx, queued); err != nil {
			return fmt.Errorf("failed to queue trace rollups: %w", err)
		}
		if err := s.store.UpsertTraceScores(ctx, scores); err != nil {
			return fmt.Errorf("failed to store span scores: %w", err)
		}
		for _, comment := range comments {
			if err := s.store.CreateTraceComment(ctx, comment); err != nil {
				return fmt.Errorf("failed to store span comment: %w", err)
			}
		}
		// The first mark covers a failed score write. A flush between it and the score write
		// recomputed the rollup without the scores and consumed the mark, so the traces are
		// queued again now that the scores and comments are stored.
		if len(scores) > 0 || len(comments) > 0 {
			if err := s.store.MarkTracesDirty(ctx, queued); err != nil {
				return fmt.Errorf("failed to queue trace rollups: %w", err)
			}
		}
		next := make(map[logstore.TraceKey][]string)
		for key, spanIDs := range pending {
			now, err := s.partIDs(ctx, key, spanIDs)
			if err != nil {
				return err
			}
			if now != seen[key] {
				next[key] = spanIDs
			}
		}
		pending = next
	}
	if len(direct) > 0 {
		if len(batch) > 1 {
			// Two requests of the batch can carry the same score id; a multi-row upsert refuses that.
			direct = lastScoreCopies(direct)
		}
		if err := s.store.UpsertTraceScores(ctx, direct); err != nil {
			return fmt.Errorf("failed to store scores: %w", err)
		}
		if err := s.store.MarkTracesDirty(ctx, directKeys); err != nil {
			return fmt.Errorf("failed to queue trace rollups: %w", err)
		}
	}
	return nil
}

// lastScoreCopies keeps one score per project and id, the last one sent, in first-seen order. A
// score is keyed by both: two projects can use one score id, and each keeps its own.
func lastScoreCopies(scores []*logstore.TraceScore) []*logstore.TraceScore {
	type scoreKey struct{ projectID, id string }
	at := make(map[scoreKey]int, len(scores))
	unique := scores[:0:0]
	for _, score := range scores {
		key := scoreKey{score.ProjectID, score.ID}
		if i, seen := at[key]; seen {
			unique[i] = score
			continue
		}
		at[key] = len(unique)
		unique = append(unique, score)
	}
	return unique
}

// foldKeptPayloads makes the fold use the payload the store kept for each keyed part of the batch, so
// the folded span matches what a later refold reads from the stored parts. A part whose id is its
// content hash has the stored payload already. A store that replaces on insert reports every part
// as new and kept the batch's payload, so this does not run for it.
func (s *Service) foldKeptPayloads(ctx context.Context, parts []*logstore.TraceSpanPart, held map[string]*SpanPart) error {
	sent := make(map[string]string)
	var ids []string
	for _, part := range parts {
		if part.ID != part.ContentID() {
			sent[part.ID] = part.Payload
			ids = append(ids, part.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	stored, err := s.store.FindTraceSpanParts(ctx, ids)
	if err != nil {
		return fmt.Errorf("failed to load stored span parts: %w", err)
	}
	for _, kept := range stored {
		part := held[kept.ID]
		if part == nil || kept.Payload == sent[kept.ID] {
			continue
		}
		decoded, err := partFromStored(kept)
		if err != nil {
			continue // a stored part that no longer decodes is left to the batch's own payload
		}
		// In place: the batch's span lists hold the same pointer.
		*part = *decoded
	}
	return nil
}

// maxFoldAttempts bounds how often a batch's spans are folded again because another writer stored
// parts of them meanwhile.
const maxFoldAttempts = 5

// partIDs names the parts stored for the spans, in a form two reads compare equal only when they
// saw the same parts.
func (s *Service) partIDs(ctx context.Context, key logstore.TraceKey, spanIDs []string) (string, error) {
	headers, err := s.store.ListTraceSpanPartHeadersForSpans(ctx, key.ProjectID, key.TraceID, spanIDs)
	if err != nil {
		return "", fmt.Errorf("failed to load span parts: %w", err)
	}
	ids := make([]string, len(headers))
	for i, header := range headers {
		ids[i] = header.ID
	}
	slices.Sort(ids)
	return strings.Join(ids, ","), nil
}

// foldResult is what folding one trace's touched spans produced.
type foldResult struct {
	spans    []*logstore.TraceSpan
	scores   []*logstore.TraceScore
	comments []*logstore.TraceComment
	partIDs  string // the parts the fold read, as partIDs names them
}

// foldTrace folds the touched spans of one trace from their stored parts. A new span expires at
// expiry, the earliest admission expiry of the batch's requests that touch it; a stored span keeps
// its own.
func (s *Service) foldTrace(ctx context.Context, key logstore.TraceKey, spanIDs []string, held map[string]*SpanPart, fresh map[spanRef][]*SpanPart, meta map[spanRef]*commitRequest, hidden map[spanRef]bool, source map[spanRef]string, expiry map[spanRef]*time.Time) (*foldResult, error) {
	result := &foldResult{}
	// The parts are read back so a part another request or node stored is folded in too. Only
	// their headers: a part this batch just wrote is already in memory, and decoding its JSON
	// again was a third of ingest allocation. Payloads are fetched for the other parts alone.
	headers, err := s.store.ListTraceSpanPartHeadersForSpans(ctx, key.ProjectID, key.TraceID, spanIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to load span parts: %w", err)
	}
	ids := make([]string, len(headers))
	var missing []string
	for i, header := range headers {
		ids[i] = header.ID
		if held[header.ID] == nil {
			missing = append(missing, header.ID)
		}
	}
	slices.Sort(ids)
	result.partIDs = strings.Join(ids, ",")
	earlier, err := s.store.FindTraceSpanParts(ctx, missing)
	if err != nil {
		return nil, fmt.Errorf("failed to load span parts: %w", err)
	}
	decoded := make(map[string]*SpanPart, len(earlier))
	for _, stored := range earlier {
		// A part that no longer decodes is skipped, never a reason to fail the batch.
		if part, err := partFromStored(stored); err == nil {
			decoded[stored.ID] = part
		}
	}
	all := make(map[string][]*SpanPart, len(spanIDs))
	for _, header := range headers {
		part := held[header.ID]
		if part != nil {
			// The stored receive time is the first one when the same part was sent before.
			part.ReceivedAt = header.ReceivedAt
		} else if part = decoded[header.ID]; part == nil {
			continue
		}
		all[header.SpanID] = append(all[header.SpanID], part)
	}
	spanKeys := make([]logstore.TraceSpanKey, len(spanIDs))
	for i, id := range spanIDs {
		spanKeys[i] = logstore.TraceSpanKey{TraceID: key.TraceID, SpanID: id}
	}
	existing, err := s.store.FindTraceSpans(ctx, key.ProjectID, spanKeys)
	if err != nil {
		return nil, fmt.Errorf("failed to load stored spans: %w", err)
	}
	storedSpans := make(map[string]*logstore.TraceSpan, len(existing))
	for _, span := range existing {
		storedSpans[span.SpanID] = span
	}
	for _, spanID := range spanIDs {
		ref := spanRef{key.ProjectID, key.TraceID, spanID}
		stored := storedSpans[spanID]
		inputs := all[spanID]
		// Without the base among the stored parts, the stored span already holds the parts that
		// expired. The parts still stored, this batch's among them, are laid over it again in
		// receive order: laying a part twice changes nothing, and a retried part that was already
		// stored keeps its first receive time, so it cannot undo a newer part.
		if len(inputs) == 0 {
			inputs = fresh[ref]
		}
		part := Fold(stored, inputs)
		span := part.Span(key.ProjectID, source[ref], stored)
		if stored == nil {
			span.ExpiresAt = expiry[ref]
		} else if stored.Source != "" {
			span.Source = stored.Source
		}
		span.ContentHidden = span.ContentHidden || hidden[ref]
		if len(s.hooks) > 0 {
			// The span shares its maps and lists with the held parts, which a retried fold reads
			// again. Hooks get their own copies, so an edit never reaches the next pass.
			if span.MetadataParsed != nil {
				span.MetadataParsed = copyValue(span.MetadataParsed).(map[string]any)
			}
			if span.AttributesParsed != nil {
				span.AttributesParsed = copyValue(span.AttributesParsed).(map[string]any)
			}
			span.TagsParsed = slices.Clone(span.TagsParsed)
			span.ParentSpanIDsParsed = slices.Clone(span.ParentSpanIDsParsed)
			if span.EndTime != nil {
				span.EndTime = new(*span.EndTime)
			}
			if span.Cost != nil {
				span.Cost = new(*span.Cost)
			}
			if span.TimeToFirstTokenMs != nil {
				span.TimeToFirstTokenMs = new(*span.TimeToFirstTokenMs)
			}
		}
		for _, hook := range s.hooks {
			hook(ctx, span)
		}
		result.spans = append(result.spans, span)
		for name, value := range part.Scores {
			result.scores = append(result.scores, &logstore.TraceScore{
				ID: SpanScoreID(key.ProjectID, key.TraceID, spanID, name), ProjectID: key.ProjectID, TraceID: key.TraceID, SpanID: spanID,
				Name: name, Value: new(value), DataType: "numeric", Source: logstore.TraceAuthorSDK, ExpiresAt: span.ExpiresAt,
			})
		}
		for _, text := range part.Comments {
			result.comments = append(result.comments, &logstore.TraceComment{
				ID: rowID("comment", key.ProjectID, key.TraceID, spanID, text), ProjectID: key.ProjectID, TraceID: key.TraceID, SpanID: spanID,
				Text: text, Source: logstore.TraceAuthorSDK, ExpiresAt: span.ExpiresAt,
			})
		}
	}
	return result, nil
}

// rowID derives a stable id, so a score or comment sent again replaces its first copy.
func rowID(fields ...string) string {
	size := 0
	for _, field := range fields {
		size += len(field) + 4
	}
	// The hashed bytes are "<len>:<field>" for each field, in order. Stored ids depend on them.
	buf := make([]byte, 0, size)
	for _, field := range fields {
		buf = strconv.AppendInt(buf, int64(len(field)), 10)
		buf = append(buf, ':')
		buf = append(buf, field...)
	}
	sum := sha256.Sum256(buf)
	var encoded [sha256.Size * 2]byte
	hex.Encode(encoded[:], sum[:])
	return string(encoded[:40])
}

// SpanScoreID is the id a score carried in a span's data is stored under. It is the same on every
// fold of the span, so a later part of the span rewrites the score rather than adding another, and
// a score whose id it is comes from span data rather than from a standalone score write.
func SpanScoreID(projectID, traceID, spanID, name string) string {
	return rowID("score", projectID, traceID, spanID, name)
}

// rollupLoop rebuilds the rollup row of every trace marked dirty.
func (s *Service) rollupLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(s.cfg.RollupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			if err := s.FlushRollups(ctx); err != nil && s.logger != nil {
				s.logger.Warn("traceingest: failed to rebuild trace rollups: %v", err)
			}
			cancel()
		case <-s.done:
			return
		}
	}
}

// FlushRollups links, prices and rolls up every trace waiting for it. A trace that fails stays
// queued and does not hold up the others: it goes to the back of the queue and is not listed again
// in this flush. The errors are returned together once every other trace has been processed.
func (s *Service) FlushRollups(ctx context.Context) error {
	var failed map[logstore.TraceKey]struct{}
	var errs []error
	// A due retry that cannot be queued stays due for the next flush and does not hold up the
	// traces already queued.
	if err := s.requeueDueRetries(ctx, time.Now()); err != nil {
		errs = append(errs, err)
	}
	for {
		dirty, err := s.store.ListDirtyTraces(ctx, 200)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		progressed := false
		for _, trace := range dirty {
			if _, seen := failed[trace.TraceKey]; seen {
				continue
			}
			if err := s.flushTrace(ctx, trace); err != nil {
				if failed == nil {
					failed = make(map[logstore.TraceKey]struct{})
				}
				failed[trace.TraceKey] = struct{}{}
				errs = append(errs, err)
				s.requeueFailedTrace(ctx, trace.TraceKey)
				continue
			}
			progressed = true
		}
		// A listing of only traces that already failed in this flush means the rest are done.
		if len(dirty) < 200 || !progressed {
			return errors.Join(errs...)
		}
	}
}

// flushTrace links, prices and rolls up one trace and takes it off the queue.
func (s *Service) flushTrace(ctx context.Context, trace logstore.DirtyTrace) error {
	pending, err := s.enrichTrace(ctx, trace.TraceKey)
	if err != nil {
		return err
	}
	rolled, err := s.store.RecomputeTraceRollup(ctx, trace.ProjectID, trace.TraceID)
	if err != nil {
		return err
	}
	if err := s.store.ClearTraceDirty(ctx, trace); err != nil {
		return err
	}
	exportPending := s.traceRolledUp(ctx, rolled)
	s.scheduleRetry(trace.TraceKey, pending)
	if exportPending {
		// After scheduleRetry, which forgets a trace whose matching is done.
		s.scheduleExportRetry(trace.TraceKey)
	}
	return nil
}

// requeueFailedTrace moves a trace that failed to the back of the queue, so a run of failing traces
// cannot fill every listing, and drops its retry booking: the queued mark is what brings it back,
// and it survives a restart. If the move fails, the trace keeps the mark it had.
func (s *Service) requeueFailedTrace(ctx context.Context, key logstore.TraceKey) {
	s.retryMu.Lock()
	s.retries.Delete(key)
	s.retryMu.Unlock()
	if err := s.store.MarkTracesDirty(ctx, []logstore.TraceKey{key}); err != nil && s.logger != nil {
		s.logger.Warn("traceingest: failed to requeue trace %s: %v", key.TraceID, err)
	}
}

// scheduleRetry books the next look at a trace, or forgets it once every call is linked or the
// retries are used up. pending is what the pass left unsettled (enrichTrace); a span in it that the
// booking does not hold yet starts the schedule over, so it gets the same retries as the first.
func (s *Service) scheduleRetry(key logstore.TraceKey, pending []string) {
	retry := len(pending) > 0
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	current, scheduled := s.retries.Get(key)
	now := time.Now()
	if !retry {
		// Every link is final. One last pass still comes, after the longest delay, to refresh the
		// snapshots: the gateway can fill in a cost after a row is final (a pricing recalculation).
		// After that pass the trace is forgotten. The entry is one small value per trace for at most
		// the longest delay.
		if scheduled && current.export {
			if !current.at.IsZero() {
				// The export's pass runs first; the pass it causes books the last refresh.
				return
			}
			final := len(matchRetryDelays)
			s.retries.Put(key, matchRetry{attempt: final, at: now.Add(matchRetryDelays[final-1]), final: true})
			return
		}
		if scheduled && current.final {
			if !current.at.IsZero() {
				// The last pass has not fired yet (requeueDueRetries clears the time when it does): a
				// pass for a new part does not consume it, even one that ends after it was due.
				return
			}
			s.retries.Delete(key)
			return
		}
		final := len(matchRetryDelays)
		s.retries.Put(key, matchRetry{attempt: final, at: now.Add(matchRetryDelays[final-1]), final: true})
		return
	}
	if scheduled && current.final {
		// A call that is not linked yet arrived while the last refresh was booked. It gets the
		// retry schedule from the start, never later than the refresh that was already due.
		at := now.Add(matchRetryDelays[0])
		if current.at.After(now) && current.at.Before(at) {
			at = current.at
		}
		s.retries.Put(key, matchRetry{attempt: 1, at: at, pending: pending})
		return
	}
	if scheduled && !current.at.IsZero() {
		// Booked and not fired yet (requeueDueRetries clears the time when it does): a new part of
		// the trace does not restart the schedule, and a pass that ends after the booking was due
		// does not spend it.
		return
	}
	if scheduled && hasNew(pending, current.pending) {
		// A span the earlier passes did not see is unsettled, such as a call whose gateway row
		// appeared only at the last retry: it starts the schedule over.
		s.retries.Put(key, matchRetry{attempt: 1, at: now.Add(matchRetryDelays[0]), pending: pending})
		return
	}
	if current.attempt >= len(matchRetryDelays) {
		s.retries.Delete(key)
		return
	}
	s.retries.Put(key, matchRetry{attempt: current.attempt + 1, at: now.Add(matchRetryDelays[current.attempt]), pending: pending})
}

// hasNew reports whether the sorted list next holds an entry the sorted list seen does not.
func hasNew(next, seen []string) bool {
	for _, id := range next {
		if _, found := slices.BinarySearch(seen, id); !found {
			return true
		}
	}
	return false
}

// requeueDueRetries marks the traces whose retry time has come. A booking is spent (its time set to
// zero, so the pass it causes may settle the entry) only once the queue write succeeded, and only
// when it is still the booking that was enqueued, so a rejected write keeps the deadline and a
// booking written while the lock was released is left alone.
func (s *Service) requeueDueRetries(ctx context.Context, now time.Time) error {
	var due []logstore.TraceKey
	var fired []matchRetry
	s.retryMu.Lock()
	s.retries.Range(func(key logstore.TraceKey, retry matchRetry) bool {
		if !retry.at.After(now) {
			due = append(due, key)
			fired = append(fired, retry)
		}
		return true
	})
	s.retryMu.Unlock()
	if err := s.store.MarkTracesDirty(ctx, due); err != nil {
		return err
	}
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	for i, key := range due {
		current, booked := s.retries.Get(key)
		if !booked || !current.at.Equal(fired[i].at) {
			continue
		}
		current.at = time.Time{}
		s.retries.Put(key, current)
	}
	return nil
}
