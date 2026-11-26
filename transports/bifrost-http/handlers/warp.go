package handlers

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/google/uuid"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/sidekiq"
	"github.com/maximhq/bifrost/framework/vectorstore"
	"github.com/maximhq/bifrost/framework/warp"
	"github.com/maximhq/bifrost/plugins/logging"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

type warpBackfillJobStore interface {
	GetSidekiqJob(ctx context.Context, id string) (*tables.TableSidekiqJob, error)
	GetInFlightSidekiqJobByKind(ctx context.Context, kind string) (*tables.TableSidekiqJob, error)
	GetLatestSidekiqJobByKind(ctx context.Context, kind string) (*tables.TableSidekiqJob, error)
}

// WarpHandler is the HTTP face of the Warp service. It parses requests, maps
// service errors to status codes and writes responses; everything Warp actually
// does lives in framework/warp.
type WarpHandler struct {
	service            *warp.Service
	unsubscribeLogs    func()
	unsubscribeDeletes func()
	sidekiqRunner      *sidekiq.Runner
	backfillStore      warpBackfillJobStore
	// enabled reports the Warp feature flag. It is read per request and per
	// log rather than once at startup, so toggling the flag takes effect
	// without a restart. Nil means ungated.
	enabled func() bool
	// live resolves Warp's own virtual key; see warpVirtualKey.
	live *livestore.Store
}

// NewWarpLogReader adapts a log manager to what Warp reads through, reading model routers from
// live as the logs API does. Exported so the server can rebind it when the logging plugin is
// reloaded.
func NewWarpLogReader(manager logging.LogManager, live *livestore.Store) warp.LogReader {
	if manager == nil {
		return nil
	}
	return warpLogReader{LogManager: manager, live: live}
}

// WarpResolvers are the governance overlays the server may have, handed to Warp
// so describe_virtual_key sees a key the way the dashboard's key pages do and
// describe_user_limits has something to answer with. All optional: an OSS
// build passes the zero value and Warp reads key rows as they are.
type WarpResolvers struct {
	// ExternalQuotaBudgets overlays access-profile budgets and rate limits onto
	// a managed key, the same resolver the governance handler uses.
	ExternalQuotaBudgets ExternalQuotaBudgetResolver
	// VirtualKeyAssignees names the user a key is assigned to.
	VirtualKeyAssignees VirtualKeyAssigneeResolver
	// UserGovernance answers what governs one person's spend. Nil leaves
	// describe_user_limits out of Warp's tool set.
	UserGovernance warp.UserGovernanceReader
	// VectorStores are the configured vector stores, and VectorStoreName the one config.json
	// names for Warp's log index ("" is the primary). Nil uses the vectors given.
	VectorStores    warp.VectorStoreResolver
	VectorStoreName string
	// CallerRestriction reports whether row-level access control narrows the
	// caller's reads. Nil leaves Warp reading that off the request's own
	// query scope, which is all an OSS deployment has.
	CallerRestriction warp.CallerRestrictionResolver
}

// warpVirtualKeyDecorator builds the overlay describe_virtual_key applies to a
// key row: the standalone-key rehydration from key-scoped model configs that
// every dashboard read path does, then the external budget resolver for a
// managed key, then the assignee. Read raw, a standalone key with a budget
// reported none, and a managed key reported none while the dashboard showed
// $450 at 85% - both because the row is not where the cap lives.
func warpVirtualKeyDecorator(store vkModelConfigReader, resolvers WarpResolvers) warp.VirtualKeyDecorator {
	return func(ctx context.Context, vk *tables.TableVirtualKey) ([]string, error) {
		if store != nil {
			if err := hydrateVKGovernanceFromStoreErr(ctx, store, vk); err != nil {
				return nil, err
			}
		}
		var governedBy []string
		ext, err := applyExternalQuotaBudgets(ctx, resolvers.ExternalQuotaBudgets, vk)
		if err != nil {
			return nil, err
		}
		if ext != nil {
			seen := map[string]bool{}
			for _, budget := range ext.Budgets {
				name := strings.TrimSpace(budget.SourceName)
				if name == "" || seen[name] {
					continue
				}
				seen[name] = true
				governedBy = append(governedBy, strings.TrimSpace(strings.ReplaceAll(budget.SourceType, "_", " ")+" "+name))
			}
			if vk.AssignedUser == nil && ext.UsageUserID != "" {
				vk.AssignedUser = &tables.AssignedUser{ID: ext.UsageUserID}
			}
		}
		if resolvers.VirtualKeyAssignees != nil {
			assignees, err := resolvers.VirtualKeyAssignees(ctx, []string{vk.ID})
			if err != nil {
				return nil, err
			}
			if assignee := assignees[vk.ID]; assignee != nil {
				vk.AssignedUser = assignee
			}
		}
		return governedBy, nil
	}
}

