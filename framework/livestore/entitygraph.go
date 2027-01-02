package livestore

import (
	"slices"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/entitygraph"
	"github.com/maximhq/bifrost/framework/livestore/registry"
)

// entityGraphTable names the table behind Views.EntityGraph.
const entityGraphTable = internalPrefix + "entity_graph"

// entityGraphKey is the one key Views.EntityGraph holds: the graph is a single snapshot.
const entityGraphKey = ""

// BuiltInEntityTypes is the organization every build knows: teams take people, customers contain
// teams.
func BuiltInEntityTypes() []entitygraph.TypeDef {
	return []entitygraph.TypeDef{
		{Slug: schemas.EntityTypeTeam, Attachment: entitygraph.AttachmentUsers, Order: 0},
		{Slug: schemas.EntityTypeCustomer, Attachment: entitygraph.AttachmentEntities, MemberTypes: []string{schemas.EntityTypeTeam}, Order: 1},
	}
}

// EntityGraph returns the current organization snapshot, never nil. It is shared and read-only.
func (v *Views) EntityGraph() *entitygraph.Graph {
	if g, ok := v.entityGraph.Get(entityGraphKey); ok {
		return g
	}
	g, _ := entitygraph.Build(BuiltInEntityTypes(), nil)
	return g
}

// rebuildEntityGraph builds the graph from the stored types and links and publishes it. Links the types do
// not allow are dropped; types that do not validate keep the previous graph.
func (s *Store) rebuildEntityGraph() {
	if s.Views == nil {
		return
	}
	types := s.storedEntityTypes()
	if len(types) == 0 {
		types = BuiltInEntityTypes()
	}
	var links []entitygraph.Link
	s.Collections.EntityLinks.Range(func(l *registry.EntityLink) bool {
		links = append(links, entitygraph.Link{
			Child:   entitygraph.Ref{Type: l.ChildType, ID: l.ChildID},
			Parent:  entitygraph.Ref{Type: l.ParentType, ID: l.ParentID},
			Primary: l.Primary,
		})
		return true
	})
	typesOnly, err := entitygraph.Build(types, nil)
	if err != nil {
		return
	}
	links = slices.DeleteFunc(links, func(l entitygraph.Link) bool { return !linkAllowed(typesOnly, l) })
	g, err := entitygraph.Build(types, links)
	if err != nil {
		return
	}
	s.Views.entityGraph.Put(entityGraphKey, g)
}

// storedEntityTypes returns the entity types the EntityTypes collection holds, as graph types.
func (s *Store) storedEntityTypes() []entitygraph.TypeDef {
	var types []entitygraph.TypeDef
	s.Collections.EntityTypes.Range(func(t *registry.EntityType) bool {
		types = append(types, entitygraph.TypeDef{Slug: t.Slug, Attachment: t.Attachment, MemberTypes: t.MemberTypes, Order: t.DisplayOrder})
		return true
	})
	return types
}

// linkAllowed reports whether a link names two records and follows a relation the types declare.
func linkAllowed(g *entitygraph.Graph, link entitygraph.Link) bool {
	if link.Child.ID == "" || link.Parent.ID == "" {
		return false
	}
	if _, ok := g.Type(link.Child.Type); !ok {
		return false
	}
	parentType, ok := g.Type(link.Parent.Type)
	return ok && slices.Contains(parentType.MemberTypes, link.Child.Type)
}
