package livestore

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/entitygraph"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// governanceDB returns a SQLite config store holding a team record with a budget and a rate limit,
// two keys it owns, and a model config scoped to the first key. The first key holds a budget, a rate
// limit and a provider config with a budget of its own; the model config holds a budget and a
// rate limit.
func governanceDB(t *testing.T) configstore.ConfigStore {
	t.Helper()
	ctx := context.Background()
	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })
	db := store.DB()
	create := func(rows ...any) {
		t.Helper()
		for _, row := range rows {
			require.NoError(t, db.Omit(clause.Associations).Create(row).Error)
		}
	}
	limit := func(requests int64) *int64 { return &requests }
	window := "1m"
	ref := func(s string) *string { return &s }
	create(
		&tables.TableRateLimit{ID: "rl-team", RequestMaxLimit: limit(1), RequestResetDuration: &window, OwnerType: ref(tables.EntityTypeTeam), OwnerID: ref("team-1")},
		&tables.TableRateLimit{ID: "rl-vk", RequestMaxLimit: limit(2), RequestResetDuration: &window},
		&tables.TableRateLimit{ID: "rl-mc", RequestMaxLimit: limit(3), RequestResetDuration: &window},
		&tables.TableEntity{EntityType: tables.EntityTypeTeam, ID: "team-1", Name: "Platform"},
		&tables.TableVirtualKey{ID: "vk-1", Name: "one", Value: *schemas.NewSecretVar("sk-1"), OwnerType: ref(tables.EntityTypeTeam), OwnerID: ref("team-1"), RateLimitID: ref("rl-vk")},
		&tables.TableVirtualKey{ID: "vk-2", Name: "two", Value: *schemas.NewSecretVar("sk-2"), OwnerType: ref(tables.EntityTypeTeam), OwnerID: ref("team-1")},
		&tables.TableModelConfig{ID: "mc-1", ModelName: "gpt-4o", Scope: tables.ModelConfigScopeVirtualKey, ScopeID: ref("vk-1"), RateLimitID: ref("rl-mc")},
	)
	pc := &tables.TableVirtualKeyProviderConfig{VirtualKeyID: "vk-1", Provider: "openai", AllowedModels: schemas.WhiteList{"*"}}
	create(pc)
	create(
		&tables.TableBudget{ID: "b-team", MaxLimit: 10, ResetDuration: "1d", OwnerType: ref(tables.EntityTypeTeam), OwnerID: ref("team-1")},
		&tables.TableBudget{ID: "b-vk", MaxLimit: 20, ResetDuration: "1d", VirtualKeyID: ref("vk-1")},
		&tables.TableBudget{ID: "b-pc", MaxLimit: 30, ResetDuration: "1d", ProviderConfigID: &pc.ID},
		&tables.TableBudget{ID: "b-mc", MaxLimit: 40, ResetDuration: "1d", ModelConfigID: ref("mc-1")},
	)
	return store
}

// loadedGovernance returns a store loaded from db.
func loadedGovernance(t *testing.T, db *gorm.DB) *Store {
	t.Helper()
	s, err := New()
	require.NoError(t, err)
	t.Cleanup(s.Close)
	require.NoError(t, s.LoadAll(context.Background(), db))
	return s
}

// TestRefreshOfKeyRereadsItsLimits checks that refreshing only a key re-reads the limits it holds,
// its provider configs' included: a changed budget takes its new value, and a budget added to the
// key, which no ref named, is found.
func TestRefreshOfKeyRereadsItsLimits(t *testing.T) {
	ctx := context.Background()
	db := governanceDB(t).DB()
	s := loadedGovernance(t, db)
	cols := s.Collections

	b, ok := cols.Budgets.Get("b-vk")
	require.True(t, ok)
	require.Equal(t, 20.0, b.MaxLimit)
	b, ok = cols.Budgets.Get("b-pc")
	require.True(t, ok)
	require.Equal(t, "vk-1", b.KeyID)

	require.NoError(t, db.Model(&tables.TableBudget{}).Where("id = ?", "b-vk").UpdateColumn("max_limit", 500).Error)
	require.NoError(t, db.Model(&tables.TableBudget{}).Where("id = ?", "b-pc").UpdateColumn("max_limit", 600).Error)
	require.NoError(t, db.Model(&tables.TableRateLimit{}).Where("id = ?", "rl-vk").UpdateColumn("request_max_limit", 9).Error)
	vkID := "vk-1"
	require.NoError(t, db.Omit(clause.Associations).Create(&tables.TableBudget{ID: "b-vk-new", MaxLimit: 70, ResetDuration: "1w", VirtualKeyID: &vkID}).Error)

	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindVirtualKey, ID: "vk-1"}}))

	b, _ = cols.Budgets.Get("b-vk")
	require.Equal(t, 500.0, b.MaxLimit, "the key's budget is re-read with it")
	b, _ = cols.Budgets.Get("b-pc")
	require.Equal(t, 600.0, b.MaxLimit, "so is its provider config's")
	rl, ok := cols.RateLimits.Get("rl-vk")
	require.True(t, ok)
	require.Equal(t, int64(9), *rl.RequestMaxLimit, "and its rate limit")
	b, ok = cols.Budgets.Get("b-vk-new")
	require.True(t, ok, "a budget added to the key is found by the key's refresh")
	require.Equal(t, "vk-1", b.KeyID)
	k, _ := cols.VirtualKeys.Get("vk-1")
	require.ElementsMatch(t, []string{"b-vk", "b-vk-new"}, k.BudgetIDs)
	b, _ = cols.Budgets.Get("b-team")
	require.Equal(t, 10.0, b.MaxLimit, "the team was not refreshed")

	require.NoError(t, db.Delete(&tables.TableBudget{}, "id = ?", "b-vk-new").Error)
	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindVirtualKey, ID: "vk-1"}}))
	_, ok = cols.Budgets.Get("b-vk-new")
	require.False(t, ok, "a budget whose row is gone is dropped by the key's refresh")
	k, _ = cols.VirtualKeys.Get("vk-1")
	require.Equal(t, []string{"b-vk"}, k.BudgetIDs)
}

