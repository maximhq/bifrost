// Package entitygraph models an organization as entity types and the records linked between them,
// and answers what a record sits under.
//
// An entity type is attached either to users, whose records people are added to directly, or to
// other entity types, whose records contain records of those types. A link places a child record
// inside a parent record, and everyone in the child is then in the parent too. Because a type is
// attached to users or to entities and never both, and links only follow declared type relations, an
// acyclic type graph is enough to rule out loops between records.
//
// A Graph is an immutable snapshot: build a new one to change it and swap it in. Queries are safe for
// concurrent use. Ancestors are computed once per record and kept for the life of the snapshot, so a
// request that asks what its records sit under pays a map load per record after the first ask, and a
// snapshot retains at most one ancestor slice per linked record.
package entitygraph

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Attachment values: what a type's records contain.
const (
	// AttachmentUsers means people are added to the type's records directly.
	AttachmentUsers = "users"
	// AttachmentEntities means the type's records contain records of its member types.
	AttachmentEntities = "entities"
)

// maxExplainPaths bounds how many paths Explain returns. Paths are for showing an admin why someone
// belongs somewhere, and a few are enough; a wide organization can otherwise have very many.
const maxExplainPaths = 100

// Ref names one record by its type and id. Ids are only unique within a type.
type Ref struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// String renders a ref as type:id.
func (r Ref) String() string { return r.Type + ":" + r.ID }

// TypeDef is one entity type and what its records contain.
type TypeDef struct {
	Slug       string `json:"slug"`
	Attachment string `json:"attachment"`
	// MemberTypes are the slugs whose records this type's records contain. Empty unless Attachment is
	// AttachmentEntities.
	MemberTypes []string `json:"member_types"`
	// Order breaks ties when listing records of different types; lower comes first.
	Order int `json:"order"`
}

// Link places Child inside Parent. Primary marks the one parent of its type that single-value
// attribution uses when a record has several.
type Link struct {
	Child   Ref
	Parent  Ref
	Primary bool
}

// linkJSON is a link in the flat shape stored links use on the wire.
type linkJSON struct {
	ChildType  string `json:"child_type"`
	ChildID    string `json:"child_id"`
	ParentType string `json:"parent_type"`
	ParentID   string `json:"parent_id"`
	IsPrimary  bool   `json:"is_primary"`
}

// MarshalJSON writes a link in the flat shape stored links use, so every response carries one shape.
func (l Link) MarshalJSON() ([]byte, error) {
	return json.Marshal(linkJSON{ChildType: l.Child.Type, ChildID: l.Child.ID, ParentType: l.Parent.Type, ParentID: l.Parent.ID, IsPrimary: l.Primary})
}

// UnmarshalJSON reads a link in the flat shape.
func (l *Link) UnmarshalJSON(data []byte) error {
	var raw linkJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*l = Link{Child: Ref{Type: raw.ChildType, ID: raw.ChildID}, Parent: Ref{Type: raw.ParentType, ID: raw.ParentID}, Primary: raw.IsPrimary}
	return nil
}

// CycleError reports a set of types that would contain each other, as the path of slugs that loops
// back to its start.
type CycleError struct {
	Path []string
}

// Error renders the looping path.
func (e *CycleError) Error() string {
	return "entity types would contain each other: " + strings.Join(e.Path, " -> ")
}

// Changes is a proposed edit to a graph. A nil Types keeps the current types.
type Changes struct {
	Types  []TypeDef
	Add    []Link
	Remove []Link
}

// Graph is an immutable snapshot of entity types and record links.
type Graph struct {
	types    map[string]TypeDef
	typeList []TypeDef
	depth    map[string]int
	links    []Link
	parents  map[Ref][]Link
	children map[Ref][]Ref
	// ancestors holds every linked record's ancestors, computed once at build so reads never write.
	ancestors map[Ref][]Ref
}

