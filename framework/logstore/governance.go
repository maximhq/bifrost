package logstore

import (
	"slices"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
)

// governanceSnapshotTarget describes the persisted request-time attribution shared
// by MCP and A2A logs.
type governanceSnapshotTarget struct {
	virtualKeyID, virtualKeyName       **string
	userID, userName                   **string
	userEmail                          **string // nil for tables without a user_email column
	teamID, teamName                   **string
	customerID, customerName           **string
	businessUnitID, businessUnitName   **string
	projectID, projectName             **string
	teamIDs, teamNames                 *[]string
	customerIDs, customerNames         *[]string
	businessUnitIDs, businessUnitNames *[]string
	budgetIDs, rateLimitIDs            *[]string
}

// ApplyGovernanceContext records the request's governance attribution on the entry: every id the
// request settled, and the name that id had at the time.
//
// The names are snapshots, not a cache of the current directory. That is the whole point of writing
// them here rather than resolving them when the log is read: a row keeps saying who made the call
// after the team is renamed or the key is deleted, and it says it without a lookup.
//
// Two rules follow from that. A value the context does not carry leaves whatever is already on the
// entry alone, so a later hook stamping a partially settled identity cannot blank what an earlier one
// knew. And changing an id clears the name beside it, because a name belongs to the id it was read
// with — an id paired with some other entity's name is worse than an id with no name at all.
func (l *MCPToolLog) ApplyGovernanceContext(ctx *schemas.BifrostContext) {
	if l == nil {
		return
	}
	applyGovernanceContext(ctx, governanceSnapshotTarget{
		virtualKeyID: &l.VirtualKeyID, virtualKeyName: &l.VirtualKeyName,
		userID: &l.UserID, userName: &l.UserName, userEmail: &l.UserEmail,
		teamID: &l.TeamID, teamName: &l.TeamName,
		customerID: &l.CustomerID, customerName: &l.CustomerName,
		businessUnitID: &l.BusinessUnitID, businessUnitName: &l.BusinessUnitName,
		projectID: &l.ProjectID, projectName: &l.ProjectName,
		teamIDs: &l.TeamIDsParsed, teamNames: &l.TeamNamesParsed,
		customerIDs: &l.CustomerIDsParsed, customerNames: &l.CustomerNamesParsed,
		businessUnitIDs: &l.BusinessUnitIDsParsed, businessUnitNames: &l.BusinessUnitNamesParsed,
		budgetIDs: &l.BudgetIDsParsed, rateLimitIDs: &l.RateLimitIDsParsed,
	})
	l.ApplyEntityContext(ctx)
}

// ApplyGovernanceContext records the request's governance attribution on an agent log row, with the
// same snapshot rules as the MCP tool log.
func (l *AgentLog) ApplyGovernanceContext(ctx *schemas.BifrostContext) {
	if l == nil {
		return
	}
	applyGovernanceContext(ctx, governanceSnapshotTarget{
		virtualKeyID: &l.VirtualKeyID, virtualKeyName: &l.VirtualKeyName,
		userID: &l.UserID, userName: &l.UserName,
		teamID: &l.TeamID, teamName: &l.TeamName,
		customerID: &l.CustomerID, customerName: &l.CustomerName,
		businessUnitID: &l.BusinessUnitID, businessUnitName: &l.BusinessUnitName,
		projectID: &l.ProjectID, projectName: &l.ProjectName,
		teamIDs: &l.TeamIDsParsed, teamNames: &l.TeamNamesParsed,
		customerIDs: &l.CustomerIDsParsed, customerNames: &l.CustomerNamesParsed,
		businessUnitIDs: &l.BusinessUnitIDsParsed, businessUnitNames: &l.BusinessUnitNamesParsed,
		budgetIDs: &l.BudgetIDsParsed, rateLimitIDs: &l.RateLimitIDsParsed,
	})
	l.ApplyEntityContext(ctx)
}

