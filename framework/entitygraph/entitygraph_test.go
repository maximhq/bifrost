package entitygraph

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// diamondTypes is today's shape: teams and business units take people, customers contain both.
func diamondTypes() []TypeDef {
	return []TypeDef{
		{Slug: "team", Attachment: AttachmentUsers, Order: 0},
		{Slug: "business_unit", Attachment: AttachmentUsers, Order: 1},
		{Slug: "customer", Attachment: AttachmentEntities, MemberTypes: []string{"team", "business_unit"}, Order: 2},
	}
}

// reshapedTypes puts business units over teams, and customers over business units.
func reshapedTypes() []TypeDef {
	return []TypeDef{
		{Slug: "team", Attachment: AttachmentUsers, Order: 0},
		{Slug: "business_unit", Attachment: AttachmentEntities, MemberTypes: []string{"team"}, Order: 1},
		{Slug: "customer", Attachment: AttachmentEntities, MemberTypes: []string{"business_unit"}, Order: 2},
	}
}

// ref is shorthand for a record reference in tests.
func ref(entityType, id string) Ref { return Ref{Type: entityType, ID: id} }

// The diamond places teams and business units one level above users and customers two; putting
// business units over teams pushes customers to three.
func TestDepthFollowsTheTypeGraph(t *testing.T) {
	g, err := Build(diamondTypes(), nil)
	require.NoError(t, err)
	assert.Equal(t, 1, g.Depth("team"))
	assert.Equal(t, 1, g.Depth("business_unit"))
	assert.Equal(t, 2, g.Depth("customer"))
	assert.Equal(t, 0, g.Depth("missing"))

	g, err = Build(reshapedTypes(), nil)
	require.NoError(t, err)
	assert.Equal(t, []int{1, 2, 3}, []int{g.Depth("team"), g.Depth("business_unit"), g.Depth("customer")})
}

// A loop between types is refused with the path that loops, whichever order the types come in.
func TestValidateTypesReportsTheLoop(t *testing.T) {
	types := []TypeDef{
		{Slug: "a", Attachment: AttachmentEntities, MemberTypes: []string{"b"}},
		{Slug: "b", Attachment: AttachmentEntities, MemberTypes: []string{"c"}},
		{Slug: "c", Attachment: AttachmentEntities, MemberTypes: []string{"a"}},
	}
	for range 5 {
		rand.Shuffle(len(types), func(i, j int) { types[i], types[j] = types[j], types[i] })
		err := ValidateTypes(types)
		var cycle *CycleError
		require.ErrorAs(t, err, &cycle)
		assert.Equal(t, []string{"a", "b", "c", "a"}, cycle.Path)
	}

	var self *CycleError
	require.ErrorAs(t, ValidateTypes([]TypeDef{{Slug: "a", Attachment: AttachmentEntities, MemberTypes: []string{"a"}}}), &self)
	assert.Equal(t, []string{"a", "a"}, self.Path)
}

// Each malformed definition is refused with a reason.
func TestValidateTypesRefusesMalformedDefinitions(t *testing.T) {
	cases := map[string][]TypeDef{
		"empty slug":                   {{Attachment: AttachmentUsers}},
		"duplicate slug":               {{Slug: "a", Attachment: AttachmentUsers}, {Slug: "a", Attachment: AttachmentUsers}},
		"unknown attachment":           {{Slug: "a", Attachment: "groups"}},
		"users type with members":      {{Slug: "a", Attachment: AttachmentUsers, MemberTypes: []string{"b"}}, {Slug: "b", Attachment: AttachmentUsers}},
		"entities type without member": {{Slug: "a", Attachment: AttachmentEntities}},
		"unknown member":               {{Slug: "a", Attachment: AttachmentEntities, MemberTypes: []string{"ghost"}}},
	}
	for name, types := range cases {
		assert.Error(t, ValidateTypes(types), name)
	}
	assert.NoError(t, ValidateTypes(diamondTypes()))
}

