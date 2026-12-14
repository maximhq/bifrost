package schemas

import (
	"context"
	"slices"
	"strings"
)

// EntityAttrPrefix starts the attributes that name a request's records by type: EntityAttrKey holds
// the record names and EntityIDAttrKey the ids, aligned index by index.
const EntityAttrPrefix = "entity."

// entityIDAttrSuffix ends the id half of a type's attribute pair.
const entityIDAttrSuffix = ".id"

// EntityAttrKey is the attribute holding the names of a request's records of entityType.
func EntityAttrKey(entityType string) string { return EntityAttrPrefix + entityType }

// EntityIDAttrKey is the attribute holding the ids of a request's records of entityType.
func EntityIDAttrKey(entityType string) string {
	return EntityAttrPrefix + entityType + entityIDAttrSuffix
}

// IsEntityAttrKey reports whether key is one of the per-type record attributes. A type slug holds no
// dot, so nothing else in the "entity." namespace matches.
func IsEntityAttrKey(key string) bool {
	rest, ok := strings.CutPrefix(key, EntityAttrPrefix)
	if !ok {
		return false
	}
	rest = strings.TrimSuffix(rest, entityIDAttrSuffix)
	return rest != "" && !strings.Contains(rest, ".")
}

// ContextEntityRefs lists every organization record ctx is attributed to, with its name where one is
// known: the full entity set governance stamped, plus the team, customer and business unit keys so
// builds that stamp only those still name them. Each record appears once, in a stable order.
func ContextEntityRefs(ctx context.Context) []EntityRef {
	if ctx == nil {
		return nil
	}
	var out []EntityRef
	index := map[string]int{}
	add := func(entityType, id, name string) {
		if entityType == "" || id == "" {
			return
		}
		key := EntityKey(entityType, id)
		if i, ok := index[key]; ok {
			if out[i].Name == "" {
				out[i].Name = name
			}
			return
		}
		index[key] = len(out)
		out = append(out, EntityRef{Type: entityType, ID: id, Name: name})
	}
	refs, _ := ctx.Value(BifrostContextKeyGovernanceEntities).([]EntityRef)
	for _, ref := range refs {
		add(ref.Type, ref.ID, ref.Name)
	}
	for _, set := range []struct {
		entityType           string
		scalarID, scalarName BifrostContextKey
		listIDs, listNames   BifrostContextKey
	}{
		{EntityTypeTeam, BifrostContextKeyGovernanceTeamID, BifrostContextKeyGovernanceTeamName, BifrostContextKeyGovernanceTeamIDs, BifrostContextKeyGovernanceTeamNames},
		{EntityTypeCustomer, BifrostContextKeyGovernanceCustomerID, BifrostContextKeyGovernanceCustomerName, BifrostContextKeyGovernanceCustomerIDs, BifrostContextKeyGovernanceCustomerNames},
		{EntityTypeBusinessUnit, BifrostContextKeyGovernanceBusinessUnitID, BifrostContextKeyGovernanceBusinessUnitName, BifrostContextKeyGovernanceBusinessUnitIDs, BifrostContextKeyGovernanceBusinessUnitNames},
	} {
		scalarID, _ := ctx.Value(set.scalarID).(string)
		scalarName, _ := ctx.Value(set.scalarName).(string)
		add(set.entityType, scalarID, scalarName)
		ids, _ := ctx.Value(set.listIDs).([]string)
		names, _ := ctx.Value(set.listNames).([]string)
		for i, id := range ids {
			name := ""
			if i < len(names) {
				name = names[i]
			}
			add(set.entityType, id, name)
		}
	}
	return out
}

// ContextEntityKeys lists every organization record ctx is attributed to as "<entity_type>:<id>", in
// the order ContextEntityRefs gives.
func ContextEntityKeys(ctx context.Context) []string {
	return EntityRefKeys(ContextEntityRefs(ctx))
}

