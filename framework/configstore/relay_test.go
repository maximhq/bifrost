package configstore

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/relay"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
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

	require.NoError(t, store.CreateRelay(ctx, testRelay("tavily"), "hash-1"))
	err := store.CreateRelay(ctx, testRelay("tavily"), "")
	require.ErrorIs(t, err, ErrRelayExists)

	got, err := store.GetRelay(ctx, "tavily")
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
	assert.Equal(t, "hash-1", hashes["tavily"])
	require.NoError(t, store.UpdateRelay(ctx, got, "hash-2"))
	hashes, err = store.GetRelayConfigHashes(ctx)
	require.NoError(t, err)
	assert.Equal(t, "hash-2", hashes["tavily"])

	reloaded, err := store.GetRelay(ctx, "tavily")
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

	got, err := store.GetRelay(ctx, "docs")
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
	require.NoError(t, store.CreateRelay(ctx, testRelay("tavily"), ""))
	require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{ID: "vk-granted", Name: "granted", Value: *schemas.NewSecretVar("v-granted"), IsActive: schemas.Ptr(true), RelayConfigs: []tables.TableVirtualKeyRelayGrant{{VirtualKeyID: "vk-granted", RelayName: "tavily"}}}))
	ids, err := store.GetRelayGrantedVirtualKeyIDs(ctx, "tavily")
	require.NoError(t, err)
	assert.Equal(t, []string{"vk-granted"}, ids)

	require.NoError(t, store.DeleteVirtualKey(ctx, "vk-granted"))
	ids, err = store.GetRelayGrantedVirtualKeyIDs(ctx, "tavily")
	require.NoError(t, err)
	assert.Empty(t, ids, "the deleted key's grant rows are gone")
}

// TestRelayRoutesKeepIDsAcrossUpdates checks a full-replace save keeps each surviving route's ID
// and created_at, drops removed routes, and stores new routes after the kept ones.
func TestRelayRoutesKeepIDsAcrossUpdates(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	cfg := testRelay("tavily")
	cfg.Routes = append(cfg.Routes, schemas.RelayRouteConfig{Method: "POST", Path: "/extract"}, schemas.RelayRouteConfig{Method: "GET", Path: "/usage"})
	require.NoError(t, store.CreateRelay(ctx, cfg, ""))
	created, err := store.GetRelay(ctx, "tavily")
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
	edit.Routes = []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/crawl"},
		{ID: ids["/extract"], Method: "POST", Path: "/extract", Billable: schemas.Ptr(false)},
		{Method: "POST", Path: "/search", Usage: edit.Routes[0].Usage},
	}
	require.NoError(t, store.UpdateRelay(ctx, edit, ""))
	got, err := store.GetRelay(ctx, "tavily")
	require.NoError(t, err)
	assert.Equal(t, []string{"/search", "/extract", "/crawl"}, routePaths(got.Routes), "kept routes keep their order; the new one goes last")
	assert.Equal(t, ids["/search"], got.Routes[0].ID)
	assert.Equal(t, ids["/extract"], got.Routes[1].ID)
	require.NotNil(t, got.Routes[1].Billable)
	assert.False(t, *got.Routes[1].Billable, "the edit is saved")
	assert.NotContains(t, []string{ids["/search"], ids["/extract"], ids["/usage"]}, got.Routes[2].ID)
	assert.Equal(t, got.Routes[2].ID, edit.Routes[0].ID, "assigned IDs are written back to the caller's config")

	var count int64
	require.NoError(t, store.DB().Model(&tables.TableRelayRoute{}).Where("relay_name = ?", "tavily").Count(&count).Error)
	assert.EqualValues(t, 3, count, "the removed route's row is gone")

	require.NoError(t, store.DeleteRelay(ctx, "tavily"))
	require.NoError(t, store.DB().Model(&tables.TableRelayRoute{}).Count(&count).Error)
	assert.Zero(t, count, "deleting the relay deletes its routes")
}