// NewWarpHandler builds the handler and the service behind it. live is where
// Warp resolves the virtual key its settings name.
//
// A nil loggerPlugin is a supported deployment (logging disabled): Warp then
// serves only its configuration routes, because its tools would have nothing to
// read. A nil catalog is likewise supported and simply leaves Warp's own spend
// unpriced. logsStore is separate from loggerPlugin because the two answer
// different questions - the plugin is what Warp researches through, the store
// is where it files what was said - and a deployment can have the store without
// the plugin.
//
// enabled is the Warp feature flag. The service is still built when it is off,
// because the flag can be switched on at runtime and routes are only
// registered once; what the flag withholds is every route and the indexing of
// new logs. live, which is required, holds the service's runtime state; Shutdown
// releases it, so a reload builds the next handler on the same store.
func NewWarpHandler(store configstore.ConfigStore, live *livestore.Store, loggerPlugin *logging.LoggerPlugin, client *bifrost.Bifrost, logsStore logstore.LogStore, vectors vectorstore.VectorStore, runner *sidekiq.Runner, catalog *modelcatalog.ModelCatalog, logger schemas.Logger, enabled func() bool, resolvers WarpResolvers) (*WarpHandler, error) {
	if live == nil {
		return nil, MissingDependency("warp", "live store")
	}
	opts := []warp.Option{warp.WithLogger(logger), warp.WithModelCatalog(catalog), warp.WithVectorStore(vectors)}
	if store != nil {
		opts = append(opts, warp.WithVirtualKeyDecorator(warpVirtualKeyDecorator(store, resolvers)))
	}
	if resolvers.UserGovernance != nil {
		opts = append(opts, warp.WithUserGovernanceReader(resolvers.UserGovernance))
	}
	if resolvers.VectorStores != nil {
		opts = append(opts, warp.WithVectorStores(resolvers.VectorStores, resolvers.VectorStoreName))
	}
	if resolvers.CallerRestriction != nil {
		opts = append(opts, warp.WithCallerRestrictionResolver(resolvers.CallerRestriction))
	}
	if client != nil {
		opts = append(opts, warp.WithEmbeddingExecutor(client.EmbeddingRequest), warp.WithResponsesExecutor(warp.StreamedResponses(client.ResponsesStreamRequest)))
	}
	if loggerPlugin != nil {
		opts = append(opts, warp.WithLogReader(warpLogReader{LogManager: loggerPlugin.GetPluginLogManager(), live: live}))
	}
	if logsStore != nil {
		opts = append(opts, warp.WithConversationStore(logsStore))
	}
	service, err := warp.NewService(store, live, opts...)
	if err != nil {
		return nil, err
	}
	handler := &WarpHandler{service: service, sidekiqRunner: runner, enabled: enabled, live: live}
	handler.backfillStore, _ = store.(warpBackfillJobStore)
	handler.service.RegisterBackfill(runner)
	if loggerPlugin != nil {
		handler.unsubscribeLogs = loggerPlugin.SubscribeLogCallback(handler.indexLog)
		handler.unsubscribeDeletes = loggerPlugin.SubscribeLogDeleteCallback(handler.forgetLogs)
	}
	// Retention runs on a timer rather than on write: what expires is age, so a
	// deployment nobody has chatted on for a month is exactly where a
	// write-triggered sweep would never fire. It is a no-op without a history
	// store, and Shutdown stops it.
	handler.service.StartHistoryCleanup()
	handler.service.StartTopicUpkeep()
	return handler, nil
}

// Shutdown stops the service's background work and log subscription.
func (h *WarpHandler) Shutdown() {
	if h.unsubscribeLogs != nil {
		h.unsubscribeLogs()
		h.unsubscribeLogs = nil
	}
	if h.unsubscribeDeletes != nil {
		h.unsubscribeDeletes()
		h.unsubscribeDeletes = nil
	}
	h.service.Shutdown()
}

// forgetLogs drops the vectors of logs a caller deleted, flag or no flag: a
// vector left behind by a deleted log is a leak whether or not Warp is on.
func (h *WarpHandler) forgetLogs(ctx context.Context, ids []string) {
	h.service.ForgetLogs(ctx, ids)
}

// isEnabled reports whether the Warp feature flag is on.
func (h *WarpHandler) isEnabled() bool {
	return h.enabled == nil || h.enabled()
}

// indexLog feeds a finished log to Warp's indexer while the flag is on. With it
// off nothing is embedded: indexing spends provider calls on every request, and
// a feature nobody can use should not be paying for them. Logs written while it
// was off can be indexed afterwards with a backfill.
func (h *WarpHandler) indexLog(ctx context.Context, entry *logstore.Log) {
	// With no indexer (Warp enabled without a vector store) IndexLog does nothing,
	// so there is no reason to parse the row below.
	if !h.isEnabled() || !h.service.IndexesLogs() {
		return
	}
	// The logging writer serializes a row and drops its parsed payloads when it
	// queues it. The indexer builds its text from the parsed messages and, without
	// them, falls back to the stored search summary, so rebuild them here. Only for
	// rows the indexer could embed: an embedding or image request would be parsed
	// in full and then rejected.
	if warp.IndexableLog(entry) {
		if err := entry.DeserializeFields(); err != nil {
			return
		}
	}
	h.service.IndexLog(ctx, entry)
}

