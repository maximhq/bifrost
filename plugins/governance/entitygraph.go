package governance

import (
	"context"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/entitygraph"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore/registry"
)

// EntityGraph returns the organization as entity types and record links: the snapshot the live store
// keeps current from teams and any part a deployment adds. It is never nil and must be treated as
// read-only.
func (gs *LocalGovernanceStore) EntityGraph() *entitygraph.Graph { return gs.live.Views.EntityGraph() }

// EntityLimitReader returns the display name and the limits a record holds directly, for a record of
// a type the live store keeps no governance collection of. ok is false for a record it does not hold.
// It is called on the request path, so it reads memory only.
type EntityLimitReader func(ref entitygraph.Ref) (name string, budgetIDs []string, rateLimitID string, ok bool)

// SetEntityLimitReader registers how the store reads the limits of records of types a deployment
// defines, so their keys and members are charged through the same chain as teams and customers.
func (gs *LocalGovernanceStore) SetEntityLimitReader(read EntityLimitReader) {
	gs.entityLimitReader.Store(&read)
}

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
// rate limit its owner pair names or, for a type a deployment keeps in a table of its own, what its
// EntityLimitReader returns.
func (gs *LocalGovernanceStore) EntityLimits(_ context.Context, ref entitygraph.Ref) (budgets []schemas.Limit, rateLimits []schemas.Limit) {
	var name, rateLimitID string
	var budgetIDs []string
	if record, ok := gs.Entity(ref); ok && (len(record.BudgetIDs) > 0 || record.RateLimitID != "") {
		name, budgetIDs, rateLimitID = record.Name, record.BudgetIDs, record.RateLimitID
	} else if read := gs.entityLimitReader.Load(); read != nil {
		if name, budgetIDs, rateLimitID, ok = (*read)(ref); !ok {
			return nil, nil
		}
	} else {
		return nil, nil
	}
	holder := grant.EntityLimitHolder(ref.Type)
	return grant.LimitsHeldBy(holder, ref.ID, name, "", "", budgetIDs...),
		grant.LimitsHeldBy(holder, ref.ID, name, "", "", idList(rateLimitID)...)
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
// A request scoped to one customer is funded by that customer alone among the customers above owner;
// owner itself is never dropped, so a customer that owns a key still funds it.
func (gs *LocalGovernanceStore) ChainLimits(ctx context.Context, owner entitygraph.Ref, scopedCustomerID string) (budgets []schemas.Limit, rateLimits []schemas.Limit) {
	if owner.ID == "" {
		return nil, nil
	}
	budgets, rateLimits = gs.EntityLimits(ctx, owner)
	for _, ancestor := range gs.EntityGraph().Ancestors(owner) {
		if ancestor.Type == schemas.EntityTypeCustomer && scopedCustomerID != "" && ancestor.ID != scopedCustomerID {
			continue
		}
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
	keyOrganizationOf(gs.live, vk, scopedCustomerOf(ctx)).stamp(ctx)
}
