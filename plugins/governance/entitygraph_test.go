package governance

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/entitygraph"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// teamRef names a team record in these tests.
func teamRef(id string) entitygraph.Ref { return entitygraph.Ref{Type: schemas.EntityTypeTeam, ID: id} }

// customerRef names a customer record.
func customerRef(id string) entitygraph.Ref {
	return entitygraph.Ref{Type: schemas.EntityTypeCustomer, ID: id}
}

// newGraphHarness loads two customers and two teams, one of them linked under a customer.
func newGraphHarness(t *testing.T) (*liveHarness, *LocalGovernanceStore) {
	t.Helper()
	h := newLiveHarness(t, &configstore.GovernanceConfig{
		Entities: []configstore.EntityConfig{
			{Type: schemas.EntityTypeCustomer, ID: "acme", Name: "Acme"},
			{Type: schemas.EntityTypeCustomer, ID: "globex", Name: "Globex"},
			{Type: schemas.EntityTypeTeam, ID: "payments", Name: "Payments", Parents: customerParents(new("acme"))},
			{Type: schemas.EntityTypeTeam, ID: "search", Name: "Search"},
		},
	}, nil)
	return h, h.mustGovernanceStore(NewMockLogger(), nil)
}

// A team's customer is its primary link in the graph from the moment the store loads.
func TestEntityGraphIsBuiltFromTheTeamCustomerColumn(t *testing.T) {
	_, store := newGraphHarness(t)
	g := store.EntityGraph()
	assert.Equal(t, []entitygraph.Ref{customerRef("acme")}, g.Ancestors(teamRef("payments")))
	primary, ok := g.PrimaryParent(teamRef("payments"), schemas.EntityTypeCustomer)
	assert.True(t, ok)
	assert.Equal(t, customerRef("acme"), primary)
	assert.Nil(t, g.Ancestors(teamRef("search")))
	assert.Equal(t, 1, g.Depth(schemas.EntityTypeTeam))
	assert.Equal(t, 2, g.Depth(schemas.EntityTypeCustomer))
}

// Creating, moving and deleting a team keeps the graph in step, through the live store's publishes.
func TestEntityGraphFollowsTeamWrites(t *testing.T) {
	h, store := newGraphHarness(t)

	h.putTeam(&configstore.EntityConfig{Type: schemas.EntityTypeTeam, ID: "billing", Name: "Billing", Parents: customerParents(new("globex"))})
	assert.Equal(t, []entitygraph.Ref{customerRef("globex")}, store.EntityGraph().Ancestors(teamRef("billing")))

	h.putTeam(&configstore.EntityConfig{Type: schemas.EntityTypeTeam, ID: "payments", Name: "Payments", Parents: customerParents(new("globex"))})
	assert.Equal(t, []entitygraph.Ref{customerRef("globex")}, store.EntityGraph().Ancestors(teamRef("payments")))

	h.deleteTeam("billing")
	assert.Nil(t, store.EntityGraph().Ancestors(teamRef("billing")))
	assert.Equal(t, []entitygraph.Ref{teamRef("payments")}, store.EntityGraph().Children(customerRef("globex")))
}

// putOrganization stores types and links as the entity API does, and refreshes memory from them. Links
// skip the store's checks, so a test can store one the types do not allow.
func (h *liveHarness) putOrganization(types []configstoreTables.TableEntityType, links ...entitygraph.Link) {
	h.t.Helper()
	for i := range types {
		require.NoError(h.t, h.configStore.UpsertEntityType(h.ctx, &types[i]))
	}
	for _, l := range links {
		require.NoError(h.t, h.db.Create(&configstoreTables.TableEntityLink{ChildType: l.Child.Type, ChildID: l.Child.ID,
			ParentType: l.Parent.Type, ParentID: l.Parent.ID, Source: configstoreTables.EntityLinkSourceManual}).Error)
	}
	require.NoError(h.t, h.live.RefreshKind(h.ctx, livestore.KindEntityType))
	require.NoError(h.t, h.live.RefreshKind(h.ctx, livestore.KindEntity))
	require.NoError(h.t, h.live.RefreshKind(h.ctx, livestore.KindEntityLink))
}