// gated answers 404 while the Warp feature flag is off, so a disabled Warp is
// indistinguishable from one this build does not have. The check runs per
// request because routes are registered once and the flag can change after.
func (h *WarpHandler) gated(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		if !h.isEnabled() {
			SendError(ctx, fasthttp.StatusNotFound, "Warp is not enabled. Turn on the \"warp\" feature flag to use it.")
			return
		}
		next(ctx)
	}
}

// SearchLogs serves GET /api/logs/search from Warp's log index. It needs the
// Warp feature flag on; the index itself reports when it is not set up.
func (h *WarpHandler) SearchLogs(ctx context.Context, queries []string, filters *logstore.SearchFilters, limit int) (warp.SemanticSearchResult, error) {
	if !h.isEnabled() {
		return warp.SemanticSearchResult{}, warp.ErrUnavailable
	}
	return h.service.SearchLogs(ctx, queries, filters, limit)
}

// Service exposes the underlying service to in-process callers.
func (h *WarpHandler) Service() *warp.Service {
	return h.service
}

// RegisterRoutes wires the configuration API. Every route goes through the
// standard middleware chain: Warp reads the deployment's own telemetry, so it
// must never be reachable on an unauthenticated route the way the OAuth2
// issuance handler deliberately is.
func (h *WarpHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.GET("/api/warp/config", lib.ChainMiddlewares(h.gated(h.getConfig), middlewares...))
	r.PUT("/api/warp/config", lib.ChainMiddlewares(h.gated(h.putConfig), middlewares...))
	r.POST("/api/warp/log-index/backfill", lib.ChainMiddlewares(h.gated(h.startBackfill), middlewares...))
	r.GET("/api/warp/log-index/backfill/status", lib.ChainMiddlewares(h.gated(h.backfillStatus), middlewares...))
	r.POST("/api/warp/log-index/backfill/cancel", lib.ChainMiddlewares(h.gated(h.cancelBackfill), middlewares...))
	// Topic clustering runs over what the backfill and live indexing wrote,
	// and is driven through the same job shape.
	r.POST("/api/warp/log-index/topics", lib.ChainMiddlewares(h.gated(h.startTopics), middlewares...))
	r.GET("/api/warp/log-index/topics/status", lib.ChainMiddlewares(h.gated(h.topicsStatus), middlewares...))
	r.POST("/api/warp/log-index/topics/cancel", lib.ChainMiddlewares(h.gated(h.cancelTopics), middlewares...))
	// A read-only summary for the tray. Unlike the backfill controls above it is
	// not admin-gated: whether semantic search is usable is something everyone
	// who can ask Warp a question needs to see.
	r.GET("/api/warp/log-index/status", lib.ChainMiddlewares(h.gated(h.logIndexStatus), middlewares...))

	// Registered unconditionally, and 503 while Warp cannot answer.
	//
	// This runs once, at startup. Gating the route on CanChat() meant a
	// deployment that turned logging on afterwards kept answering 405 for the
	// life of the process, with nothing to say the feature had become available.
	// The 503 body carries a machine-readable reason, which is what keeps
	// "present but unusable" distinguishable from "absent" - the concern the
	// gate was there for in the first place.
	r.POST("/api/warp/chat", lib.ChainMiddlewares(h.gated(h.chat), middlewares...))

	// History rides on the same middleware chain. Every route resolves its owner
	// from the request context, so an unauthenticated deployment shares one
	// history and an authenticated one gives each person their own, with no
	// second code path between them.
	if h.service.HasHistory() {
		r.GET("/api/warp/conversations", lib.ChainMiddlewares(h.gated(h.listConversations), middlewares...))
		r.GET("/api/warp/conversations/{id}", lib.ChainMiddlewares(h.gated(h.getConversation), middlewares...))
		r.DELETE("/api/warp/conversations/{id}", lib.ChainMiddlewares(h.gated(h.deleteConversation), middlewares...))
	}
}

