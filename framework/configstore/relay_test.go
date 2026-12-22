package configstore

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/relay"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

func testRelay(name string) *schemas.RelayConfig {
	return &schemas.RelayConfig{
		Name:         name,
		Description:  "search API",
		BaseURL:      "https://search.example.com",
		Auth:         schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer},
		Credential:   &schemas.RelayCredential{Value: schemas.NewSecretVar("tvly-secret-value")},
		ExtraHeaders: map[string]schemas.SecretVar{"X-Tenant": *schemas.NewSecretVar("acme")},
		Usage:        &schemas.RelayUsageConfig{CostPerRequest: schemas.Ptr(0.001)},
		Routes:       []schemas.RelayRouteConfig{{Method: "POST", Path: "/search", Usage: &schemas.RelayUsageConfig{CostPerUnit: schemas.Ptr(0.008), UnitsPath: "usage.credits"}}},
	}
}

func TestRelayPersistence(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)

	created := testRelay("tavily")
	require.NoError(t, store.CreateRelay(ctx, created, "hash-1"))
	err := store.CreateRelay(ctx, testRelay("tavily"), "")
	require.ErrorIs(t, err, ErrRelayExists)

	got, err := store.GetRelay(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, "tvly-secret-value", got.Credential.Value.GetValue(), "the credential round-trips")
	tenant := got.ExtraHeaders["X-Tenant"]
	assert.Equal(t, "acme", tenant.GetValue())
	require.Len(t, got.Routes, 1)
	assert.InDelta(t, 0.008, *got.Routes[0].Usage.CostPerUnit, 1e-12, "per-route overrides round-trip")

	var raw tables.TableRelay
	require.NoError(t, store.DB().Session(&gorm.Session{SkipHooks: true}).First(&raw, "name = ?", "tavily").Error)
	assert.Equal(t, tables.EncryptionStatusEncrypted, raw.EncryptionStatus)
	require.NotNil(t, raw.CredentialValue)
	assert.NotEqual(t, "tvly-secret-value", raw.CredentialValue.Val, "the credential is encrypted at rest")
	assert.False(t, strings.Contains(raw.ExtraHeadersJSON, "acme"), "extra header values are encrypted at rest")
	assert.False(t, strings.Contains(raw.ConfigJSON, "tvly-secret-value"), "and never land in the plain config column")

	// An API update keeps the stored config hash; a file sync replaces it.
	got.Description = "edited"
	require.NoError(t, store.UpdateRelay(ctx, got, ""))
	hashes, err := store.GetRelayConfigHashes(ctx)
	require.NoError(t, err)
	assert.Equal(t, RelayConfigHash{ID: created.ID, Hash: "hash-1"}, hashes["tavily"])
	require.NoError(t, store.UpdateRelay(ctx, got, "hash-2"))
	hashes, err = store.GetRelayConfigHashes(ctx)
	require.NoError(t, err)
	assert.Equal(t, "hash-2", hashes["tavily"].Hash)

	reloaded, err := store.GetRelay(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, "edited", reloaded.Description)
	assert.Equal(t, "tvly-secret-value", reloaded.Credential.Value.GetValue(), "an update re-encrypts and still decrypts")

	missing := testRelay("missing")
	require.ErrorIs(t, store.UpdateRelay(ctx, missing, ""), ErrNotFound)

	list, err := store.ListRelays(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
}

// An env- or vault-backed header is stored as its reference, never as the value it resolves to, so
// a database copy holds no secret even for headers encryption skips.
func TestRelayHeaderReferencesStayReferences(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	t.Setenv("PTE_RELAY_HEADER_SECRET", "hunter2-from-env")
	cfg := testRelay("docs")
	cfg.ExtraHeaders["X-Env-Key"] = *schemas.NewSecretVar("env.PTE_RELAY_HEADER_SECRET")
	require.NoError(t, store.CreateRelay(ctx, cfg, ""))

	var raw tables.TableRelay
	require.NoError(t, store.DB().Session(&gorm.Session{SkipHooks: true}).First(&raw, "name = ?", "docs").Error)
	assert.False(t, strings.Contains(raw.ExtraHeadersJSON, "hunter2-from-env"), "the resolved value never reaches the column")
	assert.True(t, strings.Contains(raw.ExtraHeadersJSON, "env.PTE_RELAY_HEADER_SECRET"), "the reference is what is stored")

	got, err := store.GetRelay(ctx, cfg.ID)
	require.NoError(t, err)
	envHeader := got.ExtraHeaders["X-Env-Key"]
	assert.True(t, envHeader.IsFromSecret(), "the header loads back as a reference")
	assert.Equal(t, "hunter2-from-env", envHeader.GetValue(), "and resolves from the environment on load")
	tenant := got.ExtraHeaders["X-Tenant"]
	assert.Equal(t, "acme", tenant.GetValue(), "a literal header still round-trips through encryption")
}

