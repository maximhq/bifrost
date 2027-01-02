package logstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/objectstore"
)

// LogStoreType represents the type of log store.
type LogStoreType string

// LogStoreTypeSQLite is the type of log store for SQLite.
const (
	LogStoreTypeSQLite     LogStoreType = "sqlite"
	LogStoreTypePostgres   LogStoreType = "postgres"
	LogStoreTypeClickHouse LogStoreType = "clickhouse"
)

// CostUpdate is the repriced cost for a single log row, applied in bulk by
// BulkUpdateCost. It carries the per-category split alongside the total so a
// reprice keeps the denormalized input/output/additional cost columns in sync
// with the cost column (they otherwise go stale on recompute). Input + Output +
// Additional == Total, mirroring schemas.BifrostCost.
type CostUpdate struct {
	Total      float64
	Input      float64
	Output     float64
	Additional float64
}

// CostUpdateFromBreakdown builds a CostUpdate from a cost breakdown, falling back
// to attributing an unsplit total to the input side (mirrors the SerializeFields
// reconciliation for opaque provider totals).
func CostUpdateFromBreakdown(bd *schemas.BifrostCost) CostUpdate {
	if bd == nil {
		return CostUpdate{}
	}
	u := CostUpdate{
		Total:      bd.TotalCost,
		Input:      bd.InputCost,
		Output:     bd.OutputCost,
		Additional: bd.AdditionalCost,
	}
	if u.Input == 0 && u.Output == 0 && u.Additional == 0 && u.Total > 0 {
		u.Input = u.Total
	}
	return u
}

type lookupContextKey string

// LogTimestampContextKey carries the time.Time of the row a FindByID call
// addresses, as an earlier list response reported it. It is a hint only:
// stores whose sort key leads with timestamp use it to prune the lookup and
// fall back to the id alone when no row matches near it.
const LogTimestampContextKey lookupContextKey = "logstore-log-timestamp"

// logTimestampFromContext returns the FindByID timestamp hint, if any.
func logTimestampFromContext(ctx context.Context) (time.Time, bool) {
	if ctx == nil {
		return time.Time{}, false
	}
	ts, ok := ctx.Value(LogTimestampContextKey).(time.Time)
	return ts, ok && !ts.IsZero()
}

// withLogTimestamp attaches ts as the row timestamp hint (LogTimestampContextKey)
// when it is set, so a store can bound the id lookup an update or read makes.
func withLogTimestamp(ctx context.Context, ts time.Time) context.Context {
	if ts.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, LogTimestampContextKey, ts)
}