type warpBackfillRequest struct {
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`
	// Restart discards a resumable checkpoint from a prior failed/cancelled run
	// over this same window and scans from the beginning anyway. Omitted (the
	// common case) resumes automatically when one is found.
	Restart bool `json:"restart,omitempty"`
}

type warpBackfillCancelRequest struct {
	ID string `json:"id,omitempty"`
}

type warpBackfillStatus struct {
	ID     string `json:"id,omitempty"`
	Status string `json:"status"`
	// Pointers, because omitempty does not omit a zero time.Time - it is a
	// struct, never "empty" to the encoder - so the idle and pending responses
	// shipped 0001-01-01 for timestamps they simply do not have. These are
	// optional properties in the schema, and a year-1 date reads as real.
	StartTime *time.Time `json:"start_time,omitempty"`
	EndTime   *time.Time `json:"end_time,omitempty"`
	Total     int64      `json:"total"`
	Scanned   int        `json:"scanned"`
	Indexed   int        `json:"indexed"`
	Skipped   int        `json:"skipped"`
	Failed    int        `json:"failed"`
	// EmbeddingTokens/EmbeddingCost are what the job's embedding calls have
	// consumed so far. Cost is omitted when the deployment cannot price it.
	EmbeddingTokens int64      `json:"embedding_tokens,omitempty"`
	EmbeddingCost   *float64   `json:"embedding_cost,omitempty"`
	LastError       string     `json:"last_error,omitempty"`
	Message         string     `json:"message,omitempty"`
	CreatedAt       *time.Time `json:"created_at,omitempty"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	CompletedAt     *time.Time `json:"completed_at,omitempty"`
	// Merged, MergeThreshold and Topics are reported by topic clustering
	// only, and absent from a backfill's status.
	Merged       int `json:"merged,omitempty"`
	MergedByName int `json:"merged_by_name,omitempty"`
	// Clustered, Assigned and Unassigned split what a topics run read.
	Clustered  int `json:"clustered,omitempty"`
	Assigned   int `json:"assigned,omitempty"`
	Unassigned int `json:"unassigned,omitempty"`
	// Capped is set when a run stopped at a read limit; default runs have none.
	Capped         bool                `json:"capped,omitempty"`
	MergeThreshold *float64            `json:"merge_threshold,omitempty"`
	Topics         []warp.TopicSummary `json:"topics,omitempty"`
}

// warpJobSpec names one of Warp's background jobs for the shared handlers.
type warpJobSpec struct {
	kind      string
	partition string
	// conflicts are the kinds whose in-flight job refuses a start, and admit,
	// when set, takes the lock a start is admitted under from that lookup to
	// the enqueue.
	conflicts []string
	admit     func() (unlock func())
	// noun and plural are how the job is called in messages: "backfill" and
	// "backfills", "topic clustering" and "topic clustering runs".
	noun   string
	plural string
	// startDenied is what a non-admin is told when starting one.
	startDenied string
	buildMeta   func(ctx context.Context, start, end time.Time, restart bool) (string, error)
}

func (h *WarpHandler) backfillSpec() warpJobSpec {
	return warpJobSpec{
		kind:        warp.BackfillJobKind,
		partition:   "warp_log_embeddings",
		conflicts:   []string{warp.BackfillJobKind},
		noun:        "backfill",
		plural:      "backfills",
		startDenied: "Only administrators can backfill Warp embeddings",
		buildMeta:   h.service.BuildBackfillJobMeta,
	}
}

func (h *WarpHandler) topicsSpec() warpJobSpec {
	return warpJobSpec{
		kind:      warp.TopicsJobKind,
		partition: warp.TopicsJobPartition,
		// A discovery writes topics in the same partition, so it holds a run
		// back as another run does, and upkeep starts discoveries under the
		// same lock.
		conflicts:   warp.TopicsJobKinds,
		admit:       h.service.LockTopicsJobAdmission,
		noun:        "topic clustering",
		plural:      "topic clustering runs",
		startDenied: "Only administrators can start Warp topic clustering",
		// Clustering recomputes from the vectors every run, so there is nothing
		// partial to resume and restart has no meaning for it.
		buildMeta: func(ctx context.Context, start, end time.Time, _ bool) (string, error) {
			return h.service.BuildTopicsJobMeta(ctx, start, end)
		},
	}
}

func (h *WarpHandler) startBackfill(ctx *fasthttp.RequestCtx)  { h.startJob(ctx, h.backfillSpec()) }
func (h *WarpHandler) backfillStatus(ctx *fasthttp.RequestCtx) { h.jobStatus(ctx, h.backfillSpec()) }
func (h *WarpHandler) cancelBackfill(ctx *fasthttp.RequestCtx) { h.cancelJob(ctx, h.backfillSpec()) }
func (h *WarpHandler) startTopics(ctx *fasthttp.RequestCtx)    { h.startJob(ctx, h.topicsSpec()) }
func (h *WarpHandler) topicsStatus(ctx *fasthttp.RequestCtx)   { h.jobStatus(ctx, h.topicsSpec()) }
func (h *WarpHandler) cancelTopics(ctx *fasthttp.RequestCtx)   { h.cancelJob(ctx, h.topicsSpec()) }