// TestMigrationAddRelayRoutesTable checks the migration copies routes into rows in their saved
// order, leaves config_json's copy for older nodes until the next save, and is safe to re-run.
func TestMigrationAddRelayRoutesTable(t *testing.T) {
	ctx := context.Background()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, migrationAddRelaysTables(ctx, db, testMigrationLogger))

	legacy := []schemas.RelayRouteConfig{
		{Method: "POST", Path: "/v1/*", Headers: map[string]string{"X-Mode": "a*"}},
		{Method: "POST", Path: "/v1/*", Headers: map[string]string{"X-Tier": "b*"}},
		{Method: "POST", Path: "/v1/search", Billable: schemas.Ptr(false)},
		{Method: "POST", Path: "/v1/search", Billable: schemas.Ptr(false)}, // a config.json duplicate
	}
	configJSON, err := json.Marshal(map[string]any{"base_url": "https://api.example.com", "routes": legacy, "skip_route_check": true})
	require.NoError(t, err)
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, db.Exec("INSERT INTO config_relays (name, description, config_json, created_at, updated_at) VALUES (?, '', ?, ?, ?)", "legacy", string(configJSON), created, created).Error)

	require.NoError(t, migrationAddRelayRoutesTable(ctx, db, testMigrationLogger))

	var kept string
	require.NoError(t, db.Table("config_relays").Where("name = ?", "legacy").Pluck("config_json", &kept).Error)
	assert.JSONEq(t, string(configJSON), kept, "config_json is untouched, so older nodes still read its routes")
	require.NoError(t, migrationAddRelayRoutesTable(ctx, db, testMigrationLogger))
	var rows int64
	require.NoError(t, db.Model(&tables.TableRelayRoute{}).Count(&rows).Error)
	assert.EqualValues(t, 4, rows, "a re-run adds no rows")

	store := &RDBConfigStore{}
	store.db.Store(db)
	got, err := store.GetRelay(ctx, "legacy")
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
	again, err := store.GetRelay(ctx, "legacy")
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
		return store.ReplaceVirtualKeyRelayGrants(ctx, vk, []tables.TableVirtualKeyRelayGrant{{RelayName: "tavily", Routes: routes}})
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
	require.NoError(t, store.ReplaceVirtualKeyRelayGrants(ctx, "vk", []tables.TableVirtualKeyRelayGrant{{RelayName: "tavily", Routes: schemas.WhiteList{extract}}}))

	grantReads := 0
	countGrantReads := func(tx *gorm.DB) {
		if tx.Statement.Table == (tables.TableVirtualKeyRelayGrant{}).TableName() {
			grantReads++
		}
	}
	require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("bifrost:test_count_grant_queries", countGrantReads))
	require.NoError(t, store.DB().Callback().Row().After("gorm:row").Register("bifrost:test_count_grant_rows", countGrantReads))
	edit := testRelay("tavily")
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
	require.NoError(t, store.ReplaceVirtualKeyRelayGrants(ctx, "vk", []tables.TableVirtualKeyRelayGrant{{RelayName: "tavily", Routes: schemas.WhiteList{extract}}}))

	// Stands in for a relay edit that removes /extract and prunes the grant right after the save
	// reads which relays the key holds.
	pruned := false
	require.NoError(t, store.DB().Callback().Query().After("gorm:query").Register("bifrost:test_prune_after_held_read", func(tx *gorm.DB) {
		if _, held := tx.Statement.Dest.(*[]string); held && !pruned && tx.Statement.Table == (tables.TableVirtualKeyRelayGrant{}).TableName() {
			pruned = true
			require.NoError(t, tx.Session(&gorm.Session{NewDB: true}).Exec("DELETE FROM governance_virtual_key_relay_grants WHERE virtual_key_id = ?", "vk").Error)
		}
	}))
	require.NoError(t, store.ReplaceVirtualKeyRelayGrants(ctx, "vk", []tables.TableVirtualKeyRelayGrant{{RelayName: "tavily", Routes: schemas.WhiteList{search}}}))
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
// it did before routes: in a response it lists the relays a key reaches on every route, and as
// input each relay it names is granted on every route unless relay_configs is sent.
func TestVirtualKeyRelayGrantsStayReadable(t *testing.T) {
	const search = "11111111-1111-4111-8111-111111111111"
	vk := tables.TableVirtualKey{ID: "vk-1", Name: "prod", Value: *schemas.NewSecretVar("sk-bf-1"), RelayConfigs: []tables.TableVirtualKeyRelayGrant{
		{VirtualKeyID: "vk-1", RelayName: "tavily", Routes: schemas.WhiteList{"*"}},
		{VirtualKeyID: "vk-1", RelayName: "exa", Routes: schemas.WhiteList{search}},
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
	assert.Equal(t, "tavily", body.RelayGrants[0]["relay_name"])

	legacy := tables.TableVirtualKey{RelayGrants: []tables.TableVirtualKeyRelayGrant{{RelayName: "tavily"}}}
	legacy.PromoteDeprecatedRelayGrants()
	assert.Equal(t, []tables.TableVirtualKeyRelayGrant{{RelayName: "tavily", Routes: schemas.WhiteList{"*"}}}, legacy.RelayConfigs)
	assert.Nil(t, legacy.RelayGrants)

	both := tables.TableVirtualKey{
		RelayConfigs: []tables.TableVirtualKeyRelayGrant{{RelayName: "exa", Routes: schemas.WhiteList{search}}},
		RelayGrants:  []tables.TableVirtualKeyRelayGrant{{RelayName: "tavily"}},
	}
	both.PromoteDeprecatedRelayGrants()
	assert.Equal(t, []tables.TableVirtualKeyRelayGrant{{RelayName: "exa", Routes: schemas.WhiteList{search}}}, both.RelayConfigs, "relay_configs wins")
}

// Deleting a relay removes the per-user tokens, flows, header credentials and header flows held for
// it and the OAuth client it signed in with, in its own transaction; rows of an MCP client with the
// same ID and of another relay stay.
func TestDeleteRelayRemovesItsPerUserCredentials(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	db := store.DB()
	require.NoError(t, db.Create(&tables.TableOauthConfig{ID: "oc-crm", Status: "pending", RedirectURI: "http://localhost/api/oauth/callback"}).Error)
	require.NoError(t, store.CreateRelay(ctx, &schemas.RelayConfig{Name: "crm", BaseURL: "https://crm.example.com",
		Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserOAuth, OauthConfigID: "oc-crm"}}, ""))
	require.NoError(t, store.CreateRelay(ctx, &schemas.RelayConfig{Name: "other", BaseURL: "https://other.example.com",
		Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserHeaders, PerUserHeaderKeys: []string{"x-k"}}}, ""))
	used, err := store.RelayUsesOauthConfig(ctx, "oc-crm")
	require.NoError(t, err)
	assert.True(t, used)

	vk := "vk-1"
	seed := func(kind schemas.CredentialTargetKind, id, suffix string) {
		require.NoError(t, db.Create(&tables.TableMCPOauthToken{ID: "tok-" + suffix, TargetKind: kind, TargetID: id, AuthMode: "vk", VirtualKeyID: &vk,
			OauthConfigID: "oc-crm", Status: "active", AccessToken: "at", TokenType: "Bearer"}).Error)
		require.NoError(t, db.Create(&tables.TableMCPOauthFlow{ID: "flow-" + suffix, TargetKind: kind, TargetID: id, State: "state-" + suffix,
			OauthConfigID: "oc-crm", FlowMode: "vk", VirtualKeyID: &vk, Status: "pending", ExpiresAt: time.Now().Add(time.Hour)}).Error)
		require.NoError(t, db.Create(&tables.TableMCPPerUserHeaderCredential{ID: "cred-" + suffix, TargetKind: kind, TargetID: id, AuthMode: "vk",
			VirtualKeyID: &vk, HeadersJSON: `{"x-k":"v"}`, Status: "active"}).Error)
		require.NoError(t, db.Create(&tables.TableMCPPerUserHeaderFlow{ID: "hflow-" + suffix, TargetKind: kind, TargetID: id, FlowMode: "vk",
			VirtualKeyID: &vk, Status: "pending", ExpiresAt: time.Now().Add(time.Hour)}).Error)
	}
	seed(schemas.CredentialTargetRelay, "crm", "relay")
	seed(schemas.CredentialTargetMCPClient, "crm", "mcp")
	seed(schemas.CredentialTargetRelay, "other", "other")

	require.NoError(t, store.DeleteRelay(ctx, "crm"))

	ids := func(model any) []string {
		var out []string
		require.NoError(t, db.Model(model).Order("id").Pluck("id", &out).Error)
		return out
	}
	assert.Equal(t, []string{"tok-mcp", "tok-other"}, ids(&tables.TableMCPOauthToken{}))
	assert.Equal(t, []string{"flow-mcp", "flow-other"}, ids(&tables.TableMCPOauthFlow{}))
	assert.Equal(t, []string{"cred-mcp", "cred-other"}, ids(&tables.TableMCPPerUserHeaderCredential{}))
	assert.Equal(t, []string{"hflow-mcp", "hflow-other"}, ids(&tables.TableMCPPerUserHeaderFlow{}))
	assert.Empty(t, ids(&tables.TableOauthConfig{}), "the relay's OAuth client goes with it")
	used, err = store.RelayUsesOauthConfig(ctx, "oc-crm")
	require.NoError(t, err)
	assert.False(t, used)
}