// Types and links a deployment adds join the graph, a team's primary customer stays primary, and a
// link the types do not allow is dropped without stalling the graph.
func TestEntityGraphTakesADeploymentsTypesAndLinks(t *testing.T) {
	h, store := newGraphHarness(t)
	emea := entitygraph.Ref{Type: "region", ID: "emea"}
	require.NoError(t, h.db.Create(&configstoreTables.TableEntity{EntityType: emea.Type, ID: emea.ID, Name: "EMEA"}).Error)
	h.putOrganization([]configstoreTables.TableEntityType{
		{Slug: schemas.EntityTypeTeam, Name: "Team", Attachment: configstoreTables.EntityAttachmentUsers},
		{Slug: emea.Type, Name: "Region", Attachment: configstoreTables.EntityAttachmentUsers, DisplayOrder: 1},
		{Slug: schemas.EntityTypeCustomer, Name: "Customer", Attachment: configstoreTables.EntityAttachmentEntities, ParsedMemberTypes: []string{schemas.EntityTypeTeam, emea.Type}, DisplayOrder: 2},
	},
		entitygraph.Link{Child: teamRef("payments"), Parent: customerRef("globex")},
		entitygraph.Link{Child: emea, Parent: customerRef("acme")},
		entitygraph.Link{Child: customerRef("acme"), Parent: teamRef("search")},
	)

	g := store.EntityGraph()
	assert.Equal(t, []entitygraph.Ref{customerRef("acme"), customerRef("globex")}, g.Ancestors(teamRef("payments")))
	primary, _ := g.PrimaryParent(teamRef("payments"), schemas.EntityTypeCustomer)
	assert.Equal(t, customerRef("acme"), primary, "the primary customer stays primary")
	assert.Equal(t, []entitygraph.Ref{customerRef("acme")}, g.Ancestors(emea))
	assert.Nil(t, g.Ancestors(customerRef("acme")), "a customer cannot sit under a team")
}

// Types that do not validate keep the previous graph.
func TestEntityGraphKeepsThePreviousGraphOnALoop(t *testing.T) {
	h, store := newGraphHarness(t)
	h.putOrganization([]configstoreTables.TableEntityType{
		{Slug: schemas.EntityTypeTeam, Name: "Team", Attachment: configstoreTables.EntityAttachmentEntities, ParsedMemberTypes: []string{schemas.EntityTypeCustomer}},
		{Slug: schemas.EntityTypeCustomer, Name: "Customer", Attachment: configstoreTables.EntityAttachmentEntities, ParsedMemberTypes: []string{schemas.EntityTypeTeam}},
	})
	assert.Equal(t, []entitygraph.Ref{customerRef("acme")}, store.EntityGraph().Ancestors(teamRef("payments")))
}

// chainHarness is an organization with types a deployment added: regions, which contain teams and sit
// under customers, and business units, which take people and sit under customers.
func chainHarness(t *testing.T) *LocalGovernanceStore {
	t.Helper()
	teamRL, regionRL := "rl-team", "rl-emea"
	h := newLiveHarness(t, &configstore.GovernanceConfig{
		Entities: []configstore.EntityConfig{
			{Type: schemas.EntityTypeCustomer, ID: "acme", Name: "Acme", Budgets: []configstoreTables.TableBudget{{ID: "b-acme", MaxLimit: 10, ResetDuration: "1d"}}},
			{Type: schemas.EntityTypeCustomer, ID: "globex", Name: "Globex", Budgets: []configstoreTables.TableBudget{{ID: "b-globex", MaxLimit: 10, ResetDuration: "1d"}}},
			{Type: schemas.EntityTypeTeam, ID: "payments", Name: "Payments", RateLimitID: &teamRL,
				Budgets: []configstoreTables.TableBudget{{ID: "b-team", MaxLimit: 10, ResetDuration: "1d"}}},
			{Type: "region", ID: "emea", Name: "EMEA", RateLimitID: &regionRL,
				Budgets: []configstoreTables.TableBudget{{ID: "b-emea", MaxLimit: 10, ResetDuration: "1d"}}},
			{Type: schemas.EntityTypeBusinessUnit, ID: "eng", Name: "Engineering",
				Budgets: []configstoreTables.TableBudget{{ID: "b-eng", MaxLimit: 10, ResetDuration: "1d"}}},
		},
		RateLimits: []configstoreTables.TableRateLimit{{ID: teamRL}, {ID: regionRL}},
	}, nil)
	emea := entitygraph.Ref{Type: "region", ID: "emea"}
	h.putOrganization([]configstoreTables.TableEntityType{
		{Slug: schemas.EntityTypeTeam, Name: "Team", Attachment: configstoreTables.EntityAttachmentUsers},
		{Slug: schemas.EntityTypeBusinessUnit, Name: "Business Unit", Attachment: configstoreTables.EntityAttachmentUsers, DisplayOrder: 1},
		{Slug: emea.Type, Name: "Region", Attachment: configstoreTables.EntityAttachmentEntities, ParsedMemberTypes: []string{schemas.EntityTypeTeam}, DisplayOrder: 2},
		{Slug: schemas.EntityTypeCustomer, Name: "Customer", Attachment: configstoreTables.EntityAttachmentEntities, ParsedMemberTypes: []string{emea.Type, schemas.EntityTypeBusinessUnit}, DisplayOrder: 3},
	},
		entitygraph.Link{Child: teamRef("payments"), Parent: emea},
		entitygraph.Link{Child: emea, Parent: customerRef("acme")},
		entitygraph.Link{Child: emea, Parent: customerRef("globex")},
		entitygraph.Link{Child: entitygraph.Ref{Type: schemas.EntityTypeBusinessUnit, ID: "eng"}, Parent: customerRef("globex")},
	)
	return h.mustGovernanceStore(NewMockLogger(), nil)
}