// A link must follow a declared relation, and a record has at most one primary parent per type.
func TestBuildRefusesLinksTheTypesDoNotAllow(t *testing.T) {
	_, err := Build(diamondTypes(), []Link{{Child: ref("customer", "acme"), Parent: ref("team", "payments")}})
	assert.ErrorContains(t, err, "does not contain")

	_, err = Build(diamondTypes(), []Link{{Child: ref("team", "payments"), Parent: ref("department", "eng")}})
	assert.ErrorContains(t, err, "unknown type")

	_, err = Build(diamondTypes(), []Link{{Child: ref("team", ""), Parent: ref("customer", "acme")}})
	assert.ErrorContains(t, err, "empty id")

	_, err = Build(diamondTypes(), []Link{
		{Child: ref("team", "payments"), Parent: ref("customer", "acme"), Primary: true},
		{Child: ref("team", "payments"), Parent: ref("customer", "globex"), Primary: true},
	})
	assert.ErrorContains(t, err, "two primary")
}

// Without a marked parent, a record's only parent of a type counts as its primary one; of several none does.
func TestPrimaryParentFallsBackToTheOnlyOne(t *testing.T) {
	g, err := Build(diamondTypes(), []Link{
		{Child: ref("team", "payments"), Parent: ref("customer", "acme")},
		{Child: ref("team", "search"), Parent: ref("customer", "acme")},
		{Child: ref("team", "search"), Parent: ref("customer", "globex")},
	})
	require.NoError(t, err)
	primary, ok := g.PrimaryParent(ref("team", "payments"), "customer")
	assert.True(t, ok)
	assert.Equal(t, ref("customer", "acme"), primary)
	_, ok = g.PrimaryParent(ref("team", "search"), "customer")
	assert.False(t, ok)
}

// A repeated link is kept once, and a repeat marking it primary makes it primary.
func TestBuildCollapsesRepeatedLinks(t *testing.T) {
	g, err := Build(diamondTypes(), []Link{
		{Child: ref("team", "payments"), Parent: ref("customer", "acme")},
		{Child: ref("team", "payments"), Parent: ref("customer", "acme"), Primary: true},
	})
	require.NoError(t, err)
	assert.Len(t, g.Links(), 1)
	primary, ok := g.PrimaryParent(ref("team", "payments"), "customer")
	assert.True(t, ok)
	assert.Equal(t, ref("customer", "acme"), primary)
}

// sampleGraph is the reshaped org from the product brief: Payments and Search in EMEA, EMEA and APAC
// in Acme, with Billing in APAC and Acme reachable two ways from Payments.
func sampleGraph(t *testing.T) *Graph {
	t.Helper()
	types := append(reshapedTypes(), TypeDef{Slug: "department", Attachment: AttachmentUsers, Order: 3})
	types[2].MemberTypes = []string{"business_unit", "department"}
	g, err := Build(types, []Link{
		{Child: ref("team", "payments"), Parent: ref("business_unit", "emea"), Primary: true},
		{Child: ref("team", "payments"), Parent: ref("business_unit", "apac")},
		{Child: ref("team", "search"), Parent: ref("business_unit", "emea")},
		{Child: ref("team", "billing"), Parent: ref("business_unit", "apac")},
		{Child: ref("business_unit", "emea"), Parent: ref("customer", "acme")},
		{Child: ref("business_unit", "apac"), Parent: ref("customer", "acme")},
		{Child: ref("department", "eng"), Parent: ref("customer", "acme")},
	})
	require.NoError(t, err)
	return g
}

// Parents list the primary link first; ancestors are nearest first and each once even when reached
// two ways.
func TestParentsAndAncestors(t *testing.T) {
	g := sampleGraph(t)
	assert.Equal(t, []Ref{ref("business_unit", "emea"), ref("business_unit", "apac")}, g.Parents(ref("team", "payments")))
	assert.Equal(t, []Ref{ref("business_unit", "emea"), ref("business_unit", "apac"), ref("customer", "acme")}, g.Ancestors(ref("team", "payments")))
	assert.Nil(t, g.Ancestors(ref("customer", "acme")))
	assert.Nil(t, g.Parents(ref("team", "unknown")))

	primary, ok := g.PrimaryParent(ref("team", "payments"), "business_unit")
	assert.True(t, ok)
	assert.Equal(t, ref("business_unit", "emea"), primary)
	primary, ok = g.PrimaryParent(ref("team", "search"), "business_unit")
	assert.True(t, ok, "an only parent is primary without a mark")
	assert.Equal(t, ref("business_unit", "emea"), primary)

	g, err := g.With(Changes{Add: []Link{{Child: ref("team", "search"), Parent: ref("business_unit", "apac")}}})
	require.NoError(t, err)
	_, ok = g.PrimaryParent(ref("team", "search"), "business_unit")
	assert.False(t, ok, "two unmarked parents give no primary")
}

