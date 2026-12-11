package warp

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/logstore"
)

// EntityDiscoveryReader lists the organization records logged traffic is attributed to, as
// "<entity_type>:<id>", from each log's entity_ids. Kept out of LogReader for the reason
// SemanticHydrator is: a reader without it leaves records of other entity types out of
// describe_filter_space and the rest of Warp as it was.
type EntityDiscoveryReader interface {
	GetAvailableEntityIDs(ctx context.Context, limit int, query string) ([]string, error)
}

// entityDiscoveryScan bounds how many distinct records describe_filter_space reads before matching
// a search against record names, which the logs do not hold.
const entityDiscoveryScan = 1000

// columnEntityTypes are the entity types describe_filter_space already lists from their own log
// columns (teams, customers, business_units), so the entities list leaves them out.
var columnEntityTypes = map[string]bool{
	schemas.EntityTypeTeam:         true,
	schemas.EntityTypeCustomer:     true,
	schemas.EntityTypeBusinessUnit: true,
}

// entityTypeInfo is one entity type as describe_filter_space reports it: what to call it and the
// query_usage_by dimension that ranks its records.
type entityTypeInfo struct {
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	Dimension string `json:"dimension"`
}

// describeEntityTypes lists the deployment's entity types from the live store, in display order.
// Nil without a live store.
func describeEntityTypes(live *livestore.Store) []entityTypeInfo {
	if live == nil || live.Collections == nil || live.Collections.EntityTypes == nil {
		return nil
	}
	var types []*registry.EntityType
	live.Collections.EntityTypes.Range(func(t *registry.EntityType) bool {
		types = append(types, t)
		return true
	})
	sort.SliceStable(types, func(i, j int) bool {
		if types[i].DisplayOrder != types[j].DisplayOrder {
			return types[i].DisplayOrder < types[j].DisplayOrder
		}
		return types[i].Slug < types[j].Slug
	})
	out := make([]entityTypeInfo, 0, len(types))
	for _, t := range types {
		out = append(out, entityTypeInfo{Slug: t.Slug, Name: t.Name, Dimension: string(logstore.EntityRankingDimension(t.Slug))})
	}
	return out
}

// entityRecordName is a record's current name in the live store, or "" when the store does not
// hold it.
func entityRecordName(live *livestore.Store, entityType, id string) string {
	if live == nil || live.Collections == nil || live.Collections.Entities == nil {
		return ""
	}
	if e, ok := live.Collections.Entities.Get(registry.EntityKey(entityType, id)); ok && e != nil {
		return e.Name
	}
	return ""
}

// describeEntityRecords lists, per entity type, the records seen in logged traffic, named from the
// live store as "Name (id)", at most limit per type. Types with columns of their own are left out.
// query keeps records whose name or id contains it. Empty when the reader cannot list records.
func describeEntityRecords(ctx context.Context, logs LogReader, live *livestore.Store, limit int, query string) (map[string][]string, error) {
	reader, ok := logs.(EntityDiscoveryReader)
	if !ok {
		return map[string][]string{}, nil
	}
	keys, err := reader.GetAvailableEntityIDs(ctx, entityDiscoveryScan, "")
	if err != nil {
		return nil, fmt.Errorf("could not list entity records: %w", err)
	}
	needle := strings.ToLower(strings.TrimSpace(query))
	byType := map[string][]KeyPair{}
	for _, key := range keys {
		entityType, id, ok := strings.Cut(key, ":")
		if !ok || entityType == "" || id == "" || columnEntityTypes[entityType] || len(byType[entityType]) >= limit {
			continue
		}
		pair := KeyPair{ID: id, Name: entityRecordName(live, entityType, id)}
		if needle != "" && !strings.Contains(strings.ToLower(pair.ID), needle) && !strings.Contains(strings.ToLower(pair.Name), needle) {
			continue
		}
		byType[entityType] = append(byType[entityType], pair)
	}
	out := make(map[string][]string, len(byType))
	for entityType, pairs := range byType {
		out[entityType] = keyPairLabels(pairs)
	}
	return out, nil
}

// isEntityRankingDimension reports whether raw is an "entity:<type>" dimension with a valid slug.
func isEntityRankingDimension(raw string) (logstore.RankingDimension, bool) {
	dimension := logstore.RankingDimension(raw)
	if _, ok := logstore.EntityTypeOfRankingDimension(dimension); !ok {
		return "", false
	}
	return dimension, true
}
