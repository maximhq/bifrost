package logstore

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// entityRankingDimensionPrefix marks a ranking dimension that groups by the records of one entity
// type, read from entity_ids: "entity:<type>".
const entityRankingDimensionPrefix = "entity:"

// EntityRankingDimension is the ranking dimension that ranks the records of entityType.
func EntityRankingDimension(entityType string) RankingDimension {
	return RankingDimension(entityRankingDimensionPrefix + entityType)
}

// EntityTypeOfRankingDimension returns the entity type an "entity:<type>" dimension ranks, and
// false for any other dimension or a type slug the fan-out would refuse.
func EntityTypeOfRankingDimension(d RankingDimension) (string, bool) {
	entityType, ok := strings.CutPrefix(string(d), entityRankingDimensionPrefix)
	if !ok || !entityTypePattern.MatchString(entityType) {
		return "", false
	}
	return entityType, true
}

// builtinEntityRankingDimensions are the entity types with columns of their own. Ranking them by
// type goes through their column dimension, which keeps the matview fast path and the Unassigned
// and Other buckets.
var builtinEntityRankingDimensions = map[string]RankingDimension{
	"team":          RankingDimensionTeam,
	"customer":      RankingDimensionCustomer,
	"business_unit": RankingDimensionBusinessUnit,
}

// IsValidRankingDimension reports whether the HTTP rankings endpoint accepts d: a listed column
// dimension, or an entity dimension with a well-formed type slug.
func IsValidRankingDimension(d RankingDimension) bool {
	if ValidRankingDimensions[d] {
		return true
	}
	_, ok := EntityTypeOfRankingDimension(d)
	return ok
}

// getEntityRankings ranks the records of entityType by requests, with trends, from the entity_ids
// each LLM log carries. A request belonging to several records of the type counts for each, so the
// attributed total can exceed the actual one, as for teams. Records the caller may not be shown are
// summed into one Other row. There is no Unassigned bucket: a request without a record of the type
// simply does not appear.
func (s *RDBLogStore) getEntityRankings(ctx context.Context, filters SearchFilters, dimension RankingDimension, entityType string) (*DimensionRankingResult, error) {
	entries, err := s.GetEntityUsage(ctx, filters, entityType, nil, true)
	if err != nil {
		return nil, err
	}
	hidden, err := s.hiddenEntityUsage(ctx, filters, entityType)
	if err != nil {
		return nil, err
	}
	if hidden != nil {
		entries = append(entries, *hidden)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].TotalRequests != entries[j].TotalRequests {
			return entries[i].TotalRequests > entries[j].TotalRequests
		}
		return entries[i].ID < entries[j].ID
	})

	result := &DimensionRankingResult{Rankings: []DimensionRankingWithTrend{}, Dimension: dimension}
	if len(entries) == 0 {
		return result, nil
	}
	for _, entry := range entries {
		result.TotalAttributedRequests += entry.TotalRequests
	}
	if limit := filters.EffectiveRankingLimit(defaultMaxRankingsLimit); limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}
	for _, entry := range entries {
		name := ""
		if entry.ID == otherDimensionID {
			name = otherDimensionName
		}
		result.Rankings = append(result.Rankings, DimensionRankingWithTrend{
			DimensionRankingEntry: DimensionRankingEntry{
				ID:            entry.ID,
				Name:          name,
				TotalRequests: entry.TotalRequests,
				TotalTokens:   entry.TotalTokens,
				TotalCost:     entry.TotalCost,
			},
			Trend: entry.Trend,
		})
	}

	// Counted on the raw table so a request with several records of the type counts once.
	countQuery := s.applyFilters(s.scopedLogsDB(ctx).Model(&Log{}), filters)
	if err := countQuery.Where("status IN ?", terminalLogStatuses).Count(&result.TotalActualRequests).Error; err != nil {
		return nil, fmt.Errorf("failed to count requests for %s rankings: %w", dimension, err)
	}
	return result, nil
}

// hiddenEntityUsage sums the usage of the records of entityType the caller may not be shown, with its
// trend, or returns nil when there is none.
func (s *RDBLogStore) hiddenEntityUsage(ctx context.Context, filters SearchFilters, entityType string) (*DimensionUsageEntry, error) {
	read, err := s.entityUsageRead(entityType, nil, filters)
	if err != nil {
		return nil, err
	}
	totals, ok, err := s.hiddenDimensionTotals(ctx, read.src, read.ceiling, filters)
	if err != nil {
		return nil, fmt.Errorf("failed to get hidden %s totals: %w", entityType, err)
	}
	if !ok {
		return nil, nil
	}
	entry := &DimensionUsageEntry{
		ID:            otherDimensionID,
		TotalRequests: totals.TotalRequests,
		TotalTokens:   totals.TotalTokens.Int64,
		TotalCost:     totals.TotalCost.Float64,
	}
	if filters.StartTime == nil || filters.EndTime == nil {
		return entry, nil
	}
	previous := filters
	start, end := prevWindowStart(*filters.StartTime, *filters.EndTime), filters.StartTime.Add(-time.Nanosecond)
	previous.StartTime, previous.EndTime = &start, &end
	prev, ok, err := s.hiddenDimensionTotals(ctx, read.src, read.ceiling, previous)
	if err != nil {
		return nil, fmt.Errorf("failed to get previous period hidden %s totals: %w", entityType, err)
	}
	if ok {
		entry.Trend = DimensionRankingTrend{
			HasPreviousPeriod: true,
			RequestsTrend:     pctChange(float64(prev.TotalRequests), float64(entry.TotalRequests)),
			TokensTrend:       metricTrend(float64(prev.TotalTokens.Int64), float64(entry.TotalTokens)),
			CostTrend:         metricTrend(prev.TotalCost.Float64, entry.TotalCost),
		}
	}
	return entry, nil
}
