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
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// governanceDB returns a SQLite config store holding a team with a limit with windows, two keys under it, and three
// limits of the first key: its own, one on a provider and one on a model. It also holds a project's model config with a
// budget and a rate limit.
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
	cost := func(amount float64) *float64 { return &amount }
	ref := func(s string) *string { return &s }
	create(
		&tables.TableRateLimit{ID: "rl-mc", RequestMaxLimit: limit(3), RequestResetDuration: &window},
		&tables.TableTeam{ID: "team-1", Name: "Platform"},
		&tables.TableVirtualKey{ID: "vk-1", Name: "one", Value: *schemas.NewSecretVar("sk-1"), TeamID: ref("team-1")},
		&tables.TableVirtualKey{ID: "vk-2", Name: "two", Value: *schemas.NewSecretVar("sk-2"), TeamID: ref("team-1")},
		&tables.TableModelConfig{ID: "mc-1", ModelName: "gpt-4o", Scope: tables.ModelConfigScopeProject, ScopeID: ref("p-1"), RateLimitID: ref("rl-mc")},
	)
	pc := &tables.TableVirtualKeyProviderConfig{VirtualKeyID: "vk-1", Provider: "openai", AllowedModels: schemas.WhiteList{"*"}}
	create(pc)
	create(
		&tables.TableLimit{ID: "l-team", Scope: tables.LimitScopeTeam, ScopeID: ref("team-1"), Model: "*"},
		&tables.TableLimitWindow{ID: "w-team", LimitID: "l-team", ResetPeriod: "1d", MaxCost: cost(10), MaxRequests: limit(1)},
		&tables.TableBudget{ID: "b-mc", MaxLimit: 40, ResetDuration: "1d", ModelConfigID: ref("mc-1")},
	)
	for _, l := range []struct {
		id, model string
		provider  *string
		cap       float64
	}{{"key", "*", nil, 20}, {"provider", "*", ref("openai"), 30}, {"model", "gpt-4o", nil, 40}} {
		create(&tables.TableLimit{ID: "l-" + l.id, Scope: tables.ModelConfigScopeVirtualKey, ScopeID: ref("vk-1"), Provider: l.provider, Model: l.model},
			&tables.TableLimitWindow{ID: "w-" + l.id, LimitID: "l-" + l.id, ResetPeriod: "1d", MaxCost: cost(l.cap)})
	}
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

// keyLimits is the cost cap of each window of the limits memory holds of a key, by window ID.
func keyLimits(s *Store, keyID string) map[string]float64 {
	out := map[string]float64{}
	for _, l := range s.Collections.Limits.List(registry.LimitByScope, registry.LimitScopeKey(tables.ModelConfigScopeVirtualKey, keyID)) {
		for _, w := range l.Windows {
			out[w.ID] = *w.MaxCost
		}
	}
	return out
}

// TestRefreshOfKeyRereadsItsLimits checks that refreshing only a key re-reads its limits, those on a provider or a model
// included: a changed cap takes its new value, a limit added to the key, which no ref named, is found, and one whose row
// is gone is dropped.
func TestRefreshOfKeyRereadsItsLimits(t *testing.T) {
	ctx := context.Background()
	db := governanceDB(t).DB()
	s := loadedGovernance(t, db)
	require.Equal(t, map[string]float64{"w-key": 20, "w-provider": 30, "w-model": 40}, keyLimits(s, "vk-1"))

	for id, cost := range map[string]float64{"w-key": 500, "w-provider": 600} {
		require.NoError(t, db.Model(&tables.TableLimitWindow{}).Where("id = ?", id).UpdateColumn("max_cost", cost).Error)
	}
	keyID, cost := "vk-1", 70.0
	require.NoError(t, db.Create(&tables.TableLimit{ID: "l-new", Scope: tables.ModelConfigScopeVirtualKey, ScopeID: &keyID, Model: "o3"}).Error)
	require.NoError(t, db.Omit(clause.Associations).Create(&tables.TableLimitWindow{ID: "w-new", LimitID: "l-new", ResetPeriod: "1w", MaxCost: &cost}).Error)

	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindVirtualKey, ID: "vk-1"}}))
	require.Equal(t, map[string]float64{"w-key": 500, "w-provider": 600, "w-model": 40, "w-new": 70}, keyLimits(s, "vk-1"))

	require.NoError(t, db.Delete(&tables.TableLimit{}, "id = ?", "l-new").Error)
	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindVirtualKey, ID: "vk-1"}}))
	require.Equal(t, map[string]float64{"w-key": 500, "w-provider": 600, "w-model": 40}, keyLimits(s, "vk-1"))
}