// A closure keeps the seeds first, then adds what they sit under, each once.
func TestClosureDedupesAcrossSeeds(t *testing.T) {
	g := sampleGraph(t)
	got := g.Closure([]Ref{ref("team", "search"), ref("department", "eng"), ref("team", "search")})
	assert.Equal(t, []Ref{
		ref("team", "search"), ref("department", "eng"),
		ref("business_unit", "emea"), ref("customer", "acme"),
	}, got)
	assert.Nil(t, g.Closure(nil))
}

// Descendants walk down the links nearest first.
func TestDescendants(t *testing.T) {
	g := sampleGraph(t)
	assert.Equal(t, []Ref{
		ref("business_unit", "apac"), ref("business_unit", "emea"), ref("department", "eng"),
		ref("team", "billing"), ref("team", "payments"), ref("team", "search"),
	}, g.Descendants(ref("customer", "acme")))
	assert.Equal(t, []Ref{ref("team", "payments"), ref("team", "search")}, g.Children(ref("business_unit", "emea")))
}

// Explain returns every way a seed reaches the target, shortest first.
func TestExplainListsEveryPath(t *testing.T) {
	g := sampleGraph(t)
	paths := g.Explain([]Ref{ref("team", "payments"), ref("department", "eng")}, ref("customer", "acme"))
	assert.Equal(t, [][]Ref{
		{ref("department", "eng"), ref("customer", "acme")},
		{ref("team", "payments"), ref("business_unit", "emea"), ref("customer", "acme")},
		{ref("team", "payments"), ref("business_unit", "apac"), ref("customer", "acme")},
	}, paths)
	assert.Equal(t, [][]Ref{{ref("team", "search")}}, g.Explain([]Ref{ref("team", "search")}, ref("team", "search")))
	assert.Empty(t, g.Explain([]Ref{ref("team", "billing")}, ref("business_unit", "emea")))
}

// A preview finds the links a type change would break, removes them, and leaves the original graph
// untouched.
func TestWithAppliesChangesToACopy(t *testing.T) {
	g, err := Build(diamondTypes(), []Link{
		{Child: ref("team", "payments"), Parent: ref("customer", "acme"), Primary: true},
		{Child: ref("business_unit", "emea"), Parent: ref("customer", "acme")},
	})
	require.NoError(t, err)

	broken := g.LinksBrokenBy(reshapedTypes())
	assert.Equal(t, []Link{{Child: ref("team", "payments"), Parent: ref("customer", "acme"), Primary: true}}, broken)

	_, err = g.With(Changes{Types: reshapedTypes()})
	assert.Error(t, err, "a type change that leaves broken links is refused")

	next, err := g.With(Changes{
		Types:  reshapedTypes(),
		Remove: broken,
		Add:    []Link{{Child: ref("team", "payments"), Parent: ref("business_unit", "emea"), Primary: true}},
	})
	require.NoError(t, err)
	assert.Equal(t, []Ref{ref("business_unit", "emea"), ref("customer", "acme")}, next.Ancestors(ref("team", "payments")))
	assert.Equal(t, []Ref{ref("customer", "acme")}, g.Ancestors(ref("team", "payments")), "the original snapshot is unchanged")
	assert.Equal(t, 2, g.Depth("customer"))
	assert.Equal(t, 3, next.Depth("customer"))
}

// Concurrent readers share one computed ancestor list per record.
func TestAncestorsAreSafeForConcurrentReaders(t *testing.T) {
	g := sampleGraph(t)
	want := g.Ancestors(ref("team", "payments"))
	done := make(chan []Ref)
	for range 16 {
		go func() { done <- g.Ancestors(ref("team", "payments")) }()
	}
	for range 16 {
		assert.Equal(t, want, <-done)
	}
}

