package livestore

import (
	"context"
	"slices"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/entitygraph"
	"github.com/maximhq/bifrost/framework/livestore/registry"
)

// entityGraphTable names the table behind Views.EntityGraph.
const entityGraphTable = internalPrefix + "entity_graph"

// entityGraphKey is the one key Views.EntityGraph holds: the graph is a single snapshot.
const entityGraphKey = ""

// EntityGraphSource is a build's own part of the entity graph, for a build that defines more types or
// keeps links in collections of its own. Types replaces the built-in types when it returns any; Links
// adds links. Both are called on every rebuild, from a subscriber, so they read the store and must
// not do I/O. A build calls RebuildEntityGraph from its own subscribers when what they return changes.
type EntityGraphSource struct {
	Types func() []entitygraph.TypeDef
	Links func() []entitygraph.Link
}

// BuiltInEntityTypes is the organization every build knows: teams take people, customers contain
// teams.
func BuiltInEntityTypes() []entitygraph.TypeDef {
	return []entitygraph.TypeDef{
		{Slug: schemas.EntityTypeTeam, Attachment: entitygraph.AttachmentUsers, Order: 0},
		{Slug: schemas.EntityTypeCustomer, Attachment: entitygraph.AttachmentEntities, MemberTypes: []string{schemas.EntityTypeTeam}, Order: 1},
	}
}

// SetEntityGraphSource registers a build's part of the entity graph and rebuilds it. Call it before
// the store loads, so the first graph already holds the build's types.
func (s *Store) SetEntityGraphSource(src EntityGraphSource) {
	s.entityGraphSource.Store(&src)
	s.RebuildEntityGraph()
}

// EntityGraph returns the current organization snapshot, never nil. It is shared and read-only.
func (v *Views) EntityGraph() *entitygraph.Graph {
	if g, ok := v.entityGraph.Get(entityGraphKey); ok {
		return g
	}
	g, _ := entitygraph.Build(BuiltInEntityTypes(), nil)
	return g
}

// RebuildEntityGraph builds the graph from the stored entity types (the built-in ones when none are
// stored), every team's customer (its primary link), the stored links and the build's links, and
// publishes it. Links the types do not allow are dropped, so one stray link
// never stalls the graph; types that do not validate keep the previous graph. It runs on publishes
// only: about a millisecond per few thousand links.
func (s *Store) RebuildEntityGraph() {
	if s.Views == nil {
		return
	}
	types := s.storedEntityTypes()
	if len(types) == 0 {
		types = BuiltInEntityTypes()
	}
	var extra []entitygraph.Link
	if src := s.entityGraphSource.Load(); src != nil {
		if src.Types != nil {
			if t := src.Types(); len(t) > 0 {
				types = t
			}
		}
		if src.Links != nil {
			extra = src.Links()
		}
	}
	var links []entitygraph.Link
	s.Collections.Teams.Range(func(team *registry.Team) bool {
		if team.CustomerID != "" {
			links = append(links, entitygraph.Link{
				Child:   entitygraph.Ref{Type: schemas.EntityTypeTeam, ID: team.ID},
				Parent:  entitygraph.Ref{Type: schemas.EntityTypeCustomer, ID: team.CustomerID},
				Primary: true,
			})
		}
		return true
	})
	s.Collections.EntityLinks.Range(func(l *registry.EntityLink) bool {
		links = append(links, entitygraph.Link{
			Child:   entitygraph.Ref{Type: l.ChildType, ID: l.ChildID},
			Parent:  entitygraph.Ref{Type: l.ParentType, ID: l.ParentID},
			Primary: l.Primary,
		})
		return true
	})
	links = append(links, extra...)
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

// rebuildEntityGraphOnTeams is the Teams subscriber behind Views.EntityGraph: only a team that was
// added, removed or moved to another customer changes the graph.
func (s *Store) rebuildEntityGraphOnTeams(_ context.Context, changes []Change[registry.Team]) {
	for _, ch := range changes {
		if ch.Old == nil || ch.New == nil || ch.Old.CustomerID != ch.New.CustomerID {
			s.RebuildEntityGraph()
			return
		}
	}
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
