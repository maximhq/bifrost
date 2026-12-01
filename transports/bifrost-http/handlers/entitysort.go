package handlers

import (
	"context"

	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
)

// SetExternalEntityGovernanceResolver injects the resolver the team and customer usage sorts use.
func (h *GovernanceHandler) SetExternalEntityGovernanceResolver(resolver ExternalEntityGovernanceResolver) {
	h.externalEntityGovernanceResolver = resolver
}

// teamSortValues and customerSortValues are the sort_by values the team and customer lists accept.
var (
	teamSortValues     = append([]string{"name", "created_at", "virtual_key_count"}, UsageSortValues...)
	customerSortValues = append([]string{"name", "created_at", "team_count", "virtual_key_count"}, UsageSortValues...)
)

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

// sortTeams orders teams by sortBy.
func (h *GovernanceHandler) sortTeams(ctx context.Context, teams []configstoreTables.TableTeam, sortBy string, desc bool) {
	var external map[string]ExternalGovernance
	if IsUsageSort(sortBy) {
		ids := make([]string, len(teams))
		for i := range teams {
			ids[i] = teams[i].ID
		}
		external = h.entityGovernance(ctx, "team", ids)
	}
	SortListRows(teams, func(t *configstoreTables.TableTeam) ListSortKey {
		switch sortBy {
		case "name":
			return TextSortKey(t.Name)
		case "created_at":
			return NumberSortKey(float64(t.CreatedAt.UnixNano()))
		case "virtual_key_count":
			return NumberSortKey(float64(t.VirtualKeyCount))
		}
		return usageKeyOf(external, t.ID, t.Budgets, t.RateLimit, sortBy)
	}, func(t *configstoreTables.TableTeam) string { return t.ID }, desc)
}

// sortCustomers orders customers by sortBy.
func (h *GovernanceHandler) sortCustomers(ctx context.Context, customers []configstoreTables.TableCustomer, sortBy string, desc bool) {
	var external map[string]ExternalGovernance
	if IsUsageSort(sortBy) {
		ids := make([]string, len(customers))
		for i := range customers {
			ids[i] = customers[i].ID
		}
		external = h.entityGovernance(ctx, "customer", ids)
	}
	SortListRows(customers, func(c *configstoreTables.TableCustomer) ListSortKey {
		switch sortBy {
		case "name":
			return TextSortKey(c.Name)
		case "created_at":
			return NumberSortKey(float64(c.CreatedAt.UnixNano()))
		case "team_count":
			return NumberSortKey(float64(c.TeamCount))
		case "virtual_key_count":
			return NumberSortKey(float64(c.VirtualKeyCount))
		}
		return usageKeyOf(external, c.ID, c.Budgets, c.RateLimit, sortBy)
	}, func(c *configstoreTables.TableCustomer) string { return c.ID }, desc)
}