// LogStore is the interface for the log store.
type LogStore interface {
	// WarpConversationStore is Warp's saved-chat surface. Transcripts live here
	// rather than in the config store because they are user-generated content
	// that grows with use, not settings an install depends on.
	WarpConversationStore
	// WarpTopicStore is where Warp's topics, and each request's place among
	// them, are kept. See warptopics.go.
	WarpTopicStore
	// ComplexitySuggestionStore is where the complexity router's phrase
	// suggestions, and the runs that wrote them, are kept. See
	// complexitysuggestions.go.
	ComplexitySuggestionStore

	Ping(ctx context.Context) error
	Create(ctx context.Context, entry *Log) error
	CreateIfNotExists(ctx context.Context, entry *Log) error
	BatchCreateIfNotExists(ctx context.Context, entries []*Log) error
	FindByID(ctx context.Context, id string) (*Log, error)
	IsLogEntryPresent(ctx context.Context, id string) (bool, error)
	FindFirst(ctx context.Context, query any, fields ...string) (*Log, error)
	FindAll(ctx context.Context, query any, fields ...string) ([]*Log, error)
	FindAllDistinct(ctx context.Context, query any, fields ...string) ([]*Log, error)
	HasLogs(ctx context.Context) (bool, error)
	SearchLogs(ctx context.Context, filters SearchFilters, pagination PaginationOptions) (*SearchResult, error)
	// SearchLogsForBilling is SearchLogs projected for cost recomputation: exactly the
	// columns pricing reads and nothing else, with each modality payload pulled only
	// for the request types that bill on it.
	//
	// It does NOT hydrate offloaded payloads — that would put every row's payload in
	// memory at once. Callers walk the result in BillingHydrationChunkSize slices,
	// calling HydrateBillingChunk and then ReleaseBillingPayloads on each.
	SearchLogsForBilling(ctx context.Context, filters SearchFilters, pagination PaginationOptions) (*SearchResult, error)
	// HydrateBillingChunk restores offloaded pricing inputs for a small slice of rows.
	// It skips rows that already carry everything pricing needs, so a store with
	// nothing offloaded performs no I/O at all.
	//
	// BillingHydrationResult.Unpriceable carries the IDs whose inputs could not be
	// recovered — for example, a missing object or unavailable object storage. Callers
	// must skip those rather than price them: the
	// denormalized fallback usage omits the cache breakdown, and pricing it charges
	// every cached token at the full input rate. Hydrated carries the IDs actually
	// fetched, which are the only rows worth passing to BulkBackfillBillingPayloads.
	//
	// Pass at most BillingHydrationChunkSize rows and release them before requesting
	// more; the whole point is to bound how many payloads are resident at once.
	HydrateBillingChunk(ctx context.Context, logs []*Log) (BillingHydrationResult, error)
	// BulkBackfillBillingPayloads writes pricing inputs recovered from object storage
	// back into their rows, so a later recompute reads them from the database instead
	// of fetching the object again.
	//
	// This makes recompute self-healing: the first pass over a window pays the object
	// fetches, and every pass after it is served entirely from the DB. It is
	// opportunistic by design — only rows that were actually fetched get backfilled, so
	// there is no table-wide migration and no scan.
	//
	// Callers should treat a failure as non-fatal: the cost update is the job's real
	// output, and a missed backfill only means the next run fetches again.
	BulkBackfillBillingPayloads(ctx context.Context, updates map[string]BillingPayloadBackfill) error
	GetSessionLogs(ctx context.Context, sessionID string, pagination PaginationOptions) (*SessionDetailResult, error)
	GetSessionSummary(ctx context.Context, sessionID string) (*SessionSummaryResult, error)
	GetStats(ctx context.Context, filters SearchFilters) (*SearchStats, error)
	GetHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*HistogramResult, error)
	GetTokenHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*TokenHistogramResult, error)
	GetCostHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*CostHistogramResult, error)
	GetModelHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ModelHistogramResult, error)
	GetLatencyHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*LatencyHistogramResult, error)
	GetProviderCostHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderCostHistogramResult, error)
	GetProviderTokenHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderTokenHistogramResult, error)
	GetProviderLatencyHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderLatencyHistogramResult, error)
	// GetThroughputHistogram returns time-bucketed token-generation throughput (tokens/sec).
	GetThroughputHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ThroughputHistogramResult, error)
	// GetProviderThroughputHistogram returns time-bucketed tokens/sec with provider breakdown.
	GetProviderThroughputHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderThroughputHistogramResult, error)
	GetModelRankings(ctx context.Context, filters SearchFilters) (*ModelRankingResult, error)
	GetUserRankings(ctx context.Context, filters SearchFilters) (*UserRankingResult, error)
	// GetUserSpend returns each user's total cost inside the filter window in one
	// query: no previous-period comparison, no ordering, no row limit. It is the cheap
	// read for jobs that rank every user by spend.
	GetUserSpend(ctx context.Context, filters SearchFilters) ([]UserSpendEntry, error)
	GetDimensionRankings(ctx context.Context, filters SearchFilters, dimension RankingDimension) (*DimensionRankingResult, error)
	// GetDimensionUsage returns each entity's requests, tokens and cost on a rollup
	// dimension in one read, attributed exactly as GetDimensionRankings attributes
	// them. It skips what the rankings add for the dashboard (ordering, row limit,
	// request totals, the "Other" bucket); with compare set, the same read covers
	// the previous window and fills each entry's Trend.
	GetDimensionUsage(ctx context.Context, filters SearchFilters, dimension RankingDimension, compare bool) ([]DimensionUsageEntry, error)
	// GetDimensionModelUsage returns requests and cost per (entity, model,
	// provider) on a rollup dimension in one read, for callers that need the model
	// mix of many entities at once.
	GetDimensionModelUsage(ctx context.Context, filters SearchFilters, dimension RankingDimension) ([]DimensionModelUsageEntry, error)
	// GetEntityUsage returns requests, tokens and cost per record of one entity type, grouped over
	// each log's entity_ids, so any entity type is priced. Empty ids reads every record of the type.
	GetEntityUsage(ctx context.Context, filters SearchFilters, entityType string, ids []string, compare bool) ([]DimensionUsageEntry, error)
	// GetEntityModelUsage returns requests and cost per (record, model, provider) for one entity type.
	GetEntityModelUsage(ctx context.Context, filters SearchFilters, entityType string, ids []string) ([]DimensionModelUsageEntry, error)
	// GetDimensionCostHistogram returns time-bucketed cost data grouped by the specified dimension (e.g., team_id, customer_id).
	GetDimensionCostHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64, dimension HistogramDimension) (*DimensionCostHistogramResult, error)
	// GetDimensionTokenHistogram returns time-bucketed token usage grouped by the specified dimension.
	GetDimensionTokenHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64, dimension HistogramDimension) (*DimensionTokenHistogramResult, error)
	// GetDimensionLatencyHistogram returns time-bucketed latency percentiles grouped by the specified dimension.
	GetDimensionLatencyHistogram(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64, dimension HistogramDimension) (*DimensionLatencyHistogramResult, error)
	// GetNodeUsageAfter filters actual-reset windows and returns cumulative usage after the stable
	// cursor. When the cursor has both timestamp and log ID, rows with the same
	// timestamp but greater log ID are included to avoid skipping same-timestamp rows.
	GetNodeUsageAfter(ctx context.Context, nodeID string, cursor NodeUsageCursor, windows NodeUsageWindows) (*NodeUsageAggregate, error)
	Update(ctx context.Context, id string, entry any) error
	// BatchUpdate applies the non-zero fields of each entry onto the existing row
	// with that ID; rows that do not exist are skipped, never inserted.
	// content_hidden is the exception: it is always written from the entry, since
	// it carries the request's final visibility decision and must be able to
	// clear a flag saved earlier.
	BatchUpdate(ctx context.Context, entries []*Log) error
	BulkUpdateCost(ctx context.Context, updates map[string]CostUpdate) error
	Flush(ctx context.Context, since time.Time) error
	Close(ctx context.Context) error
	DeleteLog(ctx context.Context, id string) error
	DeleteLogs(ctx context.Context, ids []string) error
	DeleteLogsBatch(ctx context.Context, cutoff time.Time, batchSize int) (deletedCount int64, err error)
	// RetentionInterval is how often the retention cleaner runs; it lives here so wrappers that embed LogStore forward it.
	RetentionInterval() time.Duration

	CreateUserAgentMapping(ctx context.Context, mapping *UserAgentMapping) error
	UpdateUserAgentMapping(ctx context.Context, id string, mapping *UserAgentMapping) error
	DeleteUserAgentMapping(ctx context.Context, id string) error
	ListUserAgentMappings(ctx context.Context, activeOnly bool) ([]UserAgentMapping, error)

	// Distinct value methods for filter data
	GetDistinctModels(ctx context.Context, limit int, query string) ([]string, error)
	GetDistinctAliases(ctx context.Context, limit int, query string) ([]string, error)
	GetDistinctKeyPairs(ctx context.Context, idCol, nameCol string, limit int, query string) ([]KeyPairResult, error)
	GetDistinctRoutingEngines(ctx context.Context, limit int, query string) ([]string, error)
	// GetDistinctToolCallNames returns distinct function names that responses called, for the "Tool calls" filter.
	GetDistinctToolCallNames(ctx context.Context, limit int, query string) ([]string, error)
	// GetDistinctEntityIDs returns the distinct records recent logs are attributed to, as
	// "<entity_type>:<id>", from entity_ids.
	GetDistinctEntityIDs(ctx context.Context, limit int, query string) ([]string, error)
	GetDistinctStopReasons(ctx context.Context, limit int, query string) ([]string, error)
	// GetDistinctUserAgents returns distinct raw User-Agent strings from logs for the "App" filter.
	GetDistinctUserAgents(ctx context.Context, limit int, query string) ([]string, error)
	// GetDistinctApps returns distinct backend-detected app labels from logs.
	GetDistinctApps(ctx context.Context, limit int, query string) ([]string, error)
	GetDistinctMetadataKeys(ctx context.Context, limit int, query string) (map[string][]string, error)

	// MCP Tool Log histogram methods
	GetMCPHistogram(ctx context.Context, filters MCPToolLogSearchFilters, bucketSizeSeconds int64) (*MCPHistogramResult, error)
	// GetMCPLatencyHistogram returns time-bucketed latency percentiles of finished MCP tool calls.
	GetMCPLatencyHistogram(ctx context.Context, filters MCPToolLogSearchFilters, bucketSizeSeconds int64) (*LatencyHistogramResult, error)
	GetMCPCostHistogram(ctx context.Context, filters MCPToolLogSearchFilters, bucketSizeSeconds int64) (*MCPCostHistogramResult, error)
	GetMCPTopTools(ctx context.Context, filters MCPToolLogSearchFilters, limit int) (*MCPTopToolsResult, error)
	// GetMCPToolCountsByDimension returns how many distinct tools each user,
	// team, customer or business unit called, in one read.
	GetMCPToolCountsByDimension(ctx context.Context, filters MCPToolLogSearchFilters, dimension RankingDimension) (map[string]int, error)
	// GetMCPToolCountsByEntity returns how many distinct tools each record of one entity type called.
	GetMCPToolCountsByEntity(ctx context.Context, filters MCPToolLogSearchFilters, entityType string, ids []string) (map[string]int, error)

	// MCP Tool Log methods
	CreateMCPToolLog(ctx context.Context, entry *MCPToolLog) error
	BatchCreateMCPToolLogsIfNotExists(ctx context.Context, entries []*MCPToolLog) error
	FindMCPToolLog(ctx context.Context, id string) (*MCPToolLog, error)
	UpdateMCPToolLog(ctx context.Context, id string, entry any) error
	SearchMCPToolLogs(ctx context.Context, filters MCPToolLogSearchFilters, pagination PaginationOptions) (*MCPToolLogSearchResult, error)
	GetMCPToolLogStats(ctx context.Context, filters MCPToolLogSearchFilters) (*MCPToolLogStats, error)
	HasMCPToolLogs(ctx context.Context) (bool, error)
	DeleteMCPToolLogs(ctx context.Context, ids []string) error
	// DeleteMCPToolLogsBatch deletes up to batchSize MCP tool logs older than
	// cutoff, oldest first, for the retention cleaner (see LogsCleaner).
	DeleteMCPToolLogsBatch(ctx context.Context, cutoff time.Time, batchSize int) (deletedCount int64, err error)
	FlushMCPToolLogs(ctx context.Context, since time.Time) error
	GetAvailableToolNames(ctx context.Context, limit int, query string) ([]string, error)
	GetAvailableServerLabels(ctx context.Context, limit int, query string) ([]string, error)
	// GetAvailableMCPUserAgents returns distinct raw User-Agent strings from MCP tool logs for the "App" filter.
	GetAvailableMCPUserAgents(ctx context.Context, limit int, query string) ([]string, error)
	// GetAvailableMCPApps returns distinct backend-detected app labels from MCP tool logs.
	GetAvailableMCPApps(ctx context.Context, limit int, query string) ([]string, error)
	GetAvailableMCPVirtualKeys(ctx context.Context, limit int, query string) ([]MCPToolLog, error)
	// GetDistinctMCPKeyPairs returns one MCP tool log dimension's id/name pairs for the filter sidebar.
	GetDistinctMCPKeyPairs(ctx context.Context, idCol, nameCol string, limit int, query string) ([]KeyPairResult, error)

	// Agent Gateway log methods.
	BatchCreateAgentLogsIfNotExists(ctx context.Context, entries []*AgentLog) ([]string, error)
	// ReconcileAgentCorrelation fills missing task and context IDs from persisted
	// rows related to the inserted entries. Existing values are never changed.
	ReconcileAgentCorrelation(ctx context.Context, entries []*AgentLog) error
	FindAgentLog(ctx context.Context, id string) (*AgentLog, error)
	FindAgentLogsForDeletion(ctx context.Context, ids []string) ([]*AgentLog, error)
	ListAgentLogHistory(ctx context.Context, filter AgentLogHistoryFilter, pagination PaginationOptions) (*AgentLogHistoryResult, error)
	ListAgentLogOperations(ctx context.Context, filter AgentLogHistoryFilter, pagination PaginationOptions) (*AgentLogOperationResult, error)
	FindAgentLogOperation(ctx context.Context, id string) (*AgentLogOperation, error)
	GetAgentLogStats(ctx context.Context, filter AgentLogHistoryFilter) (*AgentLogStats, error)
	GetAgentHistogram(ctx context.Context, filter AgentLogHistoryFilter, bucketSizeSeconds int64) (*AgentHistogramResult, error)
	GetAgentTopAgents(ctx context.Context, filter AgentLogHistoryFilter, limit int) (*AgentTopAgentsResult, error)
	GetAgentFilterData(ctx context.Context, dimensions []string, limit int, query string) (*AgentFilterData, error)
	UpdateAgentLog(ctx context.Context, id string, entry any) error
	// DeleteAgentLogs deletes the identified rows together with every row sharing
	// their request IDs, so an operation's correlated stream events never
	// outlive the aggregate request row shown in the UI.
	DeleteAgentLogs(ctx context.Context, ids []string) error
	FlushAgentLogs(ctx context.Context, since time.Time) error

	// Relay log methods (Relay Logs).
	BatchCreateRelayLogsIfNotExists(ctx context.Context, entries []*RelayLog) ([]string, error)
	FindRelayLog(ctx context.Context, id string) (*RelayLog, error)
	FindRelayLogsForDeletion(ctx context.Context, ids []string) ([]*RelayLog, error)
	UpdateRelayLog(ctx context.Context, id string, updates map[string]any) error
	SearchRelayLogs(ctx context.Context, filters RelayLogFilters, pagination PaginationOptions) (*RelayLogSearchResult, error)
	GetRelayLogStats(ctx context.Context, filters RelayLogFilters) (*RelayLogStats, error)
	GetRelayHistogram(ctx context.Context, filters RelayLogFilters, bucketSizeSeconds int64) (*RelayHistogramResult, error)
	GetRelayLatencyHistogram(ctx context.Context, filters RelayLogFilters, bucketSizeSeconds int64) (*LatencyHistogramResult, error)
	GetRelayTopEndpoints(ctx context.Context, filters RelayLogFilters, limit int) (*RelayTopResults, error)
	GetRelayFilterData(ctx context.Context, dimensions []string, limit int, search string) (*RelayFilterData, error)
	HasRelayLogs(ctx context.Context) (bool, error)
	DeleteRelayLogs(ctx context.Context, ids []string) error
	DeleteRelayLogsBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error)
	FlushRelayLogs(ctx context.Context, since time.Time) error

	// Async Job methods
	CreateAsyncJob(ctx context.Context, job *AsyncJob) error
	FindAsyncJobByID(ctx context.Context, id string) (*AsyncJob, error)
	UpdateAsyncJob(ctx context.Context, id string, updates map[string]interface{}) error
	DeleteExpiredAsyncJobs(ctx context.Context) (int64, error)
	DeleteStaleAsyncJobs(ctx context.Context, staleSince time.Time) (int64, error)

	// Webhook Delivery methods
	CreateWebhookDelivery(ctx context.Context, delivery *WebhookDelivery) error
	FindWebhookDeliveryByID(ctx context.Context, id string) (*WebhookDelivery, error)
	SearchWebhookDeliveries(ctx context.Context, filters *WebhookDeliverySearchFilters, pagination PaginationOptions) (*WebhookDeliverySearchResult, error)
	DeleteExpiredWebhookDeliveries(ctx context.Context) (int64, error)
}

