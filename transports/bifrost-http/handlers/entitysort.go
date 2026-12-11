package handlers

import (
	"context"

	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
)

// SetExternalEntityGovernanceResolver injects the resolver the record list's usage sort uses.
func (h *GovernanceHandler) SetExternalEntityGovernanceResolver(resolver ExternalEntityGovernanceResolver) {
	h.externalEntityGovernanceResolver = resolver
}

// entitySortValues are the sort_by values the record list accepts.
var entitySortValues = append([]string{"name", "created_at", "member_count", "virtual_key_count"}, UsageSortValues...)

// entityGovernance returns, keyed by id, the external governance of the entities of kind that have
// one. A resolver error logs and returns nothing, so every entity sorts by its own limits.
func (h *GovernanceHandler) entityGovernance(ctx context.Context, kind string, ids []string) map[string]ExternalGovernance {
	if h.externalEntityGovernanceResolver == nil || len(ids) == 0 {
		return nil
	}
	gov, err := h.externalEntityGovernanceResolver(ctx, kind, ids)
	if err != nil {
		logger.Error("failed to resolve %s access profile limits for the list sort: %v", kind, err)
		return nil
	}
	return gov
}

// usageKeyOf is an entity's usage sort key: its external governance when it has one, else its own.
func usageKeyOf(external map[string]ExternalGovernance, id string, budgets []configstoreTables.TableBudget, rateLimit *configstoreTables.TableRateLimit, sortBy string) ListSortKey {
	if gov, ok := external[id]; ok {
		budgets, rateLimit = gov.Budgets, gov.RateLimit
	}
	return UsageSortKey(budgets, []*configstoreTables.TableRateLimit{rateLimit}, sortBy)
}

// sortEntities orders records of one type by sortBy.
func (h *GovernanceHandler) sortEntities(ctx context.Context, entityType string, records []configstoreTables.TableEntity, sortBy string, desc bool) {
	var external map[string]ExternalGovernance
	if IsUsageSort(sortBy) {
		ids := make([]string, len(records))
		for i := range records {
			ids[i] = records[i].ID
		}
		external = h.entityGovernance(ctx, entityType, ids)
	}
	SortListRows(records, func(e *configstoreTables.TableEntity) ListSortKey {
		switch sortBy {
		case "name":
			return TextSortKey(e.Name)
		case "created_at":
			return NumberSortKey(float64(e.CreatedAt.UnixNano()))
		case "member_count":
			return NumberSortKey(float64(e.MemberCount))
		case "virtual_key_count":
			return NumberSortKey(float64(e.VirtualKeyCount))
		}
		return usageKeyOf(external, e.ID, e.Budgets, e.RateLimit, sortBy)
	}, func(e *configstoreTables.TableEntity) string { return e.ID }, desc)
}
