package schemas

import (
	"context"
	"slices"
	"strings"
)

// ContextEntityKeys lists every organization record ctx is attributed to as "<entity_type>:<id>":
// the full entity set governance stamped, plus the team, customer and business unit keys so builds
// that stamp only those still name them. Each record appears once, in a stable order.
func ContextEntityKeys(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	var out []string
	seen := map[string]struct{}{}
	add := func(entityType, id string) {
		if entityType == "" || id == "" {
			return
		}
		key := EntityKey(entityType, id)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	refs, _ := ctx.Value(BifrostContextKeyGovernanceEntities).([]EntityRef)
	for _, ref := range refs {
		add(ref.Type, ref.ID)
	}
	for _, set := range []struct {
		entityType string
		scalarKey  BifrostContextKey
		listKey    BifrostContextKey
	}{
		{EntityTypeTeam, BifrostContextKeyGovernanceTeamID, BifrostContextKeyGovernanceTeamIDs},
		{EntityTypeCustomer, BifrostContextKeyGovernanceCustomerID, BifrostContextKeyGovernanceCustomerIDs},
		{EntityTypeBusinessUnit, BifrostContextKeyGovernanceBusinessUnitID, BifrostContextKeyGovernanceBusinessUnitIDs},
	} {
		scalar, _ := ctx.Value(set.scalarKey).(string)
		add(set.entityType, scalar)
		ids, _ := ctx.Value(set.listKey).([]string)
		for _, id := range ids {
			add(set.entityType, id)
		}
	}
	return out
}

// ContextEntityNameKeys lists the records of ContextEntityKeys that governance stamped with a name,
// as "<entity_type>:<name>", each once. Records without a name are left out.
func ContextEntityNameKeys(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	refs, _ := ctx.Value(BifrostContextKeyGovernanceEntities).([]EntityRef)
	var out []string
	seen := map[string]struct{}{}
	for _, ref := range refs {
		if ref.Type == "" || ref.Name == "" {
			continue
		}
		key := EntityKey(ref.Type, ref.Name)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out
}

// EntityTypesOfKeys returns the distinct entity types named by "<entity_type>:<id>" keys, sorted.
// The set is bounded by how many types a deployment defines, so it is safe as a metric tag where
// the ids themselves are not.
func EntityTypesOfKeys(keys []string) []string {
	var out []string
	for _, key := range keys {
		entityType, _, ok := strings.Cut(key, ":")
		if !ok || entityType == "" || slices.Contains(out, entityType) {
			continue
		}
		out = append(out, entityType)
	}
	slices.Sort(out)
	return out
}