// NewLogStore creates a new log store based on the configuration.
// When ObjectStorage is configured, the returned store is wrapped with a
// HybridLogStore that offloads payloads to S3-compatible object storage.
func NewLogStore(ctx context.Context, config *Config, logger schemas.Logger) (LogStore, error) {
	if config == nil {
		return nil, fmt.Errorf("logstore: config is nil")
	}
	if err := config.ValidateRoutes(); err != nil {
		return nil, fmt.Errorf("logstore: %w", err)
	}
	if len(config.ObjectStorageRoutes) > 0 && config.ObjectStorage == nil {
		return nil, fmt.Errorf("logstore: object_storage_routes require object_storage")
	}
	if err := validateRouteDestinations(config.ObjectStorage, config.ObjectStoragePeers, config.ObjectStorageRoutes); err != nil {
		return nil, fmt.Errorf("logstore: %w", err)
	}

	if err := config.ValidateObjectStoragePeers(); err != nil {
		return nil, err
	}

	var inner LogStore
	var err error

	switch config.Type {
	case LogStoreTypeSQLite:
		if sqliteConfig, ok := config.Config.(*SQLiteConfig); ok {
			inner, err = newSqliteLogStore(ctx, sqliteConfig, logger)
		} else {
			return nil, fmt.Errorf("invalid sqlite config: %T", config.Config)
		}
	case LogStoreTypePostgres:
		if postgresConfig, ok := config.Config.(*PostgresConfig); ok {
			inner, err = newPostgresLogStore(ctx, postgresConfig, logger)
		} else {
			return nil, fmt.Errorf("invalid postgres config: %T", config.Config)
		}
	case LogStoreTypeClickHouse:
		if clickhouseConfig, ok := config.Config.(*ClickHouseConfig); ok {
			inner, err = newClickHouseLogStore(ctx, clickhouseConfig, config.RetentionDays, logger)
		} else {
			return nil, fmt.Errorf("invalid clickhouse config: %T", config.Config)
		}
	default:
		return nil, fmt.Errorf("unsupported log store type: %s", config.Type)
	}
	if err != nil {
		return nil, err
	}

	// Optionally wrap with hybrid decorator for object storage offloading.
	if config.ObjectStorage != nil {
		objStore, objErr := objectstore.NewObjectStore(ctx, config.ObjectStorage, logger)
		if objErr != nil {
			_ = inner.Close(ctx)
			return nil, fmt.Errorf("failed to create object store: %w", objErr)
		}
		if err := objStore.Ping(ctx); err != nil {
			_ = objStore.Close()
			_ = inner.Close(ctx)
			return nil, fmt.Errorf("failed to ping object store: %w", err)
		}
		peers, peerErr := newPeerObjectTargets(ctx, config.ObjectStoragePeers, logger)
		if peerErr != nil {
			_ = objStore.Close()
			_ = inner.Close(ctx)
			return nil, peerErr
		}
		hybrid := newHybridLogStore(inner, objStore, config.ObjectStorage.GetPrefix(), logger, config.ObjectStorageExcludeFields, config.ObjectStorageExcludeRequestTypes)
		hybrid.id = config.ObjectStorage.ID
		hybrid.setObjectFormat(config.ObjectStorage.ResolvedFormat(), config.ObjectStorage.ResolvedCompression())
		hybrid.singleFormat = config.ObjectStorage.Type == objectstore.StoreTypeGCS // gcs rejects parquet, so no object is ever in the other format
		hybrid.peers = peers
		routes, routeErr := openMirrorRoutes(ctx, config.ObjectStorageRoutes, logger)
		if routeErr != nil {
			_ = hybrid.Close(ctx)
			return nil, fmt.Errorf("logstore: %w", routeErr)
		}
		hybrid.mirror = newObjectMirror(routes, logger)
		return hybrid, nil
	}
	return inner, nil
}

