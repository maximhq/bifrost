package handlers

import (
	"context"
	"maps"
	"strings"

	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
)

// virtualKeyUsageSortBatch is how many key rows one read of a usage sort loads.
const virtualKeyUsageSortBatch = 10000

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
func (h *GovernanceHandler) displayGovernanceForSort(ctx context.Context, vks []configstoreTables.TableVirtualKey) map[string]ExternalGovernance {
	out := make(map[string]ExternalGovernance, len(vks))
	for i := range vks {
		out[vks[i].ID] = ExternalGovernance{Budgets: vks[i].Budgets, RateLimit: vks[i].RateLimit}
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
		out[vks[i].ID] = ExternalGovernance{Budgets: budgets, RateLimit: ext.RateLimit}
	}
	return out
}

// sortVirtualKeysByUsage orders keys by the usage sortBy names, from what the list shows for each.
func sortVirtualKeysByUsage(vks []configstoreTables.TableVirtualKey, shown map[string]ExternalGovernance, sortBy string, desc bool) {
	SortListRows(vks, func(vk *configstoreTables.TableVirtualKey) ListSortKey {
		gov := shown[vk.ID]
		return UsageSortKey(gov.Budgets, []*configstoreTables.TableRateLimit{gov.RateLimit}, sortBy)
	}, func(vk *configstoreTables.TableVirtualKey) string { return vk.ID }, desc)
}
