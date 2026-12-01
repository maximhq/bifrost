package handlers

import (
	"context"
	"maps"
	"sort"
	"strings"

	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
)

// The sort_by values for the Budget and Rate Limits columns, which the handler orders itself.
const (
	virtualKeySortBudgetUsed        = "budget_used"
	virtualKeySortBudgetSpent       = "budget_spent"
	virtualKeySortRateLimitUsed     = "rate_limit_used"
	virtualKeySortRateLimitTokens   = "rate_limit_tokens"
	virtualKeySortRateLimitRequests = "rate_limit_requests"
)

// virtualKeyUsageSortBatch is how many key rows one read of a usage sort loads.
const virtualKeyUsageSortBatch = 10000

// isVirtualKeyUsageSort reports whether sortBy orders by budget or rate-limit usage.
func isVirtualKeyUsageSort(sortBy string) bool {
	switch sortBy {
	case virtualKeySortBudgetUsed, virtualKeySortBudgetSpent, virtualKeySortRateLimitUsed, virtualKeySortRateLimitTokens, virtualKeySortRateLimitRequests:
		return true
	}
	return false
}

// SetExternalGovernanceBatchResolver injects the batched governance resolver the usage sorts use.
func (h *GovernanceHandler) SetExternalGovernanceBatchResolver(resolver ExternalGovernanceBatchResolver) {
	h.externalGovernanceBatchResolver = resolver
}

// getVirtualKeysSortedByUsage orders every key matching params by the budgets or rate limit the
// list shows for it, then loads the requested page. The order cannot come from SQL: an
// access-profile key shows its profile's limits, which only the external resolver knows.
func (h *GovernanceHandler) getVirtualKeysSortedByUsage(ctx context.Context, params configstore.VirtualKeyQueryParams) ([]configstoreTables.TableVirtualKey, int64, error) {
	all, total, err := h.loadVirtualKeysForUsageSort(ctx, params)
	if err != nil {
		return nil, 0, err
	}
	if err := h.hydrateVKListGovernance(ctx, all); err != nil {
		return nil, 0, err
	}
	shown := h.displayGovernanceForSort(ctx, all)
	sortVirtualKeysByUsage(all, shown, params.SortBy, strings.EqualFold(params.Order, "desc"))

	// The page is reloaded by id in one read the store caps at virtualKeyUsageSortBatch rows, so a
	// larger limit is clamped here; otherwise the store would pick which of the ids to return.
	limit := params.Limit
	if limit <= 0 || limit > virtualKeyUsageSortBatch {
		limit = virtualKeyUsageSortBatch
	}
	start := min(max(params.Offset, 0), len(all))
	end := min(start+limit, len(all))
	if start == end {
		return []configstoreTables.TableVirtualKey{}, total, nil
	}
	ids := make([]string, 0, end-start)
	for i := start; i < end; i++ {
		ids = append(ids, all[i].ID)
	}

	page, _, err := h.configStore.GetVirtualKeysPaginated(ctx, configstore.VirtualKeyQueryParams{IDs: ids, Limit: len(ids), Export: true})
	if err != nil {
		return nil, 0, err
	}
	byID := make(map[string]configstoreTables.TableVirtualKey, len(page))
	for i := range page {
		byID[page[i].ID] = page[i]
	}
	ordered := make([]configstoreTables.TableVirtualKey, 0, len(ids))
	for _, id := range ids {
		if vk, ok := byID[id]; ok {
			ordered = append(ordered, vk)
		}
	}
	return ordered, total, nil
}

// loadVirtualKeysForUsageSort loads every key matching params without relations, in batches.
func (h *GovernanceHandler) loadVirtualKeysForUsageSort(ctx context.Context, params configstore.VirtualKeyQueryParams) ([]configstoreTables.TableVirtualKey, int64, error) {
	lite := params
	lite.SortBy = ""
	lite.Order = ""
	lite.Export = true
	lite.SkipRelations = true
	lite.Limit = virtualKeyUsageSortBatch
	var all []configstoreTables.TableVirtualKey
	var total int64
	for offset := 0; ; offset += virtualKeyUsageSortBatch {
		lite.Offset = offset
		rows, count, err := h.configStore.GetVirtualKeysPaginated(ctx, lite)
		if err != nil {
			return nil, 0, err
		}
		total = count
		all = append(all, rows...)
		if len(rows) < virtualKeyUsageSortBatch || int64(len(all)) >= count {
			break
		}
	}
	return all, total, nil
}