// FuzzBuild checks random organizations: Build accepts them, no record is its own ancestor, and closures
// are stable.
func FuzzBuild(f *testing.F) {
	for _, seed := range []uint64{1, 2, 3, 42, 1000} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, seed uint64) {
		r := rand.New(rand.NewPCG(seed, 7))
		types, links := randomGraphInput(r)
		g, err := Build(types, links)
		require.NoError(t, err)
		var all []Ref
		for _, link := range g.Links() {
			all = append(all, link.Child, link.Parent)
		}
		for _, record := range all {
			assert.NotContains(t, g.Ancestors(record), record, "a record never sits under itself")
			for _, ancestor := range g.Ancestors(record) {
				assert.Contains(t, g.Descendants(ancestor), record, "ancestors and descendants agree")
			}
		}
		seeds := all[:min(len(all), 4)]
		assert.Equal(t, g.Closure(seeds), g.Closure(slices.Clone(seeds)))
	})
}

// randomGraphInput builds layered types, where each type contains only types from lower layers, and
// random links that follow those relations.
func randomGraphInput(r *rand.Rand) ([]TypeDef, []Link) {
	layers := 1 + r.IntN(4)
	var types []TypeDef
	var layerSlugs [][]string
	for layer := range layers {
		var slugs []string
		for i := range 1 + r.IntN(3) {
			slug := fmt.Sprintf("l%d_%d", layer, i)
			def := TypeDef{Slug: slug, Attachment: AttachmentUsers, Order: layer}
			if layer > 0 {
				def.Attachment = AttachmentEntities
				below := layerSlugs[r.IntN(layer)]
				def.MemberTypes = []string{below[r.IntN(len(below))]}
			}
			types = append(types, def)
			slugs = append(slugs, slug)
		}
		layerSlugs = append(layerSlugs, slugs)
	}
	var links []Link
	for _, parent := range types {
		for _, member := range parent.MemberTypes {
			for range r.IntN(6) {
				links = append(links, Link{
					Child:  Ref{Type: member, ID: fmt.Sprintf("r%d", r.IntN(4))},
					Parent: Ref{Type: parent.Slug, ID: fmt.Sprintf("r%d", r.IntN(4))},
				})
			}
		}
	}
	return types, links
}

// benchmarkGraph is a realistic large org: 2,000 teams in 50 business units in 10 customers.
func benchmarkGraph(b *testing.B) *Graph {
	b.Helper()
	var links []Link
	for i := range 2000 {
		links = append(links, Link{Child: ref("team", fmt.Sprintf("t%d", i)), Parent: ref("business_unit", fmt.Sprintf("u%d", i%50)), Primary: true})
	}
	for i := range 50 {
		links = append(links, Link{Child: ref("business_unit", fmt.Sprintf("u%d", i)), Parent: ref("customer", fmt.Sprintf("c%d", i%10)), Primary: true})
	}
	g, err := Build(reshapedTypes(), links)
	require.NoError(b, err)
	return g
}

// BenchmarkAncestorsCached is the steady-state request-path cost of asking what one record sits
// under: a map load once the snapshot has computed it.
func BenchmarkAncestorsCached(b *testing.B) {
	g := benchmarkGraph(b)
	team := ref("team", "t17")
	g.Ancestors(team)
	b.ReportAllocs()
	for b.Loop() {
		_ = g.Ancestors(team)
	}
}

// BenchmarkClosureThreeSeeds is a user in three teams asking for everything they belong to.
func BenchmarkClosureThreeSeeds(b *testing.B) {
	g := benchmarkGraph(b)
	seeds := []Ref{ref("team", "t1"), ref("team", "t2"), ref("team", "t51")}
	g.Closure(seeds)
	b.ReportAllocs()
	for b.Loop() {
		_ = g.Closure(seeds)
	}
}

// BenchmarkBuild is the cost of rebuilding the snapshot after a change, which happens on writes and
// reloads, never per request.
func BenchmarkBuild(b *testing.B) {
	g := benchmarkGraph(b)
	types, links := g.Types(), g.Links()
	b.ReportAllocs()
	for b.Loop() {
		_, _ = Build(types, links)
	}
}