// A key's organization is its owner and everything above it, whatever their types; a scope drops
// only the other customers, and a customer that owns the key ignores the scope.
func TestKeyChainFollowsTheGraphForAnyType(t *testing.T) {
	store := chainHarness(t)
	ctx := func() *schemas.BifrostContext { return schemas.NewBifrostContext(t.Context(), schemas.NoDeadline) }
	teamKey := &registry.VirtualKey{ID: "vk-team", OwnerType: schemas.EntityTypeTeam, OwnerID: "payments"}
	unitKey := &registry.VirtualKey{ID: "vk-unit", OwnerType: schemas.EntityTypeBusinessUnit, OwnerID: "eng"}

	budgets, rateLimits := store.organizationLimitsForVirtualKey(ctx(), teamKey)
	assert.Equal(t, []string{"b-team", "b-emea", "b-acme", "b-globex"}, limitIDsOf(budgets))
	assert.Equal(t, []string{"rl-team", "rl-emea"}, limitIDsOf(rateLimits))
	assert.Equal(t, "EMEA", budgets[1].HolderName, "a refusal names the record")
	assert.Equal(t, "region", budgets[1].HolderKind, "the holder kind is the record's type")

	direct := &registry.VirtualKey{ID: "vk-direct", OwnerType: schemas.EntityTypeCustomer, OwnerID: "acme"}
	budgets, _ = store.organizationLimitsForVirtualKey(ctx(), direct)
	assert.Equal(t, []string{"b-acme"}, limitIDsOf(budgets), "a customer that owns the key funds it")

	budgets, _ = store.organizationLimitsForVirtualKey(ctx(), unitKey)
	assert.Equal(t, []string{"b-eng", "b-globex"}, limitIDsOf(budgets), "a business unit key is funded like any other owner")

	budgets, _ = store.organizationLimitsForVirtualKey(ctx(), &registry.VirtualKey{ID: "vk-none"})
	assert.Empty(t, budgets, "a key no record owns answers to no organization")
}

// A key's request names every record above its owner in the lists, and its owner and primary customer in
// the single fields.
func TestKeyOrganizationListsTheWholeChain(t *testing.T) {
	store := chainHarness(t)
	list := func(ctx *schemas.BifrostContext, key schemas.BifrostContextKey) []string {
		ids, _ := ctx.Value(key).([]string)
		return ids
	}
	stamped := func(vk *registry.VirtualKey) *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
		ctx.SetGrant(grant.New())
		ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, "sk"), nil, nil, nil, nil, nil, nil))
		store.StampVirtualKeyScope(ctx, vk)
		return ctx
	}

	teamKey := &registry.VirtualKey{ID: "vk-team", OwnerType: schemas.EntityTypeTeam, OwnerID: "payments"}
	ctx := stamped(teamKey)
	assert.Equal(t, "payments", ctx.Value(schemas.BifrostContextKeyGovernanceTeamID))
	assert.Equal(t, []string{"payments"}, list(ctx, schemas.BifrostContextKeyGovernanceTeamIDs))
	assert.Equal(t, []string{"acme", "globex"}, list(ctx, schemas.BifrostContextKeyGovernanceCustomerIDs))
	assert.Equal(t, []string{"Acme", "Globex"}, list(ctx, schemas.BifrostContextKeyGovernanceCustomerNames))
	assert.Contains(t, schemas.ContextEntityKeys(ctx), "region:emea")
	assert.Len(t, ctx.Grant().Identity().Customers(), 2)

	ctx = stamped(&registry.VirtualKey{ID: "vk-unit", OwnerType: schemas.EntityTypeBusinessUnit, OwnerID: "eng"})
	assert.Equal(t, []string{"eng"}, list(ctx, schemas.BifrostContextKeyGovernanceBusinessUnitIDs))
	assert.Equal(t, []string{"globex"}, list(ctx, schemas.BifrostContextKeyGovernanceCustomerIDs))

	_, store = newGraphHarness(t)
	ctx = stamped(teamKey)
	assert.Equal(t, "acme", ctx.Value(schemas.BifrostContextKeyGovernanceCustomerID))
	assert.Empty(t, list(ctx, schemas.BifrostContextKeyGovernanceCustomerIDs))
}