// displayGovernanceForSort returns, per key id, the budgets and rate limit the list response
// carries for it: its own, or the access-profile ones applyExternalBudgets swaps in. A resolver
// error falls back to the per-key resolver, then to the key's own rows, as applyExternalBudgets does.
func (h *GovernanceHandler) displayGovernanceForSort(ctx context.Context, vks []configstoreTables.TableVirtualKey) map[string]ExternalVKGovernance {
	out := make(map[string]ExternalVKGovernance, len(vks))
	for i := range vks {
		out[vks[i].ID] = ExternalVKGovernance{Budgets: vks[i].Budgets, RateLimit: vks[i].RateLimit}
	}
	if h.externalGovernanceBatchResolver != nil {
		external, err := h.externalGovernanceBatchResolver(ctx, virtualKeyPtrs(vks))
		if err == nil {
			maps.Copy(out, external)
			return out
		}
		logger.Error("failed to resolve external governance for the key list sort: %v", err)
	}
	if h.externalQuotaBudgetResolver == nil {
		return out
	}
	for i := range vks {
		ext, err := h.externalQuotaBudgetResolver(ctx, &vks[i])
		if err != nil {
			logger.Error("failed to resolve external budgets for VK %s: %v", vks[i].ID, err)
			continue
		}
		if ext == nil {
			continue
		}
		budgets := make([]configstoreTables.TableBudget, len(ext.Budgets))
		for j := range ext.Budgets {
			budgets[j] = ext.Budgets[j].TableBudget
		}
		out[vks[i].ID] = ExternalVKGovernance{Budgets: budgets, RateLimit: ext.RateLimit}
	}
	return out
}

// usageSortKey is one key's position in a usage sort: whether it has anything to compare, then a
// primary and a secondary value.
type usageSortKey struct {
	present            bool
	primary, secondary float64
}

// budgetUsage is how full a key's fullest budget is, against its limit with any active override,
// and the most spent on any one budget.
func budgetUsage(budgets []configstoreTables.TableBudget) (present bool, used, spent float64) {
	for i := range budgets {
		b := &budgets[i]
		present = true
		if limit := b.EffectiveMaxLimit(); limit > 0 {
			used = max(used, b.CurrentUsage/limit)
		}
		spent = max(spent, b.CurrentUsage)
	}
	return present, used, spent
}

// rateLimitUsage is a rate limit's usage per dimension. A dimension counts only when it has a
// positive max limit, the same rule the Rate Limits cell uses to draw a bar.
func rateLimitUsage(rl *configstoreTables.TableRateLimit) (hasTokens, hasRequests bool, tokenShare, requestShare, tokens, requests float64) {
	if rl == nil {
		return
	}
	if rl.TokenMaxLimit != nil && *rl.TokenMaxLimit > 0 {
		hasTokens = true
		tokens = float64(rl.TokenCurrentUsage)
		tokenShare = tokens / float64(*rl.TokenMaxLimit)
	}
	if rl.RequestMaxLimit != nil && *rl.RequestMaxLimit > 0 {
		hasRequests = true
		requests = float64(rl.RequestCurrentUsage)
		requestShare = requests / float64(*rl.RequestMaxLimit)
	}
	return
}

// usageSortKeyFor builds a key's sort position for sortBy.
func usageSortKeyFor(gov ExternalVKGovernance, sortBy string) usageSortKey {
	switch sortBy {
	case virtualKeySortBudgetUsed, virtualKeySortBudgetSpent:
		present, used, spent := budgetUsage(gov.Budgets)
		if sortBy == virtualKeySortBudgetSpent {
			return usageSortKey{present, spent, used}
		}
		return usageSortKey{present, used, spent}
	}
	hasTokens, hasRequests, tokenShare, requestShare, tokens, requests := rateLimitUsage(gov.RateLimit)
	switch sortBy {
	case virtualKeySortRateLimitTokens:
		return usageSortKey{hasTokens, tokens, tokenShare}
	case virtualKeySortRateLimitRequests:
		return usageSortKey{hasRequests, requests, requestShare}
	}
	return usageSortKey{hasTokens || hasRequests, max(tokenShare, requestShare), min(tokenShare, requestShare)}
}

// sortVirtualKeysByUsage orders keys by sortBy's primary value, then its secondary, then id. Keys
// with nothing to compare go last in either direction.
func sortVirtualKeysByUsage(vks []configstoreTables.TableVirtualKey, shown map[string]ExternalVKGovernance, sortBy string, desc bool) {
	keys := make(map[string]usageSortKey, len(vks))
	for i := range vks {
		keys[vks[i].ID] = usageSortKeyFor(shown[vks[i].ID], sortBy)
	}
	sort.SliceStable(vks, func(i, j int) bool {
		a, b := keys[vks[i].ID], keys[vks[j].ID]
		if a.present != b.present {
			return a.present
		}
		if a.primary != b.primary {
			return (a.primary < b.primary) != desc
		}
		if a.secondary != b.secondary {
			return (a.secondary < b.secondary) != desc
		}
		return vks[i].ID < vks[j].ID
	})
}