// startJob enqueues one run of a Warp background job over a window.
func (h *WarpHandler) startJob(ctx *fasthttp.RequestCtx, spec warpJobSpec) {
	if !warpAdmin(ctx) {
		SendError(ctx, fasthttp.StatusForbidden, spec.startDenied)
		return
	}
	if h.sidekiqRunner == nil || h.backfillStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, warpBackfillUnavailable)
		return
	}
	var request warpBackfillRequest
	if err := sonic.Unmarshal(ctx.PostBody(), &request); err != nil || request.StartTime.IsZero() || request.EndTime.IsZero() {
		SendError(ctx, fasthttp.StatusBadRequest, "start_time and end_time must be RFC3339 timestamps")
		return
	}
	// Checked here rather than left to buildMeta, which runs after the
	// conflict lookup: an inverted range sent while a job was in flight came
	// back 409 with the running job's status, so the caller went looking for a
	// conflict they did not have instead of the range they got wrong. The service
	// still enforces the same rule for in-process callers.
	if !request.EndTime.After(request.StartTime) {
		SendError(ctx, fasthttp.StatusBadRequest, "end_time must be after start_time")
		return
	}
	if spec.admit != nil {
		defer spec.admit()()
	}
	for _, kind := range spec.conflicts {
		if existing, err := h.backfillStore.GetInFlightSidekiqJobByKind(ctx, kind); err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, "Failed to check running jobs")
			return
		} else if existing != nil {
			ctx.SetStatusCode(fasthttp.StatusConflict)
			SendJSON(ctx, warpBackfillStatusFromRow(existing))
			return
		}
	}
	metadata, err := spec.buildMeta(ctx, request.StartTime, request.EndTime, request.Restart)
	switch {
	case errors.Is(err, warp.ErrInvalidConfig):
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	case errors.Is(err, warp.ErrTopicsAlreadyBuilt):
		SendError(ctx, fasthttp.StatusConflict, err.Error())
		return
	case errors.Is(err, warp.ErrNoVectorStore):
		h.sendUnavailable(ctx, schemas.WarpUnavailableNoVectorStore, err.Error())
		return
	case errors.Is(err, warp.ErrUnavailable):
		SendError(ctx, fasthttp.StatusServiceUnavailable, err.Error())
		return
	case err != nil:
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to prepare Warp "+spec.noun)
		return
	}
	id := uuid.NewString()
	createdBy, _ := ctx.UserValue(schemas.BifrostContextKeyUserID).(string)
	if err := h.sidekiqRunner.EnqueuePartitioned(ctx, id, spec.kind, spec.partition, metadata, createdBy); err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to start Warp "+spec.noun)
		return
	}
	lib.RecordAuditChange(ctx, "warp_backfill.started", "warp_backfill", id, id, nil, map[string]any{"job_id": id, "start_time": request.StartTime, "end_time": request.EndTime, "restart": request.Restart})
	ctx.SetStatusCode(fasthttp.StatusAccepted)
	if job, err := h.backfillStore.GetSidekiqJob(ctx, id); err == nil && job != nil {
		SendJSON(ctx, warpBackfillStatusFromRow(job))
		return
	}
	SendJSON(ctx, warpBackfillStatus{ID: id, Status: tables.SidekiqStatusPending})
}

// warpBackfillUnavailable names both dependencies the start and cancel routes
// need, because either can be missing independently: NewWarpHandler takes the
// runner directly but derives backfillStore from a type assertion on the store,
// so a non-nil runner with a nil store is reachable - and blaming the runner
// there points at the wrong thing.
const warpBackfillUnavailable = "Background job runner or backfill store is not available"

// jobStatus reports one job by id, else the in-flight one, else the latest
// of any status so a reloaded page still shows how the last run ended.
func (h *WarpHandler) jobStatus(ctx *fasthttp.RequestCtx, spec warpJobSpec) {
	if !warpAdmin(ctx) {
		SendError(ctx, fasthttp.StatusForbidden, "Only administrators can inspect Warp "+spec.plural)
		return
	}
	// This endpoint reads job rows and never enqueues, so the store is the only
	// dependency it has. Naming the runner pointed at the wrong thing and
	// contradicted the documented status contract.
	if h.backfillStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "Warp "+spec.noun+" history is not available on this deployment")
		return
	}
	id := strings.TrimSpace(string(ctx.QueryArgs().Peek("id")))
	var job *tables.TableSidekiqJob
	var err error
	if id != "" {
		job, err = h.backfillStore.GetSidekiqJob(ctx, id)
	} else {
		job, err = h.backfillStore.GetInFlightSidekiqJobByKind(ctx, spec.kind)
		if err == nil && job == nil {
			// Nothing running. A reloaded page still wants to see how the last
			// run ended, so fall back to the newest job of any status - unless
			// it ran under an embedding space that is no longer the configured
			// one, in which case it says nothing about this space and the page
			// shows its empty default instead. For topics that matters most:
			// the run's "N topics written" sat beside "0 active topics", since
			// its topics belong to a space nothing reads.
			job, err = h.backfillStore.GetLatestSidekiqJobByKind(ctx, spec.kind)
			if err == nil && job != nil && !h.service.BackfillMatchesConfig(ctx, job.Metadata) {
				job = nil
			}
			// An embedding backfill that indexed into other data says nothing about this
			// index: after a restart where config.json names another store, the page offers
			// a fresh backfill instead of showing the old store's run as done. A run still in
			// flight is shown whichever store it names, since it holds the slot; one into
			// other data ends fast, refusing to run here.
			if err == nil && job != nil && spec.kind == warp.BackfillJobKind && !h.service.BackfillMatchesStore(job.Metadata) {
				job = nil
			}
		}
	}
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to fetch Warp "+spec.noun+" status")
		return
	}
	// An explicit id has to name a job of this kind. Without the kind check this
	// endpoint describes any sidekiq job in the deployment - handing a caller
	// asking about a backfill the progress metadata of a pricing sync.
	if job != nil && id != "" && job.Kind != spec.kind {
		job = nil
	}
	if job == nil {
		if id != "" {
			SendError(ctx, fasthttp.StatusNotFound, "Job not found")
			return
		}
		SendJSON(ctx, warpBackfillStatus{Status: "idle"})
		return
	}
	SendJSON(ctx, warpBackfillStatusFromRow(job))
}