// TestRemoveOfKeyDropsWhatItHolds checks that a Remove ref of a key drops its limits, those on a provider or a model
// included, while the team's records, the project's and the other key stay.
func TestRemoveOfKeyDropsWhatItHolds(t *testing.T) {
	ctx := context.Background()
	s := loadedGovernance(t, governanceDB(t).DB())
	cols := s.Collections
	require.Len(t, keyLimits(s, "vk-1"), 3, "fixture check")

	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindVirtualKey, ID: "vk-1", Remove: true}}))

	_, ok := cols.VirtualKeys.Get("vk-1")
	require.False(t, ok)
	require.Empty(t, keyLimits(s, "vk-1"))
	_, ok = cols.VirtualKeys.Get("vk-2")
	require.True(t, ok)
	_, ok = cols.Budgets.Get("b-mc")
	require.True(t, ok)
	_, ok = cols.Limits.Get("l-team")
	require.True(t, ok)
}

// TestRefreshOfAnOwnerRereadsItsLimit checks that refreshing only a team, or a customer, re-reads the limit it owns: a changed cap takes its
// new value, a limit made since, which no ref named, is found, and one whose row is gone is dropped.
func TestRefreshOfAnOwnerRereadsItsLimit(t *testing.T) {
	for kind, scope := range map[Kind]string{KindTeam: tables.LimitScopeTeam, KindCustomer: tables.LimitScopeCustomer} {
		t.Run(scope, func(t *testing.T) {
			ctx, db, owner := context.Background(), governanceDB(t).DB(), "owner-1"
			require.NoError(t, db.Create(&tables.TableTeam{ID: owner, Name: owner}).Error)
			require.NoError(t, db.Create(&tables.TableCustomer{ID: owner, Name: owner}).Error)
			limit := func(id string, cost float64) {
				require.NoError(t, db.Create(&tables.TableLimit{ID: "l-" + id, Scope: scope, ScopeID: &owner, Model: "*"}).Error)
				require.NoError(t, db.Create(&tables.TableLimitWindow{ID: "w-" + id, LimitID: "l-" + id, ResetPeriod: "1w", MaxCost: &cost}).Error)
			}
			limit("old", 10)
			s := loadedGovernance(t, db)
			held := func() []*registry.Limit {
				return s.Collections.Limits.List(registry.LimitByScope, registry.LimitScopeKey(scope, owner))
			}
			refresh := func() { t.Helper(); require.NoError(t, s.Refresh(ctx, []Ref{{Kind: kind, ID: owner}})) }
			require.Len(t, held(), 1)

			require.NoError(t, db.Model(&tables.TableLimitWindow{}).Where("id = ?", "w-old").UpdateColumn("max_cost", 25).Error)
			refresh()
			require.Equal(t, 25.0, *held()[0].Windows[0].MaxCost)
			require.NoError(t, db.Where("limit_id = ?", "l-old").Delete(&tables.TableLimitWindow{}).Error)
			require.NoError(t, db.Delete(&tables.TableLimit{ID: "l-old"}).Error)
			refresh()
			require.Empty(t, held())
			limit("new", 5)
			refresh()
			require.Equal(t, "l-new", held()[0].ID)
		})
	}
}

