package governance

import (
	"context"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/entitygraph"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore/registry"
)

// EntityGraph returns the organization as the live store keeps it. It is never nil and must be treated as
// read-only.
func (gs *LocalGovernanceStore) EntityGraph() *entitygraph.Graph { return gs.live.Views.EntityGraph() }

// Entity returns a record the live store holds, read-only.
func (gs *LocalGovernanceStore) Entity(ref entitygraph.Ref) (*registry.Entity, bool) {
	return gs.live.Collections.Entities.Get(registry.EntityKey(ref.Type, ref.ID))
}

// EntityName returns a record's display name, or "" when the store does not hold it.
func (gs *LocalGovernanceStore) EntityName(ref entitygraph.Ref) string {
	if record, ok := gs.Entity(ref); ok {
		return record.Name
	}
	return ""
}

// EntityLimits returns the limits a record holds directly, named after the record: the budgets and
// rate limit its owner pair names.
func (gs *LocalGovernanceStore) EntityLimits(_ context.Context, ref entitygraph.Ref) (budgets []schemas.Limit, rateLimits []schemas.Limit) {
	record, ok := gs.Entity(ref)
	if !ok {
		return nil, nil
	}
	holder := grant.EntityLimitHolder(ref.Type)
	return grant.LimitsHeldBy(holder, ref.ID, record.Name, "", "", record.BudgetIDs...),
		grant.LimitsHeldBy(holder, ref.ID, record.Name, "", "", idList(record.RateLimitID)...)
}

// CollectEntityBudgets returns the live budgets a record holds, or nil when it holds none.
func (gs *LocalGovernanceStore) CollectEntityBudgets(ctx context.Context, ref entitygraph.Ref) []*configstoreTables.TableBudget {
	record, ok := gs.Entity(ref)
	if !ok {
		return nil
	}
	return gs.loadBudgets(ctx, record.BudgetIDs)
}

// CollectEntityRateLimits returns the live rate limit a record holds (at most one), or nil.
func (gs *LocalGovernanceStore) CollectEntityRateLimits(ctx context.Context, ref entitygraph.Ref) []*configstoreTables.TableRateLimit {
	record, ok := gs.Entity(ref)
	if !ok {
		return nil
	}
	return gs.loadRateLimits(ctx, record.RateLimitID)
}

// ChainLimits returns the limits held by owner and by every record it sits under, each record once.
func (gs *LocalGovernanceStore) ChainLimits(ctx context.Context, owner entitygraph.Ref) (budgets []schemas.Limit, rateLimits []schemas.Limit) {
	if owner.ID == "" {
		return nil, nil
	}
	budgets, rateLimits = gs.EntityLimits(ctx, owner)
	for _, ancestor := range gs.EntityGraph().Ancestors(owner) {
		ancestorBudgets, ancestorRateLimits := gs.EntityLimits(ctx, ancestor)
		budgets = append(budgets, ancestorBudgets...)
		rateLimits = append(rateLimits, ancestorRateLimits...)
	}
	return budgets, rateLimits
}

// VirtualKeyOwner names the record that owns a key, from its owner pair. False for a key no record
// owns, including one a user owns.
func VirtualKeyOwner(vk *registry.VirtualKey) (entitygraph.Ref, bool) {
	if vk == nil || vk.OwnerType == "" || vk.OwnerType == "user" || vk.OwnerID == "" {
		return entitygraph.Ref{}, false
	}
	return entitygraph.Ref{Type: vk.OwnerType, ID: vk.OwnerID}, true
}

// EntityTypeDepth reports how far an entity type sits from people in the store's organization, so
// other plugins can order records of different types from most to least specific.
func (p *GovernancePlugin) EntityTypeDepth(entityType string) (int, bool) {
	reader, ok := p.store.(interface{ EntityGraph() *entitygraph.Graph })
	if !ok {
		return 0, false
	}
	g := reader.EntityGraph()
	if g == nil {
		return 0, false
	}
	if _, ok := g.Type(entityType); !ok {
		return 0, false
	}
	return g.Depth(entityType), true
}

// StampVirtualKeyOrganization puts the records a key sits under on ctx, the way resolution
// stamps them, for paths that look a key up outside resolution.
func (gs *LocalGovernanceStore) StampVirtualKeyOrganization(ctx *schemas.BifrostContext, vk *registry.VirtualKey) {
	if ctx == nil || vk == nil {
		return
	}
	keyOrganizationOf(gs.live, vk).stamp(ctx)
}
