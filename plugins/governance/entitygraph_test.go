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

// A deployment can add a type and links of its own; a link repeating the team's stored one is kept once
// and stays primary, and a link the types do not allow is dropped without stalling the graph.
func TestEntityGraphTakesADeploymentsTypesAndLinks(t *testing.T) {
	h, store := newGraphHarness(t)
	links := []entitygraph.Link{
		{Child: teamRef("payments"), Parent: customerRef("acme")},
		{Child: teamRef("payments"), Parent: customerRef("globex")},
		{Child: entitygraph.Ref{Type: "region", ID: "emea"}, Parent: customerRef("acme")},
		{Child: customerRef("acme"), Parent: teamRef("search")},
	}
	h.live.SetEntityGraphSource(livestore.EntityGraphSource{
		Types: func() []entitygraph.TypeDef {
			return []entitygraph.TypeDef{
				{Slug: schemas.EntityTypeTeam, Attachment: entitygraph.AttachmentUsers},
				{Slug: "region", Attachment: entitygraph.AttachmentUsers, Order: 1},
				{Slug: schemas.EntityTypeCustomer, Attachment: entitygraph.AttachmentEntities, MemberTypes: []string{schemas.EntityTypeTeam, "region"}, Order: 2},
			}
		},
		Links: func() []entitygraph.Link { return links },
	})

	g := store.EntityGraph()
	assert.Equal(t, []entitygraph.Ref{customerRef("acme"), customerRef("globex")}, g.Ancestors(teamRef("payments")))
	primary, _ := g.PrimaryParent(teamRef("payments"), schemas.EntityTypeCustomer)
	assert.Equal(t, customerRef("acme"), primary, "the column stays the primary customer")
	assert.Equal(t, []entitygraph.Ref{customerRef("acme")}, g.Ancestors(entitygraph.Ref{Type: "region", ID: "emea"}))
	assert.Nil(t, g.Ancestors(customerRef("acme")), "a customer cannot sit under a team")

	links = nil
	h.live.RebuildEntityGraph()
	assert.Equal(t, []entitygraph.Ref{customerRef("acme")}, store.EntityGraph().Ancestors(teamRef("payments")), "only the column is left")
}

// Types that do not validate keep the previous graph.
func TestEntityGraphKeepsThePreviousGraphOnALoop(t *testing.T) {
	h, store := newGraphHarness(t)
	h.live.SetEntityGraphSource(livestore.EntityGraphSource{Types: func() []entitygraph.TypeDef {
		return []entitygraph.TypeDef{
			{Slug: schemas.EntityTypeTeam, Attachment: entitygraph.AttachmentEntities, MemberTypes: []string{schemas.EntityTypeCustomer}},
			{Slug: schemas.EntityTypeCustomer, Attachment: entitygraph.AttachmentEntities, MemberTypes: []string{schemas.EntityTypeTeam}},
		}
	}})
	assert.Equal(t, []entitygraph.Ref{customerRef("acme")}, store.EntityGraph().Ancestors(teamRef("payments")))
}

