// Package logging provides utility functions and interfaces for the GORM-based logging plugin
package logging

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/streaming"
)

// KeyPair represents an ID-Name pair for keys
type KeyPair struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// LogManager defines the main interface that combines all logging functionality
type LogManager interface {
	// GetLog retrieves a single log entry by ID (includes all fields, including raw_request/raw_response)
	GetLog(ctx context.Context, id string) (*logstore.Log, error)

	// Search searches for log entries based on filters and pagination
	Search(ctx context.Context, filters *logstore.SearchFilters, pagination *logstore.PaginationOptions) (*logstore.SearchResult, error)

	// GetSessionLogs returns paginated logs for a single parent_request_id session.
	GetSessionLogs(ctx context.Context, sessionID string, pagination *logstore.PaginationOptions) (*logstore.SessionDetailResult, error)

	// GetSessionSummary returns aggregate totals for a single parent_request_id session.
	GetSessionSummary(ctx context.Context, sessionID string) (*logstore.SessionSummaryResult, error)

	// MoveSessionVirtualKey re-attributes a session's logs from one virtual key to another.
	MoveSessionVirtualKey(ctx context.Context, req logstore.SessionMoveRequest) (*logstore.SessionMoveResult, error)

	// GetStats calculates statistics for logs matching the given filters
	GetStats(ctx context.Context, filters *logstore.SearchFilters) (*logstore.SearchStats, error)

	// GetHistogram returns time-bucketed request counts for the given filters
	GetHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.HistogramResult, error)

	// GetTokenHistogram returns time-bucketed token usage for the given filters
	GetTokenHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.TokenHistogramResult, error)

	// GetCostHistogram returns time-bucketed cost data with model breakdown for the given filters
	GetCostHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.CostHistogramResult, error)

	// GetModelHistogram returns time-bucketed model usage with success/error breakdown for the given filters
	GetModelHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ModelHistogramResult, error)

	// GetLatencyHistogram returns time-bucketed latency percentiles for the given filters
	GetLatencyHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.LatencyHistogramResult, error)

	// GetProviderCostHistogram returns time-bucketed cost data with provider breakdown for the given filters
	GetProviderCostHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderCostHistogramResult, error)

	// GetProviderTokenHistogram returns time-bucketed token usage with provider breakdown for the given filters
	GetProviderTokenHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderTokenHistogramResult, error)

	// GetProviderLatencyHistogram returns time-bucketed latency percentiles with provider breakdown for the given filters
	GetProviderLatencyHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderLatencyHistogramResult, error)

	// GetThroughputHistogram returns time-bucketed token-generation throughput (tokens/sec) for the given filters
	GetThroughputHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ThroughputHistogramResult, error)

	// GetProviderThroughputHistogram returns time-bucketed tokens/sec with provider breakdown for the given filters
	GetProviderThroughputHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderThroughputHistogramResult, error)

	// GetModelRankings returns models ranked by usage with trend comparison
	GetModelRankings(ctx context.Context, filters *logstore.SearchFilters) (*logstore.ModelRankingResult, error)

	// GetDimensionRankings returns entities ranked by usage grouped by the given dimension
	GetDimensionRankings(ctx context.Context, filters *logstore.SearchFilters, dimension logstore.RankingDimension) (*logstore.DimensionRankingResult, error)

	// Get the number of dropped requests
	GetDroppedRequests(ctx context.Context) int64

	// GetAvailableModels returns all unique models from logs
	GetAvailableModels(ctx context.Context, limit int, query string) ([]string, error)

	// GetAvailableAliases returns all unique alias values from logs
	GetAvailableAliases(ctx context.Context, limit int, query string) ([]string, error)

	// GetAvailableSelectedKeys returns all unique selected key ID-Name pairs from logs
	GetAvailableSelectedKeys(ctx context.Context, limit int, query string) ([]KeyPair, error)

	// GetAvailableVirtualKeys returns all unique virtual key ID-Name pairs from logs
	GetAvailableVirtualKeys(ctx context.Context, limit int, query string) ([]KeyPair, error)

	// GetAvailableModelRouters returns all unique model router ID-Name pairs from logs
	GetAvailableModelRouters(ctx context.Context, limit int, query string) ([]KeyPair, error)

	// GetAvailableRoutingEngines returns all unique routing engine types from logs
	GetAvailableRoutingEngines(ctx context.Context, limit int, query string) ([]string, error)

	// GetAvailableStopReasons returns all unique stop reason values from logs
	GetAvailableStopReasons(ctx context.Context, limit int, query string) ([]string, error)

	// GetAvailableToolCallNames returns all unique function names that responses called
	GetAvailableToolCallNames(ctx context.Context, limit int, query string) ([]string, error)

	// GetAvailableUserAgents returns all unique raw User-Agent strings from logs
	GetAvailableUserAgents(ctx context.Context, limit int, query string) ([]string, error)
	// GetAvailableApps returns all unique backend-detected app labels from logs
	GetAvailableApps(ctx context.Context, limit int, query string) ([]string, error)

	// GetAvailableTeams returns all unique team ID-Name pairs from logs
	GetAvailableTeams(ctx context.Context, limit int, query string) ([]KeyPair, error)

	// GetAvailableCustomers returns all unique customer ID-Name pairs from logs
	GetAvailableCustomers(ctx context.Context, limit int, query string) ([]KeyPair, error)

	// GetAvailableUsers returns all unique user IDs from logs
	GetAvailableUsers(ctx context.Context, limit int, query string) ([]KeyPair, error)

	// GetAvailableBusinessUnits returns all unique business unit ID-Name pairs from logs
	GetAvailableBusinessUnits(ctx context.Context, limit int, query string) ([]KeyPair, error)

	// GetAvailableProjects returns all unique project ID-Name pairs from logs
	GetAvailableProjects(ctx context.Context, limit int, query string) ([]KeyPair, error)

	// GetAvailableMetadataKeys returns distinct metadata keys and their values from recent logs
	GetAvailableMetadataKeys(ctx context.Context, limit int, query string) (map[string][]string, error)

	// GetDimensionCostHistogram returns time-bucketed cost data grouped by the specified dimension
	GetDimensionCostHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64, dimension logstore.HistogramDimension) (*logstore.DimensionCostHistogramResult, error)

	// GetDimensionTokenHistogram returns time-bucketed token usage grouped by the specified dimension
	GetDimensionTokenHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64, dimension logstore.HistogramDimension) (*logstore.DimensionTokenHistogramResult, error)

	// GetDimensionLatencyHistogram returns time-bucketed latency percentiles grouped by the specified dimension
	GetDimensionLatencyHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64, dimension logstore.HistogramDimension) (*logstore.DimensionLatencyHistogramResult, error)

	// DeleteLog deletes a log entry by its ID
	DeleteLog(ctx context.Context, id string) error

	// DeleteLogs deletes multiple log entries by their IDs
	DeleteLogs(ctx context.Context, ids []string) error

	// RecalculateCosts recomputes missing costs for logs matching the filters
	RecalculateCosts(ctx context.Context, filters *logstore.SearchFilters, limit int) (*RecalculateCostResult, error)
	// RecalculateCostsWithProgress recomputes missing costs and emits batch progress updates
	RecalculateCostsWithProgress(ctx context.Context, filters *logstore.SearchFilters, limit int, progress func(RecalculateCostProgress)) (*RecalculateCostResult, error)
	// BuildCostRecalcJobMeta counts the in-scope rows and returns the initial
	// metadata JSON for a background cost-recalculation job. The caller must have
	// already resolved any period into filters.StartTime/EndTime.
	BuildCostRecalcJobMeta(ctx context.Context, filters logstore.SearchFilters, missingCostOnly bool) (string, error)
	// RunCostRecalcJob executes one background cost-recalculation job, resuming
	// from the cursor in metaJSON and checkpointing after each batch. It returns
	// the final metadata JSON to persist.
	RunCostRecalcJob(ctx context.Context, metaJSON string, checkpoint func(string) error) (string, error)

	// MCP Tool Log methods
	// GetMCPToolLog retrieves a single MCP tool log entry by ID.
	GetMCPToolLog(ctx context.Context, id string) (*logstore.MCPToolLog, error)

	// SearchMCPToolLogs searches for MCP tool log entries based on filters and pagination
	SearchMCPToolLogs(ctx context.Context, filters *logstore.MCPToolLogSearchFilters, pagination *logstore.PaginationOptions) (*logstore.MCPToolLogSearchResult, error)

	// GetMCPToolLogStats calculates statistics for MCP tool logs matching the given filters
	GetMCPToolLogStats(ctx context.Context, filters *logstore.MCPToolLogSearchFilters) (*logstore.MCPToolLogStats, error)

	// GetAvailableToolNames returns all unique tool names from MCP tool logs
	GetAvailableToolNames(ctx context.Context, limit int, query string) ([]string, error)

	// GetAvailableServerLabels returns all unique server labels from MCP tool logs
	GetAvailableServerLabels(ctx context.Context, limit int, query string) ([]string, error)

	// GetAvailableMCPUserAgents returns all unique raw User-Agent strings from MCP tool logs
	GetAvailableMCPUserAgents(ctx context.Context, limit int, query string) ([]string, error)
	// GetAvailableMCPApps returns all unique backend-detected app labels from MCP tool logs
	GetAvailableMCPApps(ctx context.Context, limit int, query string) ([]string, error)

	// GetAvailableMCPVirtualKeys returns all unique virtual key ID-Name pairs from MCP tool logs
	GetAvailableMCPVirtualKeys(ctx context.Context, limit int, query string) ([]KeyPair, error)

	// GetAvailableMCPUsers returns the users ID-Name pairs from MCP tool logs
	GetAvailableMCPUsers(ctx context.Context, limit int, query string) ([]KeyPair, error)

	// GetAvailableMCPTeams returns the teams ID-Name pairs from MCP tool logs
	GetAvailableMCPTeams(ctx context.Context, limit int, query string) ([]KeyPair, error)

	// GetAvailableMCPCustomers returns the customers ID-Name pairs from MCP tool logs
	GetAvailableMCPCustomers(ctx context.Context, limit int, query string) ([]KeyPair, error)

	// GetAvailableMCPBusinessUnits returns the business units ID-Name pairs from MCP tool logs
	GetAvailableMCPBusinessUnits(ctx context.Context, limit int, query string) ([]KeyPair, error)

	// GetAvailableMCPProjects returns the projects ID-Name pairs from MCP tool logs
	GetAvailableMCPProjects(ctx context.Context, limit int, query string) ([]KeyPair, error)

	// GetMCPHistogram returns time-bucketed MCP tool call volume
	GetMCPHistogram(ctx context.Context, filters logstore.MCPToolLogSearchFilters, bucketSizeSeconds int64) (*logstore.MCPHistogramResult, error)

	// GetMCPLatencyHistogram returns time-bucketed latency percentiles of finished MCP tool calls
	GetMCPLatencyHistogram(ctx context.Context, filters logstore.MCPToolLogSearchFilters, bucketSizeSeconds int64) (*logstore.LatencyHistogramResult, error)

	// GetMCPCostHistogram returns time-bucketed MCP cost data
	GetMCPCostHistogram(ctx context.Context, filters logstore.MCPToolLogSearchFilters, bucketSizeSeconds int64) (*logstore.MCPCostHistogramResult, error)

	// GetMCPTopTools returns the top N MCP tools by call count
	GetMCPTopTools(ctx context.Context, filters logstore.MCPToolLogSearchFilters, limit int) (*logstore.MCPTopToolsResult, error)

	// DeleteMCPToolLogs deletes multiple MCP tool log entries by their IDs
	DeleteMCPToolLogs(ctx context.Context, ids []string) error

	ListUserAgentMappings(ctx context.Context) ([]logstore.UserAgentMapping, error)
	CreateUserAgentMapping(ctx context.Context, mapping *logstore.UserAgentMapping) (*logstore.UserAgentMapping, error)
	UpdateUserAgentMapping(ctx context.Context, id string, mapping *logstore.UserAgentMapping) (*logstore.UserAgentMapping, error)
	DeleteUserAgentMapping(ctx context.Context, id string) error
}

