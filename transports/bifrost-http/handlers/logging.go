// Package handlers provides HTTP request handlers for the Bifrost HTTP transport.
// This file contains logging-related handlers for log search, stats, and management.
package handlers

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/queryscope"
	"github.com/maximhq/bifrost/framework/sidekiq"
	"github.com/maximhq/bifrost/framework/warp"
	"github.com/maximhq/bifrost/plugins/logging"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
)

// LoggingHandler manages HTTP requests for logging operations
type LoggingHandler struct {
	logManager                     logging.LogManager
	redactedKeysResolver           RedactedKeysResolver
	userAgentMappingReloader       UserAgentMappingReloader // optional; nil skips the matcher reload after a mapping write
	config                         *lib.Config
	logRedactionMappingResolver    LogRedactionMappingResolver
	mcpLogRedactionMappingResolver MCPLogRedactionMappingResolver

	// filterDataCache memoizes /api/logs/filterdata response bodies. Filter
	// dropdowns don't need request-fresh data and the underlying matview-backed
	// query set is heavy; a short TTL plus single-flight collapses hot reloads
	// (every page load fires this) into one DB roundtrip.
	filterDataCache    *filterDataCache
	mcpFilterDataCache *filterDataCache

	// sidekiqRunner runs the background cost-recalculation job; sidekiqStore reads
	// job rows for status/dedup. Both are nil until SetSidekiqBackend wires them,
	// in which case the recalculate-cost endpoints return 503.
	sidekiqRunner *sidekiq.Runner
	sidekiqStore  SidekiqJobStore

	// topics lists Warp's topics for the topics filter dimension. Nil until
	// SetTopicLister wires it, in which case the dimension is empty.
	topics warp.TopicLister
	// logSearch serves GET /api/logs/search. Nil until SetLogSearch wires it,
	// in which case the route answers 503.
	logSearch LogSearcher
}

// SetTopicLister wires the Warp topic reader the topics filter dimension
// lists from.
func (h *LoggingHandler) SetTopicLister(topics warp.TopicLister) {
	h.topics = topics
}

// topicFilterWindow is how far back the topics filter dimension looks for a
// topic with requests. Warp's upkeep retires a topic silent for this long, so
// the window holds exactly the topics still in use.
const topicFilterWindow = 30 * 24 * time.Hour

// topicFilterData lists the topics a caller may filter the logs by: those
// with a request they may see in the last month, by name, largest first,
// narrowed to the ones whose name contains query. The reader narrows before it
// applies limit, so a matching topic outside the largest few is still found.
//
// It reads through Warp's own topic reader rather than the topic rows, so a
// restricted caller is offered only the topics their own requests fall under,
// as Warp's list_topics shows them (see TopicReader.ListTopics).
func topicFilterData(ctx context.Context, topics warp.TopicLister, limit int, query string) ([]logging.KeyPair, error) {
	if topics == nil {
		return []logging.KeyPair{}, nil
	}
	end := time.Now().UTC()
	start := end.Add(-topicFilterWindow)
	list, err := topics.ListTopics(ctx, warp.TopicQuery{
		Filter: logstore.WarpTopicAssignmentFilter{StartTime: &start, EndTime: &end}, Limit: limit,
		NameContains: strings.ToLower(strings.TrimSpace(query)),
	})
	if err != nil {
		if errors.Is(err, warp.ErrUnavailable) {
			return []logging.KeyPair{}, nil
		}
		return nil, err
	}
	pairs := make([]logging.KeyPair, 0, len(list.Topics))
	for _, topic := range list.Topics {
		pairs = append(pairs, logging.KeyPair{ID: topic.ID, Name: topic.Label})
	}
	return pairs, nil
}

// SidekiqJobStore is the narrow read surface the recalculate-cost endpoints need
// from the job store: fetch a job by id, and find the in-flight job of a kind for
// deduplication. configstore.ConfigStore satisfies this.
type SidekiqJobStore interface {
	GetSidekiqJob(ctx context.Context, id string) (*tables.TableSidekiqJob, error)
	GetInFlightSidekiqJobByKind(ctx context.Context, kind string) (*tables.TableSidekiqJob, error)
}

// LogSearcher is semantic log search, which Warp's log index provides.
type LogSearcher interface {
	SearchLogs(ctx context.Context, queries []string, filters *logstore.SearchFilters, limit int) (warp.SemanticSearchResult, error)
}

// SetLogSearch wires the semantic search GET /api/logs/search serves.
func (h *LoggingHandler) SetLogSearch(search LogSearcher) {
	h.logSearch = search
}

// SetSidekiqBackend wires the sidekiq runner and job store, and registers the
// cost-recalculation handler. It must be called during startup, before the runner
// recovers incomplete jobs, so a recovered job finds its handler.
func (h *LoggingHandler) SetSidekiqBackend(runner *sidekiq.Runner, store SidekiqJobStore) {
	h.sidekiqRunner = runner
	h.sidekiqStore = store
	runner.Register(logging.CostRecalcJobKind, func(ctx context.Context, job tables.TableSidekiqJob, progress sidekiq.ProgressFunc) (string, error) {
		return h.logManager.RunCostRecalcJob(ctx, job.Metadata, func(meta string) error {
			return progress(meta)
		})
	})
	runner.RegisterSummarizer(logging.CostRecalcJobKind, func(metadata string) sidekiq.JobSummary {
		done, total, message := logging.CostRecalcProgress(metadata)
		return sidekiq.JobSummary{Done: done, Total: total, Message: message}
	})
}

// Keep session log page size in one place so the session sheet limit is easy to tune later.
const sessionLogPageLimit = 500

// filterDataCacheTTL is short enough that newly used models/keys appear in
// dropdowns promptly without hiding results beyond the matview refresh cadence.
const filterDataCacheTTL = 30 * time.Second

// logsFilterDataTable and mcpLogsFilterDataTable name the live-store tables the
// two filter-data caches keep their responses in; one logging handler per process.
const (
	logsFilterDataTable    = "logs_filter_data"
	mcpLogsFilterDataTable = "mcp_logs_filter_data"
)

const filterDataFanOutLimit = 4

const defaultFilterDataLimit = 1000

// filterDataMatViewBackedDims lists the dimensions served by a per-dimension
// materialized view (see framework/logstore filterMatViews). Those reads are
// small indexed lookups, so caching them buys little — the cache exists for the
// dimensions that still hit the raw logs table.
//
// metadata_keys is the notable absentee: it has no matview and scans up to
// maxMetadataRows recent rows, JSON-parsing each, on every dialect. It is also
// the one dimension the logs page requests unconditionally on mount.
var filterDataMatViewBackedDims = map[string]struct{}{
	filterDimModels:         {},
	filterDimAliases:        {},
	filterDimSelectedKeys:   {},
	filterDimVirtualKeys:    {},
	filterDimModelRouters:   {},
	filterDimRoutingEngines: {},
	filterDimStopReasons:    {},
	filterDimToolCallNames:  {},
	filterDimTeams:          {},
	filterDimCustomers:      {},
	filterDimUsers:          {},
	filterDimBusinessUnits:  {},
}

// shouldCacheFilterDimensions reports whether the requested dimensions are
// expensive enough to be worth a cache entry.
//
// Caching is not free here: entries are partitioned per caller (see
// filterDataCacheIdentity) because dropdown values are row-visibility-scoped,
// so a cached response serves exactly one user. Spending that memory on a
// single indexed matview read is a poor trade; spending it on a raw-table scan
// is a good one.
//
// Without matviews (SQLite, or any non-Postgres store) every dimension is a raw
// scan, so everything stays cacheable. This deliberately does not track
// matViewsReady: that flag lives inside the store and flips on shape errors, and
// the decision has to be made before the single-flight lock is taken — deciding
// after the fetch would serialize concurrent callers behind each other. The cost
// of getting it wrong during a self-heal window is a few uncached matview reads.
func (h *LoggingHandler) shouldCacheFilterDimensions(dims []string) bool {
	if !h.logStoreServesMatViews() {
		return true
	}
	for _, dim := range dims {
		if _, backed := filterDataMatViewBackedDims[dim]; !backed {
			return true
		}
	}
	return false
}

// logStoreServesMatViews reports whether the configured logs store is one that
// builds the filter matviews at all. Conservative: an unknown/absent config
// reports false, so the cache stays on rather than silently dropping it.
func (h *LoggingHandler) logStoreServesMatViews() bool {
	if h == nil || h.config.LogsStoreConfig == nil {
		return false
	}
	return h.config.LogsStoreConfig.Type == logstore.LogStoreTypePostgres
}

// shouldUseFilterDataCache reports whether a filterdata response is cacheable
// at all. Text-search responses are not (unbounded key space), nor are ones
// already carrying an explicit query scope.
//
// Note this is NOT what makes the cache DAC-safe: row visibility is resolved
// deeper in the store, so no QueryScope is on the request context yet at this
// point. Sharing across callers is prevented by filterDataCacheIdentity, which
// partitions the cache key per caller.
func shouldUseFilterDataCache(ctx context.Context, query string) bool {
	return strings.TrimSpace(query) == "" && queryscope.FromContext(ctx) == nil
}

// filterDataLabels files a cached filter-data response under the user it was
// built for and that user's role, read back from the "who=<user>/<role>|" start
// of its key (see filterDataCacheIdentity), so removing the user, changing their
// access or changing the role's permissions clears it with one
// Store.DeleteByLabel. The shared "anon" partition belongs to no caller.
func filterDataLabels(key string, _ map[string]interface{}) []string {
	who, _, _ := strings.Cut(strings.TrimPrefix(key, "who="), "|")
	slash := strings.LastIndexByte(who, '/')
	if slash <= 0 {
		return nil
	}
	labels := []string{registry.CallerLabel(schemas.MCPAuthModeUser, who[:slash])}
	if roleID, err := strconv.ParseUint(who[slash+1:], 10, 0); err == nil && roleID != 0 {
		labels = append(labels, lib.RoleLabel(uint(roleID)))
	}
	return labels
}

// filterDataCacheIdentity returns the cache-key fragment that partitions
// filterdata responses per caller.
//
// Filter dropdowns are row-visibility-scoped in enterprise builds: two users
// hitting the same dimensions legitimately get different values. The cache key
// therefore carries the caller's user and role, so a narrowly-scoped user's
// response can never be served to anyone else — and a role change (which
// changes visibility) misses the cache immediately rather than after the TTL.
//
// Requests with no user identity (OSS deployments, local-admin sessions) share
// a single "anon" partition, which is exactly the pre-DAC behaviour.
func filterDataCacheIdentity(ctx *fasthttp.RequestCtx) string {
	userID, _ := ctx.UserValue(schemas.BifrostContextKeyUserID).(string)
	if userID == "" {
		return "anon"
	}
	roleID, _ := ctx.UserValue(schemas.BifrostContextKeyUserRoleID).(uint)
	return fmt.Sprintf("%s/%d", userID, roleID)
}

// Filter dimension names accepted by the ?dimensions= query param on
// /api/logs/filterdata. Each maps to one DB call and one response field.
const (
	filterDimModels         = "models"
	filterDimAliases        = "aliases"
	filterDimSelectedKeys   = "selected_keys"
	filterDimVirtualKeys    = "virtual_keys"
	filterDimModelRouters   = "model_routers"
	filterDimRoutingEngines = "routing_engines"
	filterDimStopReasons    = "stop_reasons"
	filterDimToolCallNames  = "tool_call_names"
	filterDimApps           = "apps"
	filterDimUserAgents     = "user_agents"
	filterDimTeams          = "teams"
	filterDimCustomers      = "customers"
	filterDimUsers          = "users"
	filterDimBusinessUnits  = "business_units"
	filterDimProjects       = "projects"
	filterDimTopics         = "topics"
	filterDimMetadataKeys   = "metadata_keys"
)

// MCP filter dimensions for /api/mcp-logs/filterdata.
const (
	mcpFilterDimToolNames     = "tool_names"
	mcpFilterDimServerLabels  = "server_labels"
	mcpFilterDimApps          = "apps"
	mcpFilterDimUserAgents    = "user_agents"
	mcpFilterDimVirtualKeys   = "virtual_keys"
	mcpFilterDimUsers         = "users"
	mcpFilterDimTeams         = "teams"
	mcpFilterDimCustomers     = "customers"
	mcpFilterDimBusinessUnits = "business_units"
	mcpFilterDimProjects      = "projects"
)

var allFilterDimensions = []string{
	filterDimModels, filterDimAliases, filterDimSelectedKeys, filterDimVirtualKeys,
	filterDimModelRouters, filterDimRoutingEngines, filterDimStopReasons, filterDimToolCallNames, filterDimApps,
	filterDimUserAgents, filterDimTeams, filterDimCustomers, filterDimUsers,
	filterDimBusinessUnits, filterDimProjects, filterDimTopics, filterDimMetadataKeys,
}

var allMCPFilterDimensions = []string{
	mcpFilterDimToolNames, mcpFilterDimServerLabels, mcpFilterDimApps, mcpFilterDimUserAgents, mcpFilterDimVirtualKeys,
	mcpFilterDimUsers, mcpFilterDimTeams, mcpFilterDimCustomers, mcpFilterDimBusinessUnits, mcpFilterDimProjects,
}

// parseFilterDimensions returns the requested subset of dimensions in a
// canonical (sorted, deduped) order. Empty/absent param means "all". Unknown
// dimensions are silently dropped; if nothing valid remains we fall back to all.
func parseFilterDimensions(raw string, allowed []string) []string {
	if strings.TrimSpace(raw) == "" {
		out := make([]string, len(allowed))
		copy(out, allowed)
		return out
	}
	allow := make(map[string]struct{}, len(allowed))
	for _, d := range allowed {
		allow[d] = struct{}{}
	}
	seen := make(map[string]struct{})
	var out []string
	for _, item := range strings.Split(raw, ",") {
		d := strings.TrimSpace(item)
		if d == "" {
			continue
		}
		if _, ok := allow[d]; !ok {
			continue
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	if len(out) == 0 {
		out = make([]string, len(allowed))
		copy(out, allowed)
	}
	// canonicalize for stable cache key
	sort.Strings(out)
	return out
}

// dimSet builds a quick membership lookup.
func dimSet(dims []string) map[string]struct{} {
	m := make(map[string]struct{}, len(dims))
	for _, d := range dims {
		m[d] = struct{}{}
	}
	return m
}

// filterDataCache stores one cached response per cache key. Entries are simple
// JSON-ready maps — by the time we reach the cache we've already done all the
// redaction/merging the handler does. Single-flight is implemented via a per-
// key sync.Mutex so that on cache miss only one request hits the DB and the
// rest wait for it.
type filterDataCache struct {
	// payloads holds each key's response for filterDataCacheTTL; the live store
	// sweeps expired ones, so a key nobody asks for again does not stay.
	payloads *livestore.Table[string, map[string]interface{}]
	// builds holds the single-flight lock of each key being read or built: a
	// handle that lives only while some request holds or waits on it.
	mu     sync.Mutex
	builds map[string]*filterDataBuild
}

// filterDataBuild is one key's single-flight lock and how many requests hold
// or wait on it.
type filterDataBuild struct {
	mu   sync.Mutex
	refs int
}

// filterDataCacheEntry is a request's hold on one key's single-flight lock.
type filterDataCacheEntry struct {
	key   string
	build *filterDataBuild
}

// newFilterDataCache creates a filter-data cache whose responses live in the
// live-store table named name, labeled with the user and role each was built for
// (see filterDataLabels).
func newFilterDataCache(live *livestore.Store, name string) (*filterDataCache, error) {
	// caller-keyed: logs filter data
	payloads, err := live.NewTable[string, map[string]interface{}](context.Background(), name, livestore.WithTTL(filterDataCacheTTL), livestore.WithLabels(filterDataLabels))
	if err != nil {
		return nil, err
	}
	return &filterDataCache{payloads: payloads, builds: make(map[string]*filterDataBuild)}, nil
}

// load returns the cached payload for key if it hasn't expired. On a miss the
// returned entry holds the key's lock for single-flight: callers MUST call
// store() or release() before discarding it. On a hit the lock is already
// released.
func (c *filterDataCache) load(key string) (*filterDataCacheEntry, map[string]interface{}, bool) {
	c.mu.Lock()
	build, ok := c.builds[key]
	if !ok {
		build = &filterDataBuild{}
		c.builds[key] = build
	}
	build.refs++
	c.mu.Unlock()

	build.mu.Lock()
	entry := &filterDataCacheEntry{key: key, build: build}
	if payload, ok := c.payloads.Get(key); ok && payload != nil {
		c.release(entry)
		return entry, payload, true
	}
	return entry, nil, false
}

// store publishes a completed filter-data cache result and releases the key.
func (c *filterDataCache) store(entry *filterDataCacheEntry, payload map[string]interface{}) {
	c.payloads.Put(entry.key, payload)
	c.release(entry)
}

// release releases a filter-data cache entry after a fetch attempt, dropping
// the key's lock once no request holds or waits on it.
func (c *filterDataCache) release(entry *filterDataCacheEntry) {
	entry.build.mu.Unlock()
	c.mu.Lock()
	entry.build.refs--
	if entry.build.refs == 0 {
		delete(c.builds, entry.key)
	}
	c.mu.Unlock()
}

// parseParentRequestIDFilter reads the parent request ID filter from the request.
func parseParentRequestIDFilter(ctx *fasthttp.RequestCtx) string {
	if parentRequestID := string(ctx.QueryArgs().Peek("parent_request_id")); strings.TrimSpace(parentRequestID) != "" {
		return parentRequestID
	}
	return ""
}

// RedactedKeysResolver looks up the keys and virtual keys a log names, with their secrets
// redacted, so a log view can show what a request used.
type RedactedKeysResolver interface {
	GetAllRedactedKeys(ctx context.Context, ids []string) []schemas.Key
	GetAllRedactedVirtualKeys(ctx context.Context, ids []string) []tables.TableVirtualKey
}

// LogRedactionMappingResolver optionally exposes decoded redaction mappings on log-detail responses.
type LogRedactionMappingResolver interface {
	// ResolveLogRedactionMapping returns phase-scoped placeholder-to-original mappings when the caller may reveal them.
	// Implementations should return nil, nil when the caller is not authorized or no mapping is available.
	// Errors are treated as reveal-data failures only; the base log detail response is still served.
	ResolveLogRedactionMapping(ctx *fasthttp.RequestCtx, log *logstore.Log) (*schemas.RedactionMapsByPhase, error)
}

// MCPLogRedactionMappingResolver optionally exposes decoded redaction mappings on MCP log-detail responses.
type MCPLogRedactionMappingResolver interface {
	// ResolveMCPLogRedactionMapping returns phase-scoped placeholder-to-original mappings when the caller may reveal them.
	// Implementations should return nil, nil when the caller is not authorized or no mapping is available.
	// Errors are treated as reveal-data failures only; the base MCP log detail response is still served.
	ResolveMCPLogRedactionMapping(ctx *fasthttp.RequestCtx, log *logstore.MCPToolLog) (*schemas.RedactionMapsByPhase, error)
}

// UserAgentMappingReloader refreshes the custom User-Agent matcher after a mapping write.
type UserAgentMappingReloader interface {
	ReloadUserAgentMappings(ctx context.Context) error
}

// reloadUserAgentMappings logs a failed reload instead of failing a write that already committed.
func (h *LoggingHandler) reloadUserAgentMappings(ctx context.Context) {
	if h.userAgentMappingReloader == nil {
		return
	}
	if err := h.userAgentMappingReloader.ReloadUserAgentMappings(context.WithoutCancel(ctx)); err != nil {
		logger.Warn("user agent mapping saved but matcher reload failed: %v", err)
	}
}

// NewLoggingHandler creates a new logging handler instance. logManager, redactedKeysResolver and
// config, with its client config and live store, are required. userAgentMappingReloader is
// optional: nil skips the matcher reload after a mapping write.
func NewLoggingHandler(logManager logging.LogManager, redactedKeysResolver RedactedKeysResolver, userAgentMappingReloader UserAgentMappingReloader, config *lib.Config) (*LoggingHandler, error) {
	if logManager == nil {
		return nil, MissingDependency("logging", "logManager")
	}
	if redactedKeysResolver == nil {
		return nil, MissingDependency("logging", "redactedKeysResolver")
	}
	if config == nil {
		return nil, MissingDependency("logging", "config")
	}
	if config.LiveStore == nil {
		return nil, MissingDependency("logging", "config.LiveStore")
	}
	filterData, err := newFilterDataCache(config.LiveStore, logsFilterDataTable)
	if err != nil {
		return nil, err
	}
	mcpFilterData, err := newFilterDataCache(config.LiveStore, mcpLogsFilterDataTable)
	if err != nil {
		return nil, err
	}
	return &LoggingHandler{
		logManager:               logManager,
		redactedKeysResolver:     redactedKeysResolver,
		userAgentMappingReloader: userAgentMappingReloader,
		config:                   config,
		filterDataCache:          filterData,
		mcpFilterDataCache:       mcpFilterData,
	}, nil
}

// SetLogRedactionMappingResolver wires the optional resolver used by Enterprise log-detail reads.
func (h *LoggingHandler) SetLogRedactionMappingResolver(resolver LogRedactionMappingResolver) {
	h.logRedactionMappingResolver = resolver
}

// SetMCPLogRedactionMappingResolver wires the optional resolver used by Enterprise MCP log-detail reads.
func (h *LoggingHandler) SetMCPLogRedactionMappingResolver(resolver MCPLogRedactionMappingResolver) {
	h.mcpLogRedactionMappingResolver = resolver
}

// shouldHideDeletedVirtualKeysInFilters reads the configured deleted-key visibility policy.
func (h *LoggingHandler) shouldHideDeletedVirtualKeysInFilters() bool {
	if h == nil {
		return false
	}
	return h.config.ClientSettings().HideDeletedVirtualKeysInFilters
}

// RegisterRoutes registers all logging-related routes. Log routes read the log store and stay
// open with the config store disabled; cost recalculation runs as a background job kept in the
// config store, so its routes answer 503 from RequireConfigStoreMiddleware.
func (h *LoggingHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	configRoutes := append(slices.Clip(middlewares), RequireConfigStoreMiddleware(h.config.ConfigStore))
	// LLM Log retrieval with filtering, search, and pagination
	r.GET("/api/logs", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogs), middlewares...))
	r.GET("/api/logs/sessions/{session_id}/summary", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogSessionSummaryByID), middlewares...))
	r.GET("/api/logs/sessions/{session_id}", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogSessionByID), middlewares...))
	r.GET("/api/logs/user-agent-mappings", lib.ChainMiddlewares(h.listUserAgentMappings, middlewares...))
	r.POST("/api/logs/user-agent-mappings", lib.ChainMiddlewares(h.createUserAgentMapping, middlewares...))
	r.PUT("/api/logs/user-agent-mappings/{id}", lib.ChainMiddlewares(h.updateUserAgentMapping, middlewares...))
	r.DELETE("/api/logs/user-agent-mappings/{id}", lib.ChainMiddlewares(h.deleteUserAgentMapping, middlewares...))
	r.GET("/api/logs/app-icons", lib.ChainMiddlewares(h.listAppIcons, middlewares...))
	r.GET("/api/logs/{id}", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogByID), middlewares...))
	r.GET("/api/logs/search", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.searchLogs), middlewares...))
	r.GET("/api/logs/{id}/trace", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogTrace), middlewares...))
	r.GET("/api/logs/stats", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogsStats), middlewares...))
	r.GET("/api/logs/histogram", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogsHistogram), middlewares...))
	r.GET("/api/logs/histogram/tokens", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogsTokenHistogram), middlewares...))
	r.GET("/api/logs/histogram/cost", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogsCostHistogram), middlewares...))
	r.GET("/api/logs/histogram/models", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogsModelHistogram), middlewares...))
	r.GET("/api/logs/histogram/latency", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogsLatencyHistogram), middlewares...))
	r.GET("/api/logs/histogram/cost/by-provider", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogsProviderCostHistogram), middlewares...))
	r.GET("/api/logs/histogram/tokens/by-provider", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogsProviderTokenHistogram), middlewares...))
	r.GET("/api/logs/histogram/latency/by-provider", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogsProviderLatencyHistogram), middlewares...))
	r.GET("/api/logs/histogram/throughput", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogsThroughputHistogram), middlewares...))
	r.GET("/api/logs/histogram/throughput/by-provider", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogsProviderThroughputHistogram), middlewares...))
	r.GET("/api/logs/histogram/cost/by-dimension", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogsDimensionCostHistogram), middlewares...))
	r.GET("/api/logs/histogram/tokens/by-dimension", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogsDimensionTokenHistogram), middlewares...))
	r.GET("/api/logs/histogram/latency/by-dimension", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getLogsDimensionLatencyHistogram), middlewares...))
	r.GET("/api/logs/dropped", lib.ChainMiddlewares(h.getDroppedRequests, middlewares...))
	r.GET("/api/logs/filterdata", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getAvailableFilterData), middlewares...))
	r.GET("/api/logs/rankings", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getModelRankings), middlewares...))
	r.GET("/api/logs/rankings/by-dimension", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getDimensionRankings), middlewares...))
	// Consolidated, public-facing dashboard payload (all of the above in one call)
	r.GET("/api/logs/dashboard", lib.ChainMiddlewares(h.withHiddenRequestTypes(h.getDashboard), middlewares...))
	r.DELETE("/api/logs", lib.ChainMiddlewares(h.deleteLogs, middlewares...))
	r.POST("/api/logs/recalculate-cost", lib.ChainMiddlewares(h.recalculateLogCosts, configRoutes...))
	r.GET("/api/logs/recalculate-cost/status", lib.ChainMiddlewares(h.getRecalculateCostStatus, configRoutes...))
	r.POST("/api/logs/recalculate-cost/cancel", lib.ChainMiddlewares(h.cancelRecalculateCost, configRoutes...))

	// MCP Tool Log retrieval with filtering, search, and pagination
	r.GET("/api/mcp-logs", lib.ChainMiddlewares(h.getMCPLogs, middlewares...))
	r.GET("/api/mcp-logs/stats", lib.ChainMiddlewares(h.getMCPLogsStats, middlewares...))
	r.GET("/api/mcp-logs/filterdata", lib.ChainMiddlewares(h.getMCPLogsFilterData, middlewares...))
	r.GET("/api/mcp-logs/histogram", lib.ChainMiddlewares(h.getMCPHistogram, middlewares...))
	r.GET("/api/mcp-logs/histogram/cost", lib.ChainMiddlewares(h.getMCPCostHistogram, middlewares...))
	r.GET("/api/mcp-logs/histogram/latency", lib.ChainMiddlewares(h.getMCPLatencyHistogram, middlewares...))
	r.GET("/api/mcp-logs/histogram/top-tools", lib.ChainMiddlewares(h.getMCPTopTools, middlewares...))
	r.GET("/api/mcp-logs/{id}", lib.ChainMiddlewares(h.getMCPLogByID, middlewares...))
	r.DELETE("/api/mcp-logs", lib.ChainMiddlewares(h.deleteMCPLogs, middlewares...))
}