// EntityRefKeys names each ref as "<entity_type>:<id>", once each, skipping refs without both.
func EntityRefKeys(refs []EntityRef) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, ref := range refs {
		if ref.Type == "" || ref.ID == "" {
			continue
		}
		key := EntityKey(ref.Type, ref.ID)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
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

// EntityAttrSet is a request's records of one entity type: ids and names aligned index by index, a
// record with no known name holding "".
type EntityAttrSet struct {
	Type  string
	IDs   []string
	Names []string
}

// NamesCSV is the type's record names as one canonical value (sorted by id, comma-joined), the
// form the singular team_name and customer_name metric labels take.
func (s EntityAttrSet) NamesCSV() string {
	_, names := CanonicalEntitySet(s.IDs, s.Names)
	return names
}

// IDsCSV is the type's record ids as one canonical value (sorted, comma-joined).
func (s EntityAttrSet) IDsCSV() string {
	ids, _ := CanonicalEntitySet(s.IDs, s.Names)
	return ids
}

// EntityAttrSets groups refs by entity type, types sorted by slug and records kept in the order
// given, each record once. A repeat of a record fills in a name the first sighting lacked. Refs
// without a type or id are skipped.
func EntityAttrSets(refs []EntityRef) []EntityAttrSet {
	var out []EntityAttrSet
	for _, ref := range refs {
		if ref.Type == "" || ref.ID == "" {
			continue
		}
		i := slices.IndexFunc(out, func(s EntityAttrSet) bool { return s.Type == ref.Type })
		if i < 0 {
			out = append(out, EntityAttrSet{Type: ref.Type})
			i = len(out) - 1
		}
		if j := slices.Index(out[i].IDs, ref.ID); j >= 0 {
			if out[i].Names[j] == "" {
				out[i].Names[j] = ref.Name
			}
			continue
		}
		out[i].IDs = append(out[i].IDs, ref.ID)
		out[i].Names = append(out[i].Names, ref.Name)
	}
	slices.SortFunc(out, func(a, b EntityAttrSet) int { return strings.Compare(a.Type, b.Type) })
	return out
}

// EntityAttrSetsFromAttrs reads the per-type record sets back from a span's attribute map, for
// readers that only see the attributes. A type is read from its id attribute; names missing or
// misaligned with the ids come back as "".
func EntityAttrSetsFromAttrs(attrs map[string]any) []EntityAttrSet {
	var out []EntityAttrSet
	for key, value := range attrs {
		rest, ok := strings.CutPrefix(key, EntityAttrPrefix)
		if !ok {
			continue
		}
		entityType, ok := strings.CutSuffix(rest, entityIDAttrSuffix)
		if !ok || entityType == "" || strings.Contains(entityType, ".") {
			continue
		}
		ids := attrStrings(value)
		if len(ids) == 0 {
			continue
		}
		names := attrStrings(attrs[EntityAttrKey(entityType)])
		aligned := make([]string, len(ids))
		if len(names) == len(ids) {
			copy(aligned, names)
		}
		out = append(out, EntityAttrSet{Type: entityType, IDs: ids, Names: aligned})
	}
	slices.SortFunc(out, func(a, b EntityAttrSet) int { return strings.Compare(a.Type, b.Type) })
	return out
}

// attrStrings reads a string-list attribute ([]string, or []any after a round trip), or a single
// string as a list of one.
func attrStrings(value any) []string {
	switch v := value.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, len(v))
		for i, e := range v {
			out[i], _ = e.(string)
		}
		return out
	case string:
		if v != "" {
			return []string{v}
		}
	}
	return nil
}

// SetEntityAttrs writes the record attributes for refs through set: AttrBifrostEntityIDs with every
// record as "<entity_type>:<id>", then one EntityIDAttrKey and EntityAttrKey pair per type, each a
// string list. A type whose records have no known name gets no name attribute. Nothing is written
// when refs name no record.
func SetEntityAttrs(refs []EntityRef, set func(key string, value any)) {
	keys := EntityRefKeys(refs)
	if len(keys) == 0 {
		return
	}
	set(AttrBifrostEntityIDs, keys)
	for _, s := range EntityAttrSets(refs) {
		set(EntityIDAttrKey(s.Type), s.IDs)
		if slices.ContainsFunc(s.Names, func(name string) bool { return name != "" }) {
			set(EntityAttrKey(s.Type), s.Names)
		}
	}
}