// PluginLogManager implements LogManager interface wrapping the plugin
type PluginLogManager struct {
	plugin *LoggerPlugin
}

func (p *PluginLogManager) GetLog(ctx context.Context, id string) (*logstore.Log, error) {
	return p.plugin.GetLog(ctx, id)
}

// LogStore returns the store the plugin writes to, for readers that need a
// surface the manager does not adapt, such as Warp's topic tables. Nil when
// the plugin has none.
func (p *PluginLogManager) LogStore() logstore.LogStore {
	if p == nil || p.plugin == nil {
		return nil
	}
	return p.plugin.store
}

func (p *PluginLogManager) Search(ctx context.Context, filters *logstore.SearchFilters, pagination *logstore.PaginationOptions) (*logstore.SearchResult, error) {
	if filters == nil || pagination == nil {
		return nil, fmt.Errorf("filters and pagination cannot be nil")
	}
	return p.plugin.SearchLogs(ctx, *filters, *pagination)
}

func (p *PluginLogManager) GetSessionLogs(ctx context.Context, sessionID string, pagination *logstore.PaginationOptions) (*logstore.SessionDetailResult, error) {
	if pagination == nil {
		return nil, fmt.Errorf("pagination cannot be nil")
	}
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("sessionID cannot be empty")
	}
	return p.plugin.GetSessionLogs(ctx, sessionID, *pagination)
}

func (p *PluginLogManager) GetSessionSummary(ctx context.Context, sessionID string) (*logstore.SessionSummaryResult, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("sessionID cannot be empty")
	}
	return p.plugin.GetSessionSummary(ctx, sessionID)
}