// listUserAgentMappings returns configured client identification mappings.
func (h *LoggingHandler) listUserAgentMappings(ctx *fasthttp.RequestCtx) {
	mappings, err := h.logManager.ListUserAgentMappings(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to list user agent mappings: %v", err))
		return
	}
	SendJSON(ctx, map[string]any{"mappings": mappings})
}

// AppIcon is a custom app logo, without the mapping pattern that produced the label.
type AppIcon struct {
	App      string `json:"app"`
	Logo     []byte `json:"logo"`
	LogoMime string `json:"logo_mime"`
}

// listAppIcons returns the uploaded logo for each custom app label, first mapping wins.
func (h *LoggingHandler) listAppIcons(ctx *fasthttp.RequestCtx) {
	mappings, err := h.logManager.ListUserAgentMappings(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to list app icons: %v", err))
		return
	}
	SendJSON(ctx, map[string]any{"icons": appIconsFromMappings(mappings)})
}

func appIconsFromMappings(mappings []logstore.UserAgentMapping) []AppIcon {
	icons := make([]AppIcon, 0, len(mappings))
	seen := make(map[string]struct{}, len(mappings))
	for _, m := range mappings {
		if m.App == "" || len(m.Logo) == 0 || m.LogoMime == nil || *m.LogoMime == "" {
			continue
		}
		if _, ok := seen[m.App]; ok {
			continue
		}
		seen[m.App] = struct{}{}
		icons = append(icons, AppIcon{App: m.App, Logo: m.Logo, LogoMime: *m.LogoMime})
	}
	return icons
}

// createUserAgentMapping validates and creates a client identification mapping.
func (h *LoggingHandler) createUserAgentMapping(ctx *fasthttp.RequestCtx) {
	var mapping logstore.UserAgentMapping
	if err := sonic.Unmarshal(ctx.PostBody(), &mapping); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid request format: %v", err))
		return
	}
	created, err := h.logManager.CreateUserAgentMapping(ctx, &mapping)
	if err != nil {
		if errors.Is(err, logging.ErrInvalidUserAgentMapping) {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("failed to create user agent mapping: %v", err))
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to create user agent mapping: %v", err))
		return
	}
	h.reloadUserAgentMappings(ctx)
	if created != nil {
		lib.RecordAuditChange(ctx, "user_agent_mapping.created", "user_agent_mapping", created.ID, created.App, nil, auditUserAgentMapping(created))
	}
	SendJSON(ctx, created)
}

// updateUserAgentMapping updates an identified client mapping after request validation.
func (h *LoggingHandler) updateUserAgentMapping(ctx *fasthttp.RequestCtx) {
	id, ok := ctx.UserValue("id").(string)
	if !ok || strings.TrimSpace(id) == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "id is required")
		return
	}
	var mapping logstore.UserAgentMapping
	if err := sonic.Unmarshal(ctx.PostBody(), &mapping); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid request format: %v", err))
		return
	}
	before := h.findUserAgentMapping(ctx, id)
	updated, err := h.logManager.UpdateUserAgentMapping(ctx, id, &mapping)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "user agent mapping not found")
			return
		}
		if errors.Is(err, logging.ErrInvalidUserAgentMapping) {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("failed to update user agent mapping: %v", err))
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to update user agent mapping: %v", err))
		return
	}
	h.reloadUserAgentMappings(ctx)
	if updated != nil {
		lib.RecordAuditChange(ctx, "user_agent_mapping.updated", "user_agent_mapping", id, updated.App, auditUserAgentMapping(before), auditUserAgentMapping(updated))
	}
	SendJSON(ctx, updated)
}

// deleteUserAgentMapping deletes an identified client mapping and reports missing records.
func (h *LoggingHandler) deleteUserAgentMapping(ctx *fasthttp.RequestCtx) {
	id, ok := ctx.UserValue("id").(string)
	if !ok || strings.TrimSpace(id) == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "id is required")
		return
	}
	before := h.findUserAgentMapping(ctx, id)
	if err := h.logManager.DeleteUserAgentMapping(ctx, id); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "user agent mapping not found")
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to delete user agent mapping: %v", err))
		return
	}
	h.reloadUserAgentMappings(ctx)
	targetName := id
	if before != nil && before.App != "" {
		targetName = before.App
	}
	lib.RecordAuditChange(ctx, "user_agent_mapping.deleted", "user_agent_mapping", id, targetName, auditUserAgentMapping(before), nil)
	SendJSON(ctx, map[string]any{"success": true})
}

// findUserAgentMapping returns the mapping with the given id for an audit before-snapshot, or nil.
func (h *LoggingHandler) findUserAgentMapping(ctx context.Context, id string) *logstore.UserAgentMapping {
	mappings, err := h.logManager.ListUserAgentMappings(ctx)
	if err != nil {
		return nil
	}
	for i := range mappings {
		if mappings[i].ID == id {
			return &mappings[i]
		}
	}
	return nil
}

// auditUserAgentMapping snapshots a mapping without its logo bytes.
func auditUserAgentMapping(m *logstore.UserAgentMapping) any {
	if m == nil {
		return nil
	}
	return lib.AuditSnapshot(m, "logo")
}

// getLogSessionByID handles GET /api/logs/sessions/{session_id} - Get logs in a single session.
func (h *LoggingHandler) getLogSessionByID(ctx *fasthttp.RequestCtx) {
	rawSessionID, ok := ctx.UserValue("session_id").(string)
	if !ok || strings.TrimSpace(rawSessionID) == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "session_id is required")
		return
	}

	pagination := &logstore.PaginationOptions{
		Limit:  sessionLogPageLimit,
		Offset: 0,
		SortBy: "timestamp",
		Order:  "asc",
	}
	if limit := string(ctx.QueryArgs().Peek("limit")); limit != "" {
		i, err := strconv.Atoi(limit)
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "invalid limit")
			return
		}
		if i <= 0 {
			SendError(ctx, fasthttp.StatusBadRequest, "limit must be greater than 0")
			return
		}
		if i > sessionLogPageLimit {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("limit cannot exceed %d", sessionLogPageLimit))
			return
		}
		pagination.Limit = i
	}
	if offset := string(ctx.QueryArgs().Peek("offset")); offset != "" {
		i, err := strconv.Atoi(offset)
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "invalid offset")
			return
		}
		if i < 0 {
			SendError(ctx, fasthttp.StatusBadRequest, "offset cannot be negative")
			return
		}
		pagination.Offset = i
	}
	if order := string(ctx.QueryArgs().Peek("order")); order != "" {
		if order != "asc" && order != "desc" {
			SendError(ctx, fasthttp.StatusBadRequest, "order must be 'asc' or 'desc'")
			return
		}
		pagination.Order = order
	}

	result, err := h.logManager.GetSessionLogs(ctx, rawSessionID, pagination)
	if err != nil {
		logger.Error("failed to fetch session logs: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Session fetch failed: %v", err))
		return
	}

	selectedKeyIDs := make(map[string]struct{})
	virtualKeyIDs := make(map[string]struct{})
	for _, log := range result.Logs {
		if log.SelectedKeyID != "" {
			selectedKeyIDs[log.SelectedKeyID] = struct{}{}
		}
		if log.VirtualKeyID != nil && *log.VirtualKeyID != "" {
			virtualKeyIDs[*log.VirtualKeyID] = struct{}{}
		}
	}

	toSlice := func(m map[string]struct{}) []string {
		if len(m) == 0 {
			return nil
		}
		out := make([]string, 0, len(m))
		for id := range m {
			out = append(out, id)
		}
		return out
	}

	// The GetAllRedacted* lookups read every row for an empty id list, so a page
	// that names no key of a kind skips that lookup: it has no name to resolve.
	var redactedKeys []schemas.Key
	if len(selectedKeyIDs) > 0 {
		redactedKeys = h.redactedKeysResolver.GetAllRedactedKeys(ctx, toSlice(selectedKeyIDs))
	}
	var redactedVirtualKeys []tables.TableVirtualKey
	if len(virtualKeyIDs) > 0 {
		redactedVirtualKeys = h.redactedKeysResolver.GetAllRedactedVirtualKeys(ctx, toSlice(virtualKeyIDs))
	}

	for i, log := range result.Logs {
		if log.SelectedKeyID != "" && log.SelectedKeyName != "" {
			result.Logs[i].SelectedKey = findRedactedKey(redactedKeys, &log)
		}
		if log.VirtualKeyID != nil && log.VirtualKeyName != nil && *log.VirtualKeyID != "" && *log.VirtualKeyName != "" {
			result.Logs[i].VirtualKey = findRedactedVirtualKey(redactedVirtualKeys, *log.VirtualKeyID, *log.VirtualKeyName)
		}
		readRuleRowAsRouter(h.liveStore(), &result.Logs[i])
	}

	SendJSON(ctx, result)
}

