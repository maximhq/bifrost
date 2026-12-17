package logstore

import "context"

type routerGroupsKey struct{}

// RouterRankingGroups maps the logged IDs that count toward a single model
// router's ranking. A router can replace several routing rules. Historical
// logs keep each rule's ID, while new requests use the router's ID.
//
// Ranking each ID separately can split a router's traffic across rows and
// push it out of the top results. A rule with traffic only in the previous
// period would also be missing from the router's trend.
//
// The raw and materialized view readers use the same grouping logic here
// to sum each period's totals before computing trends and applying the
// ranking limit. Both reuse their existing queries. Other dimensions keep
// their usual per-ID rankings.
type RouterRankingGroups map[string]routerGroup

type routerGroup struct {
	owner string
	ids   []string
}

// Add registers a router and its disjoint set of logged IDs (including itself).
func (groups RouterRankingGroups) Add(router string, ids []string) {
	for _, id := range ids {
		groups[id] = routerGroup{owner: router, ids: ids}
	}
}

// Resolve returns the current router and its shared, read-only list of
// logged IDs. A standalone or unknown ID maps to itself with no extra IDs.
func (groups RouterRankingGroups) Resolve(id string) (string, []string) {
	if group, ok := groups[id]; ok {
		return group.owner, group.ids
	}
	return id, nil
}

// WithRouterRankingGroups keeps the ownership snapshot on the same scoped
// read as the ranking. The caller applies its limit after grouping.
func WithRouterRankingGroups(ctx context.Context, groups RouterRankingGroups) context.Context {
	return context.WithValue(ctx, routerGroupsKey{}, groups)
}

func routerGroupsFor(ctx context.Context, dimension RankingDimension) RouterRankingGroups {
	if dimension != RankingDimensionModelRouter || ctx == nil {
		return nil
	}
	groups, _ := ctx.Value(routerGroupsKey{}).(RouterRankingGroups)
	return groups
}

// previousIDs preserves the raw reader's restriction to currently ranked
// entities while including siblings active only in the comparison period.
func (groups RouterRankingGroups) previousIDs(ids []string) []string {
	seen := make(map[string]bool)
	expanded := make([]string, 0, len(ids))
	for _, id := range ids {
		group := groups[id]
		if len(group.ids) == 0 {
			expanded = append(expanded, id)
			continue
		}
		if !seen[group.owner] {
			seen[group.owner] = true
			expanded = append(expanded, group.ids...)
		}
	}
	return expanded
}

// merge combines the current rows in place. Look up the previous totals
// directly in the reader's existing index, including rules absent today.
func (groups RouterRankingGroups) merge(rows []DimensionRankingWithTrend, previous func(string) DimensionRankingEntry) []DimensionRankingWithTrend {
	merged := rows[:0]
	at := make(map[string]int)
	for _, row := range rows {
		if group := groups[row.ID]; len(group.ids) > 0 {
			row.ID = group.owner
			if i, ok := at[row.ID]; ok {
				merged[i].TotalRequests += row.TotalRequests
				merged[i].TotalTokens += row.TotalTokens
				merged[i].TotalCost += row.TotalCost
				continue
			}
			at[row.ID] = len(merged)
		}
		merged = append(merged, row)
	}
	for id, i := range at {
		var prev DimensionRankingEntry
		for _, member := range groups[id].ids {
			totals := previous(member)
			prev.TotalRequests += totals.TotalRequests
			prev.TotalTokens += totals.TotalTokens
			prev.TotalCost += totals.TotalCost
		}
		if prev.TotalRequests > 0 {
			row := &merged[i]
			row.Trend = DimensionRankingTrend{
				HasPreviousPeriod: true,
				RequestsTrend:     pctChange(float64(prev.TotalRequests), float64(row.TotalRequests)),
				TokensTrend:       metricTrend(float64(prev.TotalTokens), float64(row.TotalTokens)),
				CostTrend:         metricTrend(prev.TotalCost, row.TotalCost),
			}
		}
	}
	return merged
}