// A per_user_oauth relay keeps the OAuth client it signs in with in its own column, never in the
// stored config, and the block it was registered from is not stored at all.
func TestRelayOAuthClientIsStoredOutsideTheConfig(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	cfg := &schemas.RelayConfig{Name: "crm", BaseURL: "https://crm.example.com", Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserOAuth, OauthConfigID: "oc-1",
		OauthConfig: &schemas.OAuth2Config{ClientID: schemas.NewSecretVar("cid"), ClientSecret: schemas.NewSecretVar("client-secret-value")}}}
	require.NoError(t, store.CreateRelay(ctx, cfg, ""))
	got, err := store.GetRelay(ctx, "crm")
	require.NoError(t, err)
	assert.Equal(t, "oc-1", got.Auth.OauthConfigID)
	assert.Nil(t, got.Auth.OauthConfig)

	var raw tables.TableRelay
	require.NoError(t, store.DB().Session(&gorm.Session{SkipHooks: true}).First(&raw, "name = ?", "crm").Error)
	assert.Equal(t, "oc-1", raw.OauthConfigID)
	assert.NotContains(t, raw.ConfigJSON, "client-secret-value")
	assert.NotContains(t, raw.ConfigJSON, "oc-1")

	got.Auth.OauthConfigID = "oc-2"
	require.NoError(t, store.UpdateRelay(ctx, got, ""))
	got, err = store.GetRelay(ctx, "crm")
	require.NoError(t, err)
	assert.Equal(t, "oc-2", got.Auth.OauthConfigID, "an update writes the new client")
}