// getLogSessionSummaryByID handles GET /api/logs/sessions/{session_id}/summary - Get aggregate totals for a single session.
func (h *LoggingHandler) getLogSessionSummaryByID(ctx *fasthttp.RequestCtx) {
	rawSessionID, ok := ctx.UserValue("session_id").(string)
	if !ok || strings.TrimSpace(rawSessionID) == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "session_id is required")
		return
	}

	result, err := h.logManager.GetSessionSummary(ctx, rawSessionID)
	if err != nil {
		logger.Error("failed to fetch session summary: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Session summary fetch failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// getLogs handles GET /api/logs - Get logs with filtering, search, and pagination via query parameters
func (h *LoggingHandler) getLogs(ctx *fasthttp.RequestCtx) {
	// Parse query parameters into filters
	filters := &logstore.SearchFilters{}
	pagination := &logstore.PaginationOptions{}

	// Extract filters from query parameters
	if providers := string(ctx.QueryArgs().Peek("providers")); providers != "" {
		filters.Providers = parseCommaSeparated(providers)
	}
	if models := string(ctx.QueryArgs().Peek("models")); models != "" {
		filters.Models = parseCommaSeparated(models)
	}
	if aliases := string(ctx.QueryArgs().Peek("aliases")); aliases != "" {
		filters.Aliases = parseCommaSeparated(aliases)
	}
	if statuses := string(ctx.QueryArgs().Peek("status")); statuses != "" {
		filters.Status = parseCommaSeparated(statuses)
	}
	if objects := string(ctx.QueryArgs().Peek("objects")); objects != "" {
		filters.Objects = parseCommaSeparated(objects)
	}
	if parentRequestID := parseParentRequestIDFilter(ctx); parentRequestID != "" {
		filters.ParentRequestID = parentRequestID
	}
	if selectedKeyIDs := string(ctx.QueryArgs().Peek("selected_key_ids")); selectedKeyIDs != "" {
		filters.SelectedKeyIDs = parseCommaSeparated(selectedKeyIDs)
	}
	if virtualKeyIDs := string(ctx.QueryArgs().Peek("virtual_key_ids")); virtualKeyIDs != "" {
		filters.VirtualKeyIDs = parseCommaSeparated(virtualKeyIDs)
	}
	if teamIDs := string(ctx.QueryArgs().Peek("team_ids")); teamIDs != "" {
		filters.TeamIDs = parseCommaSeparated(teamIDs)
	}
	if customerIDs := string(ctx.QueryArgs().Peek("customer_ids")); customerIDs != "" {
		filters.CustomerIDs = parseCommaSeparated(customerIDs)
	}
	if userIDs := string(ctx.QueryArgs().Peek("user_ids")); userIDs != "" {
		filters.UserIDs = parseCommaSeparated(userIDs)
	}
	if businessUnitIDs := string(ctx.QueryArgs().Peek("business_unit_ids")); businessUnitIDs != "" {
		filters.BusinessUnitIDs = parseCommaSeparated(businessUnitIDs)
	}
	entityIDs, ok := parseEntityFilterOrReject(ctx)
	if !ok {
		return
	}
	filters.EntityIDs = entityIDs
	if projectIDs := string(ctx.QueryArgs().Peek("project_ids")); projectIDs != "" {
		filters.ProjectIDs = parseCommaSeparated(projectIDs)
	}
	if !parseTopicIDsFilter(ctx, filters) {
		return
	}
	if routingEngines := string(ctx.QueryArgs().Peek("routing_engine_used")); routingEngines != "" {
		filters.RoutingEngineUsed = parseCommaSeparated(routingEngines)
	}
	if stopReasons := string(ctx.QueryArgs().Peek("stop_reasons")); stopReasons != "" {
		filters.StopReasons = parseCommaSeparated(stopReasons)
	}
	parseToolCallNamesFilter(ctx, filters)
	if userAgents := string(ctx.QueryArgs().Peek("user_agents")); userAgents != "" {
		filters.UserAgents = parseStringArrayParam(userAgents)
	}
	if apps := string(ctx.QueryArgs().Peek("apps")); apps != "" {
		filters.Apps = parseStringArrayParam(apps)
	}
	parseAgentNamesFilter(ctx, filters)
	if sessionID := strings.TrimSpace(string(ctx.QueryArgs().Peek("session_id"))); sessionID != "" {
		filters.SessionID = sessionID
	}
	parseAgentCorrelationIDFilter(ctx, filters)
	parseComplexityFilters(ctx, filters)
	if startTime := string(ctx.QueryArgs().Peek("start_time")); startTime != "" {
		if t, err := time.Parse(time.RFC3339Nano, startTime); err == nil {
			filters.StartTime = &t
		}
	}
	if endTime := string(ctx.QueryArgs().Peek("end_time")); endTime != "" {
		if t, err := time.Parse(time.RFC3339Nano, endTime); err == nil {
			filters.EndTime = &t
		}
	}
	if period := string(ctx.QueryArgs().Peek("period")); period != "" {
		if start, end := ResolvePeriod(period, string(ctx.QueryArgs().Peek("timezone"))); start != nil {
			filters.StartTime = start
			filters.EndTime = end
		}
	}
	if minLatency := string(ctx.QueryArgs().Peek("min_latency")); minLatency != "" {
		if f, err := strconv.ParseFloat(minLatency, 64); err == nil {
			filters.MinLatency = &f
		}
	}
	if maxLatency := string(ctx.QueryArgs().Peek("max_latency")); maxLatency != "" {
		if val, err := strconv.ParseFloat(maxLatency, 64); err == nil {
			filters.MaxLatency = &val
		}
	}
	if minTokens := string(ctx.QueryArgs().Peek("min_tokens")); minTokens != "" {
		if val, err := strconv.Atoi(minTokens); err == nil {
			filters.MinTokens = &val
		}
	}
	if maxTokens := string(ctx.QueryArgs().Peek("max_tokens")); maxTokens != "" {
		if val, err := strconv.Atoi(maxTokens); err == nil {
			filters.MaxTokens = &val
		}
	}
	if cost := string(ctx.QueryArgs().Peek("min_cost")); cost != "" {
		if val, err := strconv.ParseFloat(cost, 64); err == nil {
			filters.MinCost = &val
		}
	}
	if maxCost := string(ctx.QueryArgs().Peek("max_cost")); maxCost != "" {
		if val, err := strconv.ParseFloat(maxCost, 64); err == nil {
			filters.MaxCost = &val
		}
	}
	if missingCost := string(ctx.QueryArgs().Peek("missing_cost_only")); missingCost != "" {
		if val, err := strconv.ParseBool(missingCost); err == nil {
			filters.MissingCostOnly = val
		}
	}
	if classifierOnly := string(ctx.QueryArgs().Peek("safeguard_classifier_only")); classifierOnly != "" {
		if val, err := strconv.ParseBool(classifierOnly); err == nil {
			filters.SafeguardClassifierOnly = val
		}
	}
	if cacheHitTypes := string(ctx.QueryArgs().Peek("cache_hit_types")); cacheHitTypes != "" {
		filters.CacheHitTypes = parseCommaSeparated(cacheHitTypes)
	}
	parseGuardrailFilters(ctx, filters)
	if contentSearch := string(ctx.QueryArgs().Peek("content_search")); contentSearch != "" {
		filters.ContentSearch = contentSearch
	}
	if requestID := string(ctx.QueryArgs().Peek("request_id")); requestID != "" {
		filters.RequestID = requestID
	}
	if rootsOnly := string(ctx.QueryArgs().Peek("roots_only")); rootsOnly != "" {
		if val, err := strconv.ParseBool(rootsOnly); err == nil {
			filters.RootsOnly = val
		}
	}
	if groupSessions := string(ctx.QueryArgs().Peek("group_sessions")); groupSessions != "" {
		if val, err := strconv.ParseBool(groupSessions); err == nil {
			filters.GroupSessions = val
		}
	}
	parseMetadataFilters(ctx, filters)
	h.withRouterRules(filters)

	// Extract pagination parameters
	pagination.Limit = 50 // Default limit
	if limit := string(ctx.QueryArgs().Peek("limit")); limit != "" {
		if i, err := strconv.Atoi(limit); err == nil {
			if i <= 0 {
				SendError(ctx, fasthttp.StatusBadRequest, "limit must be greater than 0")
				return
			}
			if i > 1000 {
				SendError(ctx, fasthttp.StatusBadRequest, "limit cannot exceed 1000")
				return
			}
			pagination.Limit = i
		}
	}

	pagination.Offset = 0 // Default offset
	if offset := string(ctx.QueryArgs().Peek("offset")); offset != "" {
		if i, err := strconv.Atoi(offset); err == nil {
			if i < 0 {
				SendError(ctx, fasthttp.StatusBadRequest, "offset cannot be negative")
				return
			}
			pagination.Offset = i
		}
	}

	// Sort parameters
	pagination.SortBy = "timestamp" // Default sort field
	if sortBy := string(ctx.QueryArgs().Peek("sort_by")); sortBy != "" {
		if sortBy == "timestamp" || sortBy == "latency" || sortBy == "tokens" || sortBy == "cost" {
			pagination.SortBy = sortBy
		}
	}

	pagination.Order = "desc" // Default sort order
	if order := string(ctx.QueryArgs().Peek("order")); order != "" {
		if order == "asc" || order == "desc" {
			pagination.Order = order
		}
	}

	result, err := h.logManager.Search(ctx, filters, pagination)
	if err != nil {
		logger.Error("failed to search logs: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Search failed: %v", err))
		return
	}

	selectedKeyIDs := make(map[string]struct{})
	virtualKeyIDs := make(map[string]struct{})
	for _, log := range result.Logs {
		if log.SelectedKeyID != "" {
			selectedKeyIDs[log.SelectedKeyID] = struct{}{}
		}
		if log.VirtualKeyID != nil && *log.VirtualKeyID != "" {
			virtualKeyIDs[*log.VirtualKeyID] = struct{}{}
		}
	}

	toSlice := func(m map[string]struct{}) []string {
		if len(m) == 0 {
			return nil
		}
		out := make([]string, 0, len(m))
		for id := range m {
			out = append(out, id)
		}
		return out
	}

	// The GetAllRedacted* lookups read every row for an empty id list, so a page
	// that names no key of a kind skips that lookup: it has no name to resolve.
	var redactedKeys []schemas.Key
	if len(selectedKeyIDs) > 0 {
		redactedKeys = h.redactedKeysResolver.GetAllRedactedKeys(ctx, toSlice(selectedKeyIDs))
	}
	var redactedVirtualKeys []tables.TableVirtualKey
	if len(virtualKeyIDs) > 0 {
		redactedVirtualKeys = h.redactedKeysResolver.GetAllRedactedVirtualKeys(ctx, toSlice(virtualKeyIDs))
	}

	// Add selected key and virtual key to the result
	for i, log := range result.Logs {
		if log.SelectedKeyID != "" && log.SelectedKeyName != "" {
			result.Logs[i].SelectedKey = findRedactedKey(redactedKeys, &log)
		}
		if log.VirtualKeyID != nil && log.VirtualKeyName != nil && *log.VirtualKeyID != "" && *log.VirtualKeyName != "" {
			result.Logs[i].VirtualKey = findRedactedVirtualKey(redactedVirtualKeys, *log.VirtualKeyID, *log.VirtualKeyName)
		}
		readRuleRowAsRouter(h.liveStore(), &result.Logs[i])
	}

	SendJSON(ctx, result)
}

// logSearchTimeout bounds one semantic search: its embedding requests and
// vector searches.
const logSearchTimeout = time.Minute

// searchLogs finds logged conversations by meaning. Each query parameter is one
// phrasing; a log scores by its best match across them. The other parameters
// are the log filters the stats and histogram routes take, plus limit. Matches
// are reloaded through the log store, so the caller's access scope applies.
func (h *LoggingHandler) searchLogs(ctx *fasthttp.RequestCtx) {
	// The request is checked whole before availability and before any search,
	// so a bad one is a 400 whether or not Warp is on, and never pays for an
	// embedding.
	filters, ok := parseLogSearchFilters(ctx)
	if !ok {
		return
	}
	// Counted as sent, before de-duplication, as the spec's maxItems is: a
	// repeated phrasing still counts, and an oversized request is never copied.
	raw := ctx.QueryArgs().PeekMulti("query")
	if len(raw) > warp.MaxSemanticQueries {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("%d queries given; at most %d are accepted", len(raw), warp.MaxSemanticQueries))
		return
	}
	queries := make([]string, 0, len(raw))
	for _, value := range raw {
		queries = append(queries, string(value))
	}
	if err := warp.ValidateLogSearch(queries, filters); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	limit := 0
	if raw := string(ctx.QueryArgs().Peek("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > warp.MaxLogRows {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("limit must be between 1 and %d", warp.MaxLogRows))
			return
		}
		limit = parsed
	}
	if h.logSearch == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, logSearchUnavailableMsg)
		return
	}
	searchCtx, cancel := RequestWorkContext(ctx, logSearchTimeout)
	defer cancel()
	result, err := h.logSearch.SearchLogs(searchCtx, queries, filters, limit)
	switch {
	case errors.Is(err, warp.ErrInvalidSearchQuery):
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
	case errors.Is(err, warp.ErrUnavailable), errors.Is(err, warp.ErrNoVectorStore):
		SendError(ctx, fasthttp.StatusServiceUnavailable, logSearchUnavailableMsg)
	case err != nil:
		// The cause can name embedding providers and vector store hosts, so it is
		// logged here and the caller gets a fixed message.
		logger.Warn("semantic log search failed: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "semantic log search failed")
	default:
		SendJSON(ctx, result)
	}
}

const logSearchUnavailableMsg = "semantic log search needs Warp enabled, with an embedding model and its log index set up"

// logSearchStrictParams are the values parseHistogramFilters drops when they do
// not parse. Dropped, a bound silently widens a search, so the search route
// refuses them instead.
var logSearchStrictParams = []struct {
	name  string
	parse func(string) error
}{
	{"start_time", func(v string) error { _, err := time.Parse(time.RFC3339Nano, v); return err }},
	{"end_time", func(v string) error { _, err := time.Parse(time.RFC3339Nano, v); return err }},
	{"min_latency", parseLogSearchBound},
	{"max_latency", parseLogSearchBound},
	{"min_cost", parseLogSearchBound},
	{"max_cost", parseLogSearchBound},
	{"min_tokens", func(v string) error { _, err := strconv.Atoi(v); return err }},
	{"max_tokens", func(v string) error { _, err := strconv.Atoi(v); return err }},
	{"missing_cost_only", func(v string) error { _, err := strconv.ParseBool(v); return err }},
	{"safeguard_classifier_only", func(v string) error { _, err := strconv.ParseBool(v); return err }},
	// ResolvePeriod returns a nil start only for a period it does not recognise; an
	// unknown timezone falls back to UTC instead, so it is not checked here.
	{"period", func(v string) error {
		if start, _ := ResolvePeriod(v, ""); start == nil {
			return errors.New("unrecognised period")
		}
		return nil
	}},
}

// parseLogSearchBound accepts a latency or cost bound: any number, including
// +Inf and -Inf, but not NaN, which ParseFloat accepts and which no row
// compares against, so it would turn the bound into a filter matching nothing.
func parseLogSearchBound(v string) error {
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return err
	}
	if math.IsNaN(f) {
		return errors.New("not a number")
	}
	return nil
}

// logSearchParams are the query parameters the search route reads: its own
// (query, limit), every key parseHistogramFilters reads, and the flags
// parseLogSearchFilters reads to refuse. metadata_<key> filters are matched by
// prefix. Anything else is refused: a filter the route does not read would be
// silently dropped and widen the search, the failure the strict parsing above
// exists to prevent.
var logSearchParams = map[string]bool{
	"query": true, "limit": true,
	"providers": true, "models": true, "aliases": true, "status": true, "objects": true,
	"selected_key_ids": true, "virtual_key_ids": true, "model_router_ids": true, "team_ids": true,
	"customer_ids": true, "user_ids": true, "business_unit_ids": true, "project_ids": true, entityFilterParam: true,
	"topic_ids": true, "routing_engine_used": true, "stop_reasons": true, "user_agents": true,
	"apps": true, "session_id": true, "start_time": true, "end_time": true, "period": true,
	"timezone": true, "min_latency": true, "max_latency": true, "min_tokens": true,
	"max_tokens": true, "min_cost": true, "max_cost": true, "missing_cost_only": true, "safeguard_classifier_only": true,
	"cache_hit_types": true, "content_search": true, "request_id": true,
	"roots_only": true, "group_sessions": true, "fallback_hops_only": true,
}

// logSearchListParams are the list filters parseHistogramFilters reads, each with
// its parser. A value that parses to no entries (",", "[]") would leave the
// filter unset and so lift the restriction, so the search refuses it.
var logSearchListParams = map[string]func(string) []string{
	"providers": parseCommaSeparated, "models": parseCommaSeparated, "aliases": parseCommaSeparated,
	"status": parseCommaSeparated, "objects": parseCommaSeparated, "selected_key_ids": parseCommaSeparated,
	"virtual_key_ids": parseCommaSeparated, "model_router_ids": parseCommaSeparated, "team_ids": parseCommaSeparated,
	"customer_ids": parseCommaSeparated, "user_ids": parseCommaSeparated, "business_unit_ids": parseCommaSeparated,
	"project_ids": parseCommaSeparated, "routing_engine_used": parseCommaSeparated, "stop_reasons": parseCommaSeparated,
	"cache_hit_types": parseCommaSeparated, "user_agents": parseStringArrayParam, "apps": parseStringArrayParam,
}

// parseLogSearchFilters reads the search route's filters: the histogram set,
// with its malformed bounds refused rather than dropped, plus roots_only,
// group_sessions and fallback_hops_only, which that parser does not read. They are read so the search
// can refuse them; ignored, they would widen the result. On a refusal it has
// already written the 400 and returns false.
func parseLogSearchFilters(ctx *fasthttp.RequestCtx) (*logstore.SearchFilters, bool) {
	// Every parameter but query (one phrasing each) and metadata_<key> (any of
	// its values) is read once, by Peek, so a repeat is refused rather than
	// silently ignored. A metadata parameter that names no key or no value is
	// refused too: dropped by the parser, it would lift the filter it asked for.
	seen := make(map[string]bool)
	for name, value := range ctx.QueryArgs().All() {
		key := string(name)
		if metadataKey, isMetadata := strings.CutPrefix(key, "metadata_"); isMetadata {
			if metadataKey == "" || len(parseMetadataFilterValues(string(value))) == 0 {
				SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("%s must name a metadata key and at least one value", key))
				return nil, false
			}
			continue
		}
		if !logSearchParams[key] {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("%s is not a filter semantic log search can apply", key))
			return nil, false
		}
		if key != "query" && key != entityFilterParam && seen[key] {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("%s is given more than once; send it once, with every value in it", key))
			return nil, false
		}
		seen[key] = true
	}
	for _, param := range logSearchStrictParams {
		if raw := string(ctx.QueryArgs().Peek(param.name)); raw != "" {
			if err := param.parse(raw); err != nil {
				SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid %s: %q", param.name, raw))
				return nil, false
			}
		}
	}
	for name, parse := range logSearchListParams {
		if raw := string(ctx.QueryArgs().Peek(name)); raw != "" && len(parse(raw)) == 0 {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("%s must name at least one value", name))
			return nil, false
		}
	}
	filters := parseHistogramFilters(ctx)
	if filters == nil {
		return nil, false
	}
	for _, flag := range []struct {
		name string
		dst  *bool
	}{{"roots_only", &filters.RootsOnly}, {"group_sessions", &filters.GroupSessions}, {"fallback_hops_only", &filters.FallbackHopsOnly}} {
		if raw := string(ctx.QueryArgs().Peek(flag.name)); raw != "" {
			val, err := strconv.ParseBool(raw)
			if err != nil {
				SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid %s: %q", flag.name, raw))
				return nil, false
			}
			*flag.dst = val
		}
	}
	return filters, true
}

// getLogTrace returns the causal chain behind one request: its retries, every
// fallback hop in order, and each hop's error, guardrail, cache and latency
// detail. The id can be the root request or any of its fallback hops. Reads go
// through the log manager, so the caller's access scope applies to every row.
func (h *LoggingHandler) getLogTrace(ctx *fasthttp.RequestCtx) {
	id, ok := ctx.UserValue("id").(string)
	if !ok || id == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "log id is required")
		return
	}
	trace, err := logstore.BuildRequestTrace(ctx, h.logManager, id)
	if errors.Is(err, logstore.ErrNotFound) {
		SendError(ctx, fasthttp.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to build request trace: %v", err))
		return
	}
	SendJSON(ctx, trace)
}

// getLogByID handles GET /api/logs/{id} - Get a single log entry by ID including raw_request and raw_response
func (h *LoggingHandler) getLogByID(ctx *fasthttp.RequestCtx) {
	id, ok := ctx.UserValue("id").(string)
	if !ok || id == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "log id is required")
		return
	}
	// The row's timestamp from the list response, so a ClickHouse store can prune the lookup instead of scanning logs.
	if raw := string(ctx.QueryArgs().Peek("timestamp")); raw != "" {
		ts, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "invalid timestamp: must be RFC 3339")
			return
		}
		ctx.SetUserValue(logstore.LogTimestampContextKey, ts)
	}

	log, err := h.logManager.GetLog(ctx, id)
	if err != nil {
		if errors.Is(err, logstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "log not found")
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get log: %v", err))
		return
	}

	if h.logRedactionMappingResolver != nil && log.RedactionMapping != "" {
		mapping, err := h.logRedactionMappingResolver.ResolveLogRedactionMapping(ctx, log)
		if err != nil {
			logger.Error("failed to resolve redaction mapping for log %s: %v", id, err)
		} else if mapping != nil && mapping.HasReplacements() {
			log.RevealRedactionMapping = mapping
		}
	}

	// Assemble virtual key and selected key objects (gorm:"-" fields not
	// populated by GetLog) so the detail view receives the same structure as the list endpoint.
	if log.SelectedKeyID != "" && log.SelectedKeyName != "" {
		redactedKeys := h.redactedKeysResolver.GetAllRedactedKeys(ctx, []string{log.SelectedKeyID})
		log.SelectedKey = findRedactedKey(redactedKeys, log)
	}
	if log.VirtualKeyID != nil && log.VirtualKeyName != nil && *log.VirtualKeyID != "" && *log.VirtualKeyName != "" {
		redactedVirtualKeys := h.redactedKeysResolver.GetAllRedactedVirtualKeys(ctx, []string{*log.VirtualKeyID})
		log.VirtualKey = findRedactedVirtualKey(redactedVirtualKeys, *log.VirtualKeyID, *log.VirtualKeyName)
	}
	readRuleRowAsRouter(h.liveStore(), log)

	SendJSON(ctx, log)
}