// cancelJob stops one job by id, else the in-flight one.
func (h *WarpHandler) cancelJob(ctx *fasthttp.RequestCtx, spec warpJobSpec) {
	if !warpAdmin(ctx) {
		SendError(ctx, fasthttp.StatusForbidden, "Only administrators can cancel Warp "+spec.plural)
		return
	}
	if h.sidekiqRunner == nil || h.backfillStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, warpBackfillUnavailable)
		return
	}
	var request warpBackfillCancelRequest
	if len(ctx.PostBody()) > 0 {
		if err := sonic.Unmarshal(ctx.PostBody(), &request); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
			return
		}
	}
	var job *tables.TableSidekiqJob
	var err error
	if strings.TrimSpace(request.ID) != "" {
		job, err = h.backfillStore.GetSidekiqJob(ctx, strings.TrimSpace(request.ID))
	} else {
		job, err = h.backfillStore.GetInFlightSidekiqJobByKind(ctx, spec.kind)
	}
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to fetch Warp "+spec.noun)
		return
	}
	// CancelSidekiqJob does not check Kind, so without this the Warp endpoint
	// could cancel any pending or running job in the deployment by id.
	if job != nil && job.Kind != spec.kind {
		job = nil
	}
	if job == nil {
		SendError(ctx, fasthttp.StatusNotFound, "Job not found")
		return
	}
	cancelled, err := h.sidekiqRunner.Cancel(ctx, job.ID)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to cancel Warp "+spec.noun)
		return
	}
	status := warpBackfillStatusFromRow(job)
	if refreshed, err := h.backfillStore.GetSidekiqJob(ctx, job.ID); err == nil && refreshed != nil {
		status = warpBackfillStatusFromRow(refreshed)
	} else if cancelled {
		// Cancel succeeded but the re-read did not, so the row we hold predates
		// it. Reporting its "running" back would say the cancellation failed when
		// it did not - and CancelSidekiqJob writes this status directly, so it is
		// the state we know to be true.
		//
		// Only when Cancel actually cancelled. It returns false for a job that had
		// already finished, and claiming "cancelled" there reports an outcome this
		// request did not produce - the job may well have completed successfully.
		// With a failed re-read and nothing cancelled, the row we already hold is
		// the most honest thing available.
		status.Status = tables.SidekiqStatusCancelled
	}
	if cancelled {
		lib.RecordAuditChange(ctx, "warp_backfill.cancelled", "warp_backfill", job.ID, job.ID, map[string]any{"job_id": job.ID, "status": job.Status}, map[string]any{"job_id": job.ID, "status": status.Status})
	}
	SendJSON(ctx, status)
}

// warpLogIndexStatus folds the vector store connection, the embedding
// configuration and the latest indexing job into one state the tray can show.
type warpLogIndexStatus struct {
	// State is one of: unavailable (no vector store), not_configured (no
	// embedding model), indexing (a backfill is in flight), failed (the last
	// backfill failed), ready.
	State                string              `json:"state"`
	VectorStoreConnected bool                `json:"vector_store_connected"`
	EmbeddingConfigured  bool                `json:"embedding_configured"`
	Backfill             *warpBackfillStatus `json:"backfill,omitempty"`
	// Topics is how live topic filing is doing, when the index is usable and
	// the log store keeps topics. Deployment-wide, so absent for a caller
	// whose reads are narrowed.
	Topics *warp.TopicHealth `json:"topics,omitempty"`
	// HasIndexedRequests says whether the namespace holds any indexed request
	// to seed topics from. Only when Topics is present and has no active
	// topics, and absent when the vector store cannot say.
	HasIndexedRequests *bool `json:"has_indexed_requests,omitempty"`
}