// newPeerObjectTargets opens the peer stores. A peer that fails its ping is still kept: its rows read as
// missing payloads until it is reachable, rather than keeping this node from starting.
func newPeerObjectTargets(ctx context.Context, configs []*objectstore.Config, logger schemas.Logger) (map[string]*objectTarget, error) {
	if len(configs) == 0 {
		return nil, nil
	}
	peers := make(map[string]*objectTarget, len(configs))
	for _, cfg := range configs {
		objStore, err := objectstore.NewObjectStore(ctx, cfg, logger)
		if err != nil {
			for _, p := range peers {
				_ = p.objects.Close()
			}
			return nil, fmt.Errorf("failed to create peer object store %q: %w", cfg.ID, err)
		}
		if err := probePeerObjectStore(ctx, objStore, cfg.GetPrefix(), peerProbeTimeout); err != nil {
			logger.Warn("objectstore: peer object store %q is not reachable yet: %v", cfg.ID, err)
		}
		t := &objectTarget{id: cfg.ID, objects: objStore, prefix: cfg.GetPrefix(), singleFormat: cfg.Type == objectstore.StoreTypeGCS}
		t.setObjectFormat(cfg.ResolvedFormat(), cfg.ResolvedCompression())
		peers[cfg.ID] = t
	}
	return peers, nil
}

// peerProbeTimeout bounds the startup read against each peer, so a peer that accepts connections and
// never answers costs startup at most this long before it is logged as unreachable.
const peerProbeTimeout = 10 * time.Second

// probePeerObjectStore checks that a peer store answers reads within timeout. Ping is not used: the GCS
// and Azure stores prove write access by uploading an object, and a peer is only ever read from and
// deleted from, so credentials scoped that way would fail it. A read under the peer's prefix that comes
// back not-found proves the bucket is reachable with the access reads need.
func probePeerObjectStore(ctx context.Context, store objectstore.ObjectStore, prefix string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	key := "__bifrost_peer_probe__/" + uuid.NewString()
	if prefix != "" {
		key = strings.TrimSuffix(prefix, "/") + "/" + key
	}
	if _, err := store.Get(ctx, key); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
		return fmt.Errorf("objectstore: peer probe read %s: %w", key, err)
	}
	return nil
}