// getLogsStats handles GET /api/logs/stats - Get statistics for logs with filtering
func (h *LoggingHandler) getLogsStats(ctx *fasthttp.RequestCtx) {
	// Parse query parameters into filters (same as getLogs)
	filters := &logstore.SearchFilters{}

	// Extract filters from query parameters
	if providers := string(ctx.QueryArgs().Peek("providers")); providers != "" {
		filters.Providers = parseCommaSeparated(providers)
	}
	if models := string(ctx.QueryArgs().Peek("models")); models != "" {
		filters.Models = parseCommaSeparated(models)
	}
	if aliases := string(ctx.QueryArgs().Peek("aliases")); aliases != "" {
		filters.Aliases = parseCommaSeparated(aliases)
	}
	if statuses := string(ctx.QueryArgs().Peek("status")); statuses != "" {
		filters.Status = parseCommaSeparated(statuses)
	}
	if objects := string(ctx.QueryArgs().Peek("objects")); objects != "" {
		filters.Objects = parseCommaSeparated(objects)
	}
	if parentRequestID := parseParentRequestIDFilter(ctx); parentRequestID != "" {
		filters.ParentRequestID = parentRequestID
	}
	if selectedKeyIDs := string(ctx.QueryArgs().Peek("selected_key_ids")); selectedKeyIDs != "" {
		filters.SelectedKeyIDs = parseCommaSeparated(selectedKeyIDs)
	}
	if virtualKeyIDs := string(ctx.QueryArgs().Peek("virtual_key_ids")); virtualKeyIDs != "" {
		filters.VirtualKeyIDs = parseCommaSeparated(virtualKeyIDs)
	}
	if teamIDs := string(ctx.QueryArgs().Peek("team_ids")); teamIDs != "" {
		filters.TeamIDs = parseCommaSeparated(teamIDs)
	}
	if customerIDs := string(ctx.QueryArgs().Peek("customer_ids")); customerIDs != "" {
		filters.CustomerIDs = parseCommaSeparated(customerIDs)
	}
	if userIDs := string(ctx.QueryArgs().Peek("user_ids")); userIDs != "" {
		filters.UserIDs = parseCommaSeparated(userIDs)
	}
	if businessUnitIDs := string(ctx.QueryArgs().Peek("business_unit_ids")); businessUnitIDs != "" {
		filters.BusinessUnitIDs = parseCommaSeparated(businessUnitIDs)
	}
	entityIDs, ok := parseEntityFilterOrReject(ctx)
	if !ok {
		return
	}
	filters.EntityIDs = entityIDs
	if projectIDs := string(ctx.QueryArgs().Peek("project_ids")); projectIDs != "" {
		filters.ProjectIDs = parseCommaSeparated(projectIDs)
	}
	if !parseTopicIDsFilter(ctx, filters) {
		return
	}
	if routingEngines := string(ctx.QueryArgs().Peek("routing_engine_used")); routingEngines != "" {
		filters.RoutingEngineUsed = parseCommaSeparated(routingEngines)
	}
	if stopReasons := string(ctx.QueryArgs().Peek("stop_reasons")); stopReasons != "" {
		filters.StopReasons = parseCommaSeparated(stopReasons)
	}
	parseToolCallNamesFilter(ctx, filters)
	if userAgents := string(ctx.QueryArgs().Peek("user_agents")); userAgents != "" {
		filters.UserAgents = parseStringArrayParam(userAgents)
	}
	if apps := string(ctx.QueryArgs().Peek("apps")); apps != "" {
		filters.Apps = parseStringArrayParam(apps)
	}
	parseAgentNamesFilter(ctx, filters)
	if sessionID := strings.TrimSpace(string(ctx.QueryArgs().Peek("session_id"))); sessionID != "" {
		filters.SessionID = sessionID
	}
	parseAgentCorrelationIDFilter(ctx, filters)
	parseComplexityFilters(ctx, filters)
	if startTime := string(ctx.QueryArgs().Peek("start_time")); startTime != "" {
		if t, err := time.Parse(time.RFC3339Nano, startTime); err == nil {
			filters.StartTime = &t
		}
	}
	if endTime := string(ctx.QueryArgs().Peek("end_time")); endTime != "" {
		if t, err := time.Parse(time.RFC3339Nano, endTime); err == nil {
			filters.EndTime = &t
		}
	}
	if period := string(ctx.QueryArgs().Peek("period")); period != "" {
		if start, end := ResolvePeriod(period, string(ctx.QueryArgs().Peek("timezone"))); start != nil {
			filters.StartTime = start
			filters.EndTime = end
		}
	}
	if minLatency := string(ctx.QueryArgs().Peek("min_latency")); minLatency != "" {
		if f, err := strconv.ParseFloat(minLatency, 64); err == nil {
			filters.MinLatency = &f
		}
	}
	if maxLatency := string(ctx.QueryArgs().Peek("max_latency")); maxLatency != "" {
		if val, err := strconv.ParseFloat(maxLatency, 64); err == nil {
			filters.MaxLatency = &val
		}
	}
	if minTokens := string(ctx.QueryArgs().Peek("min_tokens")); minTokens != "" {
		if val, err := strconv.Atoi(minTokens); err == nil {
			filters.MinTokens = &val
		}
	}
	if maxTokens := string(ctx.QueryArgs().Peek("max_tokens")); maxTokens != "" {
		if val, err := strconv.Atoi(maxTokens); err == nil {
			filters.MaxTokens = &val
		}
	}
	if cost := string(ctx.QueryArgs().Peek("min_cost")); cost != "" {
		if val, err := strconv.ParseFloat(cost, 64); err == nil {
			filters.MinCost = &val
		}
	}
	if maxCost := string(ctx.QueryArgs().Peek("max_cost")); maxCost != "" {
		if val, err := strconv.ParseFloat(maxCost, 64); err == nil {
			filters.MaxCost = &val
		}
	}
	if missingCost := string(ctx.QueryArgs().Peek("missing_cost_only")); missingCost != "" {
		if val, err := strconv.ParseBool(missingCost); err == nil {
			filters.MissingCostOnly = val
		}
	}
	if classifierOnly := string(ctx.QueryArgs().Peek("safeguard_classifier_only")); classifierOnly != "" {
		if val, err := strconv.ParseBool(classifierOnly); err == nil {
			filters.SafeguardClassifierOnly = val
		}
	}
	if cacheHitTypes := string(ctx.QueryArgs().Peek("cache_hit_types")); cacheHitTypes != "" {
		filters.CacheHitTypes = parseCommaSeparated(cacheHitTypes)
	}
	parseGuardrailFilters(ctx, filters)
	if contentSearch := string(ctx.QueryArgs().Peek("content_search")); contentSearch != "" {
		filters.ContentSearch = contentSearch
	}
	if requestID := string(ctx.QueryArgs().Peek("request_id")); requestID != "" {
		filters.RequestID = requestID
	}
	parseMetadataFilters(ctx, filters)
	h.withRouterRules(filters)

	stats, err := h.logManager.GetStats(ctx, filters)
	if err != nil {
		logger.Error("failed to get log stats: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Stats calculation failed: %v", err))
		return
	}
	if stats == nil {
		logger.Error("log stats returned no result")
		SendError(ctx, fasthttp.StatusInternalServerError, "Stats calculation returned no result")
		return
	}

	response := &LogStatsResponse{SearchStats: *stats}

	// compare_to_previous adds the same stats for the immediately preceding window
	// of equal length, so the UI can show change-vs-previous-period without having
	// to derive that window itself (period= is resolved server side above).
	if compare := string(ctx.QueryArgs().Peek("compare_to_previous")); compare != "" {
		// Not every filter has a preceding window to compare against; where it does
		// not, has_previous_period stays false and previous is omitted.
		if enabled, parseErr := strconv.ParseBool(compare); parseErr == nil && enabled && hasComparableWindow(filters) {
			previous, prevErr := h.logManager.GetStats(ctx, previousPeriodFilters(filters))
			switch {
			case prevErr != nil:
				// The current period is still useful on its own, so degrade to no
				// comparison rather than failing the whole request.
				logger.Warn("failed to get previous period log stats: %v", prevErr)
			case previous != nil:
				response.Previous = previous
				response.HasPreviousPeriod = true
			}
		}
	}

	SendJSON(ctx, response)
}

// LogStatsResponse is the GET /api/logs/stats payload. SearchStats is embedded so
// the current period's fields stay at the top level: callers that do not pass
// compare_to_previous see exactly the shape they saw before it existed.
type LogStatsResponse struct {
	logstore.SearchStats
	Previous          *logstore.SearchStats `json:"previous,omitempty"`
	HasPreviousPeriod bool                  `json:"has_previous_period"`
}

// hasComparableWindow reports whether a filter describes a window that actually
// has a distinct preceding window to compare against.
//
// Three cases do not. An unbounded (all-time) filter has nothing before it. A
// zero-length or reversed window has no positive duration to shift back by, so
// previousPeriodFilters would build a range that ends before it starts. And an
// explicit request_id is an exact primary-key lookup, for which the store drops
// the time-range clauses entirely so an ID is never hidden by the selected window
// (see the RequestID branch in framework/logstore/rdb.go) - shifting the window
// back would read the very same row and report it as its own previous period.
func hasComparableWindow(filters *logstore.SearchFilters) bool {
	if filters.RequestID != "" || filters.StartTime == nil || filters.EndTime == nil {
		return false
	}
	return filters.EndTime.After(*filters.StartTime)
}

// previousPeriodFilters shifts a bounded filter window back by its own duration,
// ending one nanosecond before the current window starts so the two periods are
// the same length and never overlap. This mirrors the trend windowing already used
// by the ranking queries in framework/logstore/rdb.go. Callers must check that both
// StartTime and EndTime are set.
func previousPeriodFilters(filters *logstore.SearchFilters) *logstore.SearchFilters {
	duration := filters.EndTime.Sub(*filters.StartTime)
	prevStart := filters.StartTime.Add(-duration)
	prevEnd := filters.StartTime.Add(-time.Nanosecond)

	prev := *filters
	prev.StartTime = &prevStart
	prev.EndTime = &prevEnd
	return &prev
}

