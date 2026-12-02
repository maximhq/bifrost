package handlers

import (
	"context"
	"errors"

	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/warp"
	"github.com/maximhq/bifrost/plugins/logging"
)

// warpLogReader adapts the logging plugin's manager to the read surface Warp
// declares.
//
// Most methods match exactly and pass through by embedding. The two adapters
// below cover Warp-specific return types and bounded candidate hydration.
// GetAvailableVirtualKeys needs work only because
// logging.KeyPair and warp.KeyPair are field-identical but carry different
// struct tags - aliasing them would change the JSON an existing endpoint already
// serves, so the conversion lives here instead.
//
// The adapter also has to exist somewhere: plugins/logging depends on framework,
// so framework/warp cannot import it back. handlers sits above both, which makes
// this the one place that can see both types.
//
// It also reads model routers the way the logs API does, through live: a router
// filter is resolved with WithRouterRules, a row from before model routers is
// shown under its router, and the router filter list and ranking list each
// routing rule's rows under the router they belong to.
type warpLogReader struct {
	logging.LogManager
	live *livestore.Store
}

// routed returns a copy of filters with its router filter resolved (WithRouterRules), leaving
// the filters Warp holds, and links from, as they were.
func (r warpLogReader) routed(filters *logstore.SearchFilters) *logstore.SearchFilters {
	if filters == nil || r.live == nil {
		return filters
	}
	resolved := *filters
	return WithRouterRules(r.live, &resolved)
}

// Search resolves the router filter and shows each row from before model routers under its router.
func (r warpLogReader) Search(ctx context.Context, filters *logstore.SearchFilters, pagination *logstore.PaginationOptions) (*logstore.SearchResult, error) {
	result, err := r.LogManager.Search(ctx, r.routed(filters), pagination)
	if err == nil && result != nil {
		for i := range result.Logs {
			readRuleRowAsRouter(r.live, &result.Logs[i])
		}
	}
	return result, err
}

// GetLog shows a row from before model routers under its router.
func (r warpLogReader) GetLog(ctx context.Context, id string) (*logstore.Log, error) {
	entry, err := r.LogManager.GetLog(ctx, id)
	if err == nil {
		readRuleRowAsRouter(r.live, entry)
	}
	return entry, err
}

// GetStats resolves the router filter.
func (r warpLogReader) GetStats(ctx context.Context, filters *logstore.SearchFilters) (*logstore.SearchStats, error) {
	return r.LogManager.GetStats(ctx, r.routed(filters))
}

// GetHistogram resolves the router filter.
func (r warpLogReader) GetHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.HistogramResult, error) {
	return r.LogManager.GetHistogram(ctx, r.routed(filters), bucketSizeSeconds)
}

// GetCostHistogram resolves the router filter.
func (r warpLogReader) GetCostHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.CostHistogramResult, error) {
	return r.LogManager.GetCostHistogram(ctx, r.routed(filters), bucketSizeSeconds)
}

// GetTokenHistogram resolves the router filter.
func (r warpLogReader) GetTokenHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.TokenHistogramResult, error) {
	return r.LogManager.GetTokenHistogram(ctx, r.routed(filters), bucketSizeSeconds)
}

// GetLatencyHistogram resolves the router filter.
func (r warpLogReader) GetLatencyHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.LatencyHistogramResult, error) {
	return r.LogManager.GetLatencyHistogram(ctx, r.routed(filters), bucketSizeSeconds)
}

// GetThroughputHistogram resolves the router filter.
func (r warpLogReader) GetThroughputHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ThroughputHistogramResult, error) {
	return r.LogManager.GetThroughputHistogram(ctx, r.routed(filters), bucketSizeSeconds)
}

// GetProviderCostHistogram resolves the router filter.
func (r warpLogReader) GetProviderCostHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderCostHistogramResult, error) {
	return r.LogManager.GetProviderCostHistogram(ctx, r.routed(filters), bucketSizeSeconds)
}

// GetProviderLatencyHistogram resolves the router filter.
func (r warpLogReader) GetProviderLatencyHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderLatencyHistogramResult, error) {
	return r.LogManager.GetProviderLatencyHistogram(ctx, r.routed(filters), bucketSizeSeconds)
}

// GetProviderThroughputHistogram resolves the router filter.
func (r warpLogReader) GetProviderThroughputHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderThroughputHistogramResult, error) {
	return r.LogManager.GetProviderThroughputHistogram(ctx, r.routed(filters), bucketSizeSeconds)
}

// GetProviderTokenHistogram resolves the router filter.
func (r warpLogReader) GetProviderTokenHistogram(ctx context.Context, filters *logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderTokenHistogramResult, error) {
	return r.LogManager.GetProviderTokenHistogram(ctx, r.routed(filters), bucketSizeSeconds)
}

// GetModelRankings resolves the router filter.
func (r warpLogReader) GetModelRankings(ctx context.Context, filters *logstore.SearchFilters) (*logstore.ModelRankingResult, error) {
	return r.LogManager.GetModelRankings(ctx, r.routed(filters))
}