// Changing the header names a relay declares flips its active header credentials to
// needs_update, and only its own: an MCP client with the same ID keeps its rows as they are.
func TestMarkPerUserHeaderCredentialsNeedsUpdateByTarget(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	vk := "vk-1"
	for _, row := range []tables.TableMCPPerUserHeaderCredential{
		{ID: "relay-active", TargetKind: schemas.CredentialTargetRelay, TargetID: "crm", AuthMode: "vk", VirtualKeyID: &vk, HeadersJSON: `{"x-k":"v"}`, Status: "active"},
		{ID: "mcp-active", TargetKind: schemas.CredentialTargetMCPClient, TargetID: "crm", AuthMode: "vk", VirtualKeyID: &vk, HeadersJSON: `{"x-k":"v"}`, Status: "active"},
	} {
		require.NoError(t, store.DB().Create(&row).Error)
	}
	require.NoError(t, store.MarkPerUserHeaderCredentialsNeedsUpdateByTarget(ctx, schemas.RelayCredentialTarget("crm")))
	status := func(id string) string {
		var row tables.TableMCPPerUserHeaderCredential
		require.NoError(t, store.DB().First(&row, "id = ?", id).Error)
		return row.Status
	}
	assert.Equal(t, "needs_update", status("relay-active"))
	assert.Equal(t, "active", status("mcp-active"))
}