// ValidateTypes checks a set of type definitions: unique non-empty slugs, a valid attachment, member
// types that exist, and no type containing itself directly or through others. A loop is reported as a
// *CycleError carrying the path.
func ValidateTypes(types []TypeDef) error {
	bySlug := make(map[string]TypeDef, len(types))
	for _, t := range types {
		if t.Slug == "" {
			return errors.New("entity type slug is required")
		}
		if _, dup := bySlug[t.Slug]; dup {
			return fmt.Errorf("entity type %q is defined twice", t.Slug)
		}
		bySlug[t.Slug] = t
	}
	for _, t := range types {
		switch t.Attachment {
		case AttachmentUsers:
			if len(t.MemberTypes) > 0 {
				return fmt.Errorf("entity type %q is attached to users, so it cannot contain other types", t.Slug)
			}
		case AttachmentEntities:
			if len(t.MemberTypes) == 0 {
				return fmt.Errorf("entity type %q is attached to entities but names no member type", t.Slug)
			}
		default:
			return fmt.Errorf("entity type %q has unknown attachment %q", t.Slug, t.Attachment)
		}
		for _, member := range t.MemberTypes {
			if member == t.Slug {
				return &CycleError{Path: []string{t.Slug, t.Slug}}
			}
			if _, ok := bySlug[member]; !ok {
				return fmt.Errorf("entity type %q contains unknown type %q", t.Slug, member)
			}
		}
	}
	return findTypeCycle(types, bySlug)
}