// TestRemoveOfKeyDropsWhatItHolds checks that a Remove ref of a key drops its budgets (its provider
// configs' included), its rate limit and the model configs scoped to it with their limits, while
// the team's and the other key's records stay.
func TestRemoveOfKeyDropsWhatItHolds(t *testing.T) {
	ctx := context.Background()
	s := loadedGovernance(t, governanceDB(t).DB())
	cols := s.Collections
	for _, id := range []string{"b-vk", "b-pc", "b-mc"} {
		_, ok := cols.Budgets.Get(id)
		require.True(t, ok, "fixture check: %s is loaded", id)
	}
	_, ok := cols.ModelConfigs.Get("mc-1")
	require.True(t, ok, "fixture check: the key-scoped model config is loaded")

	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindVirtualKey, ID: "vk-1", Remove: true}}))

	_, ok = cols.VirtualKeys.Get("vk-1")
	require.False(t, ok)
	for _, id := range []string{"b-vk", "b-pc", "b-mc"} {
		_, ok := cols.Budgets.Get(id)
		require.False(t, ok, "%s goes with the key", id)
	}
	for _, id := range []string{"rl-vk", "rl-mc"} {
		_, ok := cols.RateLimits.Get(id)
		require.False(t, ok, "%s goes with the key", id)
	}
	_, ok = cols.ModelConfigs.Get("mc-1")
	require.False(t, ok, "the model config scoped to the key goes with it")

	_, ok = cols.VirtualKeys.Get("vk-2")
	require.True(t, ok)
	_, ok = cols.Budgets.Get("b-team")
	require.True(t, ok)
	_, ok = cols.RateLimits.Get("rl-team")
	require.True(t, ok)
}

// TestDeleteOfTeamRereadsItsKeys checks that deleting a team record and refreshing a Remove ref of
// it re-reads its keys with their owner cleared, keeps what the keys hold, and drops the team's own
// budget and rate limit.
func TestDeleteOfTeamRereadsItsKeys(t *testing.T) {
	ctx := context.Background()
	store := governanceDB(t)
	s := loadedGovernance(t, store.DB())
	cols := s.Collections
	teamKey := registry.EntityKey(tables.EntityTypeTeam, "team-1")
	k, _ := cols.VirtualKeys.Get("vk-1")
	require.Equal(t, teamKey, registry.VirtualKeyEntityOwner(k), "fixture check")
	team, ok := cols.Entities.Get(teamKey)
	require.True(t, ok, "fixture check")
	require.Equal(t, "rl-team", team.RateLimitID, "fixture check")
	require.Equal(t, []string{"b-team"}, team.BudgetIDs, "fixture check")

	require.NoError(t, store.DeleteEntity(ctx, tables.EntityTypeTeam, "team-1"))
	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindEntity, ID: teamKey, Remove: true}}))

	_, ok = cols.Entities.Get(teamKey)
	require.False(t, ok)
	for _, id := range []string{"vk-1", "vk-2"} {
		k, ok := cols.VirtualKeys.Get(id)
		require.True(t, ok, "%s stays", id)
		require.Empty(t, k.OwnerID, "%s is re-read with its owner cleared", id)
	}
	require.Empty(t, cols.VirtualKeys.List(ParentIndex(KindEntity), teamKey), "no key is indexed under the team")
	require.Empty(t, cols.VirtualKeys.List(registry.VirtualKeyByOwner, teamKey), "nor listed as its keys")
	_, ok = cols.Budgets.Get("b-team")
	require.False(t, ok, "the team's budget goes with it")
	_, ok = cols.RateLimits.Get("rl-team")
	require.False(t, ok, "the team's rate limit goes with it")
	_, ok = cols.Budgets.Get("b-vk")
	require.True(t, ok, "the keys' own budgets stay")
	_, ok = cols.RateLimits.Get("rl-vk")
	require.True(t, ok)
}