// Adding the OAuth client column leaves existing relays with none and indexes it; a second run
// changes nothing.
func TestMigrationAddRelayOauthConfigIDColumn(t *testing.T) {
	ctx := context.Background()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE config_relays (name varchar(64) PRIMARY KEY, description text, config_json text NOT NULL, created_at datetime, updated_at datetime)").Error)
	require.NoError(t, db.Exec("INSERT INTO config_relays (name, description, config_json, created_at, updated_at) VALUES ('tavily', '', '{}', ?, ?)", time.Now(), time.Now()).Error)

	require.NoError(t, migrationAddRelayOauthConfigIDColumn(ctx, db, testMigrationLogger))
	require.NoError(t, migrationAddRelayOauthConfigIDColumn(ctx, db, testMigrationLogger))

	var id string
	require.NoError(t, db.Table("config_relays").Where("name = ?", "tavily").Pluck("oauth_config_id", &id).Error)
	assert.Empty(t, id)
	assert.True(t, db.Migrator().HasIndex("config_relays", "idx_config_relays_oauth_config_id"))
}

// Per-user credential rows name their target with no foreign key, so each target kind's own delete
// must remove them: after deleting a target of either kind, none of its tokens, flows, header
// credentials or header flows is left, and the other kind's target with the same ID keeps all of
// its rows.
func TestEveryTargetKindsDeleteLeavesNoCredentialRows(t *testing.T) {
	deletes := map[schemas.CredentialTargetKind]func(t *testing.T, store *RDBConfigStore, id string){
		schemas.CredentialTargetMCPClient: func(t *testing.T, store *RDBConfigStore, id string) {
			require.NoError(t, store.DeleteMCPClientConfig(context.Background(), id))
		},
		schemas.CredentialTargetRelay: func(t *testing.T, store *RDBConfigStore, id string) {
			require.NoError(t, store.DeleteRelay(context.Background(), id))
		},
	}
	for kind, deleteTarget := range deletes {
		t.Run(string(kind), func(t *testing.T) {
			ctx := context.Background()
			store := setupRDBTestStore(t)
			db := store.DB()
			require.NoError(t, db.Create(&tables.TableMCPClient{ClientID: "dup", Name: "dup", EndpointSlug: "dup", ConnectionType: "http", AuthType: "per_user_headers"}).Error)
			require.NoError(t, store.CreateRelay(ctx, &schemas.RelayConfig{Name: "dup", BaseURL: "https://dup.example.com",
				Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthPerUserHeaders, PerUserHeaderKeys: []string{"x-k"}}}, ""))
			vk := "vk-1"
			for _, k := range []schemas.CredentialTargetKind{schemas.CredentialTargetMCPClient, schemas.CredentialTargetRelay} {
				suffix := string(k)
				require.NoError(t, db.Create(&tables.TableMCPOauthToken{ID: "tok-" + suffix, TargetKind: k, TargetID: "dup", AuthMode: "vk", VirtualKeyID: &vk,
					Status: "active", AccessToken: "at", TokenType: "Bearer"}).Error)
				require.NoError(t, db.Create(&tables.TableMCPOauthFlow{ID: "flow-" + suffix, TargetKind: k, TargetID: "dup", State: "state-" + suffix,
					FlowMode: "vk", VirtualKeyID: &vk, Status: "pending", ExpiresAt: time.Now().Add(time.Hour)}).Error)
				require.NoError(t, db.Create(&tables.TableMCPPerUserHeaderCredential{ID: "cred-" + suffix, TargetKind: k, TargetID: "dup", AuthMode: "vk",
					VirtualKeyID: &vk, HeadersJSON: `{"x-k":"v"}`, Status: "active"}).Error)
				require.NoError(t, db.Create(&tables.TableMCPPerUserHeaderFlow{ID: "hflow-" + suffix, TargetKind: k, TargetID: "dup", FlowMode: "vk",
					VirtualKeyID: &vk, Status: "pending", ExpiresAt: time.Now().Add(time.Hour)}).Error)
			}

			deleteTarget(t, store, "dup")

			for _, model := range []any{&tables.TableMCPOauthToken{}, &tables.TableMCPOauthFlow{}, &tables.TableMCPPerUserHeaderCredential{}, &tables.TableMCPPerUserHeaderFlow{}} {
				var kinds []string
				require.NoError(t, db.Model(model).Pluck("target_kind", &kinds).Error)
				assert.NotContains(t, kinds, string(kind), "%T keeps a row of the deleted %s", model, kind)
				assert.Len(t, kinds, 1, "%T keeps the other kind's row", model)
			}
		})
	}
}