func (p *PluginLogManager) MoveSessionVirtualKey(ctx context.Context, req logstore.SessionMoveRequest) (*logstore.SessionMoveResult, error) {
	return p.plugin.MoveSessionVirtualKey(ctx, req)
}

func (p *PluginLogManager) GetStats(ctx context.Context, filters *logstore.SearchFilters) (*logstore.SearchStats, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetStats(ctx, *filters)
}

func (p *PluginLogManager) GetHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.HistogramResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetHistogram(ctx, *filters, bucketSizeSeconds)
}

func (p *PluginLogManager) GetTokenHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.TokenHistogramResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetTokenHistogram(ctx, *filters, bucketSizeSeconds)
}

func (p *PluginLogManager) GetCostHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.CostHistogramResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetCostHistogram(ctx, *filters, bucketSizeSeconds)
}

func (p *PluginLogManager) GetModelHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ModelHistogramResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetModelHistogram(ctx, *filters, bucketSizeSeconds)
}

func (p *PluginLogManager) GetLatencyHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.LatencyHistogramResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetLatencyHistogram(ctx, *filters, bucketSizeSeconds)
}

func (p *PluginLogManager) GetProviderCostHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderCostHistogramResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetProviderCostHistogram(ctx, *filters, bucketSizeSeconds)
}

func (p *PluginLogManager) GetProviderTokenHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderTokenHistogramResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetProviderTokenHistogram(ctx, *filters, bucketSizeSeconds)
}

func (p *PluginLogManager) GetProviderLatencyHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderLatencyHistogramResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetProviderLatencyHistogram(ctx, *filters, bucketSizeSeconds)
}

func (p *PluginLogManager) GetThroughputHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ThroughputHistogramResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetThroughputHistogram(ctx, *filters, bucketSizeSeconds)
}

func (p *PluginLogManager) GetProviderThroughputHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderThroughputHistogramResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetProviderThroughputHistogram(ctx, *filters, bucketSizeSeconds)
}

func (p *PluginLogManager) GetModelRankings(ctx context.Context, filters *logstore.SearchFilters) (*logstore.ModelRankingResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetModelRankings(ctx, *filters)
}

func (p *PluginLogManager) GetDimensionRankings(ctx context.Context, filters *logstore.SearchFilters, dimension logstore.RankingDimension) (*logstore.DimensionRankingResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetDimensionRankings(ctx, *filters, dimension)
}

func (p *PluginLogManager) GetDroppedRequests(ctx context.Context) int64 {
	return p.plugin.droppedRequests.Load()
}

// GetDroppedDuringMaintenance returns how many of the dropped requests were
// dropped while the writer was paused for another node's logstore migration.
func (p *PluginLogManager) GetDroppedDuringMaintenance(ctx context.Context) int64 {
	return p.plugin.droppedDuringMaintenance.Load()
}