// getLogsHistogram handles GET /api/logs/histogram - Get time-bucketed request counts
func (h *LoggingHandler) getLogsHistogram(ctx *fasthttp.RequestCtx) {
	filters := h.histogramFilters(ctx)
	if filters == nil {
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	result, err := h.logManager.GetHistogram(ctx, filters, bucketSizeSeconds)
	if err != nil {
		logger.Error("failed to get log histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Histogram calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// calculateBucketSize determines appropriate bucket size based on time range
func calculateBucketSize(start, end *time.Time) int64 {
	// Lives in logstore so Warp's tools, which are in the framework module and
	// cannot import this package, pick their buckets by exactly the same rule.
	// Two copies of a threshold table drift, and the symptom is two charts of the
	// same range disagreeing about their own resolution.
	return logstore.DefaultBucketSize(start, end)
}

// maxBucketSizeOverrideBuckets caps how many buckets an explicit bucket_size may produce over the window.
const maxBucketSizeOverrideBuckets = 5000

// parseBucketSizeOverride validates an explicit bucket_size (seconds); callers check the key is present.
// Sub-hour sizes must divide an hour and larger ones must be whole hours, so buckets read off the
// hourly matview never split an hour between two buckets.
func parseBucketSizeOverride(raw string, start, end *time.Time) (int64, error) {
	size, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || size < 60 || size > 31*24*3600 {
		return 0, fmt.Errorf("invalid bucket_size: %s. Expected seconds between 60 and 2678400", raw)
	}
	if (size < 3600 && 3600%size != 0) || (size >= 3600 && size%3600 != 0) {
		return 0, fmt.Errorf("invalid bucket_size: %d. Below an hour it must divide 3600; otherwise it must be a whole number of hours", size)
	}
	if start == nil || end == nil {
		return 0, fmt.Errorf("bucket_size requires start_time and end_time, or period")
	}
	if end.Before(*start) {
		return 0, fmt.Errorf("bucket_size requires end_time at or after start_time")
	}
	// Counted the way generateBucketTimestamps lays them out: from the aligned start through end.
	if buckets := (end.Unix()-(start.Unix()/size)*size)/size + 1; buckets > maxBucketSizeOverrideBuckets {
		return 0, fmt.Errorf("bucket_size %d gives %d buckets for this window; at most %d are allowed", size, buckets, maxBucketSizeOverrideBuckets)
	}
	return size, nil
}

func parseAgentNamesFilter(ctx *fasthttp.RequestCtx, filters *logstore.SearchFilters) {
	filters.AgentNames = parseCommaSeparated(string(ctx.QueryArgs().Peek("agent_names")))
}

func parseAgentCorrelationIDFilter(ctx *fasthttp.RequestCtx, filters *logstore.SearchFilters) {
	filters.AgentCorrelationID = strings.TrimSpace(string(ctx.QueryArgs().Peek("agent_correlation_id")))
}

// withRouterRules resolves a router filter for the log store and returns filters; see
// WithRouterRules.
func (h *LoggingHandler) withRouterRules(filters *logstore.SearchFilters) *logstore.SearchFilters {
	return WithRouterRules(h.liveStore(), filters)
}

// WithRouterRules resolves a router filter for the log store and returns filters, for any handler
// that filters logs by router. Logs written before model routers replaced routing rules (or by a
// node still on that release) name a routing rule and no router, and belong to the router
// routerOfLogged finds for the rule. So a router asked for also asks for the rules whose rows belong
// to it. A routing rule id a caller sends (an old routing_rule_ids link or body) is read as a
// router id, since routerOfLogged finds a router by either. An id no router takes (a router since
// deleted, or a rule no router was made from) is matched as a rule too. A router's own id is always
// among the rules, since a router made from a rule keeps its id; the log list reads the router
// column alone when none of the rules' rows falls in its window. A filter of blank ids only is
// kept as sent, so it matches no row rather than resolving to no filter. Resolving filters it
// already resolved gives the same filters.
func WithRouterRules(live *livestore.Store, filters *logstore.SearchFilters) *logstore.SearchFilters {
	if filters == nil || (len(filters.ModelRouterIDs) == 0 && len(filters.RoutingRuleIDs) == 0) || live == nil {
		return filters
	}
	routers := live.Collections.ModelRouters
	// Collected with repeats and made unique once at the end, so a long id list costs one pass,
	// not one scan of the list per id.
	asked := append(slices.Clone(filters.ModelRouterIDs), filters.RoutingRuleIDs...)
	if !slices.ContainsFunc(asked, func(id string) bool { return strings.TrimSpace(id) != "" }) {
		return filters
	}
	var rules []string
	for _, id := range slices.Clone(asked) {
		if r, ok := routerOfLogged(routers, id); ok {
			asked = append(asked, r.Router.ID)
			rules = append(rules, routingRulesLoggedAs(routers, r)...)
		} else {
			rules = append(rules, id)
		}
	}
	filters.ModelRouterIDs, filters.RoutingRuleIDs = uniqueTrimmed(asked), uniqueTrimmed(rules)
	return filters
}

// routerOfLogged returns the model router a log's router-or-rule id (logstore.ModelRouterOrRuleID)
// belongs to: the router with that id, else the router made from the routing rule with that id, the
// lowest id when the rule was split. ok is false when neither exists.
func routerOfLogged(routers *livestore.Collection[registry.ModelRouter], id string) (*registry.ModelRouter, bool) {
	if r, ok := routers.Get(id); ok {
		return r, true
	}
	return routers.GetBy(registry.ModelRouterByRoutingRule, id)
}

// routingRulesLoggedAs returns the routing rules whose logged rows belong to r by routerOfLogged:
// each rule in its meta that no other router takes first, and its own id, since a rule's rows go
// with the router that has the rule's id whether or not that router was made from it.
func routingRulesLoggedAs(routers *livestore.Collection[registry.ModelRouter], r *registry.ModelRouter) []string {
	candidates := append(slices.Clone(registry.ModelRouterRoutingRules(r)), r.Router.ID)
	var rules []string
	for _, rule := range candidates {
		if owner, ok := routerOfLogged(routers, rule); ok && owner.Router.ID == r.Router.ID {
			rules = append(rules, rule)
		}
	}
	return uniqueTrimmed(rules)
}

// parseComplexityFilters extracts the structured complexity and model routing
// filters shared by log search, aggregate, and histogram endpoints.
func parseComplexityFilters(ctx *fasthttp.RequestCtx, filters *logstore.SearchFilters) {
	if complexityTiers := string(ctx.QueryArgs().Peek("complexity_tiers")); complexityTiers != "" {
		filters.ComplexityTiers = parseCommaSeparated(complexityTiers)
	}
	if complexityMechanisms := string(ctx.QueryArgs().Peek("complexity_mechanisms")); complexityMechanisms != "" {
		filters.ComplexityMechanisms = parseCommaSeparated(complexityMechanisms)
	}
	if modelRouterIDs := string(ctx.QueryArgs().Peek("model_router_ids")); modelRouterIDs != "" {
		filters.ModelRouterIDs = parseCommaSeparated(modelRouterIDs)
	}
	// Deprecated: links from before model routers replaced routing rules (see withRouterRules).
	if routingRuleIDs := string(ctx.QueryArgs().Peek("routing_rule_ids")); routingRuleIDs != "" {
		filters.RoutingRuleIDs = parseCommaSeparated(routingRuleIDs)
	}
}

// parseToolCallNamesFilter reads the comma-separated tool_call_names query
// param into filters. Shared by every handler that honours log filters so the
// list, stats, histogram and ranking endpoints stay in sync.
func parseToolCallNamesFilter(ctx *fasthttp.RequestCtx, filters *logstore.SearchFilters) {
	if names := string(ctx.QueryArgs().Peek("tool_call_names")); names != "" {
		filters.ToolCallNames = parseCommaSeparated(names)
	}
}

// parseGuardrailFilters reads the comma-separated guardrail query params into
// filters: guardrail_outcomes ("blocked", "detected") and the guardrail match
// filters (guardrail_actions, guardrail_rule_ids, guardrail_profile_ids,
// guardrail_phases). Shared like parseToolCallNamesFilter so the guardrail
// incidents list and its counts agree.
func parseGuardrailFilters(ctx *fasthttp.RequestCtx, filters *logstore.SearchFilters) {
	for param, target := range map[string]*[]string{
		"guardrail_outcomes":    &filters.GuardrailOutcomes,
		"guardrail_actions":     &filters.GuardrailActions,
		"guardrail_rule_ids":    &filters.GuardrailRuleIDs,
		"guardrail_profile_ids": &filters.GuardrailProfileIDs,
		"guardrail_phases":      &filters.GuardrailPhases,
	} {
		if values := string(ctx.QueryArgs().Peek(param)); values != "" {
			*target = parseCommaSeparated(values)
		}
	}
}

// parseTopicIDsFilter reads the Warp topics a query narrows to. A topic_ids
// that names no id ("," or blanks) writes a 400 and returns false: read as
// absent it would widen the query to every topic.
func parseTopicIDsFilter(ctx *fasthttp.RequestCtx, filters *logstore.SearchFilters) bool {
	if !ctx.QueryArgs().Has("topic_ids") {
		return true
	}
	filters.TopicIDs = parseCommaSeparated(string(ctx.QueryArgs().Peek("topic_ids")))
	if len(filters.TopicIDs) == 0 {
		SendError(ctx, fasthttp.StatusBadRequest, "topic_ids must name at least one topic id")
		return false
	}
	return true
}

// histogramFilters parses the common filter parameters (parseHistogramFilters) and resolves the
// router filter in them (withRouterRules).
func (h *LoggingHandler) histogramFilters(ctx *fasthttp.RequestCtx) *logstore.SearchFilters {
	return h.withRouterRules(parseHistogramFilters(ctx))
}

// parseHistogramFilters extracts common filter parameters from query args. It
// returns nil after writing a 400 when a parameter is unusable.
func parseHistogramFilters(ctx *fasthttp.RequestCtx) *logstore.SearchFilters {
	filters := &logstore.SearchFilters{}

	if providers := string(ctx.QueryArgs().Peek("providers")); providers != "" {
		filters.Providers = parseCommaSeparated(providers)
	}
	if models := string(ctx.QueryArgs().Peek("models")); models != "" {
		filters.Models = parseCommaSeparated(models)
	}
	if aliases := string(ctx.QueryArgs().Peek("aliases")); aliases != "" {
		filters.Aliases = parseCommaSeparated(aliases)
	}
	if statuses := string(ctx.QueryArgs().Peek("status")); statuses != "" {
		filters.Status = parseCommaSeparated(statuses)
	}
	if objects := string(ctx.QueryArgs().Peek("objects")); objects != "" {
		filters.Objects = parseCommaSeparated(objects)
	}
	if parentRequestID := parseParentRequestIDFilter(ctx); parentRequestID != "" {
		filters.ParentRequestID = parentRequestID
	}
	if selectedKeyIDs := string(ctx.QueryArgs().Peek("selected_key_ids")); selectedKeyIDs != "" {
		filters.SelectedKeyIDs = parseCommaSeparated(selectedKeyIDs)
	}
	if virtualKeyIDs := string(ctx.QueryArgs().Peek("virtual_key_ids")); virtualKeyIDs != "" {
		filters.VirtualKeyIDs = parseCommaSeparated(virtualKeyIDs)
	}
	if teamIDs := string(ctx.QueryArgs().Peek("team_ids")); teamIDs != "" {
		filters.TeamIDs = parseCommaSeparated(teamIDs)
	}
	if customerIDs := string(ctx.QueryArgs().Peek("customer_ids")); customerIDs != "" {
		filters.CustomerIDs = parseCommaSeparated(customerIDs)
	}
	if userIDs := string(ctx.QueryArgs().Peek("user_ids")); userIDs != "" {
		filters.UserIDs = parseCommaSeparated(userIDs)
	}
	if businessUnitIDs := string(ctx.QueryArgs().Peek("business_unit_ids")); businessUnitIDs != "" {
		filters.BusinessUnitIDs = parseCommaSeparated(businessUnitIDs)
	}
	entityIDs, ok := parseEntityFilterOrReject(ctx)
	if !ok {
		return nil
	}
	filters.EntityIDs = entityIDs
	if projectIDs := string(ctx.QueryArgs().Peek("project_ids")); projectIDs != "" {
		filters.ProjectIDs = parseCommaSeparated(projectIDs)
	}
	if !parseTopicIDsFilter(ctx, filters) {
		return nil
	}
	if routingEngines := string(ctx.QueryArgs().Peek("routing_engine_used")); routingEngines != "" {
		filters.RoutingEngineUsed = parseCommaSeparated(routingEngines)
	}
	if stopReasons := string(ctx.QueryArgs().Peek("stop_reasons")); stopReasons != "" {
		filters.StopReasons = parseCommaSeparated(stopReasons)
	}
	parseToolCallNamesFilter(ctx, filters)
	if userAgents := string(ctx.QueryArgs().Peek("user_agents")); userAgents != "" {
		filters.UserAgents = parseStringArrayParam(userAgents)
	}
	if apps := string(ctx.QueryArgs().Peek("apps")); apps != "" {
		filters.Apps = parseStringArrayParam(apps)
	}
	parseAgentNamesFilter(ctx, filters)
	if sessionID := strings.TrimSpace(string(ctx.QueryArgs().Peek("session_id"))); sessionID != "" {
		filters.SessionID = sessionID
	}
	parseAgentCorrelationIDFilter(ctx, filters)
	parseComplexityFilters(ctx, filters)
	if startTime := string(ctx.QueryArgs().Peek("start_time")); startTime != "" {
		if t, err := time.Parse(time.RFC3339Nano, startTime); err == nil {
			filters.StartTime = &t
		}
	}
	if endTime := string(ctx.QueryArgs().Peek("end_time")); endTime != "" {
		if t, err := time.Parse(time.RFC3339Nano, endTime); err == nil {
			filters.EndTime = &t
		}
	}
	if period := string(ctx.QueryArgs().Peek("period")); period != "" {
		if start, end := ResolvePeriod(period, string(ctx.QueryArgs().Peek("timezone"))); start != nil {
			filters.StartTime = start
			filters.EndTime = end
		}
	}
	if minLatency := string(ctx.QueryArgs().Peek("min_latency")); minLatency != "" {
		if f, err := strconv.ParseFloat(minLatency, 64); err == nil {
			filters.MinLatency = &f
		}
	}
	if maxLatency := string(ctx.QueryArgs().Peek("max_latency")); maxLatency != "" {
		if val, err := strconv.ParseFloat(maxLatency, 64); err == nil {
			filters.MaxLatency = &val
		}
	}
	if minTokens := string(ctx.QueryArgs().Peek("min_tokens")); minTokens != "" {
		if val, err := strconv.Atoi(minTokens); err == nil {
			filters.MinTokens = &val
		}
	}
	if maxTokens := string(ctx.QueryArgs().Peek("max_tokens")); maxTokens != "" {
		if val, err := strconv.Atoi(maxTokens); err == nil {
			filters.MaxTokens = &val
		}
	}
	if cost := string(ctx.QueryArgs().Peek("min_cost")); cost != "" {
		if val, err := strconv.ParseFloat(cost, 64); err == nil {
			filters.MinCost = &val
		}
	}
	if maxCost := string(ctx.QueryArgs().Peek("max_cost")); maxCost != "" {
		if val, err := strconv.ParseFloat(maxCost, 64); err == nil {
			filters.MaxCost = &val
		}
	}
	if missingCost := string(ctx.QueryArgs().Peek("missing_cost_only")); missingCost != "" {
		if val, err := strconv.ParseBool(missingCost); err == nil {
			filters.MissingCostOnly = val
		}
	}
	if classifierOnly := string(ctx.QueryArgs().Peek("safeguard_classifier_only")); classifierOnly != "" {
		if val, err := strconv.ParseBool(classifierOnly); err == nil {
			filters.SafeguardClassifierOnly = val
		}
	}
	if cacheHitTypes := string(ctx.QueryArgs().Peek("cache_hit_types")); cacheHitTypes != "" {
		filters.CacheHitTypes = parseCommaSeparated(cacheHitTypes)
	}
	parseGuardrailFilters(ctx, filters)
	if contentSearch := string(ctx.QueryArgs().Peek("content_search")); contentSearch != "" {
		filters.ContentSearch = contentSearch
	}
	if requestID := string(ctx.QueryArgs().Peek("request_id")); requestID != "" {
		filters.RequestID = requestID
	}
	parseMetadataFilters(ctx, filters)

	return filters
}

// getLogsTokenHistogram handles GET /api/logs/histogram/tokens - Get time-bucketed token usage
func (h *LoggingHandler) getLogsTokenHistogram(ctx *fasthttp.RequestCtx) {
	filters := h.histogramFilters(ctx)
	if filters == nil {
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	result, err := h.logManager.GetTokenHistogram(ctx, filters, bucketSizeSeconds)
	if err != nil {
		logger.Error("failed to get token histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Token histogram calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// getLogsCostHistogram handles GET /api/logs/histogram/cost - Get time-bucketed cost data with model breakdown
func (h *LoggingHandler) getLogsCostHistogram(ctx *fasthttp.RequestCtx) {
	filters := h.histogramFilters(ctx)
	if filters == nil {
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)
	if ctx.QueryArgs().Has("bucket_size") {
		size, err := parseBucketSizeOverride(string(ctx.QueryArgs().Peek("bucket_size")), filters.StartTime, filters.EndTime)
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
		bucketSizeSeconds = size
	}

	result, err := h.logManager.GetCostHistogram(ctx, filters, bucketSizeSeconds)
	if err != nil {
		logger.Error("failed to get cost histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Cost histogram calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// getLogsModelHistogram handles GET /api/logs/histogram/models - Get time-bucketed model usage with success/error breakdown
func (h *LoggingHandler) getLogsModelHistogram(ctx *fasthttp.RequestCtx) {
	filters := h.histogramFilters(ctx)
	if filters == nil || !ParseModelGroupBy(ctx, filters) {
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	result, err := h.logManager.GetModelHistogram(ctx, filters, bucketSizeSeconds)
	if err != nil {
		logger.Error("failed to get model histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Model histogram calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// getLogsLatencyHistogram handles GET /api/logs/histogram/latency - Get time-bucketed latency percentiles
func (h *LoggingHandler) getLogsLatencyHistogram(ctx *fasthttp.RequestCtx) {
	filters := h.histogramFilters(ctx)
	if filters == nil {
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	result, err := h.logManager.GetLatencyHistogram(ctx, filters, bucketSizeSeconds)
	if err != nil {
		logger.Error("failed to get latency histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Latency histogram calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// getLogsProviderCostHistogram handles GET /api/logs/histogram/cost/by-provider - Get time-bucketed cost data with provider breakdown
func (h *LoggingHandler) getLogsProviderCostHistogram(ctx *fasthttp.RequestCtx) {
	filters := h.histogramFilters(ctx)
	if filters == nil {
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	result, err := h.logManager.GetProviderCostHistogram(ctx, filters, bucketSizeSeconds)
	if err != nil {
		logger.Error("failed to get provider cost histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Provider cost histogram calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// getLogsProviderTokenHistogram handles GET /api/logs/histogram/tokens/by-provider - Get time-bucketed token usage with provider breakdown
func (h *LoggingHandler) getLogsProviderTokenHistogram(ctx *fasthttp.RequestCtx) {
	filters := h.histogramFilters(ctx)
	if filters == nil {
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	result, err := h.logManager.GetProviderTokenHistogram(ctx, filters, bucketSizeSeconds)
	if err != nil {
		logger.Error("failed to get provider token histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Provider token histogram calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// getLogsProviderLatencyHistogram handles GET /api/logs/histogram/latency/by-provider - Get time-bucketed latency percentiles with provider breakdown
func (h *LoggingHandler) getLogsProviderLatencyHistogram(ctx *fasthttp.RequestCtx) {
	filters := h.histogramFilters(ctx)
	if filters == nil {
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	result, err := h.logManager.GetProviderLatencyHistogram(ctx, filters, bucketSizeSeconds)
	if err != nil {
		logger.Error("failed to get provider latency histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Provider latency histogram calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// getLogsThroughputHistogram handles GET /api/logs/histogram/throughput - Get time-bucketed token-generation throughput (tokens/sec)
func (h *LoggingHandler) getLogsThroughputHistogram(ctx *fasthttp.RequestCtx) {
	filters := h.histogramFilters(ctx)
	if filters == nil {
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	result, err := h.logManager.GetThroughputHistogram(ctx, filters, bucketSizeSeconds)
	if err != nil {
		logger.Error("failed to get throughput histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Throughput histogram calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// getLogsProviderThroughputHistogram handles GET /api/logs/histogram/throughput/by-provider - Get time-bucketed tokens/sec with provider breakdown
func (h *LoggingHandler) getLogsProviderThroughputHistogram(ctx *fasthttp.RequestCtx) {
	filters := h.histogramFilters(ctx)
	if filters == nil {
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	result, err := h.logManager.GetProviderThroughputHistogram(ctx, filters, bucketSizeSeconds)
	if err != nil {
		logger.Error("failed to get provider throughput histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Provider throughput histogram calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// parseDimension extracts and validates the "dimension" query parameter.
// Returns the validated HistogramDimension and true on success, or sends an error response and returns false.
func parseDimension(ctx *fasthttp.RequestCtx) (logstore.HistogramDimension, bool) {
	dim := logstore.HistogramDimension(string(ctx.QueryArgs().Peek("dimension")))
	if dim == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Missing required query parameter: dimension. Valid values: provider, team_id, customer_id, user_id, business_unit_id, project_id, app, user_agent")
		return "", false
	}
	if !logstore.ValidHistogramDimensions[dim] {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid dimension: %s. Valid values: provider, team_id, customer_id, user_id, business_unit_id, project_id, app, user_agent", dim))
		return "", false
	}
	return dim, true
}

// getLogsDimensionCostHistogram handles GET /api/logs/histogram/cost/by-dimension
// Returns time-bucketed cost data grouped by the dimension specified in the "dimension" query param.
func (h *LoggingHandler) getLogsDimensionCostHistogram(ctx *fasthttp.RequestCtx) {
	dimension, ok := parseDimension(ctx)
	if !ok {
		return
	}
	filters := h.histogramFilters(ctx)
	if filters == nil {
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	result, err := h.logManager.GetDimensionCostHistogram(ctx, filters, bucketSizeSeconds, dimension)
	if err != nil {
		logger.Error("failed to get dimension cost histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Dimension cost histogram calculation failed: %v", err))
		return
	}
	SendJSON(ctx, result)
}

// getLogsDimensionTokenHistogram handles GET /api/logs/histogram/tokens/by-dimension
// Returns time-bucketed token usage grouped by the dimension specified in the "dimension" query param.
func (h *LoggingHandler) getLogsDimensionTokenHistogram(ctx *fasthttp.RequestCtx) {
	dimension, ok := parseDimension(ctx)
	if !ok {
		return
	}
	filters := h.histogramFilters(ctx)
	if filters == nil {
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	result, err := h.logManager.GetDimensionTokenHistogram(ctx, filters, bucketSizeSeconds, dimension)
	if err != nil {
		logger.Error("failed to get dimension token histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Dimension token histogram calculation failed: %v", err))
		return
	}
	SendJSON(ctx, result)
}

// getLogsDimensionLatencyHistogram handles GET /api/logs/histogram/latency/by-dimension
// Returns time-bucketed latency percentiles grouped by the dimension specified in the "dimension" query param.
func (h *LoggingHandler) getLogsDimensionLatencyHistogram(ctx *fasthttp.RequestCtx) {
	dimension, ok := parseDimension(ctx)
	if !ok {
		return
	}
	filters := h.histogramFilters(ctx)
	if filters == nil {
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	result, err := h.logManager.GetDimensionLatencyHistogram(ctx, filters, bucketSizeSeconds, dimension)
	if err != nil {
		logger.Error("failed to get dimension latency histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Dimension latency histogram calculation failed: %v", err))
		return
	}
	SendJSON(ctx, result)
}

// maintenanceDropReporter is the optional LogManager extension that splits out
// drops incurred while the log writer was paused for a logstore migration. It is
// asserted rather than added to LogManager so other implementations keep compiling.
type maintenanceDropReporter interface {
	GetDroppedDuringMaintenance(ctx context.Context) int64
}

// getDroppedRequests handles GET /api/logs/dropped - Get the number of dropped requests
func (h *LoggingHandler) getDroppedRequests(ctx *fasthttp.RequestCtx) {
	// Read the maintenance subset before the total: a drop counted between the
	// two reads then lands only in the total, so the subset never exceeds it.
	response := map[string]int64{}
	if reporter, ok := h.logManager.(maintenanceDropReporter); ok {
		response["dropped_during_maintenance"] = reporter.GetDroppedDuringMaintenance(ctx)
	}
	response["dropped_requests"] = h.logManager.GetDroppedRequests(ctx)
	SendJSON(ctx, response)
}

// ParseRankingLimit reads the row-cap query parameters shared by the ranking
// endpoints and records them on filters:
//
//	all=true  -> return every ranked entity (used by the dashboard export)
//	limit=<n> -> return at most n rows (defaults to the store's cap of 100)
//
// It reports whether parsing succeeded; on failure it has already written the
// 400 response.
func ParseRankingLimit(ctx *fasthttp.RequestCtx, filters *logstore.SearchFilters) bool {
	if all := string(ctx.QueryArgs().Peek("all")); all != "" {
		val, err := strconv.ParseBool(all)
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid all: %s. Expected a boolean", all))
			return false
		}
		if val {
			// 0 means "no cap" to the log store; an explicit limit alongside
			// all=true is ignored on purpose - exports are never truncated.
			unlimited := 0
			filters.RankingLimit = &unlimited
			return true
		}
	}

	if limit := string(ctx.QueryArgs().Peek("limit")); limit != "" {
		val, err := strconv.Atoi(limit)
		if err != nil || val < 1 {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid limit: %s. Expected a positive integer, or all=true for no limit", limit))
			return false
		}
		filters.RankingLimit = &val
	}

	return true
}

// ParseModelGroupBy reads the group_by query param into filters.ModelGroupBy;
// on an invalid value it writes a 400 and returns false.
func ParseModelGroupBy(ctx *fasthttp.RequestCtx, filters *logstore.SearchFilters) bool {
	switch groupBy := logstore.ModelGroupBy(ctx.QueryArgs().Peek("group_by")); groupBy {
	case logstore.ModelGroupByModelProvider, logstore.ModelGroupByModel:
		filters.ModelGroupBy = groupBy
		return true
	case "model_provider":
		filters.ModelGroupBy = logstore.ModelGroupByModelProvider
		return true
	default:
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid group_by: %s. Expected model or model_provider", groupBy))
		return false
	}
}

// getModelRankings handles GET /api/logs/rankings - Get models ranked by usage with trends
func (h *LoggingHandler) getModelRankings(ctx *fasthttp.RequestCtx) {
	filters := h.histogramFilters(ctx)
	if filters == nil {
		return
	}
	if !ParseRankingLimit(ctx, filters) || !ParseModelGroupBy(ctx, filters) {
		return
	}

	result, err := h.logManager.GetModelRankings(ctx, filters)
	if err != nil {
		logger.Error("failed to get model rankings: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Model rankings calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// getDimensionRankings validates and serves rankings for the requested attribution dimension.
func (h *LoggingHandler) getDimensionRankings(ctx *fasthttp.RequestCtx) {
	dim := logstore.RankingDimension(string(ctx.QueryArgs().Peek("dimension")))
	if dim == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Missing required query parameter: dimension. Valid values: team, customer, business_unit, project, user, virtual_key, app, user_agent")
		return
	}
	if !logstore.IsValidRankingDimension(dim) {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid dimension: %s. Valid values: team, customer, business_unit, project, user, virtual_key, app, user_agent, or entity:<entity_type>", dim))
		return
	}

	filters := h.histogramFilters(ctx)
	if filters == nil {
		return
	}
	if !ParseRankingLimit(ctx, filters) {
		return
	}

	rank := func(f *logstore.SearchFilters) (*logstore.DimensionRankingResult, error) {
		return h.logManager.GetDimensionRankings(ctx, f, dim)
	}
	var result *logstore.DimensionRankingResult
	var err error
	if dim == logstore.RankingDimensionModelRouter {
		result, err = rankModelRouters(h.liveStore(), filters, rank)
	} else {
		result, err = rank(filters)
	}
	if err != nil {
		logger.Error("failed to get dimension rankings: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Dimension rankings calculation failed: %v", err))
		return
	}
	h.applyCurrentRankingNames(ctx, result)

	SendJSON(ctx, result)
}

// RankingNameResolver returns the current display name of each id of one
// ranking dimension, looked up in the config store. An id missing from the map
// no longer exists; its row keeps the name the log store resolved.
type RankingNameResolver func(ctx context.Context, ids []string) (map[string]string, error)

// rankingNameResolvers holds resolvers registered for dimensions whose entities
// the OSS config store does not own (user, business unit, project) or that a
// build wants to resolve differently. Guarded by rankingNameResolversMu.
var (
	rankingNameResolversMu sync.RWMutex
	rankingNameResolvers   = map[logstore.RankingDimension]RankingNameResolver{}
)

// RegisterRankingNameResolver installs the name resolver for a ranking
// dimension, replacing the built-in one. A nil fn removes the registration.
// Intended to be called at startup; safe to call concurrently.
func RegisterRankingNameResolver(dim logstore.RankingDimension, fn RankingNameResolver) {
	rankingNameResolversMu.Lock()
	defer rankingNameResolversMu.Unlock()
	if fn == nil {
		delete(rankingNameResolvers, dim)
		return
	}
	rankingNameResolvers[dim] = fn
}

// entityNames is the batch name lookup a config store provides for organization records; a config
// store without it keeps the log names.
type entityNames interface {
	GetEntityNames(ctx context.Context, entityType string, ids []string) ([]tables.TableEntity, error)
}

// The OSS config store must keep serving the lookup: without it team and customer rankings would
// silently fall back to their logged names.
var _ entityNames = (*configstore.RDBConfigStore)(nil)

// rankingNameResolver returns the resolver for dim: a registered one first,
// otherwise the built-in config-store lookup for the entities OSS owns.
func (h *LoggingHandler) rankingNameResolver(dim logstore.RankingDimension) RankingNameResolver {
	rankingNameResolversMu.RLock()
	fn, ok := rankingNameResolvers[dim]
	rankingNameResolversMu.RUnlock()
	if ok {
		return fn
	}
	rk := h.redactedKeysResolver
	var cs configstore.ConfigStore
	if h.config != nil {
		cs = h.config.ConfigStore
	}
	if entityType, ok := logstore.EntityTypeOfRankingDimension(dim); ok {
		return entityNameResolver(cs, entityType)
	}
	switch dim {
	case logstore.RankingDimensionVirtualKey:
		return func(ctx context.Context, ids []string) (map[string]string, error) {
			names := make(map[string]string, len(ids))
			for _, vk := range rk.GetAllRedactedVirtualKeys(ctx, ids) {
				names[vk.ID] = vk.Name
			}
			return names, nil
		}
	case logstore.RankingDimensionSelectedKey:
		return func(ctx context.Context, ids []string) (map[string]string, error) {
			names := make(map[string]string, len(ids))
			for _, key := range rk.GetAllRedactedKeys(ctx, ids) {
				names[key.ID] = key.Name
			}
			return names, nil
		}
	case logstore.RankingDimensionTeam:
		return entityNameResolver(cs, schemas.EntityTypeTeam)
	case logstore.RankingDimensionCustomer:
		return entityNameResolver(cs, schemas.EntityTypeCustomer)
	}
	return nil
}

// liveStore returns the live store the handler reads configuration from, nil without one.
func (h *LoggingHandler) liveStore() *livestore.Store {
	return h.config.LiveStore
}

// currentModelRouterNames lists each model router the logs name once, under its
// current name, with a routing rule's rows (from before model routers replaced
// them) listed under the router they belong to (routerOfLogged). One no router
// takes keeps the name it was last logged under, marked as deleted, so its logs
// can still be filtered. Without a live store the logged names stay as they are.
func currentModelRouterNames(live *livestore.Store, logged []logging.KeyPair) []logging.KeyPair {
	if live == nil {
		return logged
	}
	routers := live.Collections.ModelRouters
	listed := make(map[string]struct{}, len(logged))
	current := make([]logging.KeyPair, 0, len(logged))
	for _, pair := range logged {
		if r, ok := routerOfLogged(routers, pair.ID); ok {
			pair = logging.KeyPair{ID: r.Router.ID, Name: r.Router.Name}
		} else {
			pair.Name += " (deleted)"
		}
		if _, seen := listed[pair.ID]; seen {
			continue
		}
		listed[pair.ID] = struct{}{}
		current = append(current, pair)
	}
	return current
}

// readRuleRowAsRouter shows a log written before model routers replaced routing
// rules, which stores its rule and no router, under the router its rule's rows
// belong to (routerOfLogged), so the row links to that router. Like every other
// name a log row shows, the router's is the one logged with the request: the
// rule's. A rule no router takes, or a read without a live store, shows the
// rule's id. A row a router took is left as logged. It sets the router fields
// for the response only: the rule fields stay as read, and nothing writes the
// row back.
func readRuleRowAsRouter(live *livestore.Store, log *logstore.Log) {
	if log == nil || (log.ModelRouterID != nil && *log.ModelRouterID != "") || log.RoutingRuleID == nil || *log.RoutingRuleID == "" {
		return
	}
	id, name := *log.RoutingRuleID, ""
	if log.RoutingRuleName != nil {
		name = *log.RoutingRuleName
	}
	if live != nil {
		if r, ok := routerOfLogged(live.Collections.ModelRouters, id); ok {
			id = r.Router.ID
		}
	}
	log.ModelRouterID, log.ModelRouterName = &id, &name
}

// rankModelRouters ranks model routers through rank, which reads the log store. Each ranked
// routing rule (a row from before model routers replaced them) is added to the router its rows
// belong to (routerOfLogged) before the limit applies, so a router ranks by the sum of its rows;
// the rows come under the router's current name, and one no router takes keeps its logged name.
// A merged row's trend compares its summed totals with the sum of its rows' previous totals
// (previousTotals); a row nothing was added to keeps the store's trend. Without a live store the
// store's ranking is returned as it is.
func rankModelRouters(live *livestore.Store, filters *logstore.SearchFilters, rank func(*logstore.SearchFilters) (*logstore.DimensionRankingResult, error)) (*logstore.DimensionRankingResult, error) {
	if live == nil {
		return rank(filters)
	}
	all := *filters
	unlimited := 0
	all.RankingLimit = &unlimited
	result, err := rank(&all)
	if err != nil || result == nil {
		return result, err
	}
	routers := live.Collections.ModelRouters
	merged := make([]logstore.DimensionRankingWithTrend, 0, len(result.Rankings))
	previous := make([]rankingTotals, 0, len(result.Rankings))
	added := make([]bool, 0, len(result.Rankings))
	at := make(map[string]int, len(result.Rankings))
	for _, row := range result.Rankings {
		if r, ok := routerOfLogged(routers, row.ID); ok {
			row.ID, row.Name = r.Router.ID, r.Router.Name
		}
		if i, ok := at[row.ID]; ok {
			merged[i].TotalRequests += row.TotalRequests
			merged[i].TotalTokens += row.TotalTokens
			merged[i].TotalCost += row.TotalCost
			previous[i] = previous[i].plus(previousTotals(row))
			added[i] = true
			continue
		}
		at[row.ID] = len(merged)
		merged = append(merged, row)
		previous = append(previous, previousTotals(row))
		added = append(added, false)
	}
	for i := range merged {
		if added[i] {
			merged[i].Trend = previous[i].trendTo(merged[i].DimensionRankingEntry)
		}
	}
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].TotalRequests > merged[j].TotalRequests })
	if limit := filters.EffectiveRankingLimit(logstore.DefaultRankingLimit); limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}
	result.Rankings = merged
	return result, nil
}

// rankingTotals is a ranking row's requests, tokens and cost over one period.
type rankingTotals struct {
	requests, tokens int64
	cost             float64
}

// plus adds o to t.
func (t rankingTotals) plus(o rankingTotals) rankingTotals {
	return rankingTotals{requests: t.requests + o.requests, tokens: t.tokens + o.tokens, cost: t.cost + o.cost}
}

// trendTo is the trend from t to current by the store's rules: none when t has no requests, and a
// nil token or cost trend when t's total is zero and current's is not.
func (t rankingTotals) trendTo(current logstore.DimensionRankingEntry) logstore.DimensionRankingTrend {
	if t.requests <= 0 {
		return logstore.DimensionRankingTrend{}
	}
	return logstore.DimensionRankingTrend{
		HasPreviousPeriod: true,
		RequestsTrend:     percentChange(float64(t.requests), float64(current.TotalRequests)),
		TokensTrend:       percentChangeOrNil(float64(t.tokens), float64(current.TotalTokens)),
		CostTrend:         percentChangeOrNil(t.cost, current.TotalCost),
	}
}

// previousTotals is row's totals over the period before the ranking window, read back from its
// trend: the store sets a trend only for a row with requests then, as a percent change. A token or
// cost total with a nil trend was zero then, and one that fell to zero has no ratio to read back,
// so both count as zero.
func previousTotals(row logstore.DimensionRankingWithTrend) rankingTotals {
	if !row.Trend.HasPreviousPeriod {
		return rankingTotals{}
	}
	return rankingTotals{
		requests: int64(math.Round(beforeChange(float64(row.TotalRequests), &row.Trend.RequestsTrend))),
		tokens:   int64(math.Round(beforeChange(float64(row.TotalTokens), row.Trend.TokensTrend))),
		cost:     beforeChange(row.TotalCost, row.Trend.CostTrend),
	}
}

// beforeChange is the value a change of percent led from to current, or zero when there is none
// to read back: a nil percent, or a fall of 100% or more.
func beforeChange(current float64, percent *float64) float64 {
	if percent == nil || *percent <= -100 {
		return 0
	}
	return current / (1 + *percent/100)
}

// percentChange is the percent change from old to current, and zero when old is zero, as the log
// store computes ranking trends.
func percentChange(old, current float64) float64 {
	if old == 0 {
		return 0
	}
	return (current - old) / old * 100
}

// percentChangeOrNil is percentChange, but nil when old is zero and current is not, as the log
// store reports a token or cost trend with no base.
func percentChangeOrNil(old, current float64) *float64 {
	if old == 0 && current != 0 {
		return nil
	}
	change := percentChange(old, current)
	return &change
}

// entityNameResolver looks up record names of one entity type in the config store; nil when the
// store has no batch name lookup, which keeps the log names.
func entityNameResolver(cs configstore.ConfigStore, entityType string) RankingNameResolver {
	lookup, ok := cs.(entityNames)
	if !ok {
		return nil
	}
	return func(ctx context.Context, ids []string) (map[string]string, error) {
		rows, err := lookup.GetEntityNames(ctx, entityType, ids)
		if err != nil {
			return nil, err
		}
		names := make(map[string]string, len(rows))
		for _, row := range rows {
			names[row.ID] = row.Name
		}
		return names, nil
	}
}

// rankingNameLookupBatchSize bounds how many ids one ranking name lookup
// carries, well under the Postgres and SQLite bind-parameter limits.
const rankingNameLookupBatchSize = vkHydrationChunkSize

// applyCurrentRankingNames replaces each ranked entity's name with its current
// name from the config store, so a rename shows at once. An entity the config
// store no longer has (deleted) keeps the name the log store resolved, which is
// the last name it was logged under. The Unassigned bucket and dimensions whose
// id is the name (app, user agent, alias) are left as they are.
func (h *LoggingHandler) applyCurrentRankingNames(ctx context.Context, result *logstore.DimensionRankingResult) {
	if result == nil || len(result.Rankings) == 0 {
		return
	}
	resolve := h.rankingNameResolver(result.Dimension)
	if resolve == nil {
		return
	}
	ids := make([]string, 0, len(result.Rankings))
	for _, row := range result.Rankings {
		// The redacted lookups return every row for an empty id list, so only
		// real entity ids are sent, never "" or the Unassigned / Other buckets.
		if row.ID != "" && row.ID != logstore.UnassignedDimensionID && row.ID != logstore.OtherDimensionID {
			ids = append(ids, row.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	// An uncapped ranking (all=true) can list every id in the window, and some
	// lookups bind one parameter per id, so the ids go out in bounded batches.
	names := make(map[string]string, len(ids))
	for start := 0; start < len(ids); start += rankingNameLookupBatchSize {
		end := min(start+rankingNameLookupBatchSize, len(ids))
		batch, err := resolve(ctx, ids[start:end])
		if err != nil {
			logger.Warn("failed to resolve current %s names for rankings, keeping logged names: %v", result.Dimension, err)
			return
		}
		for id, name := range batch {
			names[id] = name
		}
	}
	for i := range result.Rankings {
		if name, ok := names[result.Rankings[i].ID]; ok && name != "" {
			result.Rankings[i].Name = name
		}
	}
}

// dashboardRankingDimensions is the fixed set of dimensions returned in the
// consolidated dashboard payload, mirroring the dimension-ranking tabs on the
// /workspace/dashboard page (Team, User, Virtual Key, Customer, Business Unit,
// Project).
var dashboardRankingDimensions = []logstore.RankingDimension{
	logstore.RankingDimensionTeam,
	logstore.RankingDimensionUser,
	logstore.RankingDimensionVirtualKey,
	logstore.RankingDimensionCustomer,
	logstore.RankingDimensionBusinessUnit,
	logstore.RankingDimensionProject,
}

const dashboardMCPTopToolsLimit = 10

// getDashboard handles GET /api/logs/dashboard - returns every metric shown on
// the /workspace/dashboard page in a single consolidated, public-facing payload.
//
// It accepts the same filter query parameters as the individual histogram and
// rankings endpoints (period OR start_time/end_time, providers, models, status,
// virtual_key_ids, team_ids, etc., plus metadata_<key> filters) and the MCP
// filter params (tool_names, server_labels), plus the ranking row-cap params
// (limit, all) and the model grouping param (group_by). Filters are parsed once and the
// histogram bucket size is derived once from the resolved time range, so every
// section is computed against an identical window. All sub-queries run
// concurrently; if any fails the whole request fails, so consumers always get a
// complete payload or a clear error, never partial data.
func (h *LoggingHandler) getDashboard(ctx *fasthttp.RequestCtx) {
	filters := h.histogramFilters(ctx)
	if filters == nil {
		return
	}
	if !ParseRankingLimit(ctx, filters) || !ParseModelGroupBy(ctx, filters) {
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	mcpFilters, err := parseMCPHistogramFilters(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	result := &logstore.DashboardResult{
		Meta: logstore.DashboardMeta{
			GeneratedAt:       time.Now().UTC(),
			BucketSizeSeconds: bucketSizeSeconds,
			StartTime:         filters.StartTime,
			EndTime:           filters.EndTime,
		},
		DimensionRankings: make(map[string]*logstore.DimensionRankingResult, len(dashboardRankingDimensions)),
	}

	// dimensionResults is written concurrently (one goroutine per dimension),
	// so guard the map; the other sections each write a distinct field.
	var dimMu sync.Mutex

	g, gCtx := errgroup.WithContext(ctx)

	// ---- Overview ----
	g.Go(func() error {
		stats, err := h.logManager.GetStats(gCtx, filters)
		if err != nil {
			return fmt.Errorf("stats: %w", err)
		}
		result.Overview.Stats = stats
		return nil
	})
	g.Go(func() error {
		res, err := h.logManager.GetHistogram(gCtx, filters, bucketSizeSeconds)
		if err != nil {
			return fmt.Errorf("request histogram: %w", err)
		}
		result.Overview.Requests = res
		return nil
	})
	g.Go(func() error {
		res, err := h.logManager.GetTokenHistogram(gCtx, filters, bucketSizeSeconds)
		if err != nil {
			return fmt.Errorf("token histogram: %w", err)
		}
		result.Overview.Tokens = res
		return nil
	})
	g.Go(func() error {
		res, err := h.logManager.GetCostHistogram(gCtx, filters, bucketSizeSeconds)
		if err != nil {
			return fmt.Errorf("cost histogram: %w", err)
		}
		result.Overview.Cost = res
		return nil
	})
	g.Go(func() error {
		res, err := h.logManager.GetLatencyHistogram(gCtx, filters, bucketSizeSeconds)
		if err != nil {
			return fmt.Errorf("latency histogram: %w", err)
		}
		result.Overview.Latency = res
		return nil
	})
	g.Go(func() error {
		res, err := h.logManager.GetThroughputHistogram(gCtx, filters, bucketSizeSeconds)
		if err != nil {
			return fmt.Errorf("throughput histogram: %w", err)
		}
		result.Overview.Throughput = res
		return nil
	})

	// modelHistogram backs both the Overview "Model Usage" card and the Model
	// Rankings "Top Models" chart; compute it once and share the pointer.
	g.Go(func() error {
		res, err := h.logManager.GetModelHistogram(gCtx, filters, bucketSizeSeconds)
		if err != nil {
			return fmt.Errorf("model histogram: %w", err)
		}
		result.Overview.Models = res
		result.ModelRankings.Histogram = res
		return nil
	})

	// ---- Provider Usage ----
	g.Go(func() error {
		res, err := h.logManager.GetProviderCostHistogram(gCtx, filters, bucketSizeSeconds)
		if err != nil {
			return fmt.Errorf("provider cost histogram: %w", err)
		}
		result.ProviderUsage.Cost = res
		return nil
	})
	g.Go(func() error {
		res, err := h.logManager.GetProviderTokenHistogram(gCtx, filters, bucketSizeSeconds)
		if err != nil {
			return fmt.Errorf("provider token histogram: %w", err)
		}
		result.ProviderUsage.Tokens = res
		return nil
	})
	g.Go(func() error {
		res, err := h.logManager.GetProviderLatencyHistogram(gCtx, filters, bucketSizeSeconds)
		if err != nil {
			return fmt.Errorf("provider latency histogram: %w", err)
		}
		result.ProviderUsage.Latency = res
		return nil
	})
	g.Go(func() error {
		res, err := h.logManager.GetProviderThroughputHistogram(gCtx, filters, bucketSizeSeconds)
		if err != nil {
			return fmt.Errorf("provider throughput histogram: %w", err)
		}
		result.ProviderUsage.Throughput = res
		return nil
	})

	// ---- Model Rankings table ----
	g.Go(func() error {
		res, err := h.logManager.GetModelRankings(gCtx, filters)
		if err != nil {
			return fmt.Errorf("model rankings: %w", err)
		}
		result.ModelRankings.Rankings = res
		return nil
	})

	// ---- Dimension Rankings (one query per dimension) ----
	for _, dim := range dashboardRankingDimensions {
		dim := dim
		g.Go(func() error {
			res, err := h.logManager.GetDimensionRankings(gCtx, filters, dim)
			if err != nil {
				return fmt.Errorf("%s rankings: %w", dim, err)
			}
			h.applyCurrentRankingNames(gCtx, res)
			dimMu.Lock()
			result.DimensionRankings[string(dim)] = res
			dimMu.Unlock()
			return nil
		})
	}

	// ---- MCP usage ----
	g.Go(func() error {
		res, err := h.logManager.GetMCPHistogram(gCtx, *mcpFilters, bucketSizeSeconds)
		if err != nil {
			return fmt.Errorf("mcp histogram: %w", err)
		}
		result.MCP.Volume = res
		return nil
	})
	g.Go(func() error {
		res, err := h.logManager.GetMCPCostHistogram(gCtx, *mcpFilters, bucketSizeSeconds)
		if err != nil {
			return fmt.Errorf("mcp cost histogram: %w", err)
		}
		result.MCP.Cost = res
		return nil
	})
	g.Go(func() error {
		res, err := h.logManager.GetMCPTopTools(gCtx, *mcpFilters, dashboardMCPTopToolsLimit)
		if err != nil {
			return fmt.Errorf("mcp top tools: %w", err)
		}
		result.MCP.TopTools = res
		return nil
	})

	if err := g.Wait(); err != nil {
		logger.Error("failed to build dashboard data: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Dashboard data calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// getAvailableFilterData handles GET /api/logs/filterdata - Get all unique filter data from logs
func (h *LoggingHandler) getAvailableFilterData(ctx *fasthttp.RequestCtx) {
	hideDeletedVirtualKeys := h.shouldHideDeletedVirtualKeysInFilters()

	dims := parseFilterDimensions(string(ctx.QueryArgs().Peek("dimensions")), allFilterDimensions)
	want := dimSet(dims)
	query := strings.TrimSpace(string(ctx.QueryArgs().Peek("q")))
	hiddenTypes := logstore.HiddenRequestTypesFromContext(ctx)
	// Hidden types require raw-table dropdown queries even on PostgreSQL, so
	// cache those responses and partition them by the configured visibility.
	useCache := shouldUseFilterDataCache(ctx, query) && (len(hiddenTypes) > 0 || h.shouldCacheFilterDimensions(dims))

	var entry *filterDataCacheEntry
	if useCache {
		cacheKey := fmt.Sprintf("who=%s|hide_deleted=%v|dims=%s|hidden=%q", filterDataCacheIdentity(ctx), hideDeletedVirtualKeys, strings.Join(dims, ","), hiddenTypes)
		var cached map[string]interface{}
		var ok bool
		entry, cached, ok = h.filterDataCache.load(cacheKey)
		if ok {
			SendJSON(ctx, cached)
			return
		}
	}
	released := false
	defer func() {
		if !released && entry != nil {
			h.filterDataCache.release(entry)
		}
	}()

	var (
		models         []string
		aliases        []string
		selectedKeys   []logging.KeyPair
		virtualKeys    []logging.KeyPair
		modelRouters   []logging.KeyPair
		routingEngines []string
		stopReasons    []string
		toolCallNames  []string
		apps           []string
		userAgents     []string
		teams          []logging.KeyPair
		customers      []logging.KeyPair
		users          []logging.KeyPair
		businessUnits  []logging.KeyPair
		projects       []logging.KeyPair
		topics         []logging.KeyPair
		metadataKeys   map[string][]string
		mu             sync.Mutex
	)

	g, gCtx := errgroup.WithContext(ctx)
	// Cap parallel DB load: we issue 12 SELECT DISTINCTs and previously fired
	// them all at once, which was the dominant Go-heap spike on this endpoint.
	g.SetLimit(filterDataFanOutLimit)

	if _, ok := want[filterDimModels]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableModels(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			models = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimAliases]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableAliases(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			aliases = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimSelectedKeys]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableSelectedKeys(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			selectedKeys = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimVirtualKeys]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableVirtualKeys(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			virtualKeys = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimModelRouters]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableModelRouters(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			modelRouters = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimRoutingEngines]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableRoutingEngines(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			routingEngines = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimStopReasons]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableStopReasons(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			stopReasons = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimToolCallNames]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableToolCallNames(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			toolCallNames = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimApps]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableApps(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			apps = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimUserAgents]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableUserAgents(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			userAgents = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimTeams]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableTeams(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			teams = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimCustomers]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableCustomers(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			customers = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimUsers]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableUsers(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			users = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimBusinessUnits]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableBusinessUnits(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			businessUnits = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimProjects]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableProjects(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			projects = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimTopics]; ok {
		g.Go(func() error {
			result, err := topicFilterData(gCtx, h.topics, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			topics = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[filterDimMetadataKeys]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableMetadataKeys(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			metadataKeys = result
			mu.Unlock()
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		logger.Error("failed to get filter data: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get filter data: %v", err))
		return
	}

	// Redaction lookups are only needed for KeyPair-style dimensions; skip the
	// extra calls when the caller didn't request them.
	//
	// They are also skipped when the scoped lookup above matched nothing, and
	// that guard is load-bearing rather than an optimisation. The
	// GetAllRedacted* store methods treat an empty id list as "no filter" and
	// return every row in the table, unscoped - so handing them the empty
	// result of a scoped query inverts it into a full disclosure of every key
	// in the deployment. It fires precisely when the caller is entitled to
	// nothing, which is the worst possible moment for it.
	redactedSelectedKeys := make(map[string]schemas.Key)
	if _, ok := want[filterDimSelectedKeys]; ok && len(selectedKeys) > 0 {
		selectedKeyIDs := make([]string, len(selectedKeys))
		for i, key := range selectedKeys {
			selectedKeyIDs[i] = key.ID
		}
		for _, selectedKey := range h.redactedKeysResolver.GetAllRedactedKeys(ctx, selectedKeyIDs) {
			redactedSelectedKeys[selectedKey.ID] = selectedKey
		}
	}
	redactedVirtualKeys := make(map[string]tables.TableVirtualKey)
	if _, ok := want[filterDimVirtualKeys]; ok && len(virtualKeys) > 0 {
		virtualKeyIDs := make([]string, len(virtualKeys))
		for i, key := range virtualKeys {
			virtualKeyIDs[i] = key.ID
		}
		for _, virtualKey := range h.redactedKeysResolver.GetAllRedactedVirtualKeys(ctx, virtualKeyIDs) {
			redactedVirtualKeys[virtualKey.ID] = virtualKey
		}
	}
	if _, ok := want[filterDimModelRouters]; ok && len(modelRouters) > 0 {
		modelRouters = currentModelRouterNames(h.liveStore(), modelRouters)
	}

	// Check if all selected key ids are present in the redacted selected keys (will not be present in case a key is deleted, but we still need to show its filter)
	for _, selectedKey := range selectedKeys {
		if _, ok := redactedSelectedKeys[selectedKey.ID]; !ok {
			// Create a new key struct directly since we know it doesn't exist
			redactedSelectedKeys[selectedKey.ID] = schemas.Key{
				ID:   selectedKey.ID,
				Name: selectedKey.Name + " (deleted)",
			}
		}
	}

	// Check if all virtual key ids are present in the redacted virtual keys (will not be present in case a virtual key is deleted, but we still need to show its filter)
	for _, virtualKey := range virtualKeys {
		if _, ok := redactedVirtualKeys[virtualKey.ID]; !ok {
			if hideDeletedVirtualKeys {
				continue
			}
			// Create a new virtual key struct directly since we know it doesn't exist
			redactedVirtualKeys[virtualKey.ID] = tables.TableVirtualKey{
				ID:   virtualKey.ID,
				Name: virtualKey.Name + " (deleted)",
			}
		}
	}

	// Convert maps to arrays for frontend consumption
	selectedKeysArray := make([]schemas.Key, 0, len(redactedSelectedKeys))
	for _, key := range redactedSelectedKeys {
		selectedKeysArray = append(selectedKeysArray, key)
	}

	virtualKeysArray := make([]tables.TableVirtualKey, 0, len(redactedVirtualKeys))
	for _, key := range redactedVirtualKeys {
		virtualKeysArray = append(virtualKeysArray, key)
	}

	payload := make(map[string]interface{}, len(dims))
	if _, ok := want[filterDimModels]; ok {
		payload[filterDimModels] = models
	}
	if _, ok := want[filterDimAliases]; ok {
		payload[filterDimAliases] = aliases
	}
	if _, ok := want[filterDimSelectedKeys]; ok {
		payload[filterDimSelectedKeys] = selectedKeysArray
	}
	if _, ok := want[filterDimVirtualKeys]; ok {
		payload[filterDimVirtualKeys] = virtualKeysArray
	}
	if _, ok := want[filterDimModelRouters]; ok {
		payload[filterDimModelRouters] = modelRouters
	}
	if _, ok := want[filterDimRoutingEngines]; ok {
		payload[filterDimRoutingEngines] = routingEngines
	}
	if _, ok := want[filterDimStopReasons]; ok {
		payload[filterDimStopReasons] = stopReasons
	}
	if _, ok := want[filterDimToolCallNames]; ok {
		payload[filterDimToolCallNames] = toolCallNames
	}
	if _, ok := want[filterDimApps]; ok {
		payload[filterDimApps] = apps
	}
	if _, ok := want[filterDimUserAgents]; ok {
		payload[filterDimUserAgents] = userAgents
	}
	if _, ok := want[filterDimTeams]; ok {
		payload[filterDimTeams] = teams
	}
	if _, ok := want[filterDimCustomers]; ok {
		payload[filterDimCustomers] = customers
	}
	if _, ok := want[filterDimUsers]; ok {
		payload[filterDimUsers] = users
	}
	if _, ok := want[filterDimBusinessUnits]; ok {
		payload[filterDimBusinessUnits] = businessUnits
	}
	if _, ok := want[filterDimProjects]; ok {
		payload[filterDimProjects] = projects
	}
	if _, ok := want[filterDimTopics]; ok {
		payload[filterDimTopics] = topics
	}
	if _, ok := want[filterDimMetadataKeys]; ok {
		if metadataKeys == nil {
			metadataKeys = make(map[string][]string)
		}
		payload[filterDimMetadataKeys] = metadataKeys
	}
	if useCache && entry != nil {
		h.filterDataCache.store(entry, payload)
		released = true
	}
	SendJSON(ctx, payload)
}

// deleteLogs handles DELETE /api/logs - Delete logs by their IDs
func (h *LoggingHandler) deleteLogs(ctx *fasthttp.RequestCtx) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid JSON")
		return
	}

	if len(req.IDs) == 0 {
		SendError(ctx, fasthttp.StatusBadRequest, "No log IDs provided")
		return
	}

	if err := h.logManager.DeleteLogs(ctx, req.IDs); err != nil {
		logger.Error("failed to delete logs: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to delete logs")
		return
	}
	lib.RecordAuditChange(ctx, "logs.deleted", "logs", "logs", "Logs", auditDeletedIDs(req.IDs), nil)

	SendJSON(ctx, map[string]interface{}{
		"message": "Logs deleted successfully",
	})
}

// recalculateLogCosts handles POST /api/logs/recalculate-cost. It enqueues a
// background sidekiq job that recomputes costs for logs in the current window and
// filters, then returns 202 with the job status. Only one recalculation runs at a
// time: if one is already in flight it returns 409 with that job's status so the
// caller can attach to it. It returns 503 when the background runner is unavailable.
func (h *LoggingHandler) recalculateLogCosts(ctx *fasthttp.RequestCtx) {
	if h.sidekiqRunner == nil || h.sidekiqStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "Background job runner is not available")
		return
	}

	var payload recalculateCostRequest
	body := ctx.PostBody()
	if len(body) > 0 {
		if err := sonic.Unmarshal(body, &payload); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "Invalid JSON")
			return
		}
	}

	filters := payload.Filters.SearchFilters
	if payload.Filters.Period != "" {
		// An unknown period must not fall through to an unbounded window: that
		// would recalculate every log instead of the range the caller meant.
		start, end := ResolvePeriod(payload.Filters.Period, payload.Filters.Timezone)
		if start == nil {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid period: %s", payload.Filters.Period))
			return
		}
		filters.StartTime = start
		filters.EndTime = end
	}
	// A router filter covers the router's rows from before routers replaced routing rules too, as
	// on every other log read; the job stores the resolved ids and runs on them.
	h.withRouterRules(&filters)
	// MissingCostOnly is driven by the request payload:
	//   true  -> only logs that currently have no cost are recalculated
	//   false -> every log matching the filters/time window is recalculated
	missingCostOnly := filters.MissingCostOnly

	// Enforce a single in-flight recalculation. If one exists, return it so the
	// caller polls that job instead of starting a duplicate.
	if existing, err := h.sidekiqStore.GetInFlightSidekiqJobByKind(ctx, logging.CostRecalcJobKind); err != nil {
		logger.Error("failed to check in-flight recalculate-cost job: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to check running jobs")
		return
	} else if existing != nil {
		ctx.SetStatusCode(fasthttp.StatusConflict)
		SendJSON(ctx, recalcJobStatusFromRow(existing))
		return
	}

	metaJSON, err := h.logManager.BuildCostRecalcJobMeta(ctx, filters, missingCostOnly)
	if err != nil {
		logger.Error("failed to prepare recalculate-cost job: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to prepare recalculation: %v", err))
		return
	}

	jobID := uuid.NewString()
	createdBy, _ := ctx.UserValue(schemas.BifrostContextKeyUserID).(string)
	if err := h.sidekiqRunner.Enqueue(ctx, jobID, logging.CostRecalcJobKind, metaJSON, createdBy); err != nil {
		logger.Error("failed to enqueue recalculate-cost job: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to start recalculation: %v", err))
		return
	}

	lib.RecordAuditChange(ctx, "logs.cost_recalculation_started", "logs", jobID, "Cost recalculation", nil, map[string]any{
		"job_id":            jobID,
		"missing_cost_only": missingCostOnly,
		"period":            payload.Filters.Period,
		"start_time":        filters.StartTime,
		"end_time":          filters.EndTime,
	})
	ctx.SetStatusCode(fasthttp.StatusAccepted)
	if job, err := h.sidekiqStore.GetSidekiqJob(ctx, jobID); err == nil && job != nil {
		SendJSON(ctx, recalcJobStatusFromRow(job))
		return
	}
	SendJSON(ctx, recalcJobStatus{ID: jobID, Status: tables.SidekiqStatusPending})
}

// getRecalculateCostStatus handles GET /api/logs/recalculate-cost/status. With an
// ?id= it returns that job; otherwise it returns the most recent in-flight job, or
// an "idle" status when none is running.
func (h *LoggingHandler) getRecalculateCostStatus(ctx *fasthttp.RequestCtx) {
	if h.sidekiqStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "Background job runner is not available")
		return
	}

	if id := strings.TrimSpace(string(ctx.QueryArgs().Peek("id"))); id != "" {
		job, err := h.sidekiqStore.GetSidekiqJob(ctx, id)
		if err != nil {
			logger.Error("failed to fetch recalculate-cost job %s: %v", id, err)
			SendError(ctx, fasthttp.StatusInternalServerError, "Failed to fetch job status")
			return
		}
		if job == nil {
			SendError(ctx, fasthttp.StatusNotFound, "Job not found")
			return
		}
		SendJSON(ctx, recalcJobStatusFromRow(job))
		return
	}

	job, err := h.sidekiqStore.GetInFlightSidekiqJobByKind(ctx, logging.CostRecalcJobKind)
	if err != nil {
		logger.Error("failed to fetch in-flight recalculate-cost job: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to fetch job status")
		return
	}
	if job == nil {
		SendJSON(ctx, recalcJobStatus{Status: "idle"})
		return
	}
	SendJSON(ctx, recalcJobStatusFromRow(job))
}

// cancelRecalculateCost handles POST /api/logs/recalculate-cost/cancel. With an
// ?id= it cancels that job; otherwise it cancels the current in-flight one. Costs
// already recalculated are kept — cancelling stops further work, it does not undo
// what was committed. It responds with the job's status after the cancellation so
// the caller can settle its progress UI from the same shape it was polling.
//
// Cancelling a job that has already reached a terminal status is not an error: the
// job is simply returned as-is, which keeps a click racing the last batch from
// surfacing a spurious failure.
func (h *LoggingHandler) cancelRecalculateCost(ctx *fasthttp.RequestCtx) {
	if h.sidekiqRunner == nil || h.sidekiqStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "Background job runner is not available")
		return
	}

	var (
		job *tables.TableSidekiqJob
		err error
	)
	if id := strings.TrimSpace(string(ctx.QueryArgs().Peek("id"))); id != "" {
		job, err = h.sidekiqStore.GetSidekiqJob(ctx, id)
	} else {
		job, err = h.sidekiqStore.GetInFlightSidekiqJobByKind(ctx, logging.CostRecalcJobKind)
	}
	if err != nil {
		logger.Error("failed to look up recalculate-cost job to cancel: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to look up the recalculation job")
		return
	}
	if job == nil {
		SendError(ctx, fasthttp.StatusNotFound, "No recalculation job to cancel")
		return
	}
	// Guard the id-supplied path: this endpoint must not become a way to cancel
	// arbitrary background jobs of other kinds.
	if job.Kind != logging.CostRecalcJobKind {
		SendError(ctx, fasthttp.StatusBadRequest, "Job is not a cost recalculation")
		return
	}
	if tables.IsSidekiqTerminalStatus(job.Status) {
		SendJSON(ctx, recalcJobStatusFromRow(job))
		return
	}

	if _, err := h.sidekiqRunner.Cancel(ctx, job.ID); err != nil {
		logger.Error("failed to cancel recalculate-cost job %s: %v", job.ID, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to cancel the recalculation")
		return
	}
	lib.RecordAuditChange(ctx, "logs.cost_recalculation_cancelled", "logs", job.ID, "Cost recalculation", nil, map[string]any{"job_id": job.ID})

	// Re-read so the response carries the cancelled status and the counters committed
	// before the stop. The handler may still be unwinding, so its final progress
	// snapshot can land moments later — the caller's next poll picks that up.
	if fresh, ferr := h.sidekiqStore.GetSidekiqJob(ctx, job.ID); ferr == nil && fresh != nil {
		SendJSON(ctx, recalcJobStatusFromRow(fresh))
		return
	}
	SendJSON(ctx, recalcJobStatus{ID: job.ID, Status: tables.SidekiqStatusCancelled})
}

// recalcJobStatus is the API view of a cost-recalculation job: the durable sidekiq
// row fields the UI needs plus the progress counters decoded from the job metadata.
type recalcJobStatus struct {
	ID        string `json:"id,omitempty"`
	Status    string `json:"status"`
	Total     int64  `json:"total"`
	Processed int    `json:"processed"`
	Updated   int    `json:"updated"`
	Skipped   int    `json:"skipped"`
	// Unpriceable is the subset of Skipped whose pricing inputs could not be
	// recovered, so the job deliberately left their cost untouched rather than
	// writing a value it knew to be wrong. Surfaced separately because it is
	// actionable: it usually means an offloaded payload is missing from object
	// storage, or the rows are content-hidden and can never be repriced.
	Unpriceable int        `json:"unpriceable,omitempty"`
	Message     string     `json:"message,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
}

// recalcJobStatusFromRow projects a sidekiq job row into the API status, decoding
// the progress counters from the job metadata (best effort).
func recalcJobStatusFromRow(job *tables.TableSidekiqJob) recalcJobStatus {
	updatedAt := job.UpdatedAt
	status := recalcJobStatus{
		ID:        job.ID,
		Status:    job.Status,
		LastError: job.LastError,
		StartedAt: job.StartedAt,
		UpdatedAt: &updatedAt,
	}
	if job.Metadata != "" {
		var meta logging.CostRecalcJobMeta
		if err := sonic.Unmarshal([]byte(job.Metadata), &meta); err == nil {
			status.Total = meta.Total
			status.Processed = meta.Processed
			status.Updated = meta.Updated
			status.Skipped = meta.Skipped
			status.Unpriceable = meta.Unpriceable
			status.Message = meta.Message
		}
	}
	return status
}

// Helper functions

// findRedactedKey matches the log's selected key against the redacted provider keys, else returns
// the logged name, marked deleted unless the log came through a passthrough route. Passthrough rows
// stored under an inferred type (is_passthrough=true) count as passthrough too.
func findRedactedKey(redactedKeys []schemas.Key, log *logstore.Log) *schemas.Key {
	for _, key := range redactedKeys {
		if key.ID == log.SelectedKeyID {
			return &key
		}
	}
	name := log.SelectedKeyName
	if name != "" && !logstore.IsPassthroughObjectType(log.PassthroughObjectType()) {
		name += " (deleted)"
	}
	return &schemas.Key{ID: log.SelectedKeyID, Name: name}
}

// findRedactedVirtualKey matches a redacted virtual key or returns a deleted-key placeholder.
func findRedactedVirtualKey(redactedVirtualKeys []tables.TableVirtualKey, id string, name string) *tables.TableVirtualKey {
	if len(redactedVirtualKeys) == 0 {
		return &tables.TableVirtualKey{
			ID: id,
			Name: func() string {
				if name != "" {
					return name + " (deleted)"
				} else {
					return ""
				}
			}(),
		}
	}
	for _, virtualKey := range redactedVirtualKeys {
		if virtualKey.ID == id {
			return &virtualKey
		}
	}
	return &tables.TableVirtualKey{
		ID: id,
		Name: func() string {
			if name != "" {
				return name + " (deleted)"
			} else {
				return ""
			}
		}(),
	}
}

// parseCommaSeparated splits a comma-separated string into a slice
func parseCommaSeparated(s string) []string {
	if s == "" {
		return nil
	}

	var result []string
	for _, item := range strings.Split(s, ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			result = append(result, trimmed)
		}
	}

	return result
}

// parseStringArrayParam decodes a list-valued query param losslessly. Values such
// as raw User-Agent strings legitimately contain commas (e.g.
// "Mozilla/5.0 ... KHTML, like Gecko"), so newer clients send a JSON array which
// survives those commas intact. For backward compatibility with older clients (and
// other list params) it falls back to comma-splitting when the value is not a JSON
// array.
func parseStringArrayParam(s string) []string {
	if s == "" {
		return nil
	}
	if trimmed := strings.TrimSpace(s); strings.HasPrefix(trimmed, "[") {
		var values []string
		if err := sonic.Unmarshal([]byte(trimmed), &values); err == nil {
			result := make([]string, 0, len(values))
			for _, v := range values {
				if t := strings.TrimSpace(v); t != "" {
					result = append(result, t)
				}
			}
			return result
		}
	}
	return parseCommaSeparated(s)
}

// parseMetadataFilters extracts metadata_<key> query params and sets them on the filters.
// A key may carry several values, either repeated (metadata_env=a&metadata_env=b) or as a JSON
// array (metadata_env=["a","b"]); a row matches when it holds any of them. A plain value is taken
// literally, commas included, as it always has been. Values past MaxMetadataFilterValuesPerKey are dropped.
func parseMetadataFilters(ctx *fasthttp.RequestCtx, filters *logstore.SearchFilters) {
	var metadataFilters map[string][]string
	ctx.QueryArgs().VisitAll(func(key, value []byte) { //nolint:staticcheck
		keyStr := string(key)
		if !strings.HasPrefix(keyStr, "metadata_") {
			return
		}
		metadataKey := strings.TrimPrefix(keyStr, "metadata_")
		if metadataKey == "" {
			return
		}
		for _, v := range parseMetadataFilterValues(string(value)) {
			if metadataFilters == nil {
				metadataFilters = make(map[string][]string)
			}
			if len(metadataFilters[metadataKey]) < logstore.MaxMetadataFilterValuesPerKey && !slices.Contains(metadataFilters[metadataKey], v) {
				metadataFilters[metadataKey] = append(metadataFilters[metadataKey], v)
			}
		}
	})
	if len(metadataFilters) > 0 {
		filters.MetadataFilters = metadataFilters
	}
}

// parseMetadataFilterValues reads one metadata_<key> param: a JSON array of strings when it parses
// as one, otherwise the raw value as a single literal.
func parseMetadataFilterValues(raw string) []string {
	if trimmed := strings.TrimSpace(raw); strings.HasPrefix(trimmed, "[") {
		var values []string
		if err := sonic.UnmarshalString(trimmed, &values); err == nil {
			out := values[:0]
			for _, v := range values {
				if v != "" {
					out = append(out, v)
				}
			}
			return out
		}
	}
	if raw == "" {
		return nil
	}
	return []string{raw}
}

type recalculateCostRequest struct {
	Filters recalculateCostFilters `json:"filters"`
	Limit   *int                   `json:"limit,omitempty"`
}

type recalculateCostFilters struct {
	logstore.SearchFilters
	Period   string `json:"period,omitempty"`
	Timezone string `json:"timezone,omitempty"` // IANA zone for calendar periods; empty means UTC
}

func parseMCPCorrelationFilters(ctx *fasthttp.RequestCtx, filters *logstore.MCPToolLogSearchFilters) {
	filters.AgentNames = parseCommaSeparated(string(ctx.QueryArgs().Peek("agent_names")))
	filters.SessionID = strings.TrimSpace(string(ctx.QueryArgs().Peek("session_id")))
	filters.AgentCorrelationID = strings.TrimSpace(string(ctx.QueryArgs().Peek("agent_correlation_id")))
	filters.RoundTripID = strings.TrimSpace(string(ctx.QueryArgs().Peek("round_trip_id")))
}

// parseMCPFiltersAndPagination parses MCP tool log filters and pagination from query parameters.
// Returns an error if any required parsing fails (e.g., invalid time format, invalid number format).
func parseMCPFiltersAndPagination(ctx *fasthttp.RequestCtx) (*logstore.MCPToolLogSearchFilters, *logstore.PaginationOptions, error) {
	filters := &logstore.MCPToolLogSearchFilters{}
	filters.UserIDs = parseCommaSeparated(string(ctx.QueryArgs().Peek("user_ids")))
	filters.TeamIDs = parseCommaSeparated(string(ctx.QueryArgs().Peek("team_ids")))
	filters.CustomerIDs = parseCommaSeparated(string(ctx.QueryArgs().Peek("customer_ids")))
	filters.BusinessUnitIDs = parseCommaSeparated(string(ctx.QueryArgs().Peek("business_unit_ids")))
	entities, err := parseEntityFilter(ctx.QueryArgs())
	if err != nil {
		return nil, nil, err
	}
	filters.EntityIDs = entities
	filters.ProjectIDs = parseCommaSeparated(string(ctx.QueryArgs().Peek("project_ids")))
	filters.DeviceIDs = parseCommaSeparated(string(ctx.QueryArgs().Peek("device_ids")))

	pagination := &logstore.PaginationOptions{}

	// Extract filters from query parameters
	if toolNames := string(ctx.QueryArgs().Peek("tool_names")); toolNames != "" {
		filters.ToolNames = parseCommaSeparated(toolNames)
	}
	if serverLabels := string(ctx.QueryArgs().Peek("server_labels")); serverLabels != "" {
		filters.ServerLabels = parseCommaSeparated(serverLabels)
	}
	if statuses := string(ctx.QueryArgs().Peek("status")); statuses != "" {
		filters.Status = parseCommaSeparated(statuses)
	}
	if virtualKeyIDs := string(ctx.QueryArgs().Peek("virtual_key_ids")); virtualKeyIDs != "" {
		filters.VirtualKeyIDs = parseCommaSeparated(virtualKeyIDs)
	}
	if llmRequestIDs := string(ctx.QueryArgs().Peek("llm_request_ids")); llmRequestIDs != "" {
		filters.LLMRequestIDs = parseCommaSeparated(llmRequestIDs)
	}
	parseMCPCorrelationFilters(ctx, filters)
	if userAgents := string(ctx.QueryArgs().Peek("user_agents")); userAgents != "" {
		filters.UserAgents = parseStringArrayParam(userAgents)
	}
	if apps := string(ctx.QueryArgs().Peek("apps")); apps != "" {
		filters.Apps = parseStringArrayParam(apps)
	}
	var startTimeErr, endTimeErr error
	if startTime := string(ctx.QueryArgs().Peek("start_time")); startTime != "" {
		t, err := time.Parse(time.RFC3339Nano, startTime)
		if err != nil {
			startTimeErr = fmt.Errorf("invalid start_time format: %w", err)
		} else {
			filters.StartTime = &t
		}
	}
	if endTime := string(ctx.QueryArgs().Peek("end_time")); endTime != "" {
		t, err := time.Parse(time.RFC3339Nano, endTime)
		if err != nil {
			endTimeErr = fmt.Errorf("invalid end_time format: %w", err)
		} else {
			filters.EndTime = &t
		}
	}
	if period := string(ctx.QueryArgs().Peek("period")); period != "" {
		if start, end := ResolvePeriod(period, string(ctx.QueryArgs().Peek("timezone"))); start != nil {
			filters.StartTime = start
			filters.EndTime = end
			startTimeErr = nil
			endTimeErr = nil
		}
	}
	if startTimeErr != nil {
		return nil, nil, startTimeErr
	}
	if endTimeErr != nil {
		return nil, nil, endTimeErr
	}
	if minLatency := string(ctx.QueryArgs().Peek("min_latency")); minLatency != "" {
		f, err := strconv.ParseFloat(minLatency, 64)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid min_latency format: %w", err)
		}
		filters.MinLatency = &f
	}
	if maxLatency := string(ctx.QueryArgs().Peek("max_latency")); maxLatency != "" {
		val, err := strconv.ParseFloat(maxLatency, 64)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid max_latency format: %w", err)
		}
		filters.MaxLatency = &val
	}
	if contentSearch := string(ctx.QueryArgs().Peek("content_search")); contentSearch != "" {
		filters.ContentSearch = contentSearch
	}

	// Extract pagination parameters
	pagination.Limit = 50 // Default limit
	if limit := string(ctx.QueryArgs().Peek("limit")); limit != "" {
		i, err := strconv.Atoi(limit)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid limit format: %w", err)
		}
		if i <= 0 {
			return nil, nil, fmt.Errorf("limit must be greater than 0")
		}
		if i > 1000 {
			return nil, nil, fmt.Errorf("limit cannot exceed 1000")
		}
		pagination.Limit = i
	}

	pagination.Offset = 0 // Default offset
	if offset := string(ctx.QueryArgs().Peek("offset")); offset != "" {
		i, err := strconv.Atoi(offset)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid offset format: %w", err)
		}
		if i < 0 {
			return nil, nil, fmt.Errorf("offset cannot be negative")
		}
		pagination.Offset = i
	}

	// Sort parameters
	pagination.SortBy = "timestamp" // Default sort field
	if sortBy := string(ctx.QueryArgs().Peek("sort_by")); sortBy != "" {
		if sortBy == "timestamp" || sortBy == "latency" || sortBy == "cost" {
			pagination.SortBy = sortBy
		} else {
			return nil, nil, fmt.Errorf("invalid sort_by: must be 'timestamp', 'latency' or 'cost'")
		}
	}

	pagination.Order = "desc" // Default sort order
	if order := string(ctx.QueryArgs().Peek("order")); order != "" {
		if order == "asc" || order == "desc" {
			pagination.Order = order
		} else {
			return nil, nil, fmt.Errorf("invalid order: must be 'asc' or 'desc'")
		}
	}

	return filters, pagination, nil
}

// parseMCPFilters parses MCP tool log filters from query parameters (without pagination).
// Returns an error if any required parsing fails.
func parseMCPFilters(ctx *fasthttp.RequestCtx) (*logstore.MCPToolLogSearchFilters, error) {
	filters := &logstore.MCPToolLogSearchFilters{}
	filters.UserIDs = parseCommaSeparated(string(ctx.QueryArgs().Peek("user_ids")))
	filters.TeamIDs = parseCommaSeparated(string(ctx.QueryArgs().Peek("team_ids")))
	filters.CustomerIDs = parseCommaSeparated(string(ctx.QueryArgs().Peek("customer_ids")))
	filters.BusinessUnitIDs = parseCommaSeparated(string(ctx.QueryArgs().Peek("business_unit_ids")))
	entities, err := parseEntityFilter(ctx.QueryArgs())
	if err != nil {
		return nil, err
	}
	filters.EntityIDs = entities
	filters.ProjectIDs = parseCommaSeparated(string(ctx.QueryArgs().Peek("project_ids")))
	filters.DeviceIDs = parseCommaSeparated(string(ctx.QueryArgs().Peek("device_ids")))

	// Extract filters from query parameters
	if toolNames := string(ctx.QueryArgs().Peek("tool_names")); toolNames != "" {
		filters.ToolNames = parseCommaSeparated(toolNames)
	}
	if serverLabels := string(ctx.QueryArgs().Peek("server_labels")); serverLabels != "" {
		filters.ServerLabels = parseCommaSeparated(serverLabels)
	}
	if statuses := string(ctx.QueryArgs().Peek("status")); statuses != "" {
		filters.Status = parseCommaSeparated(statuses)
	}
	if virtualKeyIDs := string(ctx.QueryArgs().Peek("virtual_key_ids")); virtualKeyIDs != "" {
		filters.VirtualKeyIDs = parseCommaSeparated(virtualKeyIDs)
	}
	if llmRequestIDs := string(ctx.QueryArgs().Peek("llm_request_ids")); llmRequestIDs != "" {
		filters.LLMRequestIDs = parseCommaSeparated(llmRequestIDs)
	}
	parseMCPCorrelationFilters(ctx, filters)
	if userAgents := string(ctx.QueryArgs().Peek("user_agents")); userAgents != "" {
		filters.UserAgents = parseStringArrayParam(userAgents)
	}
	if apps := string(ctx.QueryArgs().Peek("apps")); apps != "" {
		filters.Apps = parseStringArrayParam(apps)
	}
	var timeParseErr error
	if startTime := string(ctx.QueryArgs().Peek("start_time")); startTime != "" {
		t, err := time.Parse(time.RFC3339Nano, startTime)
		if err != nil {
			timeParseErr = fmt.Errorf("invalid start_time format: %w", err)
		} else {
			filters.StartTime = &t
		}
	}
	if endTime := string(ctx.QueryArgs().Peek("end_time")); endTime != "" {
		t, err := time.Parse(time.RFC3339Nano, endTime)
		if err != nil {
			if timeParseErr == nil {
				timeParseErr = fmt.Errorf("invalid end_time format: %w", err)
			}
		} else {
			filters.EndTime = &t
		}
	}
	if period := string(ctx.QueryArgs().Peek("period")); period != "" {
		if start, end := ResolvePeriod(period, string(ctx.QueryArgs().Peek("timezone"))); start != nil {
			filters.StartTime = start
			filters.EndTime = end
			timeParseErr = nil
		}
	}
	if timeParseErr != nil {
		return nil, timeParseErr
	}
	if minLatency := string(ctx.QueryArgs().Peek("min_latency")); minLatency != "" {
		f, err := strconv.ParseFloat(minLatency, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid min_latency format: %w", err)
		}
		filters.MinLatency = &f
	}
	if maxLatency := string(ctx.QueryArgs().Peek("max_latency")); maxLatency != "" {
		val, err := strconv.ParseFloat(maxLatency, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid max_latency format: %w", err)
		}
		filters.MaxLatency = &val
	}
	if contentSearch := string(ctx.QueryArgs().Peek("content_search")); contentSearch != "" {
		filters.ContentSearch = contentSearch
	}

	return filters, nil
}

// ==================== MCP TOOL LOGGING HANDLERS ====================

// getMCPLogs handles GET /api/mcp-logs - Get MCP tool logs with filtering, search, and pagination via query parameters
func (h *LoggingHandler) getMCPLogs(ctx *fasthttp.RequestCtx) {
	filters, pagination, err := parseMCPFiltersAndPagination(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	result, err := h.logManager.SearchMCPToolLogs(ctx, filters, pagination)
	if err != nil {
		logger.Error("failed to search MCP tool logs: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Search failed: %v", err))
		return
	}

	// Collect unique virtual key IDs from the logs
	virtualKeyIDs := make(map[string]struct{})
	for _, log := range result.Logs {
		if log.VirtualKeyID != nil && *log.VirtualKeyID != "" {
			virtualKeyIDs[*log.VirtualKeyID] = struct{}{}
		}
	}

	toSlice := func(m map[string]struct{}) []string {
		if len(m) == 0 {
			return nil
		}
		out := make([]string, 0, len(m))
		for id := range m {
			out = append(out, id)
		}
		return out
	}

	// GetAllRedactedVirtualKeys reads every virtual key for an empty id list, so a
	// page whose logs name no virtual key skips the lookup.
	var redactedVirtualKeys []tables.TableVirtualKey
	if len(virtualKeyIDs) > 0 {
		redactedVirtualKeys = h.redactedKeysResolver.GetAllRedactedVirtualKeys(ctx, toSlice(virtualKeyIDs))
	}

	// Add virtual key to the result
	for i, log := range result.Logs {
		if log.VirtualKeyID != nil && log.VirtualKeyName != nil && *log.VirtualKeyID != "" && *log.VirtualKeyName != "" {
			result.Logs[i].VirtualKey = findRedactedVirtualKey(redactedVirtualKeys, *log.VirtualKeyID, *log.VirtualKeyName)
		}
	}

	SendJSON(ctx, result)
}

// getMCPLogByID handles GET /api/mcp-logs/{id} - Get a single MCP tool log entry by ID.
func (h *LoggingHandler) getMCPLogByID(ctx *fasthttp.RequestCtx) {
	id, ok := ctx.UserValue("id").(string)
	if !ok || strings.TrimSpace(id) == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "MCP log id is required")
		return
	}

	log, err := h.logManager.GetMCPToolLog(ctx, id)
	if err != nil {
		if errors.Is(err, logstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "MCP log not found")
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get MCP log: %v", err))
		return
	}
	if h.mcpLogRedactionMappingResolver != nil && log.RedactionMapping != "" {
		mapping, resolveErr := h.mcpLogRedactionMappingResolver.ResolveMCPLogRedactionMapping(ctx, log)
		if resolveErr != nil {
			logger.Error("failed to resolve redaction mapping for MCP log %s: %v", id, resolveErr)
		} else if mapping != nil && mapping.HasReplacements() {
			log.RevealRedactionMapping = mapping
		}
	}

	if log.VirtualKeyID != nil && log.VirtualKeyName != nil && *log.VirtualKeyID != "" && *log.VirtualKeyName != "" {
		redactedVirtualKeys := h.redactedKeysResolver.GetAllRedactedVirtualKeys(ctx, []string{*log.VirtualKeyID})
		log.VirtualKey = findRedactedVirtualKey(redactedVirtualKeys, *log.VirtualKeyID, *log.VirtualKeyName)
	}

	SendJSON(ctx, log)
}

// getMCPLogsStats handles GET /api/mcp-logs/stats - Get statistics for MCP tool logs with filtering
func (h *LoggingHandler) getMCPLogsStats(ctx *fasthttp.RequestCtx) {
	filters, err := parseMCPFilters(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	stats, err := h.logManager.GetMCPToolLogStats(ctx, filters)
	if err != nil {
		logger.Error("failed to get MCP tool log stats: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Stats calculation failed: %v", err))
		return
	}
	if stats == nil {
		logger.Error("MCP tool log stats returned no result")
		SendError(ctx, fasthttp.StatusInternalServerError, "Stats calculation returned no result")
		return
	}

	response := &MCPLogStatsResponse{MCPToolLogStats: *stats}

	// compare_to_previous adds the same stats for the immediately preceding window of equal length, as
	// /api/logs/stats does, so the metric strip can show the change against it. A window with no start
	// and end has nothing before it, and a failed comparison degrades to none.
	if compare := string(ctx.QueryArgs().Peek("compare_to_previous")); compare != "" {
		if enabled, parseErr := strconv.ParseBool(compare); parseErr == nil && enabled && filters.StartTime != nil && filters.EndTime != nil && filters.EndTime.After(*filters.StartTime) {
			previous, prevErr := h.logManager.GetMCPToolLogStats(ctx, previousMCPPeriodFilters(filters))
			switch {
			case prevErr != nil:
				logger.Warn("failed to get previous period MCP tool log stats: %v", prevErr)
			case previous != nil:
				response.Previous = previous
				response.HasPreviousPeriod = true
			}
		}
	}

	SendJSON(ctx, response)
}

// MCPLogStatsResponse is the GET /api/mcp-logs/stats payload: the current period's stats at the top level,
// with the preceding period's beside them when compare_to_previous was asked for, as LogStatsResponse.
type MCPLogStatsResponse struct {
	logstore.MCPToolLogStats
	Previous          *logstore.MCPToolLogStats `json:"previous,omitempty"`
	HasPreviousPeriod bool                      `json:"has_previous_period"`
}

// previousMCPPeriodFilters is previousPeriodFilters for MCP tool log filters: the same filter over the
// window of equal length that ends just before this one starts.
func previousMCPPeriodFilters(filters *logstore.MCPToolLogSearchFilters) *logstore.MCPToolLogSearchFilters {
	duration := filters.EndTime.Sub(*filters.StartTime)
	prevStart := filters.StartTime.Add(-duration)
	prevEnd := filters.StartTime.Add(-time.Nanosecond)

	prev := *filters
	prev.StartTime = &prevStart
	prev.EndTime = &prevEnd
	return &prev
}

// getMCPLogsFilterData handles GET /api/mcp-logs/filterdata - Get all unique filter data from MCP tool logs
func (h *LoggingHandler) getMCPLogsFilterData(ctx *fasthttp.RequestCtx) {
	hideDeletedVirtualKeys := h.shouldHideDeletedVirtualKeysInFilters()

	dims := parseFilterDimensions(string(ctx.QueryArgs().Peek("dimensions")), allMCPFilterDimensions)
	want := dimSet(dims)
	query := strings.TrimSpace(string(ctx.QueryArgs().Peek("q")))
	// Not narrowed by dimension like the LLM endpoint above: no mv_filter_* view
	// covers mcp_tool_logs, so every MCP dimension is a raw DISTINCT over the
	// 30-day window and all of them are worth caching.
	useCache := shouldUseFilterDataCache(ctx, query)

	var entry *filterDataCacheEntry
	if useCache {
		cacheKey := fmt.Sprintf("who=%s|hide_deleted=%v|dims=%s", filterDataCacheIdentity(ctx), hideDeletedVirtualKeys, strings.Join(dims, ","))
		var cached map[string]interface{}
		var ok bool
		entry, cached, ok = h.mcpFilterDataCache.load(cacheKey)
		if ok {
			SendJSON(ctx, cached)
			return
		}
	}
	released := false
	defer func() {
		if !released && entry != nil {
			h.mcpFilterDataCache.release(entry)
		}
	}()

	var (
		toolNames     []string
		serverLabels  []string
		apps          []string
		userAgents    []string
		virtualKeys   []logging.KeyPair
		users         []logging.KeyPair
		teams         []logging.KeyPair
		customers     []logging.KeyPair
		businessUnits []logging.KeyPair
		projects      []logging.KeyPair
		mu            sync.Mutex
	)

	// Run concurrently under the same cap as /api/logs/filterdata: a request naming no dimension
	// issues ten SELECT DISTINCTs.
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(filterDataFanOutLimit)

	if _, ok := want[mcpFilterDimToolNames]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableToolNames(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			toolNames = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[mcpFilterDimServerLabels]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableServerLabels(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			serverLabels = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[mcpFilterDimApps]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableMCPApps(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			apps = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[mcpFilterDimUserAgents]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableMCPUserAgents(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			userAgents = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[mcpFilterDimVirtualKeys]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableMCPVirtualKeys(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			virtualKeys = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[mcpFilterDimUsers]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableMCPUsers(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			users = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[mcpFilterDimTeams]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableMCPTeams(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			teams = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[mcpFilterDimCustomers]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableMCPCustomers(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			customers = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[mcpFilterDimBusinessUnits]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableMCPBusinessUnits(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			businessUnits = result
			mu.Unlock()
			return nil
		})
	}
	if _, ok := want[mcpFilterDimProjects]; ok {
		g.Go(func() error {
			result, err := h.logManager.GetAvailableMCPProjects(gCtx, defaultFilterDataLimit, query)
			if err != nil {
				return err
			}
			mu.Lock()
			projects = result
			mu.Unlock()
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		logger.Error("failed to get MCP filter data: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get MCP filter data: %v", err))
		return
	}

	var virtualKeysArray []tables.TableVirtualKey
	if _, ok := want[mcpFilterDimVirtualKeys]; ok {
		virtualKeyIDs := make([]string, len(virtualKeys))
		for i, key := range virtualKeys {
			virtualKeyIDs[i] = key.ID
		}

		// Skipped for an empty list: GetAllRedactedVirtualKeys would read every
		// virtual key, and with no MCP virtual keys there is nothing to resolve.
		redactedVirtualKeys := make(map[string]tables.TableVirtualKey)
		if len(virtualKeyIDs) > 0 {
			for _, virtualKey := range h.redactedKeysResolver.GetAllRedactedVirtualKeys(ctx, virtualKeyIDs) {
				redactedVirtualKeys[virtualKey.ID] = virtualKey
			}
		}

		for _, virtualKey := range virtualKeys {
			if _, ok := redactedVirtualKeys[virtualKey.ID]; !ok {
				if hideDeletedVirtualKeys {
					continue
				}
				redactedVirtualKeys[virtualKey.ID] = tables.TableVirtualKey{
					ID:   virtualKey.ID,
					Name: virtualKey.Name + " (deleted)",
				}
			}
		}

		virtualKeysArray = make([]tables.TableVirtualKey, 0, len(redactedVirtualKeys))
		for _, key := range redactedVirtualKeys {
			virtualKeysArray = append(virtualKeysArray, key)
		}
	}

	payload := make(map[string]interface{}, len(dims))
	if _, ok := want[mcpFilterDimToolNames]; ok {
		payload[mcpFilterDimToolNames] = toolNames
	}
	if _, ok := want[mcpFilterDimServerLabels]; ok {
		payload[mcpFilterDimServerLabels] = serverLabels
	}
	if _, ok := want[mcpFilterDimApps]; ok {
		payload[mcpFilterDimApps] = apps
	}
	if _, ok := want[mcpFilterDimUserAgents]; ok {
		payload[mcpFilterDimUserAgents] = userAgents
	}
	if _, ok := want[mcpFilterDimVirtualKeys]; ok {
		payload[mcpFilterDimVirtualKeys] = virtualKeysArray
	}
	if _, ok := want[mcpFilterDimUsers]; ok {
		payload[mcpFilterDimUsers] = users
	}
	if _, ok := want[mcpFilterDimTeams]; ok {
		payload[mcpFilterDimTeams] = teams
	}
	if _, ok := want[mcpFilterDimCustomers]; ok {
		payload[mcpFilterDimCustomers] = customers
	}
	if _, ok := want[mcpFilterDimBusinessUnits]; ok {
		payload[mcpFilterDimBusinessUnits] = businessUnits
	}
	if _, ok := want[mcpFilterDimProjects]; ok {
		payload[mcpFilterDimProjects] = projects
	}
	if useCache && entry != nil {
		h.mcpFilterDataCache.store(entry, payload)
		released = true
	}
	SendJSON(ctx, payload)
}

// deleteMCPLogs handles DELETE /api/mcp-logs - Delete MCP tool logs by their IDs
func (h *LoggingHandler) deleteMCPLogs(ctx *fasthttp.RequestCtx) {
	if isAuthBypassed(ctx) {
		SendError(ctx, fasthttp.StatusForbidden, "Deleting MCP tool logs requires an authenticated admin session; authentication was bypassed for this request")
		return
	}

	var req struct {
		IDs []string `json:"ids"`
	}
	if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid JSON")
		return
	}

	if len(req.IDs) == 0 {
		SendError(ctx, fasthttp.StatusBadRequest, "No log IDs provided")
		return
	}

	if err := h.logManager.DeleteMCPToolLogs(ctx, req.IDs); err != nil {
		logger.Error("failed to delete MCP tool logs: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to delete MCP tool logs")
		return
	}
	lib.RecordAuditChange(ctx, "mcp_logs.deleted", "mcp_logs", "mcp_logs", "MCP logs", auditDeletedIDs(req.IDs), nil)

	SendJSON(ctx, map[string]interface{}{
		"message": "MCP tool logs deleted successfully",
	})
}

// parseMCPHistogramFilters extracts time range and MCP-specific filters for histogram queries.
func parseMCPHistogramFilters(ctx *fasthttp.RequestCtx) (*logstore.MCPToolLogSearchFilters, error) {
	return parseMCPFilters(ctx)
}

// getMCPHistogram handles GET /api/mcp-logs/histogram - Get time-bucketed MCP tool call volume
func (h *LoggingHandler) getMCPHistogram(ctx *fasthttp.RequestCtx) {
	filters, err := parseMCPHistogramFilters(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	result, err := h.logManager.GetMCPHistogram(ctx, *filters, bucketSizeSeconds)
	if err != nil {
		logger.Error("failed to get MCP histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("MCP histogram calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// getMCPLatencyHistogram handles GET /api/mcp-logs/histogram/latency - Get time-bucketed latency percentiles
// of finished MCP tool calls, in the /api/logs/histogram/latency shape
func (h *LoggingHandler) getMCPLatencyHistogram(ctx *fasthttp.RequestCtx) {
	filters, err := parseMCPHistogramFilters(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	result, err := h.logManager.GetMCPLatencyHistogram(ctx, *filters, bucketSizeSeconds)
	if err != nil {
		logger.Error("failed to get MCP latency histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("MCP latency histogram calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// getMCPCostHistogram handles GET /api/mcp-logs/histogram/cost - Get time-bucketed MCP cost data
func (h *LoggingHandler) getMCPCostHistogram(ctx *fasthttp.RequestCtx) {
	filters, err := parseMCPHistogramFilters(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	bucketSizeSeconds := calculateBucketSize(filters.StartTime, filters.EndTime)

	result, err := h.logManager.GetMCPCostHistogram(ctx, *filters, bucketSizeSeconds)
	if err != nil {
		logger.Error("failed to get MCP cost histogram: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("MCP cost histogram calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}

// getMCPTopTools handles GET /api/mcp-logs/histogram/top-tools - Get top 10 MCP tools by call count
func (h *LoggingHandler) getMCPTopTools(ctx *fasthttp.RequestCtx) {
	filters, err := parseMCPHistogramFilters(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	result, err := h.logManager.GetMCPTopTools(ctx, *filters, 10)
	if err != nil {
		logger.Error("failed to get MCP top tools: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("MCP top tools calculation failed: %v", err))
		return
	}

	SendJSON(ctx, result)
}