// GetDimensionRankings resolves the router filter, and ranks model routers as the logs API does
// (rankModelRouters).
func (r warpLogReader) GetDimensionRankings(ctx context.Context, filters *logstore.SearchFilters, dimension logstore.RankingDimension) (*logstore.DimensionRankingResult, error) {
	rank := func(f *logstore.SearchFilters) (*logstore.DimensionRankingResult, error) {
		return r.LogManager.GetDimensionRankings(ctx, f, dimension)
	}
	if dimension == logstore.RankingDimensionModelRouter {
		return rankModelRouters(r.live, r.routed(filters), rank)
	}
	return rank(r.routed(filters))
}

// GetLogsByIDs preserves the vector result order while routing every read
// through LogManager.GetLog. That method applies queryscope and deliberately
// returns not-found for both absent and inaccessible rows.
func (r warpLogReader) GetLogsByIDs(ctx context.Context, ids []string) ([]logstore.Log, error) {
	const maxCandidateLogs = 100
	if len(ids) > maxCandidateLogs {
		ids = ids[:maxCandidateLogs]
	}
	logs := make([]logstore.Log, 0, len(ids))
	for _, id := range ids {
		entry, err := r.GetLog(ctx, id)
		if errors.Is(err, logstore.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if entry != nil {
			logs = append(logs, *entry)
		}
	}
	return logs, nil
}

// TopicStore hands Warp the log store's topic tables, when the manager can
// reach its store. The plugin's manager can; a manager built for a test may
// not, and then Warp has no topics, which is what it reports.
func (r warpLogReader) TopicStore() logstore.WarpTopicStore {
	provider, ok := r.LogManager.(interface{ LogStore() logstore.LogStore })
	if !ok {
		return nil
	}
	store := provider.LogStore()
	if store == nil {
		return nil
	}
	return store
}

// GetAvailableEntityIDs lists the records logs are attributed to, when the manager can; a manager
// built for a test may not, and then Warp lists no records of other entity types.
func (r warpLogReader) GetAvailableEntityIDs(ctx context.Context, limit int, query string) ([]string, error) {
	lister, ok := r.LogManager.(warp.EntityDiscoveryReader)
	if !ok {
		return nil, nil
	}
	return lister.GetAvailableEntityIDs(ctx, limit, query)
}

// GetAvailableVirtualKeys converts the manager's key pairs into Warp's.
func (r warpLogReader) GetAvailableVirtualKeys(ctx context.Context, limit int, query string) ([]warp.KeyPair, error) {
	return convertWarpKeyPairs(r.LogManager.GetAvailableVirtualKeys(ctx, limit, query))
}

// GetAvailableTeams converts the manager's key pairs into Warp's.
// The routing lookups that return pairs need the same conversion; the ones that
// return plain strings (aliases, routing engines, tool call names, metadata
// keys) are promoted from the embedded manager as they are.
func (r warpLogReader) GetAvailableModelRouters(ctx context.Context, limit int, query string) ([]warp.KeyPair, error) {
	routers, err := r.LogManager.GetAvailableModelRouters(ctx, limit, query)
	if err != nil {
		return nil, err
	}
	return convertWarpKeyPairs(currentModelRouterNames(r.live, routers), nil)
}

func (r warpLogReader) GetAvailableSelectedKeys(ctx context.Context, limit int, query string) ([]warp.KeyPair, error) {
	return convertWarpKeyPairs(r.LogManager.GetAvailableSelectedKeys(ctx, limit, query))
}

func (r warpLogReader) GetAvailableTeams(ctx context.Context, limit int, query string) ([]warp.KeyPair, error) {
	return convertWarpKeyPairs(r.LogManager.GetAvailableTeams(ctx, limit, query))
}

// GetAvailableCustomers converts the manager's key pairs into Warp's.
func (r warpLogReader) GetAvailableCustomers(ctx context.Context, limit int, query string) ([]warp.KeyPair, error) {
	return convertWarpKeyPairs(r.LogManager.GetAvailableCustomers(ctx, limit, query))
}

// GetAvailableBusinessUnits converts the manager's key pairs into Warp's.
func (r warpLogReader) GetAvailableBusinessUnits(ctx context.Context, limit int, query string) ([]warp.KeyPair, error) {
	return convertWarpKeyPairs(r.LogManager.GetAvailableBusinessUnits(ctx, limit, query))
}

// convertWarpKeyPairs maps the manager's pairs onto Warp's field-identical
// type, passing an error straight through.
func convertWarpKeyPairs(pairs []logging.KeyPair, err error) ([]warp.KeyPair, error) {
	if err != nil {
		return nil, err
	}
	converted := make([]warp.KeyPair, 0, len(pairs))
	for _, pair := range pairs {
		converted = append(converted, warp.KeyPair{ID: pair.ID, Name: pair.Name})
	}
	return converted, nil
}