// TestLimitOwnersFlagUnheldLimits checks that a store built with LimitOwners reads the owners a
// build adds with the registry's own: a budget or rate limit no registry holder holds is calendar
// aligned when one of the build's owners holds it with its flag on, on the load and on a refresh; a
// limit a registry holder holds keeps that holder's flag whatever the build's owners say; and a read
// of the build's owners that fails fails the refresh, leaving the record as it was.
func TestLimitOwnersFlagUnheldLimits(t *testing.T) {
	ctx := context.Background()
	store := governanceDB(t)
	db := store.DB()
	window := "1m"
	requests := int64(5)
	require.NoError(t, db.Exec("CREATE TABLE build_limit_owners (id VARCHAR(64) PRIMARY KEY, budget_id VARCHAR(64), rate_limit_id VARCHAR(64), calendar_aligned BOOLEAN NOT NULL)").Error)
	owner := func(id, budgetID, rateLimitID string, aligned bool) {
		t.Helper()
		require.NoError(t, db.Exec("INSERT INTO build_limit_owners (id, budget_id, rate_limit_id, calendar_aligned) VALUES (?, ?, ?, ?)", id, budgetID, rateLimitID, aligned).Error)
	}
	rollingTeam, teamType := "team-build-rolling", tables.EntityTypeTeam
	require.NoError(t, db.Create(&tables.TableEntity{EntityType: teamType, ID: rollingTeam, Name: "rolling"}).Error)
	require.NoError(t, db.Create(&tables.TableBudget{ID: "b-build-owned", MaxLimit: 1, ResetDuration: "1d"}).Error)
	require.NoError(t, db.Create(&tables.TableBudget{ID: "b-build-plain", MaxLimit: 1, ResetDuration: "1d"}).Error)
	require.NoError(t, db.Create(&tables.TableBudget{ID: "b-build-team", MaxLimit: 1, ResetDuration: "1d", OwnerType: &teamType, OwnerID: &rollingTeam}).Error)
	require.NoError(t, db.Create(&tables.TableRateLimit{ID: "rl-build-owned", RequestMaxLimit: &requests, RequestResetDuration: &window}).Error)
	owner("o-1", "b-build-owned", "", false)
	owner("o-2", "b-build-owned", "rl-build-owned", true)
	owner("o-3", "b-build-team", "", true)

	budgetOwners := []registry.LimitOwner{{From: "build_limit_owners o", Column: "o.budget_id", Calendar: "o.calendar_aligned"}}
	rateLimitOwners := []registry.LimitOwner{{From: "build_limit_owners o", Column: "o.rate_limit_id", Calendar: "o.calendar_aligned"}}
	s, err := New(LimitOwners(budgetOwners, rateLimitOwners))
	require.NoError(t, err)
	t.Cleanup(s.Close)
	require.NoError(t, s.LoadAll(ctx, db))
	cols := s.Collections

	budgetAligned := func(id string) bool {
		b, ok := cols.Budgets.Get(id)
		require.True(t, ok, id)
		return b.IsCalendarAligned
	}
	require.True(t, budgetAligned("b-build-owned"), "an unheld budget an aligned owner holds is calendar aligned")
	require.False(t, budgetAligned("b-build-plain"))
	require.False(t, budgetAligned("b-build-team"), "a team's budget takes its team's flag, not a build owner's")
	r, ok := cols.RateLimits.Get("rl-build-owned")
	require.True(t, ok)
	require.True(t, r.IsCalendarAligned)

	require.NoError(t, db.Exec("UPDATE build_limit_owners SET calendar_aligned = ? WHERE id = ?", false, "o-2").Error)
	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindBudget, ID: "b-build-owned"}}))
	require.False(t, budgetAligned("b-build-owned"), "a refresh reads the owners again")

	require.NoError(t, db.Exec("UPDATE build_limit_owners SET calendar_aligned = ? WHERE id = ?", true, "o-2").Error)
	require.NoError(t, db.Exec("DROP TABLE build_limit_owners").Error)
	require.Error(t, s.Refresh(ctx, []Ref{{Kind: KindBudget, ID: "b-build-owned"}}))
	require.False(t, budgetAligned("b-build-owned"), "a failed read leaves the record as it was")
}