const (
	warpIndexStateUnavailable   = "unavailable"
	warpIndexStateNotConfigured = "not_configured"
	warpIndexStateIndexing      = "indexing"
	warpIndexStateFailed        = "failed"
	warpIndexStateReady         = "ready"
)

// logIndexStatus serves the tray's indexing summary.
func (h *WarpHandler) logIndexStatus(ctx *fasthttp.RequestCtx) {
	view, err := h.service.ConfigView(ctx)
	if errors.Is(err, warp.ErrUnavailable) {
		// The same unavailable state getConfig reports, so the tray gets an
		// answer it already knows how to render rather than a generic failure.
		SendError(ctx, fasthttp.StatusServiceUnavailable, "Warp configuration is unavailable")
		return
	}
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to read Warp configuration")
		return
	}
	status := warpLogIndexStatus{
		VectorStoreConnected: view.VectorStoreConnected,
		EmbeddingConfigured:  view.EmbeddingProvider != "" && view.EmbeddingModel != "",
	}
	switch {
	case !status.VectorStoreConnected:
		status.State = warpIndexStateUnavailable
	case !status.EmbeddingConfigured:
		status.State = warpIndexStateNotConfigured
	default:
		status.State = warpIndexStateReady
	}
	if status.State == warpIndexStateReady {
		// Deployment-wide, so a caller whose reads are narrowed gets
		// ErrUnavailable and the status carries no topics.
		if health, err := h.service.TopicHealth(ctx); err == nil {
			status.Topics = &health
		} else if !errors.Is(err, warp.ErrUnavailable) {
			logger.Warn("failed to read Warp topic health for index status: %v", err)
		}
		// Before the first topics, the settings page needs to know whether a
		// seed run would find anything; after, the read would be wasted on
		// every poll.
		if status.Topics != nil && status.Topics.ActiveTopics == 0 {
			if indexed, err := h.service.HasIndexedRequests(ctx); err == nil {
				status.HasIndexedRequests = &indexed
			} else {
				logger.Warn("failed to check for indexed Warp requests: %v", err)
			}
		}
	}
	if h.backfillStore == nil || status.State != warpIndexStateReady {
		SendJSON(ctx, status)
		return
	}
	job, err := h.backfillStore.GetInFlightSidekiqJobByKind(ctx, warp.BackfillJobKind)
	if err == nil && job == nil {
		job, err = h.backfillStore.GetLatestSidekiqJobByKind(ctx, warp.BackfillJobKind)
	}
	if err != nil {
		// The index is still usable without the job history; the summary is
		// worth more than an error here.
		logger.Warn("failed to read Warp backfill job for index status: %v", err)
		SendJSON(ctx, status)
		return
	}
	// A job from a previous embedding space says nothing about the current one.
	// GetLatestSidekiqJobByKind returns the newest Warp backfill regardless of
	// the namespace it ran against, so after a namespace change the tray showed
	// the old run's counts - or its failure - as the state of an index that had
	// never been built.
	if job != nil && !warpJobMatchesNamespace(job, view.LogVectorStoreNamespace) {
		job = nil
	}
	// Likewise a finished job that indexed into other data: after config.json names another
	// store, the new store is empty whatever the last run said. A job still pending or running
	// is shown whichever store it names, as the backfill status shows it, since it holds the
	// slot a new backfill needs; one into other data ends fast, refusing to run here.
	if job != nil && job.Status != tables.SidekiqStatusPending && job.Status != tables.SidekiqStatusRunning && !h.service.BackfillMatchesStore(job.Metadata) {
		job = nil
	}
	if job != nil {
		backfill := warpBackfillStatusFromRow(job)
		// This route has no admin gate, unlike the backfill endpoints. LastError
		// carries whatever the provider or vector store said, which can name
		// endpoints, models and internal detail. An administrator debugging a
		// stalled index needs exactly that text; an ordinary dashboard user needs
		// the state and the counts, and gets those without the provider's words.
		// Local admin only: this route needs just WarpSession View, so a role ID proves nothing here.
		if !warpLocalAdmin(ctx) {
			backfill.LastError = ""
		}
		status.Backfill = &backfill
		switch job.Status {
		case tables.SidekiqStatusPending, tables.SidekiqStatusRunning:
			status.State = warpIndexStateIndexing
		case tables.SidekiqStatusFailed:
			status.State = warpIndexStateFailed
		}
	}
	SendJSON(ctx, status)
}

