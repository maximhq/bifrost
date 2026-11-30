package governance

import (
	"context"

	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
)

// UpsertBudgetConfig applies a budget config update without touching usage state.
// A budget already held keeps its usage; one not yet held is seeded from the row.
func (gs *LocalGovernanceStore) UpsertBudgetConfig(_ context.Context, id string, budget *configstoreTables.TableBudget, _ bool) {
	if budget == nil {
		return
	}
	gs.applyBudgetRecord(id, budget)
	gs.budgets.Store(id, budget)
}

// UpsertRateLimitConfig applies a rate limit config update without touching usage state.
func (gs *LocalGovernanceStore) UpsertRateLimitConfig(_ context.Context, id string, rl *configstoreTables.TableRateLimit, _ bool) {
	if rl == nil {
		return
	}
	gs.seedRateLimitState(id, rl)
	gs.rateLimits.Store(id, rl)
}

// CreateVirtualKeyInMemory loads the virtual key and all its associated limits into the
// in-memory governance state, as a node sees when first broadcasting a new key.
// The caller's pointer is not held: ProviderConfigs is shallow-cloned to protect against
// post-call mutations (e.g. hydrateVKGovernance reassigning pc.Budgets in-place).
func (gs *LocalGovernanceStore) CreateVirtualKeyInMemory(ctx context.Context, vk *configstoreTables.TableVirtualKey) {
	if vk == nil {
		return
	}
	clone := *vk
	if len(vk.ProviderConfigs) > 0 {
		clone.ProviderConfigs = make([]configstoreTables.TableVirtualKeyProviderConfig, len(vk.ProviderConfigs))
		copy(clone.ProviderConfigs, vk.ProviderConfigs)
	}

	var budgetIDs []string
	var rateLimitIDs []string

	for i := range clone.Budgets {
		b := clone.Budgets[i]
		gs.applyBudgetRecord(b.ID, &b)
		gs.budgets.Store(b.ID, &b)
		budgetIDs = append(budgetIDs, b.ID)
	}
	if clone.RateLimit != nil {
		rl := *clone.RateLimit
		gs.seedRateLimitState(rl.ID, &rl)
		gs.rateLimits.Store(rl.ID, &rl)
		rateLimitIDs = append(rateLimitIDs, rl.ID)
	}
	for i := range clone.ProviderConfigs {
		pc := clone.ProviderConfigs[i]
		for j := range pc.Budgets {
			b := pc.Budgets[j]
			gs.applyBudgetRecord(b.ID, &b)
			gs.budgets.Store(b.ID, &b)
			budgetIDs = append(budgetIDs, b.ID)
		}
		if pc.RateLimit != nil {
			rl := *pc.RateLimit
			gs.seedRateLimitState(rl.ID, &rl)
			gs.rateLimits.Store(rl.ID, &rl)
			rateLimitIDs = append(rateLimitIDs, rl.ID)
		}
	}

	gs.vkBudgetIDs.Store(vk.ID, budgetIDs)
	gs.vkRateLimitIDs.Store(vk.ID, rateLimitIDs)

	_ = gs.live.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: vk.ID}})
}

// UpdateVirtualKeyInMemory re-applies a virtual key's governance state after any field change.
// The trailing parameters existed on main for explicit limit cleanup; the live store tracks
// ownership itself, so they are accepted and ignored.
func (gs *LocalGovernanceStore) UpdateVirtualKeyInMemory(ctx context.Context, vk *configstoreTables.TableVirtualKey, _, _, _ any) {
	gs.CreateVirtualKeyInMemory(ctx, vk)
}