// TestKeysShareTheirGrantSet checks that keys granted the same things hold one grant set, that a
// key whose grants change moves to a set of its own, and that a set no key holds any more is
// dropped once the grace period has passed.
func TestKeysShareTheirGrantSet(t *testing.T) {
	ctx := context.Background()
	db := governanceDB(t).DB()
	clock := setClock(t, time.Unix(1_000_000, 0))
	s := loadedGovernance(t, db)
	cols := s.Collections
	grantsOf := func(id string) *registry.GrantSet {
		t.Helper()
		k, ok := cols.VirtualKeys.Get(id)
		require.True(t, ok, id)
		require.NotNil(t, k.Grants, id)
		held, ok := sharedCopy(cols.grantSets, Hash(k.Grants.ID))
		require.True(t, ok, "%s's grant set is held", id)
		require.Same(t, held, k.Grants, "%s holds the shared copy", id)
		return k.Grants
	}
	require.NotSame(t, grantsOf("vk-1"), grantsOf("vk-2"), "vk-1 holds a provider config vk-2 does not")

	require.NoError(t, db.Omit(clause.Associations).Create(&tables.TableVirtualKeyProviderConfig{
		VirtualKeyID: "vk-2", Provider: "openai", AllowedModels: schemas.WhiteList{"*"},
	}).Error)
	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindVirtualKey, ID: "vk-2"}}))
	shared := grantsOf("vk-1")
	require.Same(t, shared, grantsOf("vk-2"), "keys granted the same things share one copy of their set")
	k1, _ := cols.VirtualKeys.Get("vk-1")
	k2, _ := cols.VirtualKeys.Get("vk-2")
	require.NotEqual(t, k1.ProviderLimits[0].ConfigID, k2.ProviderLimits[0].ConfigID, "what funds each config stays with its key")

	require.NoError(t, db.Model(&tables.TableVirtualKeyProviderConfig{}).Where("virtual_key_id = ?", "vk-2").
		UpdateColumn("allowed_models", `["gpt-4o"]`).Error)
	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindVirtualKey, ID: "vk-2"}}))
	require.NotSame(t, shared, grantsOf("vk-2"), "a key whose grants change moves to its own set")
	require.Same(t, shared, grantsOf("vk-1"))

	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindVirtualKey, ID: "vk-1", Remove: true}}))
	*clock = clock.Add(internedGrace + time.Second)
	s.sweep()
	_, held := sharedCopy(cols.grantSets, Hash(shared.ID))
	require.False(t, held, "a set no key holds is dropped after the grace period")
	grantsOf("vk-2")
}

// TestFileRecordsHoldEachKeysGrantSet checks that the records a gateway without a config store
// loads come with their keys' grant sets, so a key built from config.json grants what it declares.
func TestFileRecordsHoldEachKeysGrantSet(t *testing.T) {
	s, err := New()
	require.NoError(t, err)
	t.Cleanup(s.Close)
	fc := registry.FromConfig(registry.FileInput{Governance: &configstore.GovernanceConfig{
		VirtualKeys: []tables.TableVirtualKey{{
			ID: "vk-1", Name: "file", Value: *schemas.NewSecretVar("sk-file"),
			ProviderConfigs: []tables.TableVirtualKeyProviderConfig{{Provider: "openai", AllowedModels: schemas.WhiteList{"*"}}},
		}},
	}})
	require.NoError(t, s.LoadRecords(context.Background(), s.Collections.FileRecords(fc)))
	k, ok := s.Collections.VirtualKeys.Get("vk-1")
	require.True(t, ok)
	set := k.Grants
	require.NotNil(t, set, "the key carries its grant set")
	held, ok := sharedCopy(s.Collections.grantSets, Hash(set.ID))
	require.True(t, ok, "the key's grant set is held")
	require.Same(t, held, set, "the key holds the shared copy")
	require.Len(t, set.Providers, 1)
	require.Equal(t, "openai", set.Providers[0].Provider)
}

// TestCustomerRenameIsReadOnRefresh checks that a customer record is keyed by its type and ID, and
// that a refresh of it reads a rename.
func TestCustomerRenameIsReadOnRefresh(t *testing.T) {
	ctx := context.Background()
	db := governanceDB(t).DB()
	require.NoError(t, db.Omit(clause.Associations).Create(&tables.TableEntity{EntityType: tables.EntityTypeCustomer, ID: "cust-1", Name: "Acme"}).Error)
	s := loadedGovernance(t, db)
	cols := s.Collections
	custKey := registry.EntityKey(tables.EntityTypeCustomer, "cust-1")
	c, ok := cols.Entities.Get(custKey)
	require.True(t, ok)
	require.Equal(t, "Acme", c.Name)
	require.Equal(t, tables.EntityTypeCustomer, c.Type)

	require.NoError(t, db.Model(&tables.TableEntity{}).Where("entity_type = ? AND id = ?", tables.EntityTypeCustomer, "cust-1").UpdateColumn("name", "Acme Corp").Error)
	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindEntity, ID: custKey}}))
	c, ok = cols.Entities.Get(custKey)
	require.True(t, ok)
	require.Equal(t, "Acme Corp", c.Name)
}