// Deleting a key removes its relay grant rows, as it removes its agent grants, so no grant can
// outlive the key that held it.
func TestDeleteVirtualKeyRemovesRelayGrants(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	tavily := testRelay("tavily")
	require.NoError(t, store.CreateRelay(ctx, tavily, ""))
	require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{ID: "vk-granted", Name: "granted", Value: *schemas.NewSecretVar("v-granted"), IsActive: schemas.Ptr(true), RelayConfigs: []tables.TableVirtualKeyRelayGrant{{VirtualKeyID: "vk-granted", RelayID: tavily.ID}}}))
	grantingKeys := func() []string {
		var ids []string
		require.NoError(t, store.DB().Model(&tables.TableVirtualKeyRelayGrant{}).Where("relay_id = ?", tavily.ID).Pluck("virtual_key_id", &ids).Error)
		return ids
	}
	assert.Equal(t, []string{"vk-granted"}, grantingKeys())

	require.NoError(t, store.DeleteVirtualKey(ctx, "vk-granted"))
	assert.Empty(t, grantingKeys(), "the deleted key's grant rows are gone")
}

// TestRelayRoutesKeepIDsAcrossUpdates checks a full-replace save keeps each surviving route's ID
// and created_at, drops removed routes, and stores new routes after the kept ones.
func TestRelayRoutesKeepIDsAcrossUpdates(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	cfg := testRelay("tavily")
	cfg.Routes = append(cfg.Routes, schemas.RelayRouteConfig{Method: "POST", Path: "/extract"}, schemas.RelayRouteConfig{Method: "GET", Path: "/usage"})
	require.NoError(t, store.CreateRelay(ctx, cfg, ""))
	created, err := store.GetRelay(ctx, cfg.ID)
	require.NoError(t, err)
	require.Len(t, created.Routes, 3)
	ids := map[string]string{}
	for _, route := range created.Routes {
		require.NotEmpty(t, route.ID)
		ids[route.Path] = route.ID
	}
	assert.Equal(t, []string{"/search", "/extract", "/usage"}, routePaths(created.Routes), "routes come back in the order sent")

	// Resent without IDs and reordered: /usage dropped, /extract edited by ID, /crawl added first.
	edit := testRelay("tavily")
	edit.ID = created.ID
	edit.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/crawl"},
		{ID: ids["/extract"], Method: "POST", Path: "/extract", Billable: schemas.Ptr(false)},
		{Method: "POST", Path: "/search", Usage: edit.Routes[0].Usage},
	}
	require.NoError(t, store.UpdateRelay(ctx, edit, ""))
	got, err := store.GetRelay(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"/search", "/extract", "/crawl"}, routePaths(got.Routes), "kept routes keep their order; the new one goes last")
	assert.Equal(t, ids["/search"], got.Routes[0].ID)
	assert.Equal(t, ids["/extract"], got.Routes[1].ID)
	require.NotNil(t, got.Routes[1].Billable)
	assert.False(t, *got.Routes[1].Billable, "the edit is saved")
	assert.NotContains(t, []string{ids["/search"], ids["/extract"], ids["/usage"]}, got.Routes[2].ID)
	assert.Equal(t, got.Routes[2].ID, edit.Routes[0].ID, "assigned IDs are written back to the caller's config")

	var count int64
	require.NoError(t, store.DB().Model(&tables.TableRelayRoute{}).Where("relay_id = ?", created.ID).Count(&count).Error)
	assert.EqualValues(t, 3, count, "the removed route's row is gone")

	require.NoError(t, store.DeleteRelay(ctx, created.ID))
	require.NoError(t, store.DB().Model(&tables.TableRelayRoute{}).Count(&count).Error)
	assert.Zero(t, count, "deleting the relay deletes its routes")
}