// TestDeleteOfTeamRereadsItsKeys checks that deleting a team and refreshing a Remove ref of it
// re-reads its keys with their team cleared, keeps what the keys hold, and drops the team's own
// limit.
func TestDeleteOfTeamRereadsItsKeys(t *testing.T) {
	ctx := context.Background()
	store := governanceDB(t)
	s := loadedGovernance(t, store.DB())
	cols := s.Collections
	k, _ := cols.VirtualKeys.Get("vk-1")
	require.Equal(t, "team-1", k.TeamID, "fixture check")

	require.NoError(t, store.DeleteTeam(ctx, "team-1"))
	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindTeam, ID: "team-1", Remove: true}}))

	_, ok := cols.Teams.Get("team-1")
	require.False(t, ok)
	for _, id := range []string{"vk-1", "vk-2"} {
		k, ok := cols.VirtualKeys.Get(id)
		require.True(t, ok, "%s stays", id)
		require.Empty(t, k.TeamID, "%s is re-read with its team cleared", id)
	}
	require.Empty(t, cols.VirtualKeys.List(ParentIndex(KindTeam), "team-1"), "no key is indexed under the team")
	_, ok = cols.Limits.Get("l-team")
	require.False(t, ok, "the team's limit goes with it")
	require.Len(t, keyLimits(s, "vk-1"), 3, "the keys' own limits stay")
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
	rolling := "config-build-rolling"
	require.NoError(t, db.Create(&tables.TableModelConfig{ID: rolling, ModelName: "gpt-4o", Scope: tables.ModelConfigScopeProject, ScopeID: &rolling}).Error)
	require.NoError(t, db.Create(&tables.TableBudget{ID: "b-build-owned", MaxLimit: 1, ResetDuration: "1d"}).Error)
	require.NoError(t, db.Create(&tables.TableBudget{ID: "b-build-plain", MaxLimit: 1, ResetDuration: "1d"}).Error)
	require.NoError(t, db.Create(&tables.TableBudget{ID: "b-build-config", MaxLimit: 1, ResetDuration: "1d", ModelConfigID: &rolling}).Error)
	require.NoError(t, db.Create(&tables.TableRateLimit{ID: "rl-build-owned", RequestMaxLimit: &requests, RequestResetDuration: &window}).Error)
	owner("o-1", "b-build-owned", "", false)
	owner("o-2", "b-build-owned", "rl-build-owned", true)
	owner("o-3", "b-build-config", "", true)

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
	require.False(t, budgetAligned("b-build-config"), "a model config's budget takes its config's flag, not a build owner's")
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

// TestCustomersAreFoundByName checks the customer name index: a customer is found by its name,
// and a rename moves it to the new name.
func TestCustomersAreFoundByName(t *testing.T) {
	ctx := context.Background()
	db := governanceDB(t).DB()
	require.NoError(t, db.Omit(clause.Associations).Create(&tables.TableCustomer{ID: "cust-1", Name: "Acme"}).Error)
	s := loadedGovernance(t, db)
	cols := s.Collections
	c, ok := cols.Customers.GetBy(registry.CustomerByName, "Acme")
	require.True(t, ok)
	require.Equal(t, "cust-1", c.ID)

	require.NoError(t, db.Model(&tables.TableCustomer{}).Where("id = ?", "cust-1").UpdateColumn("name", "Acme Corp").Error)
	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindCustomer, ID: "cust-1"}}))
	_, ok = cols.Customers.GetBy(registry.CustomerByName, "Acme")
	require.False(t, ok, "the old name finds nothing")
	c, ok = cols.Customers.GetBy(registry.CustomerByName, "Acme Corp")
	require.True(t, ok)
	require.Equal(t, "cust-1", c.ID)
}

// TestKeysAreFoundByCreatorAndBusinessUnit checks the key indexes by creator and by owning business
// unit, and that a key edited to another creator moves between them.
func TestKeysAreFoundByCreatorAndBusinessUnit(t *testing.T) {
	ctx := context.Background()
	db := governanceDB(t).DB()
	ref := func(s string) *string { return &s }
	for _, k := range []*tables.TableVirtualKey{
		{ID: "vk-a", Name: "a", Value: *schemas.NewSecretVar("sk-a"), CreatedByUserID: ref("user-1"), BusinessUnitID: ref("bu-1")},
		{ID: "vk-b", Name: "b", Value: *schemas.NewSecretVar("sk-b"), CreatedByUserID: ref("user-1")},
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
	require.Equal(t, []string{"vk-a"}, ids(registry.VirtualKeyByBusinessUnit, "bu-1"))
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