// CreateTeamInMemory loads a team and all its associated limits into the in-memory governance state.
func (gs *LocalGovernanceStore) CreateTeamInMemory(ctx context.Context, team *configstoreTables.TableTeam) {
	if team == nil {
		return
	}
	clone := *team
	for i := range clone.Budgets {
		b := clone.Budgets[i]
		gs.applyBudgetRecord(b.ID, &b)
		gs.budgets.Store(b.ID, &b)
	}
	if clone.RateLimit != nil {
		rl := *clone.RateLimit
		gs.seedRateLimitState(rl.ID, &rl)
		gs.rateLimits.Store(rl.ID, &rl)
	}
	gs.teams.Store(team.ID, &clone)
	_ = gs.live.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindTeam, ID: team.ID}})
}

// UpdateTeamInMemory re-applies a team's governance state after any field change.
func (gs *LocalGovernanceStore) UpdateTeamInMemory(ctx context.Context, team *configstoreTables.TableTeam) {
	gs.CreateTeamInMemory(ctx, team)
}

// DeleteTeamInMemory removes a team from in-memory state and refreshes any keys that belonged to it.
func (gs *LocalGovernanceStore) DeleteTeamInMemory(ctx context.Context, teamID string) {
	gs.teams.Delete(teamID)
	_ = gs.live.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindTeam, ID: teamID, Remove: true}})
}

// CreateCustomerInMemory loads a customer and all its associated limits into the in-memory governance state.
func (gs *LocalGovernanceStore) CreateCustomerInMemory(ctx context.Context, customer *configstoreTables.TableCustomer) {
	if customer == nil {
		return
	}
	clone := *customer
	for i := range clone.Budgets {
		b := clone.Budgets[i]
		gs.applyBudgetRecord(b.ID, &b)
		gs.budgets.Store(b.ID, &b)
	}
	if clone.RateLimit != nil {
		rl := *clone.RateLimit
		gs.seedRateLimitState(rl.ID, &rl)
		gs.rateLimits.Store(rl.ID, &rl)
	}
	gs.customers.Store(customer.ID, &clone)
	_ = gs.live.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindCustomer, ID: customer.ID}})
}

// UpdateCustomerInMemory re-applies a customer's governance state after any field change.
func (gs *LocalGovernanceStore) UpdateCustomerInMemory(ctx context.Context, customer *configstoreTables.TableCustomer) {
	gs.CreateCustomerInMemory(ctx, customer)
}

// DeleteVirtualKeyInMemory removes a virtual key and its associated limits from the in-memory
// governance state, as a node does when receiving a deletion broadcast.
func (gs *LocalGovernanceStore) DeleteVirtualKeyInMemory(ctx context.Context, vkID string) {
	if cs := gs.configStore; cs != nil {
		_ = cs.DeleteVirtualKey(ctx, vkID)
	}

	if ids, ok := gs.vkBudgetIDs.LoadAndDelete(vkID); ok {
		for _, id := range ids.([]string) {
			gs.budgets.Delete(id)
		}
	}
	if ids, ok := gs.vkRateLimitIDs.LoadAndDelete(vkID); ok {
		for _, id := range ids.([]string) {
			gs.rateLimits.Delete(id)
		}
	}

	_ = gs.live.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: vkID, Remove: true}})
}

// UpdateProviderInMemory applies new provider config settings while preserving live usage state.
// It returns a copy of the provider whose Budget and RateLimit reflect the merged (live) state.
func (gs *LocalGovernanceStore) UpdateProviderInMemory(ctx context.Context, p *configstoreTables.TableProvider) *configstoreTables.TableProvider {
	if p == nil {
		return nil
	}
	if p.Budget != nil {
		gs.applyBudgetRecord(p.Budget.ID, p.Budget)
	}
	if p.RateLimit != nil {
		gs.seedRateLimitState(p.RateLimit.ID, p.RateLimit)
	}
	result := *p
	if p.Budget != nil {
		if live := gs.LoadBudget(ctx, p.Budget.ID); live != nil {
			result.Budget = live
		}
	}
	if p.RateLimit != nil {
		result.RateLimit = gs.LoadRateLimit(ctx, p.RateLimit.ID)
	}
	return &result
}