// TestEntityLinksFollowBothEnds checks that a link is listed under the record it places and the one
// it places it in, that removing either end drops it, and that the entity graph follows.
func TestEntityLinksFollowBothEnds(t *testing.T) {
	ctx := context.Background()
	store := governanceDB(t)
	db := store.DB()
	team, customer := tables.EntityTypeTeam, tables.EntityTypeCustomer
	for _, row := range []any{
		&tables.TableEntity{EntityType: team, ID: "team-2", Name: "Billing"},
		&tables.TableEntity{EntityType: customer, ID: "cust-1", Name: "Acme"},
		&tables.TableEntity{EntityType: customer, ID: "cust-2", Name: "Globex"},
		&tables.TableEntityLink{ChildType: team, ChildID: "team-1", ParentType: customer, ParentID: "cust-1", IsPrimary: true, Source: tables.EntityLinkSourceManual},
		&tables.TableEntityLink{ChildType: team, ChildID: "team-2", ParentType: customer, ParentID: "cust-1", IsPrimary: true, Source: tables.EntityLinkSourceManual},
		&tables.TableEntityLink{ChildType: team, ChildID: "team-2", ParentType: customer, ParentID: "cust-2", Source: tables.EntityLinkSourceManual},
	} {
		require.NoError(t, db.Omit(clause.Associations).Create(row).Error)
	}
	s := loadedGovernance(t, db)
	links := s.Collections.EntityLinks
	team1, team2 := registry.EntityKey(team, "team-1"), registry.EntityKey(team, "team-2")
	cust1, cust2 := registry.EntityKey(customer, "cust-1"), registry.EntityKey(customer, "cust-2")
	require.Len(t, links.List(EntityLinksByParent, cust1), 2, "a customer's teams")
	require.Len(t, links.List(ParentIndex(KindEntity), team2), 2, "a team placed in two customers")
	graph := s.Views.EntityGraph()
	require.Len(t, graph.Links(), 3)
	parent, ok := graph.PrimaryParent(entitygraph.Ref{Type: team, ID: "team-2"}, customer)
	require.True(t, ok)
	require.Equal(t, "cust-1", parent.ID)

	require.NoError(t, store.DeleteEntity(ctx, customer, "cust-1"))
	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindEntity, ID: cust1, Remove: true}}))
	require.Empty(t, links.List(EntityLinksByParent, cust1), "a removed parent's links go with it")
	require.Empty(t, links.List(ParentIndex(KindEntity), team1))
	require.Len(t, links.List(ParentIndex(KindEntity), team2), 1, "the team's other link stays")
	require.Len(t, s.Views.EntityGraph().Links(), 1, "the graph follows")

	require.NoError(t, store.DeleteEntity(ctx, team, "team-2"))
	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindEntity, ID: team2, Remove: true}}))
	require.Empty(t, links.List(EntityLinksByParent, cust2), "a removed child's links go with it")
	_, ok = links.Get(registry.NumericID(3))
	require.False(t, ok, "no link is left")
	require.Empty(t, s.Views.EntityGraph().Links())
}

// TestARemovedEntityTypeLeavesTheTypesThatHeldIt checks that removing a type by its slug re-reads the
// types whose member lists named it, so the organization graph keeps validating without it.
func TestARemovedEntityTypeLeavesTheTypesThatHeldIt(t *testing.T) {
	ctx := context.Background()
	store := governanceDB(t)
	require.NoError(t, store.UpsertEntityType(ctx, &tables.TableEntityType{Slug: "squad", Name: "Squad", Attachment: tables.EntityAttachmentUsers, DisplayOrder: 10}))
	require.NoError(t, store.UpsertEntityType(ctx, &tables.TableEntityType{Slug: "crew", Name: "Crew", Attachment: tables.EntityAttachmentUsers, DisplayOrder: 11}))
	require.NoError(t, store.UpsertEntityType(ctx, &tables.TableEntityType{Slug: "tribe", Name: "Tribe", Attachment: tables.EntityAttachmentEntities, ParsedMemberTypes: []string{"squad", "crew"}, DisplayOrder: 12}))
	s := loadedGovernance(t, store.DB())
	_, held := s.Views.EntityGraph().Type("squad")
	require.True(t, held, "fixture check")

	require.NoError(t, store.UpsertEntityType(ctx, &tables.TableEntityType{Slug: "tribe", Name: "Tribe", Attachment: tables.EntityAttachmentEntities, ParsedMemberTypes: []string{"crew"}, DisplayOrder: 12}))
	require.NoError(t, store.DeleteEntityType(ctx, "squad"))
	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindEntityType, ID: "squad", Remove: true}}))

	_, held = s.Collections.EntityTypes.Get("squad")
	require.False(t, held)
	tribe, held := s.Collections.EntityTypes.Get("tribe")
	require.True(t, held)
	require.Equal(t, []string{"crew"}, tribe.MemberTypes)
	_, held = s.Views.EntityGraph().Type("squad")
	require.False(t, held, "the graph follows")
}