// applyGovernanceContext writes the context's governance ids and names onto the target fields,
// leaving a field alone when the context does not carry it.
func applyGovernanceContext(ctx *schemas.BifrostContext, target governanceSnapshotTarget) {
	if ctx == nil {
		return
	}
	// Runs before the dimension loop overwrites userID: the email belongs to the user id it was read with.
	if target.userEmail != nil {
		if id := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyUserID); id != "" {
			if *target.userID == nil || **target.userID != id {
				*target.userEmail = nil
			}
			if email := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyUserEmail); email != "" && (*target.userEmail == nil || **target.userEmail == "") {
				*target.userEmail = &email
			}
		}
	}
	for _, dimension := range []struct {
		idKey, nameKey schemas.BifrostContextKey
		id, name       **string
	}{
		{schemas.BifrostContextKeyGovernanceVirtualKeyID, schemas.BifrostContextKeyGovernanceVirtualKeyName, target.virtualKeyID, target.virtualKeyName},
		{schemas.BifrostContextKeyUserID, schemas.BifrostContextKeyUserName, target.userID, target.userName},
		{schemas.BifrostContextKeyGovernanceTeamID, schemas.BifrostContextKeyGovernanceTeamName, target.teamID, target.teamName},
		{schemas.BifrostContextKeyGovernanceCustomerID, schemas.BifrostContextKeyGovernanceCustomerName, target.customerID, target.customerName},
		{schemas.BifrostContextKeyGovernanceBusinessUnitID, schemas.BifrostContextKeyGovernanceBusinessUnitName, target.businessUnitID, target.businessUnitName},
		{schemas.BifrostContextKeyGovernanceProjectID, schemas.BifrostContextKeyGovernanceProjectName, target.projectID, target.projectName},
	} {
		id := bifrost.GetStringFromContext(ctx, dimension.idKey)
		if id == "" {
			continue
		}
		if *dimension.id == nil || **dimension.id != id {
			*dimension.name = nil
		}
		*dimension.id = &id
		if name := bifrost.GetStringFromContext(ctx, dimension.nameKey); name != "" && (*dimension.name == nil || **dimension.name == "") {
			*dimension.name = &name
		}
	}
	// The ids and names of a set are stored index-aligned, so they are read from
	// the context and written to the entry together, never one without the other.
	for _, set := range []struct {
		idsKey, namesKey schemas.BifrostContextKey
		ids, names       *[]string
	}{
		{schemas.BifrostContextKeyGovernanceTeamIDs, schemas.BifrostContextKeyGovernanceTeamNames, target.teamIDs, target.teamNames},
		{schemas.BifrostContextKeyGovernanceCustomerIDs, schemas.BifrostContextKeyGovernanceCustomerNames, target.customerIDs, target.customerNames},
		{schemas.BifrostContextKeyGovernanceBusinessUnitIDs, schemas.BifrostContextKeyGovernanceBusinessUnitNames, target.businessUnitIDs, target.businessUnitNames},
	} {
		ids, _ := ctx.Value(set.idsKey).([]string)
		if len(ids) == 0 {
			continue
		}
		names, _ := ctx.Value(set.namesKey).([]string)
		*set.ids = slices.Clone(ids)
		*set.names = slices.Clone(names)
	}
	// Budgets and rate limits are recorded as ids alone, as they are on the logs
	// table: neither entity carries a display name.
	for _, set := range []struct {
		key    schemas.BifrostContextKey
		target *[]string
	}{
		{schemas.BifrostContextKeyGovernanceBudgetIDs, target.budgetIDs},
		{schemas.BifrostContextKeyGovernanceRateLimitIDs, target.rateLimitIDs},
	} {
		if ids, _ := ctx.Value(set.key).([]string); len(ids) > 0 {
			*set.target = slices.Clone(ids)
		}
	}
}

// ApplyGovernanceContext records the request's governance attribution on a Relay Logs row: the
// virtual key, user, team, customer, business unit and project, and the budgets and rate limits the
// call was charged against. The multi-valued team, customer and business unit sets are not stored on
// this table; the primary of each is.
func (l *RelayLog) ApplyGovernanceContext(ctx *schemas.BifrostContext) {
	if l == nil {
		return
	}
	applyGovernanceContext(ctx, governanceSnapshotTarget{
		virtualKeyID: &l.VirtualKeyID, virtualKeyName: &l.VirtualKeyName,
		userID: &l.UserID, userName: &l.UserName, userEmail: &l.UserEmail,
		teamID: &l.TeamID, teamName: &l.TeamName,
		customerID: &l.CustomerID, customerName: &l.CustomerName,
		businessUnitID: &l.BusinessUnitID, businessUnitName: &l.BusinessUnitName,
		projectID: &l.ProjectID, projectName: &l.ProjectName,
		teamIDs: &l.TeamIDsParsed, teamNames: &l.TeamNamesParsed,
		customerIDs: &l.CustomerIDsParsed, customerNames: &l.CustomerNamesParsed,
		businessUnitIDs: &l.BusinessUnitIDsParsed, businessUnitNames: &l.BusinessUnitNamesParsed,
		budgetIDs: &l.BudgetIDsParsed, rateLimitIDs: &l.RateLimitIDsParsed,
	})
	l.ApplyEntityContext(ctx)
}

// EntityID is how entity_ids stores one organization record; see schemas.EntityKey.
func EntityID(entityType, id string) string {
	return schemas.EntityKey(entityType, id)
}

// entityAttribution is the per-type attribution a row already carries. It is folded into entity_ids
// so builds that stamp only the team, customer and business unit keys still record those records.
type entityAttribution struct {
	teamID, customerID, businessUnitID    *string
	teamIDs, customerIDs, businessUnitIDs []string
}