// warpJobMatchesNamespace reports whether a backfill ran against the namespace
// currently configured. A job whose metadata names no namespace predates the
// field and is treated as matching, so an upgrade does not blank the tray.
//
// Metadata that does not parse is a different case and does not match: an
// absent namespace is a job we know predates the field, while an unreadable one
// is a job we know nothing about, and reporting its "failed" as the state of
// the current index asserts something unsupported by anything on the row.
func warpJobMatchesNamespace(job *tables.TableSidekiqJob, namespace string) bool {
	var meta warp.BackfillJobMeta
	if sonic.Unmarshal([]byte(job.Metadata), &meta) != nil {
		return false
	}
	if strings.TrimSpace(meta.Namespace) == "" {
		return true
	}
	return strings.TrimSpace(meta.Namespace) == strings.TrimSpace(namespace)
}

func warpBackfillStatusFromRow(job *tables.TableSidekiqJob) warpBackfillStatus {
	status := warpBackfillStatus{ID: job.ID, Status: job.Status, LastError: job.LastError, CreatedAt: &job.CreatedAt, StartedAt: job.StartedAt, CompletedAt: job.CompletedAt}
	var meta warp.BackfillJobMeta
	if sonic.Unmarshal([]byte(job.Metadata), &meta) == nil {
		status.StartTime, status.EndTime, status.Total = &meta.StartTime, &meta.EndTime, meta.Total
		status.Scanned, status.Indexed, status.Skipped, status.Failed = meta.Scanned, meta.Indexed, meta.Skipped, meta.Failed
		status.Message = meta.Message
		status.EmbeddingTokens, status.EmbeddingCost = meta.EmbeddingTokens, meta.EmbeddingCost
		status.Merged, status.MergedByName, status.MergeThreshold, status.Topics = meta.Merged, meta.MergedByName, meta.MergeThreshold, meta.Topics
		status.Clustered, status.Assigned, status.Unassigned, status.Capped = meta.Clustered, meta.Assigned, meta.Unassigned, meta.Capped
		if status.LastError == "" {
			status.LastError = meta.LastError
		}
	}
	return status
}

// warpLocalAdmin reports whether the caller is the local admin: the password
// login, or any caller while dashboard auth is off.
func warpLocalAdmin(ctx *fasthttp.RequestCtx) bool {
	admin, _ := ctx.UserValue(schemas.IsLocalAdminContextKey).(bool)
	return admin
}

// warpAdmin admits the local admin, or a caller enterprise RBAC already authorized for Warp Update (the only place a role ID is set).
func warpAdmin(ctx *fasthttp.RequestCtx) bool {
	if warpLocalAdmin(ctx) {
		return true
	}
	roleID, _ := ctx.UserValue(schemas.BifrostContextKeyUserRoleID).(uint)
	return roleID != 0
}

// getConfig serves the settings page. It is safe for any authenticated caller
// because the stored credential is never part of the response.
func (h *WarpHandler) getConfig(ctx *fasthttp.RequestCtx) {
	view, err := h.service.ConfigView(ctx)
	if errors.Is(err, warp.ErrUnavailable) {
		SendError(ctx, fasthttp.StatusServiceUnavailable, err.Error())
		return
	}
	if err != nil {
		logger.Warn("failed to read warp configuration: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to read warp configuration")
		return
	}
	SendJSON(ctx, view)
}

// putConfig is admin-only, on the same reasoning notifications.go applies to
// publishing: RBAC in this transport is enterprise-only and path-based, so the
// OSS floor is enforced in the handler. A single PUT plants a credential that
// the server will then use to make outbound calls, which is not something an
// ordinary dashboard user should be able to do.
func (h *WarpHandler) putConfig(ctx *fasthttp.RequestCtx) {
	if !warpAdmin(ctx) {
		SendError(ctx, fasthttp.StatusForbidden, "Only administrators can configure Warp")
		return
	}
	var input warp.ConfigInput
	if err := sonic.Unmarshal(ctx.PostBody(), &input); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}
	var before any
	if previous, viewErr := h.service.ConfigView(ctx); viewErr == nil && previous.Configured {
		before = previous
	}
	view, err := h.service.SaveConfig(ctx, &input)
	switch {
	case errors.Is(err, warp.ErrUnavailable):
		SendError(ctx, fasthttp.StatusServiceUnavailable, err.Error())
		return
	case errors.Is(err, warp.ErrNoVectorStore):
		h.sendUnavailable(ctx, schemas.WarpUnavailableNoVectorStore, err.Error())
		return
	case errors.Is(err, warp.ErrInvalidConfig):
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	case errors.Is(err, warp.ErrBackfillInProgress):
		SendError(ctx, fasthttp.StatusConflict, err.Error())
		return
	case err != nil:
		// Log the cause. The client gets a generic message because a raw driver
		// error can name columns and constraints, but swallowing it entirely
		// leaves an operator staring at a 500 with nothing to act on - which is
		// exactly what a schema drift between the table and the row struct
		// produces.
		logger.Warn("failed to save warp configuration: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to save warp configuration")
		return
	}
	lib.RecordAuditChange(ctx, "warp_config.updated", "warp_config", "warp_config", "Warp", before, view)
	SendJSON(ctx, view)
}
