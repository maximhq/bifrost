package schemas

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestContextEntityKeysMergesEntitySetAndBuiltIns(t *testing.T) {
	ctx := context.WithValue(context.Background(), BifrostContextKeyGovernanceEntities, []EntityRef{
		{Type: EntityTypeTeam, ID: "t1", Name: "Platform"},
		{Type: "region", ID: "emea", Name: "EMEA"},
	})
	ctx = context.WithValue(ctx, BifrostContextKeyGovernanceTeamID, "t1")
	ctx = context.WithValue(ctx, BifrostContextKeyGovernanceTeamIDs, []string{"t1", "t2"})
	ctx = context.WithValue(ctx, BifrostContextKeyGovernanceCustomerID, "c1")

	assert.Equal(t, []string{"team:t1", "region:emea", "team:t2", "customer:c1"}, ContextEntityKeys(ctx))
	assert.Equal(t, []string{"team:Platform", "region:EMEA"}, ContextEntityNameKeys(ctx))
	assert.Nil(t, ContextEntityKeys(context.Background()))
}

func TestEntityTypesOfKeys(t *testing.T) {
	assert.Equal(t, []string{"region", "team"}, EntityTypesOfKeys([]string{"team:t1", "region:emea", "team:t2", "bad"}))
	assert.Nil(t, EntityTypesOfKeys(nil))
}

func TestContextEntityRefsCarriesNamesFromEveryKey(t *testing.T) {
	ctx := context.WithValue(context.Background(), BifrostContextKeyGovernanceEntities, []EntityRef{
		{Type: "department", ID: "d1", Name: "Sales"},
		{Type: EntityTypeTeam, ID: "t1"},
	})
	ctx = context.WithValue(ctx, BifrostContextKeyGovernanceTeamIDs, []string{"t1", "t2"})
	ctx = context.WithValue(ctx, BifrostContextKeyGovernanceTeamNames, []string{"Platform", "Search"})

	assert.Equal(t, []EntityRef{
		{Type: "department", ID: "d1", Name: "Sales"},
		{Type: EntityTypeTeam, ID: "t1", Name: "Platform"},
		{Type: EntityTypeTeam, ID: "t2", Name: "Search"},
	}, ContextEntityRefs(ctx))
}

func TestEntityAttrSetsGroupRecordsByType(t *testing.T) {
	sets := EntityAttrSets([]EntityRef{
		{Type: EntityTypeTeam, ID: "t2", Name: "Search"},
		{Type: "department", ID: "d1"},
		{Type: EntityTypeTeam, ID: "t1", Name: "Platform"},
		{Type: "department", ID: "d1", Name: "Sales"},
		{Type: "", ID: "x"},
	})
	assert.Equal(t, []EntityAttrSet{
		{Type: "department", IDs: []string{"d1"}, Names: []string{"Sales"}},
		{Type: EntityTypeTeam, IDs: []string{"t2", "t1"}, Names: []string{"Search", "Platform"}},
	}, sets)
	assert.Equal(t, "Platform,Search", sets[1].NamesCSV(), "canonical form sorts by id")
	assert.Equal(t, "t1,t2", sets[1].IDsCSV())
}

func TestSetEntityAttrsWritesOnePairPerType(t *testing.T) {
	attrs := map[string]any{}
	SetEntityAttrs([]EntityRef{
		{Type: "department", ID: "d1", Name: "Sales"},
		{Type: "region", ID: "emea"},
	}, func(key string, value any) { attrs[key] = value })

	assert.Equal(t, map[string]any{
		AttrBifrostEntityIDs:   []string{"department:d1", "region:emea"},
		"entity.department.id": []string{"d1"},
		"entity.department":    []string{"Sales"},
		"entity.region.id":     []string{"emea"},
	}, attrs, "a type with no known names gets no name attribute")

	SetEntityAttrs(nil, func(string, any) { t.Fatal("nothing is written without records") })
}

func TestEntityAttrSetsFromAttrsReadsBackWhatSetWrote(t *testing.T) {
	attrs := map[string]any{"entity.ids": "not a type pair", "entity.a.b.id": []string{"x"}}
	refs := []EntityRef{{Type: "department", ID: "d1", Name: "Sales"}, {Type: "region", ID: "emea"}}
	SetEntityAttrs(refs, func(key string, value any) { attrs[key] = value })
	attrs["entity.team.id"] = []any{"t1", "t2"}
	attrs["entity.team"] = []any{"Platform"}

	assert.Equal(t, []EntityAttrSet{
		{Type: "department", IDs: []string{"d1"}, Names: []string{"Sales"}},
		{Type: "region", IDs: []string{"emea"}, Names: []string{""}},
		{Type: "team", IDs: []string{"t1", "t2"}, Names: []string{"", ""}},
	}, EntityAttrSetsFromAttrs(attrs), "misaligned names are dropped rather than paired with the wrong id")
	assert.True(t, IsEntityAttrKey("entity.department"))
	assert.True(t, IsEntityAttrKey("entity.department.id"))
	assert.False(t, IsEntityAttrKey("entity."))
	assert.False(t, IsEntityAttrKey("entity.a.b"))
	assert.False(t, IsEntityAttrKey(AttrBifrostEntityIDs))
}