// mergeEntityIDs adds every record the request is attributed to onto existing, once each. Existing
// values are kept, as everywhere else in the snapshot: a later hook with less context never removes
// a record an earlier one knew.
func mergeEntityIDs(existing []string, refs []schemas.EntityRef, row entityAttribution) []string {
	merged := slices.Clone(existing)
	seen := make(map[string]struct{}, len(merged))
	for _, value := range merged {
		seen[value] = struct{}{}
	}
	add := func(entityType, id string) {
		if entityType == "" || id == "" {
			return
		}
		value := EntityID(entityType, id)
		if _, ok := seen[value]; ok {
			return
		}
		seen[value] = struct{}{}
		merged = append(merged, value)
	}
	for _, ref := range refs {
		add(ref.Type, ref.ID)
	}
	for _, set := range []struct {
		entityType string
		scalar     *string
		ids        []string
	}{
		{schemas.EntityTypeTeam, row.teamID, row.teamIDs},
		{schemas.EntityTypeCustomer, row.customerID, row.customerIDs},
		{schemas.EntityTypeBusinessUnit, row.businessUnitID, row.businessUnitIDs},
	} {
		if set.scalar != nil {
			add(set.entityType, *set.scalar)
		}
		for _, id := range set.ids {
			add(set.entityType, id)
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

// contextEntities reads the request's full entity set; nil when governance stamped none.
func contextEntities(ctx *schemas.BifrostContext) []schemas.EntityRef {
	if ctx == nil {
		return nil
	}
	refs, _ := ctx.Value(schemas.BifrostContextKeyGovernanceEntities).([]schemas.EntityRef)
	return refs
}

// ApplyEntityContext records every organization record the request is attributed to, of any entity
// type, in entity_ids. Call it after the row's team, customer and business unit fields are set.
func (l *Log) ApplyEntityContext(ctx *schemas.BifrostContext) {
	if l == nil {
		return
	}
	l.EntityIDsParsed = mergeEntityIDs(l.EntityIDsParsed, contextEntities(ctx), entityAttribution{
		teamID: l.TeamID, customerID: l.CustomerID, businessUnitID: l.BusinessUnitID,
		teamIDs: l.TeamIDsParsed, customerIDs: l.CustomerIDsParsed, businessUnitIDs: l.BusinessUnitIDsParsed,
	})
}

// ApplyEntityContext records every organization record the tool call is attributed to in entity_ids.
func (l *MCPToolLog) ApplyEntityContext(ctx *schemas.BifrostContext) {
	if l == nil {
		return
	}
	l.EntityIDsParsed = mergeEntityIDs(l.EntityIDsParsed, contextEntities(ctx), entityAttribution{
		teamID: l.TeamID, customerID: l.CustomerID, businessUnitID: l.BusinessUnitID,
		teamIDs: l.TeamIDsParsed, customerIDs: l.CustomerIDsParsed, businessUnitIDs: l.BusinessUnitIDsParsed,
	})
}

// ApplyEntityContext records every organization record the agent operation is attributed to in entity_ids.
func (l *AgentLog) ApplyEntityContext(ctx *schemas.BifrostContext) {
	if l == nil {
		return
	}
	l.EntityIDsParsed = mergeEntityIDs(l.EntityIDsParsed, contextEntities(ctx), entityAttribution{
		teamID: l.TeamID, customerID: l.CustomerID, businessUnitID: l.BusinessUnitID,
		teamIDs: l.TeamIDsParsed, customerIDs: l.CustomerIDsParsed, businessUnitIDs: l.BusinessUnitIDsParsed,
	})
}

// ApplyEntityContext records every organization record the relay call is attributed to in entity_ids.
func (l *RelayLog) ApplyEntityContext(ctx *schemas.BifrostContext) {
	if l == nil {
		return
	}
	l.EntityIDsParsed = mergeEntityIDs(l.EntityIDsParsed, contextEntities(ctx), entityAttribution{
		teamID: l.TeamID, customerID: l.CustomerID, businessUnitID: l.BusinessUnitID,
		teamIDs: l.TeamIDsParsed, customerIDs: l.CustomerIDsParsed, businessUnitIDs: l.BusinessUnitIDsParsed,
	})
}

// ApplyEntityRefs records the given records, plus the row's own team, customer and business unit, in
// entity_ids. It is for writers that resolve attribution without a request context.
func (l *MCPToolLog) ApplyEntityRefs(refs []schemas.EntityRef) {
	if l == nil {
		return
	}
	l.EntityIDsParsed = mergeEntityIDs(l.EntityIDsParsed, refs, entityAttribution{
		teamID: l.TeamID, customerID: l.CustomerID, businessUnitID: l.BusinessUnitID,
		teamIDs: l.TeamIDsParsed, customerIDs: l.CustomerIDsParsed, businessUnitIDs: l.BusinessUnitIDsParsed,
	})
}