// findTypeCycle walks member relations depth first and reports the first loop it meets, visiting
// types in slug order so the reported path does not depend on input order.
func findTypeCycle(types []TypeDef, bySlug map[string]TypeDef) error {
	const (
		unvisited = iota
		visiting
		done
	)
	state := make(map[string]int, len(types))
	var stack []string
	var visit func(slug string) error
	visit = func(slug string) error {
		state[slug] = visiting
		stack = append(stack, slug)
		for _, member := range slices.Sorted(slices.Values(bySlug[slug].MemberTypes)) {
			switch state[member] {
			case visiting:
				start := slices.Index(stack, member)
				return &CycleError{Path: append(slices.Clone(stack[start:]), member)}
			case unvisited:
				if err := visit(member); err != nil {
					return err
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[slug] = done
		return nil
	}
	slugs := make([]string, 0, len(types))
	for _, t := range types {
		slugs = append(slugs, t.Slug)
	}
	slices.Sort(slugs)
	for _, slug := range slugs {
		if state[slug] == unvisited {
			if err := visit(slug); err != nil {
				return err
			}
		}
	}
	return nil
}

// Build validates the types and links and returns a snapshot of them. A link must join records whose
// types are declared, with the parent's type containing the child's, and a record may have at most
// one primary parent of each type. Repeated links are kept once; a repeat that marks the link primary
// wins.
func Build(types []TypeDef, links []Link) (*Graph, error) {
	if err := ValidateTypes(types); err != nil {
		return nil, err
	}
	g := &Graph{
		types:    make(map[string]TypeDef, len(types)),
		typeList: slices.Clone(types),
		depth:    make(map[string]int, len(types)),
		parents:  make(map[Ref][]Link),
		children: make(map[Ref][]Ref),
	}
	for _, t := range types {
		g.types[t.Slug] = t
	}
	for _, t := range types {
		g.typeDepth(t.Slug)
	}

	index := make(map[[2]Ref]int, len(links))
	for _, link := range links {
		if err := g.checkLink(link); err != nil {
			return nil, err
		}
		key := [2]Ref{link.Child, link.Parent}
		if i, seen := index[key]; seen {
			g.links[i].Primary = g.links[i].Primary || link.Primary
			continue
		}
		index[key] = len(g.links)
		g.links = append(g.links, link)
	}
	primaries := make(map[[2]string]Ref)
	for _, link := range g.links {
		if link.Primary {
			key := [2]string{link.Child.String(), link.Parent.Type}
			if other, dup := primaries[key]; dup {
				return nil, fmt.Errorf("%s has two primary %s parents: %s and %s", link.Child, link.Parent.Type, other, link.Parent)
			}
			primaries[key] = link.Parent
		}
		g.parents[link.Child] = append(g.parents[link.Child], link)
		g.children[link.Parent] = append(g.children[link.Parent], link.Child)
	}
	for child, parents := range g.parents {
		slices.SortFunc(parents, g.compareParentLinks)
		g.parents[child] = parents
	}
	for parent, kids := range g.children {
		slices.SortFunc(kids, g.compareRefs)
		g.children[parent] = kids
	}
	g.ancestors = make(map[Ref][]Ref, len(g.parents))
	for child := range g.parents {
		g.ancestors[child] = g.walkAncestors(child)
	}
	return g, nil
}

// checkLink reports why a link cannot exist under the graph's types, or nil.
func (g *Graph) checkLink(link Link) error {
	if link.Child.ID == "" || link.Parent.ID == "" {
		return fmt.Errorf("link %s -> %s names an empty id", link.Child, link.Parent)
	}
	if _, ok := g.types[link.Child.Type]; !ok {
		return fmt.Errorf("link %s -> %s names unknown type %q", link.Child, link.Parent, link.Child.Type)
	}
	parentType, ok := g.types[link.Parent.Type]
	if !ok {
		return fmt.Errorf("link %s -> %s names unknown type %q", link.Child, link.Parent, link.Parent.Type)
	}
	if !slices.Contains(parentType.MemberTypes, link.Child.Type) {
		return fmt.Errorf("%s cannot be linked into %s: %s does not contain %s", link.Child, link.Parent, link.Parent.Type, link.Child.Type)
	}
	return nil
}

// typeDepth computes and caches how far a type sits above users: 1 for a type attached to users,
// otherwise one more than its deepest member type. Called only after validation, so it terminates.
func (g *Graph) typeDepth(slug string) int {
	if d, ok := g.depth[slug]; ok {
		return d
	}
	d := 1
	for _, member := range g.types[slug].MemberTypes {
		d = max(d, g.typeDepth(member)+1)
	}
	g.depth[slug] = d
	return d
}

// compareRefs orders records by their type's Order, then type slug, then id.
func (g *Graph) compareRefs(a, b Ref) int {
	return cmp.Or(
		cmp.Compare(g.types[a.Type].Order, g.types[b.Type].Order),
		cmp.Compare(a.Type, b.Type),
		cmp.Compare(a.ID, b.ID),
	)
}

// compareParentLinks orders a record's parent links primary first, then as compareRefs orders parents.
func (g *Graph) compareParentLinks(a, b Link) int {
	if a.Primary != b.Primary {
		if a.Primary {
			return -1
		}
		return 1
	}
	return g.compareRefs(a.Parent, b.Parent)
}

// Types returns the type definitions in the order they were given. The slice must not be modified.
func (g *Graph) Types() []TypeDef { return g.typeList }

// Type returns one type definition.
func (g *Graph) Type(slug string) (TypeDef, bool) {
	t, ok := g.types[slug]
	return t, ok
}

// Links returns every link once, in the order first given. The slice must not be modified.
func (g *Graph) Links() []Link { return g.links }

// Depth is how far a type sits above users: 1 for a type attached to users, otherwise one more than
// its deepest member type, and 0 for an unknown type.
func (g *Graph) Depth(slug string) int { return g.depth[slug] }

// Parents returns the records r is linked into directly: primary links first, then by type order,
// type slug and id.
func (g *Graph) Parents(r Ref) []Ref {
	links := g.parents[r]
	if len(links) == 0 {
		return nil
	}
	out := make([]Ref, len(links))
	for i, link := range links {
		out[i] = link.Parent
	}
	return out
}

// Children returns the records linked into r directly, by type order, type slug and id. The slice
// must not be modified.
func (g *Graph) Children(r Ref) []Ref { return g.children[r] }

// PrimaryParent returns r's primary parent of the given type: the one marked, or its only one.
func (g *Graph) PrimaryParent(r Ref, parentType string) (Ref, bool) {
	var only Ref
	count := 0
	for _, link := range g.parents[r] {
		if link.Parent.Type != parentType {
			continue
		}
		if link.Primary {
			return link.Parent, true
		}
		only = link.Parent
		count++
	}
	return only, count == 1
}

// Ancestors returns every record r sits under, nearest first and each once, following parents in
// the order Parents lists them. The result is shared by every caller, so it must not be modified.
func (g *Graph) Ancestors(r Ref) []Ref { return g.ancestors[r] }

// walkAncestors walks r's parents breadth first, for Build to compute each record's ancestors once.
func (g *Graph) walkAncestors(r Ref) []Ref {
	var out []Ref
	seen := map[Ref]bool{r: true}
	queue := []Ref{r}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, link := range g.parents[current] {
			if seen[link.Parent] {
				continue
			}
			seen[link.Parent] = true
			out = append(out, link.Parent)
			queue = append(queue, link.Parent)
		}
	}
	return out
}

// Closure returns the seeds and every record they sit under, each once: the seeds first in the order
// given, then each seed's ancestors in turn. A user's seeds are the records they were added to, and
// their closure is everything they belong to.
func (g *Graph) Closure(seeds []Ref) []Ref {
	if len(seeds) == 0 {
		return nil
	}
	size := len(seeds)
	for _, seed := range seeds {
		size += len(g.Ancestors(seed))
	}
	out := make([]Ref, 0, size)
	// A user belongs to a handful of records, where scanning what was collected beats hashing it;
	// a map takes over only for unusually wide closures.
	var seen map[Ref]bool
	if size > closureScanLimit {
		seen = make(map[Ref]bool, size)
	}
	add := func(r Ref) {
		if seen != nil {
			if seen[r] {
				return
			}
			seen[r] = true
		} else if slices.Contains(out, r) {
			return
		}
		out = append(out, r)
	}
	for _, seed := range seeds {
		add(seed)
	}
	for _, seed := range seeds {
		for _, ancestor := range g.Ancestors(seed) {
			add(ancestor)
		}
	}
	return out
}

// closureScanLimit is the closure size up to which Closure dedupes by scanning instead of hashing.
const closureScanLimit = 32

// Descendants returns every record under r, nearest first and each once.
func (g *Graph) Descendants(r Ref) []Ref {
	var out []Ref
	seen := map[Ref]bool{r: true}
	queue := []Ref{r}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, child := range g.children[current] {
			if seen[child] {
				continue
			}
			seen[child] = true
			out = append(out, child)
			queue = append(queue, child)
		}
	}
	return out
}

// Explain returns the paths from any seed up to target, each starting at a seed and ending at target,
// shortest first. A target that is itself a seed has the one-element path. At most maxExplainPaths
// paths are returned. It is meant for showing an admin why someone belongs to a record, not for the
// request path.
func (g *Graph) Explain(seeds []Ref, target Ref) [][]Ref {
	var paths [][]Ref
	var walk func(path []Ref)
	walk = func(path []Ref) {
		if len(paths) >= maxExplainPaths {
			return
		}
		last := path[len(path)-1]
		if last == target {
			paths = append(paths, slices.Clone(path))
			return
		}
		for _, link := range g.parents[last] {
			walk(append(path, link.Parent))
		}
	}
	seen := make(map[Ref]bool, len(seeds))
	for _, seed := range seeds {
		if seen[seed] {
			continue
		}
		seen[seed] = true
		walk([]Ref{seed})
	}
	slices.SortStableFunc(paths, func(a, b []Ref) int { return cmp.Compare(len(a), len(b)) })
	return paths
}

// LinksBrokenBy returns the links that could not exist if the types were replaced by types: those
// whose parent type would no longer contain the child's type, or that name a type that would no
// longer exist. A preview removes them before calling With.
func (g *Graph) LinksBrokenBy(types []TypeDef) []Link {
	next := make(map[string]TypeDef, len(types))
	for _, t := range types {
		next[t.Slug] = t
	}
	var broken []Link
	for _, link := range g.links {
		parentType, parentOK := next[link.Parent.Type]
		_, childOK := next[link.Child.Type]
		if !parentOK || !childOK || !slices.Contains(parentType.MemberTypes, link.Child.Type) {
			broken = append(broken, link)
		}
	}
	return broken
}

// With returns a new graph with the changes applied, leaving g as it was. Removals match a link by its
// child and parent; additions that repeat an existing link only ever mark it primary.
func (g *Graph) With(c Changes) (*Graph, error) {
	types := g.typeList
	if c.Types != nil {
		types = c.Types
	}
	removed := make(map[[2]Ref]bool, len(c.Remove))
	for _, link := range c.Remove {
		removed[[2]Ref{link.Child, link.Parent}] = true
	}
	links := make([]Link, 0, len(g.links)+len(c.Add))
	for _, link := range g.links {
		if !removed[[2]Ref{link.Child, link.Parent}] {
			links = append(links, link)
		}
	}
	links = append(links, c.Add...)
	return Build(types, links)
}