// TestKeysAreFoundByCreatorAndOwner checks the key indexes by creator and by owning entity record,
// that a user-owned key is not listed by owner, and that a key edited to another creator moves
// between them.
func TestKeysAreFoundByCreatorAndOwner(t *testing.T) {
	ctx := context.Background()
	db := governanceDB(t).DB()
	ref := func(s string) *string { return &s }
	for _, k := range []*tables.TableVirtualKey{
		{ID: "vk-a", Name: "a", Value: *schemas.NewSecretVar("sk-a"), CreatedByUserID: ref("user-1"), OwnerType: ref("business_unit"), OwnerID: ref("bu-1")},
		{ID: "vk-b", Name: "b", Value: *schemas.NewSecretVar("sk-b"), CreatedByUserID: ref("user-1"), OwnerType: ref("user"), OwnerID: ref("user-1")},
		{ID: "vk-c", Name: "c", Value: *schemas.NewSecretVar("sk-c")},
	} {
		require.NoError(t, db.Omit(clause.Associations).Create(k).Error)
	}
	s := loadedGovernance(t, db)
	ids := func(index, key string) []string {
		var out []string
		for _, k := range s.Collections.VirtualKeys.List(index, key) {
			out = append(out, k.ID)
		}
		return out
	}
	require.Equal(t, []string{"vk-a", "vk-b"}, ids(registry.VirtualKeyByCreator, "user-1"))
	require.Equal(t, []string{"vk-a"}, ids(registry.VirtualKeyByOwner, registry.EntityKey("business_unit", "bu-1")))
	require.Equal(t, []string{"vk-1", "vk-2"}, ids(registry.VirtualKeyByOwner, registry.EntityKey(tables.EntityTypeTeam, "team-1")))
	require.Empty(t, ids(registry.VirtualKeyByOwner, registry.EntityKey("user", "user-1")), "a user-owned key is not listed by owner")
	require.Empty(t, ids(registry.VirtualKeyByCreator, ""), "a key with no creator is not listed")

	require.NoError(t, db.Model(&tables.TableVirtualKey{}).Where("id = ?", "vk-b").UpdateColumn("created_by_user_id", "user-2").Error)
	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindVirtualKey, ID: "vk-b"}}))
	require.Equal(t, []string{"vk-a"}, ids(registry.VirtualKeyByCreator, "user-1"))
	require.Equal(t, []string{"vk-b"}, ids(registry.VirtualKeyByCreator, "user-2"))
}

// TestUnreadableModelRouterFailsTheLoadAndKeepsItsRecordOnRefresh checks that a router stored in a
// form this version cannot read fails the boot load and a refresh of the whole kind, naming the
// router, and that a refresh of a router that became unreadable fails and keeps its record.
func TestUnreadableModelRouterFailsTheLoadAndKeepsItsRecordOnRefresh(t *testing.T) {
	ctx := context.Background()
	cs := governanceDB(t)
	config := configstore.ComplexityAnalyzerConfig{
		Keywords: configstore.ComplexityEditableKeywordConfig{
			SimpleKeywords: []string{"hello"}, MediumKeywords: []string{"api"}, ComplexKeywords: []string{"tradeoffs"},
		},
	}
	for _, id := range []string{"broken", "fine"} {
		require.NoError(t, cs.CreateModelRouter(ctx, &configstore.ModelRouter{ID: id, Name: id, ComplexityAnalyzerConfig: config}))
	}
	db := cs.DB()
	s := loadedGovernance(t, db)
	fine, ok := s.Collections.ModelRouters.Get("fine")
	require.True(t, ok)

	require.NoError(t, db.Model(&tables.TableModelRouter{}).Where("id = ?", "broken").Update("simple_phrases_json", `["unterminated`).Error)
	boot, err := New()
	require.NoError(t, err)
	t.Cleanup(boot.Close)
	err = boot.LoadAll(ctx, db)
	require.ErrorIs(t, err, configstore.ErrConfigUnreadable, "the boot load fails")
	require.ErrorContains(t, err, `"broken"`, "and names the router")

	err = s.RefreshKind(ctx, KindModelRouter)
	require.ErrorIs(t, err, configstore.ErrConfigUnreadable, "a refresh of the whole kind fails")
	kept, ok := s.Collections.ModelRouters.Get("fine")
	require.True(t, ok)
	require.Same(t, fine, kept, "and publishes nothing")

	require.NoError(t, db.Model(&tables.TableModelRouter{}).Where("id = ?", "fine").Update("simple_phrases_json", `["unterminated`).Error)
	err = s.Refresh(ctx, []Ref{{Kind: KindModelRouter, ID: "fine"}})
	require.ErrorIs(t, err, configstore.ErrConfigUnreadable)
	kept, ok = s.Collections.ModelRouters.Get("fine")
	require.True(t, ok)
	require.Same(t, fine, kept, "a refresh that cannot read the row keeps the record")
}