// GetAvailableModels returns all unique models from logs
func (p *PluginLogManager) GetAvailableModels(ctx context.Context, limit int, query string) ([]string, error) {
	return p.plugin.GetAvailableModels(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableAliases(ctx context.Context, limit int, query string) ([]string, error) {
	return p.plugin.GetAvailableAliases(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableSelectedKeys(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	return p.plugin.GetAvailableSelectedKeys(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableVirtualKeys(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	return p.plugin.GetAvailableVirtualKeys(ctx, limit, query)
}

// GetAvailableModelRouters returns all unique model router ID-Name pairs from logs.
func (p *PluginLogManager) GetAvailableModelRouters(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	return p.plugin.GetAvailableModelRouters(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableRoutingEngines(ctx context.Context, limit int, query string) ([]string, error) {
	return p.plugin.GetAvailableRoutingEngines(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableStopReasons(ctx context.Context, limit int, query string) ([]string, error) {
	return p.plugin.GetAvailableStopReasons(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableToolCallNames(ctx context.Context, limit int, query string) ([]string, error) {
	return p.plugin.GetAvailableToolCallNames(ctx, limit, query)
}

// GetAvailableUserAgents returns distinct raw User-Agent strings from logs for the logs "App" filter.
func (p *PluginLogManager) GetAvailableUserAgents(ctx context.Context, limit int, query string) ([]string, error) {
	return p.plugin.GetAvailableUserAgents(ctx, limit, query)
}

// GetAvailableApps returns distinct backend-detected app labels from logs for the logs "App" filter.
func (p *PluginLogManager) GetAvailableApps(ctx context.Context, limit int, query string) ([]string, error) {
	return p.plugin.GetAvailableApps(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableTeams(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	return p.plugin.GetAvailableTeams(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableCustomers(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	return p.plugin.GetAvailableCustomers(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableUsers(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	return p.plugin.GetAvailableUsers(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableBusinessUnits(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	return p.plugin.GetAvailableBusinessUnits(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableProjects(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	return p.plugin.GetAvailableProjects(ctx, limit, query)
}

// GetDimensionCostHistogram returns time-bucketed cost data grouped by the specified dimension.
func (p *PluginLogManager) GetDimensionCostHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64, dimension logstore.HistogramDimension) (*logstore.DimensionCostHistogramResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetDimensionCostHistogram(ctx, *filters, bucketSizeSeconds, dimension)
}

// GetDimensionTokenHistogram returns time-bucketed token usage grouped by the specified dimension.
func (p *PluginLogManager) GetDimensionTokenHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64, dimension logstore.HistogramDimension) (*logstore.DimensionTokenHistogramResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetDimensionTokenHistogram(ctx, *filters, bucketSizeSeconds, dimension)
}

// GetDimensionLatencyHistogram returns time-bucketed latency percentiles grouped by the specified dimension.
func (p *PluginLogManager) GetDimensionLatencyHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64, dimension logstore.HistogramDimension) (*logstore.DimensionLatencyHistogramResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.GetDimensionLatencyHistogram(ctx, *filters, bucketSizeSeconds, dimension)
}

func (p *PluginLogManager) GetAvailableMetadataKeys(ctx context.Context, limit int, query string) (map[string][]string, error) {
	if p.plugin == nil || p.plugin.store == nil {
		return map[string][]string{}, nil
	}
	return p.plugin.store.GetDistinctMetadataKeys(ctx, limit, query)
}

// DeleteLog deletes a log from the log store
func (p *PluginLogManager) DeleteLog(ctx context.Context, id string) error {
	if p.plugin == nil || p.plugin.store == nil {
		return fmt.Errorf("log store not initialized")
	}
	// A partial delete removed the log, so subscribers still hear of it.
	err := p.plugin.store.DeleteLog(ctx, id)
	if err != nil && !errors.Is(err, logstore.ErrPartialLogDelete) {
		return err
	}
	p.plugin.notifyLogDeleteCallbacks(ctx, []string{id})
	return err
}

// DeleteLogs deletes multiple logs from the log store
func (p *PluginLogManager) DeleteLogs(ctx context.Context, ids []string) error {
	if p.plugin == nil || p.plugin.store == nil {
		return fmt.Errorf("log store not initialized")
	}
	// A partial delete removed the logs, so subscribers still hear of it.
	err := p.plugin.store.DeleteLogs(ctx, ids)
	if err != nil && !errors.Is(err, logstore.ErrPartialLogDelete) {
		return err
	}
	p.plugin.notifyLogDeleteCallbacks(ctx, ids)
	return err
}

func (p *PluginLogManager) RecalculateCosts(ctx context.Context, filters *logstore.SearchFilters, limit int) (*RecalculateCostResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.RecalculateCosts(ctx, *filters, limit)
}

func (p *PluginLogManager) RecalculateCostsWithProgress(ctx context.Context, filters *logstore.SearchFilters, limit int, progress func(RecalculateCostProgress)) (*RecalculateCostResult, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.RecalculateCostsWithProgress(ctx, *filters, limit, progress)
}

func (p *PluginLogManager) BuildCostRecalcJobMeta(ctx context.Context, filters logstore.SearchFilters, missingCostOnly bool) (string, error) {
	if p.plugin == nil {
		return "", fmt.Errorf("logging plugin not initialized")
	}
	return p.plugin.BuildCostRecalcJobMeta(ctx, filters, missingCostOnly)
}

func (p *PluginLogManager) RunCostRecalcJob(ctx context.Context, metaJSON string, checkpoint func(string) error) (string, error) {
	if p.plugin == nil {
		return metaJSON, fmt.Errorf("logging plugin not initialized")
	}
	return p.plugin.RunCostRecalcJob(ctx, metaJSON, checkpoint)
}

// GetMCPToolLog retrieves a single MCP tool log entry by ID.
func (p *PluginLogManager) GetMCPToolLog(ctx context.Context, id string) (*logstore.MCPToolLog, error) {
	if p.plugin == nil || p.plugin.store == nil {
		return nil, fmt.Errorf("log store not initialized")
	}
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("id cannot be empty")
	}
	return p.plugin.GetMCPToolLog(ctx, id)
}

// SearchMCPToolLogs searches for MCP tool log entries based on filters and pagination
func (p *PluginLogManager) SearchMCPToolLogs(ctx context.Context, filters *logstore.MCPToolLogSearchFilters, pagination *logstore.PaginationOptions) (*logstore.MCPToolLogSearchResult, error) {
	if filters == nil || pagination == nil {
		return nil, fmt.Errorf("filters and pagination cannot be nil")
	}
	return p.plugin.store.SearchMCPToolLogs(ctx, *filters, *pagination)
}

// GetMCPToolLogStats calculates statistics for MCP tool logs matching the given filters
func (p *PluginLogManager) GetMCPToolLogStats(ctx context.Context, filters *logstore.MCPToolLogSearchFilters) (*logstore.MCPToolLogStats, error) {
	if filters == nil {
		return nil, fmt.Errorf("filters cannot be nil")
	}
	return p.plugin.store.GetMCPToolLogStats(ctx, *filters)
}

// GetAvailableToolNames returns all unique tool names from MCP tool logs
func (p *PluginLogManager) GetAvailableToolNames(ctx context.Context, limit int, query string) ([]string, error) {
	if p == nil || p.plugin == nil || p.plugin.store == nil {
		return []string{}, nil
	}
	return p.plugin.store.GetAvailableToolNames(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableServerLabels(ctx context.Context, limit int, query string) ([]string, error) {
	if p == nil || p.plugin == nil || p.plugin.store == nil {
		return []string{}, nil
	}
	return p.plugin.store.GetAvailableServerLabels(ctx, limit, query)
}

// GetAvailableMCPUserAgents returns distinct raw User-Agent strings from MCP tool logs for the MCP "App" filter.
func (p *PluginLogManager) GetAvailableMCPUserAgents(ctx context.Context, limit int, query string) ([]string, error) {
	if p == nil || p.plugin == nil || p.plugin.store == nil {
		return []string{}, nil
	}
	return p.plugin.store.GetAvailableMCPUserAgents(ctx, limit, query)
}

// GetAvailableMCPApps returns distinct backend-detected app labels from MCP tool logs for the MCP "App" filter.
func (p *PluginLogManager) GetAvailableMCPApps(ctx context.Context, limit int, query string) ([]string, error) {
	if p == nil || p.plugin == nil || p.plugin.store == nil {
		return []string{}, nil
	}
	return p.plugin.store.GetAvailableMCPApps(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableMCPVirtualKeys(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	if p == nil || p.plugin == nil {
		return []KeyPair{}, nil
	}
	return p.plugin.GetAvailableMCPVirtualKeys(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableMCPUsers(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	if p == nil || p.plugin == nil {
		return []KeyPair{}, nil
	}
	return p.plugin.GetAvailableMCPUsers(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableMCPTeams(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	if p == nil || p.plugin == nil {
		return []KeyPair{}, nil
	}
	return p.plugin.GetAvailableMCPTeams(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableMCPCustomers(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	if p == nil || p.plugin == nil {
		return []KeyPair{}, nil
	}
	return p.plugin.GetAvailableMCPCustomers(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableMCPBusinessUnits(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	if p == nil || p.plugin == nil {
		return []KeyPair{}, nil
	}
	return p.plugin.GetAvailableMCPBusinessUnits(ctx, limit, query)
}

func (p *PluginLogManager) GetAvailableMCPProjects(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	if p == nil || p.plugin == nil {
		return []KeyPair{}, nil
	}
	return p.plugin.GetAvailableMCPProjects(ctx, limit, query)
}

// GetMCPHistogram returns time-bucketed MCP tool call volume
func (p *PluginLogManager) GetMCPHistogram(ctx context.Context, filters logstore.MCPToolLogSearchFilters, bucketSizeSeconds int64) (*logstore.MCPHistogramResult, error) {
	if p.plugin == nil || p.plugin.store == nil {
		return &logstore.MCPHistogramResult{}, nil
	}
	return p.plugin.store.GetMCPHistogram(ctx, filters, bucketSizeSeconds)
}

// GetMCPLatencyHistogram returns time-bucketed latency percentiles of finished MCP tool calls
func (p *PluginLogManager) GetMCPLatencyHistogram(ctx context.Context, filters logstore.MCPToolLogSearchFilters, bucketSizeSeconds int64) (*logstore.LatencyHistogramResult, error) {
	if p.plugin == nil || p.plugin.store == nil {
		return &logstore.LatencyHistogramResult{}, nil
	}
	return p.plugin.store.GetMCPLatencyHistogram(ctx, filters, bucketSizeSeconds)
}

// GetMCPCostHistogram returns time-bucketed MCP cost data
func (p *PluginLogManager) GetMCPCostHistogram(ctx context.Context, filters logstore.MCPToolLogSearchFilters, bucketSizeSeconds int64) (*logstore.MCPCostHistogramResult, error) {
	if p.plugin == nil || p.plugin.store == nil {
		return &logstore.MCPCostHistogramResult{}, nil
	}
	return p.plugin.store.GetMCPCostHistogram(ctx, filters, bucketSizeSeconds)
}

// GetMCPTopTools returns the top N MCP tools by call count
func (p *PluginLogManager) GetMCPTopTools(ctx context.Context, filters logstore.MCPToolLogSearchFilters, limit int) (*logstore.MCPTopToolsResult, error) {
	if p.plugin == nil || p.plugin.store == nil {
		return &logstore.MCPTopToolsResult{}, nil
	}
	return p.plugin.store.GetMCPTopTools(ctx, filters, limit)
}

// DeleteMCPToolLogs deletes multiple MCP tool log entries by their IDs
func (p *PluginLogManager) DeleteMCPToolLogs(ctx context.Context, ids []string) error {
	if p.plugin == nil || p.plugin.store == nil {
		return fmt.Errorf("log store not initialized")
	}
	return p.plugin.store.DeleteMCPToolLogs(ctx, ids)
}

// ListUserAgentMappings returns all custom User-Agent mappings.
func (p *PluginLogManager) ListUserAgentMappings(ctx context.Context) ([]logstore.UserAgentMapping, error) {
	return p.plugin.ListUserAgentMappings(ctx)
}

// CreateUserAgentMapping creates a custom User-Agent mapping through the logging plugin.
func (p *PluginLogManager) CreateUserAgentMapping(ctx context.Context, mapping *logstore.UserAgentMapping) (*logstore.UserAgentMapping, error) {
	if mapping == nil {
		return nil, fmt.Errorf("%w: mapping cannot be nil", ErrInvalidUserAgentMapping)
	}
	return p.plugin.CreateUserAgentMapping(ctx, mapping)
}

// UpdateUserAgentMapping updates a custom User-Agent mapping through the logging plugin.
func (p *PluginLogManager) UpdateUserAgentMapping(ctx context.Context, id string, mapping *logstore.UserAgentMapping) (*logstore.UserAgentMapping, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("%w: id cannot be empty", ErrInvalidUserAgentMapping)
	}
	if mapping == nil {
		return nil, fmt.Errorf("%w: mapping cannot be nil", ErrInvalidUserAgentMapping)
	}
	return p.plugin.UpdateUserAgentMapping(ctx, id, mapping)
}

// DeleteUserAgentMapping deletes a custom User-Agent mapping through the logging plugin.
func (p *PluginLogManager) DeleteUserAgentMapping(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%w: id cannot be empty", ErrInvalidUserAgentMapping)
	}
	return p.plugin.DeleteUserAgentMapping(ctx, id)
}

// GetPluginLogManager returns a LogManager interface for this plugin
func (p *LoggerPlugin) GetPluginLogManager() *PluginLogManager {
	return &PluginLogManager{
		plugin: p,
	}
}

// retryOnNotFound retries a function up to 3 times with 1-second delays if it returns logstore.ErrNotFound
func retryOnNotFound(ctx context.Context, operation func() error) error {
	const maxRetries = 3
	const retryDelay = time.Second

	var lastErr error
	for attempt := range maxRetries {
		err := operation()
		if err == nil {
			return nil
		}

		// Check if the error is logstore.ErrNotFound
		if !errors.Is(err, logstore.ErrNotFound) {
			return err
		}

		lastErr = err

		// Don't wait after the last attempt
		if attempt < maxRetries-1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(retryDelay):
				// Continue to next retry
			}
		}
	}

	return lastErr
}

// textRequestParamsAndTools returns the logged params and tools of a text completion, chat or
// Responses request: the request's own params, plus its tools in chat shape (Responses tools are
// converted with ToChatTool). It returns nil for every other request kind. The request for the
// type must be set with non-nil Params, as every converter guarantees. PreLLMHook and passthrough log
// parsing both use it, so a parsed passthrough row records the same fields as a typed request.
func textRequestParamsAndTools(request *schemas.BifrostRequest) (interface{}, []schemas.ChatTool) {
	switch request.RequestType {
	case schemas.TextCompletionRequest, schemas.TextCompletionStreamRequest:
		return request.TextCompletionRequest.Params, nil
	case schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest:
		return request.ChatRequest.Params, request.ChatRequest.Params.Tools
	case schemas.ResponsesRequest, schemas.ResponsesStreamRequest, schemas.WebSocketResponsesRequest:
		var tools []schemas.ChatTool
		for _, tool := range request.ResponsesRequest.Params.Tools {
			tools = append(tools, *tool.ToChatTool())
		}
		return request.ResponsesRequest.Params, tools
	}
	return nil, nil
}

// extractInputHistory extracts input history from request input
func (p *LoggerPlugin) extractInputHistory(request *schemas.BifrostRequest) ([]schemas.ChatMessage, []schemas.ResponsesMessage) {
	if request.ChatRequest != nil {
		return request.ChatRequest.Input, []schemas.ResponsesMessage{}
	}
	if request.RequestType == schemas.RealtimeRequest && request.ResponsesRequest != nil {
		return extractRealtimeInputHistory(request.ResponsesRequest.Input), []schemas.ResponsesMessage{}
	}
	if request.ResponsesRequest != nil && len(request.ResponsesRequest.Input) > 0 {
		return []schemas.ChatMessage{}, responsesInputWithoutVideoReadMedia(request.ResponsesRequest.Input)
	}
	if request.TextCompletionRequest != nil {
		if request.TextCompletionRequest.Input == nil {
			return []schemas.ChatMessage{}, []schemas.ResponsesMessage{}
		}
		var text string
		if request.TextCompletionRequest.Input.PromptStr != nil {
			text = *request.TextCompletionRequest.Input.PromptStr
		} else {
			var stringBuilder strings.Builder
			for _, prompt := range request.TextCompletionRequest.Input.PromptArray {
				stringBuilder.WriteString(prompt)
			}
			text = stringBuilder.String()
		}
		return []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentStr: &text,
				},
			},
		}, []schemas.ResponsesMessage{}
	}
	if request.DecisionRequest != nil {
		return decisionInputLog(request.DecisionRequest.Input), []schemas.ResponsesMessage{}
	}
	if request.RerankRequest != nil {
		query := request.RerankRequest.Query
		return []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentStr: &query,
				},
			},
		}, []schemas.ResponsesMessage{}
	}
	if request.CountTokensRequest != nil && len(request.CountTokensRequest.Input) > 0 {
		return []schemas.ChatMessage{}, responsesInputWithoutVideoReadMedia(request.CountTokensRequest.Input)
	}
	if request.CompactionRequest != nil && len(request.CompactionRequest.Input) > 0 {
		return []schemas.ChatMessage{}, responsesInputWithoutVideoReadMedia(request.CompactionRequest.Input)
	}
	return []schemas.ChatMessage{}, []schemas.ResponsesMessage{}
}

// extractEmbeddingInput returns the request's input items, preserving all part types
// (text, image, audio, file, video) and any per-item params. Returns nil when Input is
// empty (large-payload passthrough).
func extractEmbeddingInput(request *schemas.BifrostRequest) []schemas.EmbeddingInputItem {
	if request.EmbeddingRequest == nil || len(request.EmbeddingRequest.Input) == 0 {
		return nil
	}
	return request.EmbeddingRequest.Input
}

// redactEmbeddingMediaData returns a copy of items with inline Data fields stripped from
// all media parts. Only called when the total data size exceeds the large-payload
// threshold. URL-based parts and per-item params are preserved.
func redactEmbeddingMediaData(items []schemas.EmbeddingInputItem) []schemas.EmbeddingInputItem {
	stripped := make([]schemas.EmbeddingInputItem, len(items))
	for i, item := range items {
		parts := make(schemas.EmbeddingContent, len(item.Content))
		for j, part := range item.Content {
			for _, media := range []**schemas.EmbeddingMediaPart{&part.Image, &part.Audio, &part.File, &part.Video} {
				if *media != nil {
					cp := **media
					cp.Data = nil
					*media = &cp
				}
			}
			parts[j] = part
		}
		stripped[i] = schemas.EmbeddingInputItem{Content: parts, Params: item.Params}
	}
	return stripped
}

// decisionInputLog renders a decision input as chat messages for the log.
// Text and a structured input (as JSON, the way a state was always logged)
// are one user message; messages are logged the way chat requests are, so the
// logs UI shows their text and inline images the same way. A tool call or
// output is logged as its JSON (see decisionToolItemLog). A part of a type the
// schema does not model is kept as its type name, and a message without a
// role is the user's.
func decisionInputLog(input schemas.DecisionInput) []schemas.ChatMessage {
	if input.Messages == nil {
		var text string
		if input.Text != nil {
			text = *input.Text
		} else if raw, err := sonic.Marshal(input.Structured); err == nil {
			text = string(raw)
		}
		return []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: &text},
		}}
	}
	messages := make([]schemas.ChatMessage, 0, len(input.Messages))
	for _, message := range input.Messages {
		if message.Type != nil && *message.Type != schemas.DecisionInputItemTypeMessage {
			messages = append(messages, decisionToolItemLog(message))
			continue
		}
		role := schemas.ChatMessageRole(message.Role)
		if role == "" {
			role = schemas.ChatMessageRoleUser
		}
		if message.Content.Text != nil {
			messages = append(messages, schemas.ChatMessage{
				Role:    role,
				Content: &schemas.ChatMessageContent{ContentStr: message.Content.Text},
			})
			continue
		}
		blocks := make([]schemas.ChatContentBlock, 0, len(message.Content.Parts))
		for _, part := range message.Content.Parts {
			switch {
			case (part.Type == schemas.DecisionInputPartTypeText || part.Type == schemas.DecisionInputPartTypeOutputText) && part.Text != nil:
				blocks = append(blocks, schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr(decisionPartText(part.Text))})
			case part.Type == schemas.DecisionInputPartTypeRefusal && part.Refusal != nil:
				blocks = append(blocks, schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeText, Text: part.Refusal})
			case part.Type == schemas.DecisionInputPartTypeJSON && part.Data.Structured != nil:
				blocks = append(blocks, schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr(decisionPartText(&schemas.DecisionText{Structured: part.Data.Structured}))})
			case part.IsAsset() && part.Data.File != nil:
				// An image sent by reference carries its file, not a URL: log it as an
				// image the same way. Its ID is already in the text that references it.
				blocks = append(blocks, schemas.ChatContentBlock{
					Type:           schemas.ChatContentBlockTypeImage,
					ImageURLStruct: &schemas.ChatInputImage{URL: decisionAssetDataURL(part.Data.File)},
				})
			case part.Type == schemas.DecisionInputPartTypeImage && part.ImageURL != nil:
				blocks = append(blocks, schemas.ChatContentBlock{
					Type:           schemas.ChatContentBlockTypeImage,
					ImageURLStruct: &schemas.ChatInputImage{URL: *part.ImageURL, Detail: part.Detail},
				})
			case part.Type == schemas.DecisionInputPartTypeFile:
				blocks = append(blocks, schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeFile, File: decisionFileLog(part)})
			default:
				blocks = append(blocks, schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("[" + part.Type + "]")})
			}
		}
		messages = append(messages, schemas.ChatMessage{
			Role:    role,
			Content: &schemas.ChatMessageContent{ContentBlocks: blocks},
		})
	}
	return messages
}

// decisionFileLog logs an input_file part as a chat request's file is logged:
// its bytes as base64 file data (a multipart part's bytes too, by its part name),
// or its URL, with its media type, so the log view shows audio, video, and PDFs
// the way it shows files sent to any other provider.
func decisionFileLog(part schemas.DecisionInputPart) *schemas.ChatInputFile {
	file := &schemas.ChatInputFile{FileURL: part.URL, Filename: part.Name, FileType: part.MimeType}
	if part.Data.File != nil {
		file.FileData = schemas.Ptr(base64.StdEncoding.EncodeToString(part.Data.File))
	}
	return file
}

// decisionToolItemLog logs a tool call as the assistant's message and a tool
// output as a tool message answering its call, each with the item's JSON as
// its text, so the call ID, name, input, and output are all kept.
func decisionToolItemLog(item schemas.DecisionInputMessage) schemas.ChatMessage {
	raw, _ := sonic.Marshal(item)
	text := string(raw)
	if *item.Type == schemas.DecisionInputItemTypeFunctionCallOutput || *item.Type == schemas.DecisionInputItemTypeCustomToolCallOutput {
		return schemas.ChatMessage{
			Role:            schemas.ChatMessageRoleTool,
			Content:         &schemas.ChatMessageContent{ContentStr: &text},
			ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: item.CallID},
		}
	}
	return schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: &text}}
}

// decisionAssetDataURL renders an asset's file as a data URL the logs UI shows as
// an image, with the media type read from the bytes.
func decisionAssetDataURL(data []byte) string {
	mediaType, _, _ := strings.Cut(http.DetectContentType(data), ";")
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// decisionPartText renders a text part for the log: its string, or a structured
// value as JSON, the way a structured input is logged.
func decisionPartText(text *schemas.DecisionText) string {
	if text.Text != nil {
		return *text.Text
	}
	raw, err := sonic.Marshal(text.Structured)
	if err != nil {
		return ""
	}
	return string(raw)
}

// embeddingMediaDataSize totals the inline media bytes across every item.
func embeddingMediaDataSize(items []schemas.EmbeddingInputItem) int64 {
	var total int64
	for _, item := range items {
		for _, part := range item.Content {
			for _, media := range []*schemas.EmbeddingMediaPart{part.Image, part.Audio, part.File, part.Video} {
				if media != nil && media.Data != nil {
					total += int64(len(*media.Data))
				}
			}
		}
	}
	return total
}

func extractRealtimeInputHistory(input []schemas.ResponsesMessage) []schemas.ChatMessage {
	messages := make([]schemas.ChatMessage, 0, len(input))
	for _, item := range input {
		if item.Type == nil {
			continue
		}
		switch *item.Type {
		case schemas.ResponsesMessageTypeMessage:
			if item.Role == nil || item.Content == nil {
				continue
			}
			content := extractRealtimeResponsesContent(item.Content)
			if content == "" {
				continue
			}
			messages = append(messages, schemas.ChatMessage{
				Role: mapRealtimeResponsesRole(*item.Role),
				Content: &schemas.ChatMessageContent{
					ContentStr: schemas.Ptr(content),
				},
			})
		case schemas.ResponsesMessageTypeFunctionCallOutput,
			schemas.ResponsesMessageTypeCustomToolCallOutput,
			schemas.ResponsesMessageTypeLocalShellCallOutput,
			schemas.ResponsesMessageTypeShellCallOutput,
			schemas.ResponsesMessageTypeApplyPatchCallOutput,
			schemas.ResponsesMessageTypeComputerCallOutput:
			content := extractRealtimeToolOutputContent(item.ResponsesToolMessage)
			if content == "" {
				continue
			}
			messages = append(messages, schemas.ChatMessage{
				Role: schemas.ChatMessageRoleTool,
				Content: &schemas.ChatMessageContent{
					ContentStr: schemas.Ptr(content),
				},
				ChatToolMessage: &schemas.ChatToolMessage{
					ToolCallID: item.ResponsesToolMessage.CallID,
				},
			})
		}
	}
	return messages
}

func mapRealtimeResponsesRole(role schemas.ResponsesMessageRoleType) schemas.ChatMessageRole {
	switch role {
	case schemas.ResponsesInputMessageRoleAssistant:
		return schemas.ChatMessageRoleAssistant
	case schemas.ResponsesInputMessageRoleSystem:
		return schemas.ChatMessageRoleSystem
	case schemas.ResponsesInputMessageRoleDeveloper:
		return schemas.ChatMessageRoleDeveloper
	default:
		return schemas.ChatMessageRoleUser
	}
}

func extractRealtimeResponsesContent(content *schemas.ResponsesMessageContent) string {
	if content == nil {
		return ""
	}
	if content.ContentStr != nil {
		return strings.TrimSpace(*content.ContentStr)
	}
	parts := make([]string, 0, len(content.ContentBlocks))
	for _, block := range content.ContentBlocks {
		switch {
		case block.Text != nil && strings.TrimSpace(*block.Text) != "":
			parts = append(parts, strings.TrimSpace(*block.Text))
		case block.ResponsesOutputMessageContentRefusal != nil && strings.TrimSpace(block.Refusal) != "":
			parts = append(parts, strings.TrimSpace(block.Refusal))
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func extractRealtimeToolOutputContent(toolMessage *schemas.ResponsesToolMessage) string {
	if toolMessage == nil || toolMessage.Output == nil {
		return ""
	}
	switch {
	case toolMessage.Output.ResponsesToolCallOutputStr != nil:
		return strings.TrimSpace(*toolMessage.Output.ResponsesToolCallOutputStr)
	case len(toolMessage.Output.ResponsesShellCallOutput) > 0:
		return strings.TrimSpace(schemas.ShellCallOutputText(toolMessage.Output.ResponsesShellCallOutput))
	case len(toolMessage.Output.ResponsesFunctionToolCallOutputBlocks) > 0:
		content := &schemas.ResponsesMessageContent{ContentBlocks: toolMessage.Output.ResponsesFunctionToolCallOutputBlocks}
		return extractRealtimeResponsesContent(content)
	default:
		return ""
	}
}

// convertToProcessedStreamResponse converts a StreamAccumulatorResult to ProcessedStreamResponse
// for use with the logging plugin's streaming log update functionality.
func convertToProcessedStreamResponse(result *schemas.StreamAccumulatorResult, requestType schemas.RequestType) *streaming.ProcessedStreamResponse {
	if result == nil {
		return nil
	}

	// Determine stream type from request type
	var streamType streaming.StreamType
	switch requestType {
	case schemas.TextCompletionStreamRequest:
		streamType = streaming.StreamTypeText
	case schemas.ChatCompletionStreamRequest:
		streamType = streaming.StreamTypeChat
	case schemas.ResponsesStreamRequest, schemas.ResponsesRetrieveStreamRequest, schemas.WebSocketResponsesRequest:
		streamType = streaming.StreamTypeResponses
	case schemas.SpeechStreamRequest:
		streamType = streaming.StreamTypeAudio
	case schemas.TranscriptionStreamRequest:
		streamType = streaming.StreamTypeTranscription
	case schemas.ImageGenerationStreamRequest:
		streamType = streaming.StreamTypeImage
	case schemas.PassthroughStreamRequest:
		streamType = streaming.StreamTypePassthrough
	default:
		streamType = streaming.StreamTypeChat
	}

	// Build accumulated data
	data := &streaming.AccumulatedData{
		RequestID:             result.RequestID,
		Model:                 result.RequestedModel,
		Status:                result.Status,
		Stream:                true,
		Latency:               result.Latency,
		TimeToFirstToken:      result.TimeToFirstToken,
		OutputMessage:         result.OutputMessage,
		OutputMessages:        result.OutputMessages,
		ErrorDetails:          result.ErrorDetails,
		TokenUsage:            result.TokenUsage,
		ServiceTier:           result.ServiceTier,
		CacheDebug:            result.CacheDebug,
		GuardrailDebug:        result.GuardrailDebug,
		Cost:                  result.Cost,
		AudioOutput:           result.AudioOutput,
		TranscriptionOutput:   result.TranscriptionOutput,
		ImageGenerationOutput: result.ImageGenerationOutput,
		PassthroughOutput:     result.PassthroughOutput,
		FinishReason:          result.FinishReason,
		RawResponse:           result.RawResponse,
		RawResponseFormat:     result.RawResponseFormat,
	}

	// Handle tool calls if present
	if result.OutputMessage != nil && result.OutputMessage.ChatAssistantMessage != nil {
		data.ToolCalls = result.OutputMessage.ChatAssistantMessage.ToolCalls
	}

	resp := &streaming.ProcessedStreamResponse{
		RequestID:      result.RequestID,
		StreamType:     streamType,
		Provider:       result.Provider,
		RequestedModel: result.RequestedModel,
		ResolvedModel:  result.ResolvedModel,
		RoutingInfo:    schemas.RoutingInfo{ProcessingRegion: result.ProcessingRegion},
		Data:           data,
	}

	if result.RawRequest != nil {
		rawReq := result.RawRequest
		resp.RawRequest = &rawReq
	}

	return resp
}

func mergeRealtimeMetadata(metadata map[string]interface{}, ctx *schemas.BifrostContext) map[string]interface{} {
	if ctx == nil {
		return metadata
	}
	set := func(key string, ctxKey schemas.BifrostContextKey) {
		if value := bifrost.GetStringFromContext(ctx, ctxKey); value != "" {
			if metadata == nil {
				metadata = make(map[string]interface{})
			}
			metadata[key] = value
		}
	}

	set("realtime_session_id", schemas.BifrostContextKeyRealtimeSessionID)
	set("provider_session_id", schemas.BifrostContextKeyRealtimeProviderSessionID)
	set("realtime_source", schemas.BifrostContextKeyRealtimeSource)
	set("realtime_event_type", schemas.BifrostContextKeyRealtimeEventType)
	set("realtime_transport", schemas.BifrostContextKeyRealtimeTransport)
	set("realtime_voice", schemas.BifrostContextKeyRealtimeVoice)
	if bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyRealtimeSessionID) != "" {
		if metadata == nil {
			metadata = make(map[string]interface{})
		}
		metadata["realtime"] = true
	}
	return metadata
}

// mergeLoadBalancerMetadata folds the enterprise load balancer's per-attempt routing decision into a
// log row's metadata. Only keys carrying schemas.LoadBalancerMetadataPrefix are taken, so the load
// balancer cannot write into the caller's namespace. Nor can a caller write into its: captureLoggingHeaders
// drops every prefixed key a header or dimension produced, so each prefixed key on a row came from the
// load balancer, including on a row it never stamped. The map is read at PostLLMHook time because key
// selection, which stamps the key-level decision, runs after PreLLMHook.
func mergeLoadBalancerMetadata(metadata map[string]interface{}, ctx *schemas.BifrostContext) map[string]interface{} {
	if ctx == nil {
		return metadata
	}
	attempt, ok := ctx.Value(schemas.BifrostContextKeyLoadBalancerAttempt).(map[string]string)
	if !ok || len(attempt) == 0 {
		return metadata
	}
	for key, value := range attempt {
		if !strings.HasPrefix(key, schemas.LoadBalancerMetadataPrefix) {
			continue
		}
		if metadata == nil {
			metadata = make(map[string]interface{}, len(attempt))
		}
		metadata[key] = value
	}
	return metadata
}

// virtualKeyMetadataContextKey is the context key under which the governance plugin publishes the
// resolved virtual key's metadata (governance.VirtualKeyMetadataContextKey). This module cannot
// import the governance plugin, and the key is kept out of core so both plugins build against
// published core; the string must stay identical to governance's.
const virtualKeyMetadataContextKey schemas.BifrostContextKey = "bifrost-governance-virtual-key-metadata"

// mergeVirtualKeyMetadata snapshots the resolved virtual key's metadata onto a log row's metadata,
// so spend stays filterable by it (cost center, owner, ...) even after the key's metadata changes.
// It is applied after every request-supplied source (logging headers, x-bf-lh-* and x-bf-dim-*), so
// on a key collision the virtual key's value wins: attribution an operator set on the key cannot be
// spoofed by a caller sending a header of the same name. Keys under schemas.LoadBalancerMetadataPrefix
// are skipped, as for headers; config validation already refuses them.
func mergeVirtualKeyMetadata(metadata map[string]interface{}, ctx *schemas.BifrostContext) map[string]interface{} {
	if ctx == nil {
		return metadata
	}
	vkMetadata, ok := ctx.Value(virtualKeyMetadataContextKey).(map[string]string)
	if !ok || len(vkMetadata) == 0 {
		return metadata
	}
	for key, value := range vkMetadata {
		if strings.HasPrefix(key, schemas.LoadBalancerMetadataPrefix) {
			continue
		}
		if metadata == nil {
			metadata = make(map[string]interface{}, len(vkMetadata))
		}
		metadata[key] = value
	}
	return metadata
}

// formatRoutingEngineLogs formats routing engine logs into a human-readable string.
// Format: [timestamp] [engine] [level] - message
// The level token lets the log detail view filter and badge each line by severity.
// An entry recorded without a level is written as info so every line keeps the same shape.
// Parameters:
//   - logs: Slice of routing engine log entries
//
// Returns:
//   - string: Formatted log string (empty string if no logs)
func formatRoutingEngineLogs(logs []schemas.RoutingEngineLogEntry) string {
	if len(logs) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, log := range logs {
		level := log.Level
		if level == "" {
			level = schemas.LogLevelInfo
		}
		sb.WriteString(fmt.Sprintf("[%d] [%s] [%s] - %s\n", log.Timestamp, log.Engine, level, log.Message))
	}
	return sb.String()
}

func stringSlicePtr(values []string) *string {
	if len(values) == 0 {
		return nil
	}
	out, err := sonic.MarshalString(values)
	if err != nil {
		return nil
	}
	return &out
}

// responsesInputWithoutVideoReadMedia returns input with the sampled frames and audio of every
// client-run video_read_call_output replaced by size placeholders (see
// ResponsesMessage.WithoutVideoReadMedia): one call can return hundreds of frames, and the log
// row keeps the timestamps and call ids, not the pixels. Input without such an item is returned
// as is, without copying.
func responsesInputWithoutVideoReadMedia(input []schemas.ResponsesMessage) []schemas.ResponsesMessage {
	var out []schemas.ResponsesMessage
	for i := range input {
		stripped, changed := input[i].WithoutVideoReadMedia()
		if !changed {
			continue
		}
		if out == nil {
			out = make([]schemas.ResponsesMessage, len(input))
			copy(out, input)
		}
		out[i] = stripped
	}
	if out == nil {
		return input
	}
	return out
}

// Only the transport can mark a disconnect. A logging header or a virtual
// key with the same metadata name must not produce a badge.
func mergeClientDisconnectMetadata(metadata map[string]any, ctx *schemas.BifrostContext) map[string]any {
	if !bifrost.GetBoolFromContext(ctx, schemas.BifrostContextKeyClientDisconnected) {
		delete(metadata, "client_disconnected")
		return metadata
	}
	if metadata == nil {
		metadata = make(map[string]any)
	}
	metadata["client_disconnected"] = true
	return metadata
}

// Only the transport can mark a request as paid outside the gateway (a ChatGPT
// sign-in passthrough call left out of limits). A logging header or a virtual
// key with the same metadata name must not make a charged row read as uncharged.
func mergeUsageNotChargedMetadata(metadata map[string]any, ctx *schemas.BifrostContext) map[string]any {
	if !bifrost.GetBoolFromContext(ctx, schemas.BifrostContextKeyUsageNotCharged) {
		delete(metadata, logstore.MetadataUsageNotCharged)
		return metadata
	}
	if metadata == nil {
		metadata = make(map[string]any)
	}
	metadata[logstore.MetadataUsageNotCharged] = true
	return metadata
}