// chainHarness is an organization with types the store keeps no collection of: regions, which contain
// teams and sit under customers, and business units, which take people and sit under customers. A
// deployment hands their links to the graph and their limits through an EntityLimitReader.
func chainHarness(t *testing.T) *LocalGovernanceStore {
	t.Helper()
	teamRL := "rl-team"
	h := newLiveHarness(t, &configstore.GovernanceConfig{
		Entities: []configstore.EntityConfig{
			{Type: schemas.EntityTypeCustomer, ID: "acme", Name: "Acme", Budgets: []configstoreTables.TableBudget{{ID: "b-acme", MaxLimit: 10, ResetDuration: "1d"}}},
			{Type: schemas.EntityTypeCustomer, ID: "globex", Name: "Globex", Budgets: []configstoreTables.TableBudget{{ID: "b-globex", MaxLimit: 10, ResetDuration: "1d"}}},
			{Type: schemas.EntityTypeTeam, ID: "payments", Name: "Payments", RateLimitID: &teamRL,
				Budgets: []configstoreTables.TableBudget{{ID: "b-team", MaxLimit: 10, ResetDuration: "1d"}}},
		},
		RateLimits: []configstoreTables.TableRateLimit{{ID: teamRL}},
	}, nil)
	store := h.mustGovernanceStore(NewMockLogger(), nil)
	emea := entitygraph.Ref{Type: "region", ID: "emea"}
	unit := entitygraph.Ref{Type: schemas.EntityTypeBusinessUnit, ID: "eng"}
	h.live.SetEntityGraphSource(livestore.EntityGraphSource{
		Types: func() []entitygraph.TypeDef {
			return []entitygraph.TypeDef{
				{Slug: schemas.EntityTypeTeam, Attachment: entitygraph.AttachmentUsers},
				{Slug: schemas.EntityTypeBusinessUnit, Attachment: entitygraph.AttachmentUsers, Order: 1},
				{Slug: "region", Attachment: entitygraph.AttachmentEntities, MemberTypes: []string{schemas.EntityTypeTeam}, Order: 2},
				{Slug: schemas.EntityTypeCustomer, Attachment: entitygraph.AttachmentEntities, MemberTypes: []string{"region", schemas.EntityTypeBusinessUnit}, Order: 3},
			}
		},
		Links: func() []entitygraph.Link {
			return []entitygraph.Link{
				{Child: teamRef("payments"), Parent: emea},
				{Child: emea, Parent: customerRef("acme")},
				{Child: emea, Parent: customerRef("globex")},
				{Child: unit, Parent: customerRef("globex")},
			}
		},
	})
	store.SetEntityLimitReader(func(ref entitygraph.Ref) (string, []string, string, bool) {
		switch ref {
		case emea:
			return "EMEA", []string{"b-emea"}, "rl-emea", true
		case unit:
			return "Engineering", []string{"b-eng"}, "", true
		}
		return "", nil, "", false
	})
	return store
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

	scoped := ctx()
	scoped.SetValue(schemas.BifrostContextKeyGovernanceScopedCustomerID, "globex")
	budgets, _ = store.organizationLimitsForVirtualKey(scoped, teamKey)
	assert.Equal(t, []string{"b-team", "b-emea", "b-globex"}, limitIDsOf(budgets), "the region still funds a scoped request")

	direct := &registry.VirtualKey{ID: "vk-direct", OwnerType: schemas.EntityTypeCustomer, OwnerID: "acme"}
	budgets, _ = store.organizationLimitsForVirtualKey(scoped, direct)
	assert.Equal(t, []string{"b-acme"}, limitIDsOf(budgets), "a customer that owns the key ignores the scope")

	budgets, _ = store.organizationLimitsForVirtualKey(ctx(), unitKey)
	assert.Equal(t, []string{"b-eng", "b-globex"}, limitIDsOf(budgets), "a business unit key is funded like any other owner")

	budgets, _ = store.ChainLimits(ctx(), entitygraph.Ref{Type: schemas.EntityTypeBusinessUnit, ID: "eng"}, "acme")
	assert.Equal(t, []string{"b-eng"}, limitIDsOf(budgets), "the owner is never scoped away")

	budgets, _ = store.organizationLimitsForVirtualKey(ctx(), &registry.VirtualKey{ID: "vk-none"})
	assert.Empty(t, budgets, "a key no record owns answers to no organization")
}

// A key's request names every record above its owner in the list fields, through types a deployment
// defined, and keeps the single fields for the owner and its primary customer. A plain team under one
// customer needs no lists.
func TestKeyOrganizationListsTheWholeChain(t *testing.T) {
	store := chainHarness(t)
	list := func(ctx *schemas.BifrostContext, key schemas.BifrostContextKey) []string {
		ids, _ := ctx.Value(key).([]string)
		return ids
	}
	stamped := func(vk *registry.VirtualKey, scope string) *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
		ctx.SetGrant(grant.New())
		ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, "sk"), nil, nil, nil, nil, nil, nil))
		if scope != "" {
			ctx.SetValue(schemas.BifrostContextKeyGovernanceScopedCustomerID, scope)
		}
		store.StampVirtualKeyScope(ctx, vk)
		return ctx
	}

	teamKey := &registry.VirtualKey{ID: "vk-team", OwnerType: schemas.EntityTypeTeam, OwnerID: "payments"}
	ctx := stamped(teamKey, "")
	assert.Equal(t, "payments", ctx.Value(schemas.BifrostContextKeyGovernanceTeamID))
	assert.Equal(t, []string{"payments"}, list(ctx, schemas.BifrostContextKeyGovernanceTeamIDs))
	assert.Equal(t, []string{"acme", "globex"}, list(ctx, schemas.BifrostContextKeyGovernanceCustomerIDs))
	assert.Equal(t, []string{"Acme", "Globex"}, list(ctx, schemas.BifrostContextKeyGovernanceCustomerNames))
	assert.Contains(t, schemas.ContextEntityKeys(ctx), "region:emea")
	assert.Len(t, ctx.Grant().Identity().Customers(), 2)

	assert.Equal(t, []string{"globex"}, list(stamped(teamKey, "globex"), schemas.BifrostContextKeyGovernanceCustomerIDs))

	ctx = stamped(&registry.VirtualKey{ID: "vk-unit", OwnerType: schemas.EntityTypeBusinessUnit, OwnerID: "eng"}, "")
	assert.Equal(t, []string{"eng"}, list(ctx, schemas.BifrostContextKeyGovernanceBusinessUnitIDs))
	assert.Equal(t, []string{"globex"}, list(ctx, schemas.BifrostContextKeyGovernanceCustomerIDs))

	_, store = newGraphHarness(t)
	ctx = stamped(teamKey, "")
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

// A record of a type without an owner column owns keys and holds limits through the owner pair: its
// key is charged the record's budget and everything above it, and removing the record takes its
// budget with it and leaves the key unowned.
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