// TestModelRoutersAreFoundByTheRoutingRulesTheyWereMadeFrom checks that a router is found by each
// routing rule its meta names, in ID order when several routers name one rule, that a router not
// made from a rule is found by none, and that a removed router leaves the index.
func TestModelRoutersAreFoundByTheRoutingRulesTheyWereMadeFrom(t *testing.T) {
	ctx := context.Background()
	cs := governanceDB(t)
	for _, r := range []configstore.ModelRouter{
		{ID: "tier-simple", Name: "Simple tier", Mode: tables.ModelRouterModeConditional, Meta: &tables.ModelRouterMeta{RoutingRuleIDs: []string{"tier-simple", "tier-medium"}}},
		{ID: "promo", Name: "Promo", Mode: tables.ModelRouterModeConditional, Meta: &tables.ModelRouterMeta{RoutingRuleIDs: []string{"promo"}}},
		{ID: "promo-2", Name: "Promo (2)", Mode: tables.ModelRouterModeConditional, Meta: &tables.ModelRouterMeta{RoutingRuleIDs: []string{"promo"}}},
		{ID: "support", Name: "Support desk", Mode: tables.ModelRouterModeConditional},
	} {
		require.NoError(t, cs.CreateModelRouter(ctx, &r))
	}
	s := loadedGovernance(t, cs.DB())
	ids := func(rule string) []string {
		var out []string
		for _, r := range s.Collections.ModelRouters.List(registry.ModelRouterByRoutingRule, rule) {
			out = append(out, r.Router.ID)
		}
		return out
	}

	require.Equal(t, []string{"tier-simple"}, ids("tier-medium"), "a merged rule names the router it went into")
	require.Equal(t, []string{"promo", "promo-2"}, ids("promo"), "a split rule names every piece, in ID order")
	first, ok := s.Collections.ModelRouters.GetBy(registry.ModelRouterByRoutingRule, "promo")
	require.True(t, ok)
	require.Equal(t, "promo", first.Router.ID, "the lowest ID first")
	require.Empty(t, ids("support"), "a router not made from a rule is found by no rule")

	before := s.Views.RouterRankingGroups()
	owner, members := before.Resolve("tier-medium")
	require.Equal(t, "tier-simple", owner)
	require.Equal(t, []string{"tier-simple", "tier-medium"}, members)
	require.Len(t, before, 2, "standalone IDs and split pieces with an exact owner need no mapping")
	if !raceEnabled {
		require.Zero(t, testing.AllocsPerRun(100, func() { _, _ = s.Views.RouterRankingGroups().Resolve("tier-medium") }))
	}

	require.NoError(t, cs.DeleteModelRouter(ctx, "promo"))
	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindModelRouter, ID: "promo"}}))
	require.Equal(t, []string{"promo-2"}, ids("promo"), "a removed router leaves the index")

	owner, members = s.Views.RouterRankingGroups().Resolve("promo")
	require.Equal(t, "promo-2", owner, "deleting the exact owner transfers its rule to the remaining piece")
	require.ElementsMatch(t, []string{"promo", "promo-2"}, members)
	owner, members = before.Resolve("promo")
	require.Equal(t, "promo", owner, "a request holding the old snapshot keeps its owner")
	require.Nil(t, members)

	for _, id := range []string{"promo", "tier-medium"} {
		r := configstore.ModelRouter{ID: id, Name: id, Mode: tables.ModelRouterModeConditional}
		require.NoError(t, cs.CreateModelRouter(ctx, &r))
		require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindModelRouter, ID: id}}))
	}
	require.Empty(t, s.Views.RouterRankingGroups(), "exact IDs reclaim both rules and remove the last group")
	_, members = before.Resolve("tier-medium")
	require.Equal(t, []string{"tier-simple", "tier-medium"}, members)
}

// TestPromptVersionsAreFoundByNumberAndLatest checks that prompt versions load with their messages,
// are found by prompt and number and as their prompt's latest, follow a refresh of the whole kind,
// and go with their prompt.
func TestPromptVersionsAreFoundByNumberAndLatest(t *testing.T) {
	ctx := context.Background()
	db := governanceDB(t).DB()
	require.NoError(t, db.Create(&tables.TablePrompt{ID: "p1", Name: "Support"}).Error)
	for _, v := range []*tables.TablePromptVersion{
		{PromptID: "p1", VersionNumber: 1},
		{PromptID: "p1", VersionNumber: 2, IsLatest: true},
	} {
		require.NoError(t, db.Omit(clause.Associations).Create(v).Error)
	}
	s := loadedGovernance(t, db)
	prompt, ok := s.Collections.Prompts.Get("p1")
	require.True(t, ok)
	require.Equal(t, "Support", prompt.Name)
	v1, ok := s.Collections.PromptVersions.GetBy(registry.PromptVersionByNumber, registry.PromptVersionKey("p1", 1))
	require.True(t, ok)
	require.Equal(t, 1, v1.VersionNumber)
	latest, ok := s.Collections.PromptVersions.GetBy(registry.PromptVersionLatest, "p1")
	require.True(t, ok)
	require.Equal(t, 2, latest.VersionNumber)

	require.NoError(t, db.Model(&tables.TablePromptVersion{}).Where("prompt_id = ?", "p1").Update("is_latest", false).Error)
	require.NoError(t, db.Omit(clause.Associations).Create(&tables.TablePromptVersion{PromptID: "p1", VersionNumber: 3, IsLatest: true}).Error)
	require.NoError(t, s.RefreshKind(ctx, KindPromptVersion))
	latest, ok = s.Collections.PromptVersions.GetBy(registry.PromptVersionLatest, "p1")
	require.True(t, ok)
	require.Equal(t, 3, latest.VersionNumber)

	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindPrompt, ID: "p1", Remove: true}}))
	_, ok = s.Collections.PromptVersions.GetBy(registry.PromptVersionByNumber, registry.PromptVersionKey("p1", 1))
	require.False(t, ok, "a prompt's versions go with it")
}