// TestMigrationAddRelayRoutesTable checks the migration copies routes into rows in their saved
// order, leaves config_json's copy for older nodes until the next save, and is safe to re-run; the
// rows then reach the relay once relays_keyed_by_id keys them by its ID.
func TestMigrationAddRelayRoutesTable(t *testing.T) {
	ctx := context.Background()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&preIDRelay{}))

	legacy := []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/v1/*", Headers: map[string]string{"X-Mode": "a*"}},
		{Method: "POST", Path: "/v1/*", Headers: map[string]string{"X-Tier": "b*"}},
		{Method: "POST", Path: "/v1/search", Billable: schemas.Ptr(false)},
		{Method: "POST", Path: "/v1/search", Billable: schemas.Ptr(false)}, // a config.json duplicate
	}
	configJSON, err := json.Marshal(map[string]any{"base_url": "https://api.example.com", "routes": legacy, "skip_route_check": true})
	require.NoError(t, err)
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, db.Create(&preIDRelay{Name: "legacy", ConfigJSON: string(configJSON), CreatedAt: created, UpdatedAt: created}).Error)

	require.NoError(t, migrationAddRelayRoutesTable(ctx, db, testMigrationLogger))

	var kept string
	require.NoError(t, db.Table("config_relays").Where("name = ?", "legacy").Pluck("config_json", &kept).Error)
	assert.JSONEq(t, string(configJSON), kept, "config_json is untouched, so older nodes still read its routes")
	require.NoError(t, migrationAddRelayRoutesTable(ctx, db, testMigrationLogger))
	var rows int64
	require.NoError(t, db.Model(&tables.TableRelayRoute{}).Count(&rows).Error)
	assert.EqualValues(t, 4, rows, "a re-run adds no rows")

	require.NoError(t, migrationRelaysKeyedByID(ctx, db, testMigrationLogger))
	store := &RDBConfigStore{}
	store.db.Store(db)
	ids, err := store.GetRelayIDsByName(ctx, []string{"legacy"})
	require.NoError(t, err)
	got, err := store.GetRelay(ctx, ids["legacy"])
	require.NoError(t, err)
	require.Len(t, got.Routes, 4, "duplicates each get their own row")
	seen := map[string]bool{}
	for i, route := range got.Routes {
		require.NotEmpty(t, route.ID)
		assert.False(t, seen[route.ID])
		seen[route.ID] = true
		route.ID = ""
		assert.Equal(t, legacy[i], route, "route %d keeps its saved position and settings", i)
	}
	assert.Equal(t, relay.RouteMatchOrder(legacy), relay.RouteMatchOrder(got.Routes), "match order, ties included, is unchanged")

	require.NoError(t, store.UpdateRelay(ctx, got, ""))
	var saved string
	require.NoError(t, db.Table("config_relays").Where("name = ?", "legacy").Pluck("config_json", &saved).Error)
	assert.NotContains(t, saved, "routes", "the next save drops the legacy copy")
	assert.Contains(t, saved, "skip_route_check", "other settings are untouched")
	again, err := store.GetRelay(ctx, got.ID)
	require.NoError(t, err)
	assert.Equal(t, got.Routes, again.Routes, "the save keeps every route and ID")
}

// routePaths lists route paths in order.
func routePaths(routes []schemas.RelayRouteConfig) []string {
	out := make([]string, len(routes))
	for i, route := range routes {
		out[i] = route.Path
	}
	return out
}

// TestRelayGrantRoutes checks route-level virtual-key grants at the store: ["*"] is every route, an
// empty list allows none, a list must name routes of its relay, and a relay edit that removes routes
// prunes them from grants, deleting a grant left naming none.
func TestRelayGrantRoutes(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	cfg := testRelay("tavily")
	cfg.Routes = append(cfg.Routes, schemas.RelayRouteConfig{Method: "POST", Path: "/extract"}, schemas.RelayRouteConfig{Method: "GET", Path: "/usage"})
	require.NoError(t, store.CreateRelay(ctx, cfg, ""))
	search, extract, usage := cfg.Routes[0].ID, cfg.Routes[1].ID, cfg.Routes[2].ID
	for _, id := range []string{"vk-all", "vk-two", "vk-one", "vk-none"} {
		require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar("v-" + id), IsActive: schemas.Ptr(true)}))
	}
	grant := func(vk string, routes schemas.WhiteList) error {
		return store.ReplaceVirtualKeyRelayGrants(ctx, vk, []tables.TableVirtualKeyRelayGrant{{RelayID: cfg.ID, Routes: routes}})
	}
	require.NoError(t, grant("vk-all", schemas.WhiteList{"*"}))
	require.NoError(t, grant("vk-two", schemas.WhiteList{search, extract}))
	require.NoError(t, grant("vk-one", schemas.WhiteList{usage}))
	require.NoError(t, grant("vk-none", schemas.WhiteList{}), "an empty list is a grant that allows no route")

	assert.ErrorIs(t, grant("vk-one", schemas.WhiteList{"99999999-9999-4999-8999-999999999999"}), ErrInvalidRelayGrant, "a route the relay does not have")
	assert.ErrorIs(t, grant("vk-one", schemas.WhiteList{"*", search}), ErrInvalidRelayGrant, "the wildcard stands alone")
	assert.ErrorIs(t, grant("vk-one", schemas.WhiteList{"/search"}), ErrInvalidRelayGrant, "routes are named by ID")

	routesOf := func(vk string) schemas.WhiteList {
		var rows []tables.TableVirtualKeyRelayGrant
		require.NoError(t, store.DB().Where("virtual_key_id = ?", vk).Find(&rows).Error)
		if len(rows) == 0 {
			return nil
		}
		return rows[0].Routes
	}
	assert.Equal(t, schemas.WhiteList{"*"}, routesOf("vk-all"), "an all-routes grant is stored as such")
	assert.Equal(t, schemas.WhiteList{usage}, routesOf("vk-one"), "a refused replacement leaves the grant as it was")
	assert.Equal(t, schemas.WhiteList{}, routesOf("vk-none"), "an empty list is stored as empty")

	// Drop /extract and /usage.
	edit := testRelay("tavily")
	edit.ID = cfg.ID
	edit.Routes = []schemas.RelayRouteConfig{{ID: search, Method: "POST", Path: "/search"}}
	require.NoError(t, store.UpdateRelay(ctx, edit, ""))
	assert.Equal(t, schemas.WhiteList{"*"}, routesOf("vk-all"), "an all-routes grant is untouched")
	assert.Equal(t, schemas.WhiteList{search}, routesOf("vk-two"), "a removed route leaves the grant")
	assert.Nil(t, routesOf("vk-one"), "a grant left naming no route is deleted")
}

// TestRelayEditPrunesGrantsOnlyWhenARouteIsRemoved checks an edit that keeps every route never
// reads or locks grant rows, so ordinary relay saves cost grants nothing.
func TestRelayEditPrunesGrantsOnlyWhenARouteIsRemoved(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	cfg := testRelay("tavily")
	cfg.Routes = append(cfg.Routes, schemas.RelayRouteConfig{Method: "POST", Path: "/extract"})
	require.NoError(t, store.CreateRelay(ctx, cfg, ""))
	search, extract := cfg.Routes[0].ID, cfg.Routes[1].ID
	require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{ID: "vk", Name: "vk", Value: *schemas.NewSecretVar("v-vk"), IsActive: schemas.Ptr(true)}))
	require.NoError(t, store.ReplaceVirtualKeyRelayGrants(ctx, "vk", []tables.TableVirtualKeyRelayGrant{{RelayID: cfg.ID, Routes: schemas.WhiteList{extract}}}))

	grantReads := 0
	countGrantReads := func(tx *gorm.DB) {
		if tx.Statement.Table == (tables.TableVirtualKeyRelayGrant{}).TableName() {
			grantReads++
		}
	}
	require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("bifrost:test_count_grant_queries", countGrantReads))
	require.NoError(t, store.DB().Callback().Row().After("gorm:row").Register("bifrost:test_count_grant_rows", countGrantReads))
	edit := testRelay("tavily")
	edit.ID = cfg.ID
	edit.Description = "edited"
	edit.Routes = []schemas.RelayRouteConfig{{ID: search, Method: "POST", Path: "/search"}, {ID: extract, Method: "POST", Path: "/extract/v2"}}
	require.NoError(t, store.UpdateRelay(ctx, edit, ""))
	assert.Zero(t, grantReads, "an edit that keeps every route leaves grants alone")

	edit.Routes = edit.Routes[:1]
	require.NoError(t, store.UpdateRelay(ctx, edit, ""))
	assert.NotZero(t, grantReads, "removing a route prunes")
	var rows []tables.TableVirtualKeyRelayGrant
	require.NoError(t, store.DB().Where("virtual_key_id = ?", "vk").Find(&rows).Error)
	assert.Empty(t, rows, "the grant on the removed route is pruned")
}

// TestRelayCreateThatLosesANameRaceAnswersTheNameIsTaken checks a create whose name another create
// takes after this one checked it is free: the insert the database refuses is the taken name error,
// as it is when the check finds the name, not a bare driver error.
func TestRelayCreateThatLosesANameRaceAnswersTheNameIsTaken(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	rival, err := tables.NewTableRelay(testRelay("tavily"))
	require.NoError(t, err)

	// Stands in for another create of the same name committing right after this one counted it.
	raced := false
	require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("bifrost:test_take_name_after_count", func(tx *gorm.DB) {
		if _, counted := tx.Statement.Dest.(*int64); counted && !raced && tx.Statement.Table == rival.TableName() {
			raced = true
			require.NoError(t, tx.Session(&gorm.Session{NewDB: true}).Create(rival).Error)
		}
	}))
	err = store.CreateRelay(ctx, testRelay("tavily"), "")
	require.True(t, raced, "the rival create ran between the check and the insert")
	require.ErrorIs(t, err, ErrRelayExists)
}

// TestRelayGrantSaveKeepsAGrantPrunedMidSave checks a save still stores its grant when a relay edit
// prunes the row after the save read it, instead of updating nothing and reporting success.
func TestRelayGrantSaveKeepsAGrantPrunedMidSave(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	cfg := testRelay("tavily")
	cfg.Routes = append(cfg.Routes, schemas.RelayRouteConfig{Method: "POST", Path: "/extract"})
	require.NoError(t, store.CreateRelay(ctx, cfg, ""))
	search, extract := cfg.Routes[0].ID, cfg.Routes[1].ID
	require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{ID: "vk", Name: "vk", Value: *schemas.NewSecretVar("v-vk"), IsActive: schemas.Ptr(true)}))
	require.NoError(t, store.ReplaceVirtualKeyRelayGrants(ctx, "vk", []tables.TableVirtualKeyRelayGrant{{RelayID: cfg.ID, Routes: schemas.WhiteList{extract}}}))

	// Stands in for a relay edit that removes /extract and prunes the grant right after the save
	// reads which relays the key holds.
	pruned := false
	require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("bifrost:test_prune_after_held_read", func(tx *gorm.DB) {
		if _, held := tx.Statement.Dest.(*[]string); held && !pruned && tx.Statement.Table == (tables.TableVirtualKeyRelayGrant{}).TableName() {
			pruned = true
			require.NoError(t, tx.Session(&gorm.Session{NewDB: true}).Exec("DELETE FROM governance_virtual_key_relay_grants WHERE virtual_key_id = ?", "vk").Error)
		}
	}))
	require.NoError(t, store.ReplaceVirtualKeyRelayGrants(ctx, "vk", []tables.TableVirtualKeyRelayGrant{{RelayID: cfg.ID, Routes: schemas.WhiteList{search}}}))
	require.True(t, pruned, "the prune ran between the read and the write")

	var rows []tables.TableVirtualKeyRelayGrant
	require.NoError(t, store.DB().Where("virtual_key_id = ?", "vk").Find(&rows).Error)
	require.Len(t, rows, 1, "the saved grant is stored")
	assert.Equal(t, schemas.WhiteList{search}, rows[0].Routes)
}

// TestMigrationAddRelayGrantRoutesColumn checks grants made before routes existed become
// all-routes grants, so no key loses access.
func TestMigrationAddRelayGrantRoutesColumn(t *testing.T) {
	ctx := context.Background()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE governance_virtual_key_relay_grants (virtual_key_id varchar(255), relay_name varchar(64), created_at datetime, PRIMARY KEY (virtual_key_id, relay_name))").Error)
	require.NoError(t, db.Exec("INSERT INTO governance_virtual_key_relay_grants (virtual_key_id, relay_name, created_at) VALUES ('vk-1', 'tavily', ?)", time.Now()).Error)

	require.NoError(t, migrationAddRelayGrantRoutesColumn(ctx, db, testMigrationLogger))

	var routes string
	require.NoError(t, db.Table("governance_virtual_key_relay_grants").Where("virtual_key_id = ?", "vk-1").Pluck("routes", &routes).Error)
	assert.JSONEq(t, `["*"]`, routes)
}

// TestARenamedRelayKeepsItsRoutesAndGrants checks a rename changes only the relay's name: its ID,
// routes and the grants that name it stay, the old name no longer finds it and is free for another
// relay, and a name another relay has is refused.
func TestARenamedRelayKeepsItsRoutesAndGrants(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	tavily, exa := testRelay("tavily"), testRelay("exa")
	require.NoError(t, store.CreateRelay(ctx, tavily, ""))
	require.NoError(t, store.CreateRelay(ctx, exa, ""))
	search := tavily.Routes[0].ID
	require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{ID: "vk-1", Name: "app", Value: *schemas.NewSecretVar("v-1"), IsActive: schemas.Ptr(true)}))
	require.NoError(t, store.ReplaceVirtualKeyRelayGrants(ctx, "vk-1", []tables.TableVirtualKeyRelayGrant{{RelayID: tavily.ID, Routes: schemas.WhiteList{search}}}))

	renamed, err := store.GetRelay(ctx, tavily.ID)
	require.NoError(t, err)
	renamed.Name = "tavily-search"
	require.NoError(t, store.UpdateRelay(ctx, renamed, ""))

	got, err := store.GetRelay(ctx, tavily.ID)
	require.NoError(t, err)
	assert.Equal(t, "tavily-search", got.Name)
	require.Len(t, got.Routes, 1)
	assert.Equal(t, search, got.Routes[0].ID, "the route keeps its ID")
	var grants []tables.TableVirtualKeyRelayGrant
	require.NoError(t, store.DB().Where("virtual_key_id = ?", "vk-1").Find(&grants).Error)
	require.Len(t, grants, 1)
	assert.Equal(t, tavily.ID, grants[0].RelayID, "the grant still names the relay")
	assert.Equal(t, schemas.WhiteList{search}, grants[0].Routes)

	ids, err := store.GetRelayIDsByName(ctx, []string{"tavily", "tavily-search"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"tavily-search": tavily.ID}, ids, "only the new name finds the relay")
	again := testRelay("tavily")
	require.NoError(t, store.CreateRelay(ctx, again, ""), "the old name is free")
	assert.NotEqual(t, tavily.ID, again.ID)

	got.Name = "exa"
	require.ErrorIs(t, store.UpdateRelay(ctx, got, ""), ErrRelayExists, "a name another relay has is refused")
}

// TestARelayGrantNamesARelayByID checks a grant is stored under the ID it names, that an ID no
// relay has is refused, and that a grant with no ID is refused.
func TestARelayGrantNamesARelayByID(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	tavily := testRelay("tavily")
	require.NoError(t, store.CreateRelay(ctx, tavily, ""))
	require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{ID: "vk-1", Name: "app", Value: *schemas.NewSecretVar("v-1"), IsActive: schemas.Ptr(true)}))
	grant := func(g tables.TableVirtualKeyRelayGrant) error {
		return store.ReplaceVirtualKeyRelayGrants(ctx, "vk-1", []tables.TableVirtualKeyRelayGrant{g})
	}

	require.NoError(t, grant(tables.TableVirtualKeyRelayGrant{RelayID: tavily.ID, Routes: schemas.WhiteList{"*"}}))
	var stored []string
	require.NoError(t, store.DB().Model(&tables.TableVirtualKeyRelayGrant{}).Where("virtual_key_id = ?", "vk-1").Pluck("relay_id", &stored).Error)
	assert.Equal(t, []string{tavily.ID}, stored)
	assert.ErrorIs(t, grant(tables.TableVirtualKeyRelayGrant{RelayID: "99999999-9999-4999-8999-999999999999", Routes: schemas.WhiteList{"*"}}), ErrInvalidRelayGrant, "an ID no relay has")
	assert.ErrorIs(t, grant(tables.TableVirtualKeyRelayGrant{RelayName: "tavily", Routes: schemas.WhiteList{"*"}}), ErrInvalidRelayGrant, "a name is no ID")
}

// preIDRelay is a config_relays row as released before relays had an ID: the name is the primary
// key. The columns relays_keyed_by_id must carry over are enough of it.
type preIDRelay struct {
	Name             string    `gorm:"primaryKey;type:varchar(64)"`
	Description      string    `gorm:"type:text"`
	ConfigJSON       string    `gorm:"type:text;not null"`
	CredentialValue  *string   `gorm:"column:credential_value;type:text"`
	EncryptionStatus string    `gorm:"type:varchar(20);default:'plain_text'"`
	ConfigHash       string    `gorm:"type:varchar(255);null"`
	CreatedAt        time.Time `gorm:"index;not null"`
	UpdatedAt        time.Time `gorm:"index;not null"`
}

// TableName is the relays table.
func (preIDRelay) TableName() string { return "config_relays" }

// preIDRelayGrant is a governance_virtual_key_relay_grants row as released before relays had an ID,
// naming its relay by name, held to that relay and to its key.
type preIDRelayGrant struct {
	VirtualKeyID string            `gorm:"primaryKey;type:varchar(255);not null"`
	RelayName    string            `gorm:"primaryKey;type:varchar(64);not null;index"`
	Routes       schemas.WhiteList `gorm:"type:text;serializer:json"`
	CreatedAt    time.Time         `gorm:"not null"`

	Endpoint   *preIDRelay             `gorm:"foreignKey:RelayName;references:Name;constraint:OnDelete:CASCADE"`
	VirtualKey *tables.TableVirtualKey `gorm:"foreignKey:VirtualKeyID;references:ID;constraint:OnDelete:CASCADE"`
}

// TableName is the virtual key relay grants table.
func (preIDRelayGrant) TableName() string { return "governance_virtual_key_relay_grants" }

// relayTablesBeforeIDs migrates db as released before relays had IDs: config_relays keyed by name,
// and the routes, virtual key grants and relay jobs naming their relay by name.
func relayTablesBeforeIDs(t *testing.T, db *gorm.DB) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&tables.TableCustomer{}, &tables.TableTeam{}, &tables.TableBudget{}, &tables.TableRateLimit{},
		&tables.TableProvider{}, &tables.TableKey{}, &tables.TableMCPClient{}, &tables.TableVirtualKey{}, &tables.TableProviderJob{}))
	require.NoError(t, db.AutoMigrate(&preIDRelay{}, &preIDRelayGrant{}))
	require.NoError(t, migrationAddRelayRoutesTable(ctx, db, testMigrationLogger))
	require.NoError(t, migrationAddRelayGrantRoutesColumn(ctx, db, testMigrationLogger))
}

// relayMigrationBackends are the databases TestMigrationRelaysKeyedByID runs on: a SQLite file
// opened with foreign keys on, as the store opens it, and Postgres when one is reachable.
func relayMigrationBackends(t *testing.T) map[string]*gorm.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.db")
	db, err := gorm.Open(sqlite.Open(path+"?_foreign_keys=1"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	backends := map[string]*gorm.DB{"sqlite": db}
	if pg := trySetupPostgresSchemaStore(t, "relays_keyed_by_id_test"); pg != nil {
		backends["postgres"] = pg.DB()
	}
	return backends
}

// TestMigrationRelaysKeyedByID checks relays_keyed_by_id on relay tables as released, keyed by the
// relay's name: every relay gets its own ID, which becomes the primary key while the name stays
// unique; its settings, routes, virtual key grants and relay jobs move onto the ID, and the grants
// no longer hold the name; a job of a relay with no row is left as it is; the foreign keys hold the
// routes and grants to their relay and the grants to their key; and a second run changes nothing.
func TestMigrationRelaysKeyedByID(t *testing.T) {
	for name, db := range relayMigrationBackends(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			relayTablesBeforeIDs(t, db)
			now := time.Now().UTC()
			for _, relay := range []string{"tavily", "exa"} {
				require.NoError(t, db.Create(&preIDRelay{Name: relay, ConfigJSON: `{"base_url":"https://` + relay + `.example.com","auth":{"type":"bearer"}}`,
					CredentialValue: schemas.Ptr("key-" + relay), CreatedAt: now, UpdatedAt: now}).Error)
			}
			const search = "11111111-1111-4111-8111-111111111111"
			require.NoError(t, db.Create(&legacyRelayRouteRow{RelayName: "tavily", ID: search, Method: "POST", Path: "/search", CreatedAt: now, UpdatedAt: now}).Error)
			require.NoError(t, db.Omit(clause.Associations).Create(&tables.TableVirtualKey{ID: "vk-1", Name: "app", Value: *schemas.NewSecretVar("sk-bf-app"), IsActive: schemas.Ptr(true)}).Error)
			for _, g := range []preIDRelayGrant{
				{VirtualKeyID: "vk-1", RelayName: "tavily", Routes: schemas.WhiteList{search}},
				{VirtualKeyID: "vk-1", RelayName: "exa", Routes: schemas.WhiteList{"*"}},
			} {
				g.CreatedAt = now
				require.NoError(t, db.Omit(clause.Associations).Create(&g).Error)
			}
			for _, job := range []struct{ relay, scoped string }{{"tavily", "route-a:job-1"}, {"gone", "route-a:job-2"}} {
				require.NoError(t, db.Create(&tables.TableProviderJob{ID: tables.ProviderJobID(tables.ProviderJobKindRelay, job.relay, job.scoped), Kind: tables.ProviderJobKindRelay,
					Provider: job.relay, JobID: job.scoped, AccountingStatus: "pending"}).Error)
			}

			require.NoError(t, migrationRelaysKeyedByID(ctx, db, testMigrationLogger))
			var relays []tables.TableRelay
			require.NoError(t, db.Order("name").Find(&relays).Error)
			require.Len(t, relays, 2)
			ids := map[string]string{}
			for _, r := range relays {
				_, err := uuid.Parse(r.ID)
				require.NoError(t, err, "%s gets a UUID", r.Name)
				ids[r.Name] = r.ID
			}
			require.NotEqual(t, ids["tavily"], ids["exa"], "each relay gets its own ID")
			types, err := db.Migrator().ColumnTypes(&tables.TableRelay{})
			require.NoError(t, err)
			for _, ct := range types {
				pk, _ := ct.PrimaryKey()
				require.Equal(t, ct.Name() == "id", pk, "%s is the primary key only when it is the ID", ct.Name())
			}

			store := &RDBConfigStore{}
			store.db.Store(db)
			tavily, err := store.GetRelay(ctx, ids["tavily"])
			require.NoError(t, err)
			require.Equal(t, "tavily", tavily.Name)
			require.Equal(t, "key-tavily", tavily.Credential.Value.GetValue(), "the relay keeps its credential")
			require.Len(t, tavily.Routes, 1, "the route moves onto the relay's ID")
			require.Equal(t, search, tavily.Routes[0].ID, "and keeps its ID")

			var grants []tables.TableVirtualKeyRelayGrant
			require.NoError(t, db.Order("relay_id").Find(&grants).Error)
			require.Len(t, grants, 2)
			routes := map[string]schemas.WhiteList{}
			for _, g := range grants {
				routes[g.RelayID] = g.Routes
			}
			require.Equal(t, schemas.WhiteList{"*"}, routes[ids["exa"]], "exa's grant keeps every route")
			require.Equal(t, schemas.WhiteList{search}, routes[ids["tavily"]], "tavily's grant keeps its route")
			require.False(t, db.Migrator().HasColumn(&tables.TableVirtualKeyRelayGrant{}, "relay_name"), "grants no longer hold the relay's name")

			var jobs []tables.TableProviderJob
			require.NoError(t, db.Order("batch_id").Find(&jobs).Error)
			require.Len(t, jobs, 2)
			require.Equal(t, tables.ProviderJobID(tables.ProviderJobKindRelay, ids["tavily"], "route-a:job-1"), jobs[0].ID, "the job is recorded under the relay's ID")
			require.Equal(t, ids["tavily"], jobs[0].Provider)
			require.Equal(t, "gone", jobs[1].Provider, "a job of a relay with no row is left as it is")

			m := db.Migrator()
			require.True(t, m.HasConstraint(&tables.TableRelayRoute{}, "Relay"), "routes are held to their relay")
			require.True(t, m.HasConstraint(&tables.TableVirtualKeyRelayGrant{}, "Endpoint"), "grants are held to their relay")
			require.True(t, m.HasConstraint(&tables.TableVirtualKey{}, "RelayConfigs"), "grants are held to their key")
			require.True(t, m.HasIndex(&tables.TableRelay{}, "idx_config_relays_name"), "names stay unique")

			require.NoError(t, migrationRelaysKeyedByID(ctx, db, testMigrationLogger))
			var again []tables.TableRelay
			require.NoError(t, db.Order("name").Find(&again).Error)
			for i := range again {
				require.Equal(t, relays[i].ID, again[i].ID, "a second run keeps %s's ID", again[i].Name)
			}
		})
	}
}

// TestRelayAccessHashEntries checks access to whole relays hashes as relay names alone, the form
// relay_grants had before routes, and that any narrower access hashes each relay with its routes.
func TestRelayAccessHashEntries(t *testing.T) {
	const b, a = "bbbbbbbb-0000-4000-8000-000000000002", "aaaaaaaa-0000-4000-8000-000000000001"
	entries, whole := RelayAccessHashEntries([]tables.TableVirtualKeyRelayGrant{
		{RelayName: "tavily", Routes: schemas.WhiteList{"*"}}, {RelayName: "exa", Routes: schemas.WhiteList{"*"}},
	})
	assert.True(t, whole)
	assert.Equal(t, []string{"exa", "tavily"}, entries)
	entries, whole = RelayAccessHashEntries([]tables.TableVirtualKeyRelayGrant{
		{RelayName: "tavily"}, {RelayName: "exa", Routes: schemas.WhiteList{"*"}}, {RelayName: "textract", Routes: schemas.WhiteList{b, a}},
	})
	assert.False(t, whole)
	assert.Equal(t, []string{"exa=*", "tavily=", "textract=" + a + "|" + b}, entries)
}

// TestVirtualKeyRelayGrantsStayReadable checks the deprecated relay_grants still reads and writes as
// it did before routes: in a response it lists, by ID, the relays a key reaches on every route, and
// as input each relay it lists is granted on every route unless relay_configs is sent. A config.json
// grant names its relay by relay_name, which the sync resolves to the relay's ID.
func TestVirtualKeyRelayGrantsStayReadable(t *testing.T) {
	const search = "11111111-1111-4111-8111-111111111111"
	const tavilyID, exaID = "aaaaaaaa-0000-4000-8000-000000000001", "bbbbbbbb-0000-4000-8000-000000000002"
	vk := tables.TableVirtualKey{ID: "vk-1", Name: "prod", Value: *schemas.NewSecretVar("sk-bf-1"), RelayConfigs: []tables.TableVirtualKeyRelayGrant{
		{VirtualKeyID: "vk-1", RelayID: tavilyID, Routes: schemas.WhiteList{"*"}},
		{VirtualKeyID: "vk-1", RelayID: exaID, Routes: schemas.WhiteList{search}},
	}}
	raw, err := json.Marshal(vk)
	require.NoError(t, err)
	var body struct {
		RelayConfigs []map[string]any `json:"relay_configs"`
		RelayGrants  []map[string]any `json:"relay_grants"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	require.Len(t, body.RelayConfigs, 2)
	require.Len(t, body.RelayGrants, 1, "a relay reached on only some routes is not listed")
	assert.Equal(t, tavilyID, body.RelayGrants[0]["relay_id"])
	assert.NotContains(t, body.RelayGrants[0], "relay_name", "a response names relays by ID only")

	var legacy tables.TableVirtualKey
	require.NoError(t, json.Unmarshal([]byte(`{"relay_grants":[{"relay_name":"tavily"}]}`), &legacy))
	legacy.PromoteDeprecatedRelayGrants()
	assert.Equal(t, []tables.TableVirtualKeyRelayGrant{{RelayName: "tavily", Routes: schemas.WhiteList{"*"}}}, legacy.RelayConfigs, "config.json names the relay")
	assert.Nil(t, legacy.RelayGrants)

	var both tables.TableVirtualKey
	require.NoError(t, json.Unmarshal([]byte(`{"relay_configs":[{"relay_name":"exa","routes":["`+search+`"]}],"relay_grants":[{"relay_name":"tavily"}]}`), &both))
	both.PromoteDeprecatedRelayGrants()
	assert.Equal(t, []tables.TableVirtualKeyRelayGrant{{RelayName: "exa", Routes: schemas.WhiteList{search}}}, both.RelayConfigs, "relay_configs wins")
}