// Stored links reach the graph through the live store: a link row is read with the team it places,
// and the team's removal takes its links with it.
func TestEntityGraphReadsStoredLinks(t *testing.T) {
	h, store := newGraphHarness(t)
	link := configstoreTables.TableEntityLink{ChildType: schemas.EntityTypeTeam, ChildID: "search", ParentType: schemas.EntityTypeCustomer, ParentID: "globex", Source: configstoreTables.EntityLinkSourceManual}
	require.NoError(t, h.db.Create(&link).Error)
	h.refresh(entityRef(schemas.EntityTypeTeam, "search", false))
	assert.Equal(t, []entitygraph.Ref{customerRef("globex")}, store.EntityGraph().Ancestors(teamRef("search")))

	h.deleteTeam("search")
	_, held := h.live.Collections.EntityLinks.Get(registry.NumericID(link.ID))
	assert.False(t, held, "a team's links go with it")
	assert.Empty(t, store.EntityGraph().Children(customerRef("globex")))
}

// A custom record owns keys and holds limits: its key pays the record and everything above, and removing
// the record leaves the key unowned.
func TestCustomRecordOwnsAKeyThroughTheOwnerPair(t *testing.T) {
	h := newLiveHarness(t, &configstore.GovernanceConfig{
		Entities: []configstore.EntityConfig{{Type: schemas.EntityTypeCustomer, ID: "acme", Name: "Acme", Budgets: []configstoreTables.TableBudget{{ID: "b-acme", MaxLimit: 10, ResetDuration: "1d"}}}},
	}, nil)
	store := h.mustGovernanceStore(NewMockLogger(), nil)
	ctx := context.Background()
	require.NoError(t, h.configStore.UpsertEntityType(ctx, &configstoreTables.TableEntityType{Slug: "region", Name: "Region", Attachment: configstoreTables.EntityAttachmentUsers}))
	customer, err := h.configStore.GetEntityType(ctx, schemas.EntityTypeCustomer)
	require.NoError(t, err)
	customer.ParsedMemberTypes = append(customer.ParsedMemberTypes, "region")
	require.NoError(t, h.configStore.UpsertEntityType(ctx, customer))
	require.NoError(t, h.configStore.CreateEntity(ctx, &configstoreTables.TableEntity{EntityType: "region", ID: "emea", Name: "EMEA"}))
	require.NoError(t, h.configStore.UpsertEntityLink(ctx, &configstoreTables.TableEntityLink{ChildType: "region", ChildID: "emea", ParentType: schemas.EntityTypeCustomer, ParentID: "acme", Source: configstoreTables.EntityLinkSourceManual}))
	require.NoError(t, h.db.Create(&configstoreTables.TableBudget{ID: "b-emea", MaxLimit: 5, ResetDuration: "1d", OwnerType: new("region"), OwnerID: new("emea")}).Error)
	h.putVirtualKey(&configstoreTables.TableVirtualKey{ID: "vk-emea", Name: "EMEA key", Value: *schemas.NewSecretVar("sk-bf-emea"), OwnerType: new("region"), OwnerID: new("emea")})
	require.NoError(t, h.live.RefreshKind(ctx, livestore.KindEntityType))
	require.NoError(t, h.live.RefreshKind(ctx, livestore.KindEntityLink))
	h.refresh(livestore.Ref{Kind: livestore.KindEntity, ID: registry.EntityKey("region", "emea")})

	vk, ok := h.live.Collections.VirtualKeys.Get("vk-emea")
	require.True(t, ok)
	owner, ok := VirtualKeyOwner(vk)
	require.True(t, ok)
	assert.Equal(t, entitygraph.Ref{Type: "region", ID: "emea"}, owner)
	budgets, _ := store.organizationLimitsForVirtualKey(schemas.NewBifrostContext(ctx, schemas.NoDeadline), vk)
	assert.Equal(t, []string{"b-emea", "b-acme"}, limitIDsOf(budgets))
	assert.Equal(t, "EMEA", budgets[0].HolderName)

	require.NoError(t, h.configStore.DeleteEntity(ctx, "region", "emea"))
	h.refresh(livestore.Ref{Kind: livestore.KindEntity, ID: registry.EntityKey("region", "emea"), Remove: true})
	_, held := h.live.Collections.Budgets.Get("b-emea")
	assert.False(t, held, "the record's budget goes with it")
	vk, _ = h.live.Collections.VirtualKeys.Get("vk-emea")
	_, owned := VirtualKeyOwner(vk)
	assert.False(t, owned, "the key is re-read with its owner cleared")
}