// TestUnreadablePromptVersionFailsTheLoadAndKeepsRecordsOnRefresh checks that a version whose
// stored JSON does not decode fails the boot load and a refresh of the whole kind, naming the
// version, and that refreshing its prompt by ID fails and keeps the records.
func TestUnreadablePromptVersionFailsTheLoadAndKeepsRecordsOnRefresh(t *testing.T) {
	ctx := context.Background()
	db := governanceDB(t).DB()
	require.NoError(t, db.Create(&tables.TablePrompt{ID: "p1", Name: "Support"}).Error)
	for _, v := range []*tables.TablePromptVersion{
		{PromptID: "p1", VersionNumber: 1},
		{PromptID: "p1", VersionNumber: 2, IsLatest: true},
	} {
		require.NoError(t, db.Omit(clause.Associations).Create(v).Error)
	}
	s := loadedGovernance(t, db)
	fine, ok := s.Collections.PromptVersions.GetBy(registry.PromptVersionByNumber, registry.PromptVersionKey("p1", 1))
	require.True(t, ok)

	var broken tables.TablePromptVersion
	require.NoError(t, db.Session(&gorm.Session{SkipHooks: true}).Where("version_number = ?", 2).First(&broken).Error)
	require.NoError(t, db.Model(&tables.TablePromptVersion{}).Where("version_number = ?", 2).Update("model_params_json", `{"unterminated`).Error)
	boot, err := New()
	require.NoError(t, err)
	t.Cleanup(boot.Close)
	err = boot.LoadAll(ctx, db)
	require.ErrorIs(t, err, configstore.ErrConfigUnreadable, "the boot load fails")
	require.ErrorContains(t, err, fmt.Sprintf("prompt version %d", broken.ID), "and names the version")

	require.ErrorIs(t, s.RefreshKind(ctx, KindPromptVersion), configstore.ErrConfigUnreadable, "a refresh of the whole kind fails")
	err = s.Refresh(ctx, []Ref{{Kind: KindPrompt, ID: "p1"}})
	require.ErrorIs(t, err, configstore.ErrConfigUnreadable)
	kept, ok := s.Collections.PromptVersions.GetBy(registry.PromptVersionByNumber, registry.PromptVersionKey("p1", 1))
	require.True(t, ok)
	require.Same(t, fine, kept, "a refresh that cannot read the rows keeps the records")
}

// TestUnreadableWebhookEndpointFailsTheLoadAndKeepsItsRecordOnRefresh checks that an endpoint
// stored in a form this version cannot read fails the boot load and a refresh of the whole kind,
// naming the endpoint, and that a refresh of it by ID fails and keeps its record.
func TestUnreadableWebhookEndpointFailsTheLoadAndKeepsItsRecordOnRefresh(t *testing.T) {
	ctx := context.Background()
	db := governanceDB(t).DB()
	for _, id := range []string{"broken", "fine"} {
		require.NoError(t, db.Create(&tables.TableWebhookEndpoint{ID: id, Name: id, URL: "https://example.com/" + id, EventsJSON: `[]`}).Error)
	}
	s := loadedGovernance(t, db)
	fine, ok := s.Collections.WebhookEndpoints.Get("fine")
	require.True(t, ok)

	require.NoError(t, db.Model(&tables.TableWebhookEndpoint{}).Where("id = ?", "broken").Update("events_json", `["unterminated`).Error)
	boot, err := New()
	require.NoError(t, err)
	t.Cleanup(boot.Close)
	err = boot.LoadAll(ctx, db)
	require.ErrorIs(t, err, configstore.ErrConfigUnreadable, "the boot load fails")
	require.ErrorContains(t, err, "webhook endpoint broken", "and names the endpoint")
	require.ErrorIs(t, s.RefreshKind(ctx, KindWebhookEndpoint), configstore.ErrConfigUnreadable, "a refresh of the whole kind fails")

	require.NoError(t, db.Model(&tables.TableWebhookEndpoint{}).Where("id = ?", "fine").Update("events_json", `["unterminated`).Error)
	require.ErrorIs(t, s.Refresh(ctx, []Ref{{Kind: KindWebhookEndpoint, ID: "fine"}}), configstore.ErrConfigUnreadable)
	kept, ok := s.Collections.WebhookEndpoints.Get("fine")
	require.True(t, ok)
	require.Same(t, fine, kept, "a refresh that cannot read the row keeps the record")
}
