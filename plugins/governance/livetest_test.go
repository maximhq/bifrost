package governance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// configDBTemplate is an empty config store database with every migration applied, built once per
// test binary: migrating takes most of a second under the race detector, and copying the file takes
// milliseconds.
var (
	configDBTemplateOnce sync.Once
	configDBTemplate     []byte
	configDBTemplateErr  error
)

// migratedConfigDB returns the bytes of an empty, migrated SQLite config store.
func migratedConfigDB() ([]byte, error) {
	configDBTemplateOnce.Do(func() {
		dir, err := os.MkdirTemp("", "governance-configdb-")
		if err != nil {
			configDBTemplateErr = err
			return
		}
		defer os.RemoveAll(dir)
		ctx := context.Background()
		path := filepath.Join(dir, "config.db")
		store, err := openSQLiteConfigStore(ctx, path)
		if err != nil {
			configDBTemplateErr = err
			return
		}
		// Fold the write-ahead log into the file, so the copy holds every table.
		if err := store.DB().Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error; err != nil {
			configDBTemplateErr = err
			_ = store.Close(ctx)
			return
		}
		if err := store.Close(ctx); err != nil {
			configDBTemplateErr = err
			return
		}
		configDBTemplate, configDBTemplateErr = os.ReadFile(path)
	})
	return configDBTemplate, configDBTemplateErr
}

// openSQLiteConfigStore opens the SQLite config store at path, creating and migrating it when it
// is new.
func openSQLiteConfigStore(ctx context.Context, path string) (configstore.ConfigStore, error) {
	return configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: path},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
}

// newTestConfigStore returns an empty, migrated SQLite config store in a temporary directory, closed
// when the test ends.
func newTestConfigStore(t testing.TB) (configstore.ConfigStore, error) {
	t.Helper()
	template, err := migratedConfigDB()
	if err != nil {
		return nil, fmt.Errorf("migrate the template config store: %w", err)
	}
	path := filepath.Join(t.TempDir(), "config.db")
	if err := os.WriteFile(path, template, 0o600); err != nil {
		return nil, err
	}
	ctx := context.Background()
	store, err := openSQLiteConfigStore(ctx, path)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = store.Close(ctx) })
	return store, nil
}

// liveFixture is what a test's gateway is configured with besides governance: providers, MCP
// clients and agents. The harness writes them as rows, so the live store holds them.
type liveFixture struct {
	allowedByDefaultClients map[string]string // clientID -> clientName, open to every key
	clientNames             map[string]string // clientID -> clientName, configured clients not open by default
	clientSlugs             map[string]string // endpoint slug -> clientID
	configuredProviders     map[schemas.ModelProvider]configstore.ProviderConfig
	providerKeys            map[schemas.ModelProvider][]schemas.Key // keys of providers in configuredProviders
	enabledAgents           map[string]bool                         // agent name -> allowed by default
}

// liveHarness is one test's configuration source: a SQLite config store and a live store loaded
// from it. A test changes configuration the way the gateway does: it writes the rows, then
// refreshes the records that read them.
type liveHarness struct {
	t           testing.TB
	ctx         context.Context
	configStore configstore.ConfigStore
	db          *gorm.DB
	live        *livestore.Store
}

// newLiveHarness writes cfg and fixture to a new SQLite config store and loads a live store from
// it, failing the test when either step fails.
func newLiveHarness(t testing.TB, cfg *configstore.GovernanceConfig, fixture *liveFixture) *liveHarness {
	t.Helper()
	h, err := openLiveHarness(t, nil, cfg, fixture)
	if err != nil {
		t.Fatalf("live harness: %v", err)
	}
	return h
}

// openLiveHarness writes cfg and fixture to configStore, a new SQLite config store when nil, and
// loads a live store from it.
func openLiveHarness(t testing.TB, configStore configstore.ConfigStore, cfg *configstore.GovernanceConfig, fixture *liveFixture) (*liveHarness, error) {
	t.Helper()
	if configStore == nil {
		var err error
		if configStore, err = newTestConfigStore(t); err != nil {
			return nil, err
		}
	}
	h := &liveHarness{t: t, ctx: context.Background(), configStore: configStore, db: configStore.DB()}
	if settings, err := configStore.GetClientConfig(h.ctx); err != nil {
		return nil, fmt.Errorf("read client settings: %w", err)
	} else if settings == nil {
		if err := configStore.UpdateClientConfig(h.ctx, &configstore.ClientConfig{EnforceVKObjectOwnership: true}); err != nil {
			return nil, fmt.Errorf("write client settings: %w", err)
		}
	}
	if err := h.writeFixture(fixture); err != nil {
		return nil, fmt.Errorf("write fixture: %w", err)
	}
	if err := h.writeGovernance(cfg); err != nil {
		return nil, fmt.Errorf("write governance config: %w", err)
	}
	for _, table := range []string{harnessBudgetFlags, harnessRateLimitFlags} {
		if err := h.db.Exec("CREATE TABLE IF NOT EXISTS " + table + " (limit_id VARCHAR(255) PRIMARY KEY, calendar_aligned BOOLEAN NOT NULL)").Error; err != nil {
			return nil, fmt.Errorf("create %s: %w", table, err)
		}
	}
	live, err := livestore.New(livestore.LimitOwners(
		[]registry.LimitOwner{{From: harnessBudgetFlags + " o", Column: "o.limit_id", Calendar: "o.calendar_aligned"}},
		[]registry.LimitOwner{{From: harnessRateLimitFlags + " o", Column: "o.limit_id", Calendar: "o.calendar_aligned"}},
	))
	if err != nil {
		return nil, err
	}
	t.Cleanup(live.Close)
	if err := live.LoadAll(h.ctx, h.db); err != nil {
		return nil, err
	}
	h.live = live
	harnessDBs.Store(live, h.configStore)
	t.Cleanup(func() { harnessDBs.Delete(live) })
	return h, nil
}

// harnessBudgetFlags and harnessRateLimitFlags hold the limits the harness's tests write on their
// own, with the calendar flag a holder would give them: a test sets IsCalendarAligned on such a
// limit, which the limit row does not store. The harness registers them as limit owners, so the
// live store reads them as a build reads its own holders.
const (
	harnessBudgetFlags    = "harness_budget_flags"
	harnessRateLimitFlags = "harness_rate_limit_flags"
)

// recordCalendarFlag records whether the limit id of kind that a test writes on its own is calendar
// aligned, for the live store's next read of it.
func recordCalendarFlag(tb testing.TB, store *LocalGovernanceStore, kind livestore.Kind, id string, aligned bool) {
	tb.Helper()
	value, ok := harnessDBs.Load(store.live)
	if !ok {
		tb.Errorf("the store's live store was not built by a live harness")
		return
	}
	db := value.(configstore.ConfigStore).DB()
	table := harnessRateLimitFlags
	if kind == livestore.KindBudget {
		table = harnessBudgetFlags
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("DELETE FROM "+table+" WHERE limit_id = ?", id).Error; err != nil {
			return err
		}
		return tx.Exec("INSERT INTO "+table+" (limit_id, calendar_aligned) VALUES (?, ?)", id, aligned).Error
	})
	if err != nil {
		tb.Errorf("record the calendar flag of %s %s: %v", kind, id, err)
	}
}

// harnessDBs finds the config store a harness's live store reads, for helpers given only a store.
var harnessDBs sync.Map // *livestore.Store -> configstore.ConfigStore

// harnessDB returns the database store's live store reads, failing the test when the store was
// not built over a harness.
func harnessDB(tb testing.TB, store *LocalGovernanceStore) *gorm.DB {
	tb.Helper()
	value, ok := harnessDBs.Load(store.live)
	require.True(tb, ok, "the store's live store was not built by a live harness")
	return value.(configstore.ConfigStore).DB()
}

// saveClientSettings writes settings to the database live reads and refreshes their record, as a
// settings save does.
func saveClientSettings(tb testing.TB, live *livestore.Store, settings configstore.ClientConfig) {
	tb.Helper()
	value, ok := harnessDBs.Load(live)
	require.True(tb, ok, "the live store was not built by a live harness")
	require.NoError(tb, value.(configstore.ConfigStore).UpdateClientConfig(tb.Context(), &settings))
	require.NoError(tb, live.Refresh(tb.Context(), []livestore.Ref{{Kind: livestore.KindClientSettings, ID: livestore.SettingsID}}))
}

// newTestGovernanceStore is a governance store over a live store loaded from cfg and fixture. Usage
// is kept in memory only, as with no config store.
func newTestGovernanceStore(t testing.TB, logger schemas.Logger, cfg *configstore.GovernanceConfig, modelCatalog *modelcatalog.ModelCatalog, fixture *liveFixture) (*LocalGovernanceStore, error) {
	t.Helper()
	h, err := openLiveHarness(t, nil, cfg, fixture)
	if err != nil {
		return nil, err
	}
	return h.governanceStore(logger, modelCatalog)
}

// governanceStore builds a governance store over the harness's live store, closed when the test
// ends. Usage is kept in memory only, as with no config store.
func (h *liveHarness) governanceStore(logger schemas.Logger, modelCatalog *modelcatalog.ModelCatalog) (*LocalGovernanceStore, error) {
	store, err := NewLocalGovernanceStore(h.ctx, logger, nil, h.live, modelCatalog)
	if err != nil {
		return nil, err
	}
	h.t.Cleanup(store.Close)
	return store, nil
}

// mustGovernanceStore is governanceStore failing the test on an error.
func (h *liveHarness) mustGovernanceStore(logger schemas.Logger, modelCatalog *modelcatalog.ModelCatalog) *LocalGovernanceStore {
	h.t.Helper()
	store, err := h.governanceStore(logger, modelCatalog)
	if err != nil {
		h.t.Fatalf("governance store: %v", err)
	}
	return store
}

// refresh re-reads the named rows into the live store, failing the test on an error.
func (h *liveHarness) refresh(refs ...livestore.Ref) {
	h.t.Helper()
	if err := h.live.Refresh(h.ctx, refs); err != nil {
		h.t.Fatalf("refresh %v: %v", refs, err)
	}
}

// must fails the test when err is set.
func (h *liveHarness) must(err error, what string) {
	h.t.Helper()
	if err != nil {
		h.t.Fatalf("%s: %v", what, err)
	}
}

// putVirtualKey writes vk with its provider configs, MCP configs, grants, budgets and rate limits,
// replacing the key's child rows when it already exists, and refreshes the key.
func (h *liveHarness) putVirtualKey(vk *configstoreTables.TableVirtualKey) {
	h.t.Helper()
	h.must(h.writeVirtualKey(vk, nil, nil), "write virtual key "+vk.ID)
	h.refresh(livestore.Ref{Kind: livestore.KindVirtualKey, ID: vk.ID})
}

// deleteVirtualKey deletes a key as the gateway does, with its budgets, rate limits and key-scoped
// model configs, and removes its record.
func (h *liveHarness) deleteVirtualKey(id string) {
	h.t.Helper()
	h.must(h.configStore.DeleteVirtualKey(h.ctx, id), "delete virtual key "+id)
	h.refresh(livestore.Ref{Kind: livestore.KindVirtualKey, ID: id, Remove: true})
}

// putTeam writes a config.json team as the gateway does (its record, its primary link into its
// customer, its budgets and rate limit) and refreshes the record, which re-reads its keys and links.
func (h *liveHarness) putTeam(team *configstore.TeamConfig) {
	h.t.Helper()
	h.must(h.writeTeam(team, nil, nil), "write team "+team.ID)
	h.refresh(entityRef(schemas.EntityTypeTeam, team.ID, false))
}

// deleteTeam deletes a team record, clearing its keys' owner, and removes its record.
func (h *liveHarness) deleteTeam(id string) {
	h.t.Helper()
	h.deleteEntity(schemas.EntityTypeTeam, id)
}

// putCustomer writes a config.json customer with its budgets and rate limit and refreshes it.
func (h *liveHarness) putCustomer(customer *configstore.CustomerConfig) {
	h.t.Helper()
	h.must(h.writeCustomer(customer, nil, nil), "write customer "+customer.ID)
	h.refresh(entityRef(schemas.EntityTypeCustomer, customer.ID, false))
}

// putEntity writes a record with the budgets and rate limit it holds and refreshes it.
func (h *liveHarness) putEntity(record *configstoreTables.TableEntity) {
	h.t.Helper()
	h.must(h.writeEntity(record, nil, nil), "write "+record.EntityType+" "+record.ID)
	h.refresh(entityRef(record.EntityType, record.ID, false))
}

// deleteEntity deletes a record with its links, budgets and rate limit, as the gateway does, and
// removes its record.
func (h *liveHarness) deleteEntity(entityType, id string) {
	h.t.Helper()
	h.must(h.configStore.DeleteEntity(h.ctx, entityType, id), "delete "+entityType+" "+id)
	h.refresh(entityRef(entityType, id, true))
}

// putEntityLink writes a link and refreshes its child, which re-reads the child's links.
func (h *liveHarness) putEntityLink(link configstoreTables.TableEntityLink) {
	h.t.Helper()
	h.must(h.configStore.UpsertEntityLink(h.ctx, &link), "link "+link.ChildID+" into "+link.ParentID)
	h.refresh(entityRef(link.ChildType, link.ChildID, false))
}

// deleteEntityLink removes a link and refreshes its child.
func (h *liveHarness) deleteEntityLink(link configstoreTables.TableEntityLink) {
	h.t.Helper()
	h.must(h.configStore.DeleteEntityLink(h.ctx, link.ChildType, link.ChildID, link.ParentType, link.ParentID), "unlink "+link.ChildID)
	h.refresh(entityRef(link.ChildType, link.ChildID, false))
}

// entityRef is the live store ref of the record (entityType, id).
func entityRef(entityType, id string, remove bool) livestore.Ref {
	return livestore.Ref{Kind: livestore.KindEntity, ID: registry.EntityKey(entityType, id), Remove: remove}
}

// primaryLink is the primary manual link placing a child record in a parent, as the gateway writes a
// team's customer.
func primaryLink(childType, childID, parentType, parentID string) configstoreTables.TableEntityLink {
	return configstoreTables.TableEntityLink{ChildType: childType, ChildID: childID, ParentType: parentType, ParentID: parentID,
		IsPrimary: true, Source: configstoreTables.EntityLinkSourceManual}
}

// teamInCustomer is the primary link placing a team in a customer.
func teamInCustomer(teamID, customerID string) configstoreTables.TableEntityLink {
	return primaryLink(schemas.EntityTypeTeam, teamID, schemas.EntityTypeCustomer, customerID)
}

// ownedBy makes a record the owner of a key, replacing any owner it had.
func ownedBy(vk *configstoreTables.TableVirtualKey, record *configstoreTables.TableEntity) {
	ownerType, ownerID := record.EntityType, record.ID
	vk.OwnerType, vk.OwnerID = &ownerType, &ownerID
}

// ownedByPair makes the record (entityType, id) the owner of a key.
func ownedByPair(vk *configstoreTables.TableVirtualKey, entityType, id string) {
	vk.OwnerType, vk.OwnerID = &entityType, &id
}

// putModelConfig writes mc with its budgets and rate limit and refreshes it.
func (h *liveHarness) putModelConfig(mc *configstoreTables.TableModelConfig) {
	h.t.Helper()
	h.must(h.writeModelConfig(mc, nil, nil), "write model config "+mc.ID)
	h.refresh(livestore.Ref{Kind: livestore.KindModelConfig, ID: mc.ID})
}

// deleteModelConfig deletes a model config with its budgets and rate limit and removes its record.
func (h *liveHarness) deleteModelConfig(id string) {
	h.t.Helper()
	h.must(h.configStore.DeleteModelConfig(h.ctx, id), "delete model config "+id)
	h.refresh(livestore.Ref{Kind: livestore.KindModelConfig, ID: id, Remove: true})
}

// putProvider writes a provider's governance columns (and its budget and rate limit) and refreshes
// it.
func (h *liveHarness) putProvider(p *configstoreTables.TableProvider) {
	h.t.Helper()
	h.must(h.writeProvider(p, nil, nil), "write provider "+p.Name)
	h.refresh(livestore.Ref{Kind: livestore.KindProvider, ID: p.Name})
}

// setProviders writes providers and their keys as a providers config save does and refreshes their
// records, so the live store holds them with their keys. Keys without an ID or name get one (key
// IDs are unique across providers); keys of a provider missing from providers are not written.
func (h *liveHarness) setProviders(providers map[schemas.ModelProvider]configstore.ProviderConfig, keys map[schemas.ModelProvider][]schemas.Key) {
	h.t.Helper()
	h.must(h.configStore.UpdateProvidersConfig(h.ctx, providers, withKeyIDs(keys)), "write providers")
	refs := make([]livestore.Ref, 0, len(providers))
	for name := range providers {
		refs = append(refs, livestore.Ref{Kind: livestore.KindProvider, ID: string(name)})
	}
	h.refresh(refs...)
}

// deleteProvider deletes a provider with its keys and removes its record.
func (h *liveHarness) deleteProvider(name schemas.ModelProvider) {
	h.t.Helper()
	h.must(h.configStore.DeleteProvider(h.ctx, name), "delete provider "+string(name))
	h.refresh(livestore.Ref{Kind: livestore.KindProvider, ID: string(name), Remove: true})
}

// withKeyIDs returns a copy of keys in which every key carries an ID and a name, filling the
// missing ones from the provider's name and the key's position.
func withKeyIDs(keys map[schemas.ModelProvider][]schemas.Key) map[schemas.ModelProvider][]schemas.Key {
	out := make(map[schemas.ModelProvider][]schemas.Key, len(keys))
	for name, providerKeys := range keys {
		providerKeys = slices.Clone(providerKeys)
		for i := range providerKeys {
			if providerKeys[i].ID == "" {
				providerKeys[i].ID = fmt.Sprintf("%s-key-%d", name, i)
			}
			if providerKeys[i].Name == "" {
				providerKeys[i].Name = providerKeys[i].ID
			}
		}
		out[name] = providerKeys
	}
	return out
}

// putBudget writes a budget's row and refreshes it. The budget keeps the holder its columns name.
func (h *liveHarness) putBudget(b *configstoreTables.TableBudget) {
	h.t.Helper()
	h.must(h.saveBudget(*b), "write budget "+b.ID)
	h.refresh(livestore.Ref{Kind: livestore.KindBudget, ID: b.ID})
}

// putRateLimit writes a rate limit's row and refreshes it.
func (h *liveHarness) putRateLimit(rl *configstoreTables.TableRateLimit) {
	h.t.Helper()
	h.must(h.saveRateLimit(*rl), "write rate limit "+rl.ID)
	h.refresh(livestore.Ref{Kind: livestore.KindRateLimit, ID: rl.ID})
}

// putVirtualMCP creates a virtual MCP definition (under its ID when it names one) or updates the
// one with its ID, and refreshes it, returning its row ID.
func (h *liveHarness) putVirtualMCP(def *configstoreTables.TableVirtualMCP) uint {
	h.t.Helper()
	var n int64
	if def.ID != 0 {
		h.must(h.db.Model(&configstoreTables.TableVirtualMCP{}).Where("id = ?", def.ID).Count(&n).Error, "look up virtual MCP")
	}
	if n == 0 {
		h.must(h.configStore.CreateVirtualMCP(h.ctx, def), "create virtual MCP "+def.Name)
	} else {
		h.must(h.configStore.UpdateVirtualMCP(h.ctx, def), "update virtual MCP "+def.Name)
	}
	h.refresh(livestore.Ref{Kind: livestore.KindVirtualMCP, ID: registry.VirtualMCPKey(def.ID)})
	return def.ID
}

// deleteVirtualMCP deletes a virtual MCP definition, with its assignments, and removes its record
// and refreshes the keys it was assigned to.
func (h *liveHarness) deleteVirtualMCP(id uint) {
	h.t.Helper()
	keyIDs, err := h.configStore.GetVirtualKeyIDsForVirtualMCP(h.ctx, id)
	h.must(err, "read virtual MCP assignments")
	h.must(h.configStore.DeleteVirtualMCP(h.ctx, id), "delete virtual MCP")
	refs := []livestore.Ref{{Kind: livestore.KindVirtualMCP, ID: registry.VirtualMCPKey(id), Remove: true}}
	for _, keyID := range keyIDs {
		refs = append(refs, livestore.Ref{Kind: livestore.KindVirtualKey, ID: keyID})
	}
	h.refresh(refs...)
}

// attachVirtualMCP assigns a virtual MCP to a key, as the gateway does, and refreshes the key.
func (h *liveHarness) attachVirtualMCP(vkID string, id uint) {
	h.t.Helper()
	h.must(h.configStore.AttachVirtualMCPToVirtualKey(h.ctx, id, vkID), "attach virtual MCP")
	h.refresh(livestore.Ref{Kind: livestore.KindVirtualKey, ID: vkID})
}

// detachVirtualMCP removes a virtual MCP from a key, as the gateway does, and refreshes the key.
func (h *liveHarness) detachVirtualMCP(vkID string, id uint) {
	h.t.Helper()
	h.must(h.configStore.DetachVirtualMCPFromVirtualKey(h.ctx, id, vkID), "detach virtual MCP")
	h.refresh(livestore.Ref{Kind: livestore.KindVirtualKey, ID: vkID})
}

// setVirtualMCPAssignments replaces the virtual MCPs assigned to a key and refreshes the key.
func (h *liveHarness) setVirtualMCPAssignments(vkID string, ids ...uint) {
	h.t.Helper()
	h.must(h.db.Where("virtual_key_id = ?", vkID).Delete(&configstoreTables.TableVirtualKeyVirtualMCP{}).Error, "clear assignments")
	for _, id := range ids {
		h.must(h.db.Omit(clause.Associations).Create(&configstoreTables.TableVirtualKeyVirtualMCP{VirtualKeyID: vkID, VirtualMCPID: id}).Error, "assign virtual MCP")
	}
	h.refresh(livestore.Ref{Kind: livestore.KindVirtualKey, ID: vkID})
}

// writeFixture writes the fixture's providers with their keys, its MCP clients and its agents.
func (h *liveHarness) writeFixture(f *liveFixture) error {
	if f == nil {
		return nil
	}
	if len(f.configuredProviders) > 0 {
		if err := h.configStore.UpdateProvidersConfig(h.ctx, f.configuredProviders, withKeyIDs(f.providerKeys)); err != nil {
			return err
		}
	}
	slugs := make(map[string]string, len(f.clientSlugs))
	ids := make([]string, 0, len(f.allowedByDefaultClients)+len(f.clientNames)+len(f.clientSlugs))
	for slug, id := range f.clientSlugs {
		slugs[id] = slug
		ids = append(ids, id)
	}
	for id := range f.allowedByDefaultClients {
		ids = append(ids, id)
	}
	for id := range f.clientNames {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		name, open := f.allowedByDefaultClients[id]
		if !open {
			name = f.clientNames[id]
		}
		if _, err := h.ensureMCPClient(id, name, slugs[id], open); err != nil {
			return err
		}
	}
	return h.writeAgents(f.enabledAgents)
}

// writeAgents makes the agents in enabled the enabled registrations, each allowed by default as
// its value says, and disables every other registration. It writes rows only; the caller loads or
// refreshes the live store.
func (h *liveHarness) writeAgents(enabled map[string]bool) error {
	if err := h.db.Model(&configstoreTables.TableAgentRegistration{}).Where("1 = 1").Update("enabled", false).Error; err != nil {
		return err
	}
	for name, allowByDefault := range enabled {
		row := &configstoreTables.TableAgentRegistration{Name: name, AgentCardURL: "https://" + name + ".example/card", Enabled: true, AllowByDefault: allowByDefault}
		if err := h.db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "name"}},
			DoUpdates: clause.AssignmentColumns([]string{"enabled", "allow_by_default"}),
		}).Create(row).Error; err != nil {
			return err
		}
	}
	return nil
}

// setAgents rewrites the agent registrations as writeAgents does and refreshes them, failing the
// test when either step fails.
func (h *liveHarness) setAgents(enabled map[string]bool) {
	h.t.Helper()
	require.NoError(h.t, h.writeAgents(enabled))
	require.NoError(h.t, h.live.RefreshKind(h.ctx, livestore.KindAgent))
}

// ensureMCPClient returns the row ID of the MCP client with this client ID, creating it with name,
// slug and allow-by-default flag when it does not exist. A client with no name is named by its ID.
func (h *liveHarness) ensureMCPClient(clientID, name, slug string, allowByDefault bool) (uint, error) {
	var row configstoreTables.TableMCPClient
	err := h.db.Select("id").Where("client_id = ?", clientID).First(&row).Error
	if err == nil {
		return row.ID, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, err
	}
	if name == "" {
		name = clientID
	}
	if err := h.configStore.CreateMCPClientConfig(h.ctx, &schemas.MCPClientConfig{
		ID: clientID, Name: name, EndpointSlug: slug, AllowByDefault: allowByDefault,
		ConnectionType: schemas.MCPConnectionTypeHTTP, ConnectionString: schemas.NewSecretVar("https://" + clientID + ".example/mcp"),
		AuthType: schemas.MCPAuthTypeNone, ToolsToExecute: schemas.WhiteList{"*"},
	}, nil); err != nil {
		return 0, err
	}
	if err := h.db.Select("id").Where("client_id = ?", clientID).First(&row).Error; err != nil {
		return 0, err
	}
	return row.ID, nil
}

// writeGovernance writes every row cfg declares. A listed budget or rate limit wins over a nested
// copy with the same ID; a nested one is held by what it is nested under, and a listed one nothing
// nests by the holder its columns name.
func (h *liveHarness) writeGovernance(cfg *configstore.GovernanceConfig) error {
	if cfg == nil {
		return nil
	}
	// Listed budgets may name their owner with config.json's per-kind fields, which the gateway
	// turns into the owner pair.
	budgets := slices.Clone(cfg.Budgets)
	for i := range budgets {
		if budgets[i].OwnerType == nil {
			budgets[i].OwnerType, budgets[i].OwnerID = configOwnerPair(budgets[i].ConfigTeamID, budgets[i].ConfigCustomerID, budgets[i].ConfigBusinessUnitID)
		}
	}
	listedBudgets := make(map[string]configstoreTables.TableBudget, len(budgets))
	for _, b := range budgets {
		listedBudgets[b.ID] = b
	}
	listedRateLimits := make(map[string]configstoreTables.TableRateLimit, len(cfg.RateLimits))
	for _, rl := range cfg.RateLimits {
		listedRateLimits[rl.ID] = rl
		if err := h.saveRateLimit(rl); err != nil {
			return err
		}
	}
	nested := make(map[string]bool)
	markNested := func(budgets []configstoreTables.TableBudget) {
		for _, b := range budgets {
			nested[b.ID] = true
		}
	}
	for i := range cfg.Customers {
		markNested(cfg.Customers[i].Budgets)
	}
	for i := range cfg.Teams {
		markNested(cfg.Teams[i].Budgets)
	}
	for i := range cfg.Entities {
		markNested(cfg.Entities[i].Budgets)
	}
	for i := range cfg.VirtualKeys {
		markNested(cfg.VirtualKeys[i].Budgets)
		for j := range cfg.VirtualKeys[i].ProviderConfigs {
			markNested(cfg.VirtualKeys[i].ProviderConfigs[j].Budgets)
		}
	}
	for i := range cfg.ModelConfigs {
		markNested(cfg.ModelConfigs[i].Budgets)
	}
	// Budgets with no holder (a provider's, or listed ones naming none) go first, since providers
	// and legacy model config columns reference them.
	var heldListed []configstoreTables.TableBudget
	for _, b := range budgets {
		if nested[b.ID] {
			continue
		}
		if budgetHolderCount(&b) == 0 {
			if err := h.saveBudget(b); err != nil {
				return err
			}
			continue
		}
		heldListed = append(heldListed, b)
	}
	for i := range cfg.Customers {
		if err := h.writeCustomer(&cfg.Customers[i], listedBudgets, listedRateLimits); err != nil {
			return err
		}
	}
	for i := range cfg.Teams {
		if err := h.writeTeam(&cfg.Teams[i], listedBudgets, listedRateLimits); err != nil {
			return err
		}
	}
	for i := range cfg.Entities {
		if err := h.writeEntity(&cfg.Entities[i], listedBudgets, listedRateLimits); err != nil {
			return err
		}
	}
	for i := range cfg.EntityLinks {
		link := cfg.EntityLinks[i]
		if err := h.configStore.UpsertEntityLink(h.ctx, &link); err != nil {
			return err
		}
	}
	for i := range cfg.Providers {
		if err := h.writeProvider(&cfg.Providers[i], listedBudgets, listedRateLimits); err != nil {
			return err
		}
	}
	for i := range cfg.VirtualKeys {
		if err := h.writeVirtualKey(&cfg.VirtualKeys[i], listedBudgets, listedRateLimits); err != nil {
			return err
		}
	}
	for i := range cfg.ModelConfigs {
		if err := h.writeModelConfig(&cfg.ModelConfigs[i], listedBudgets, listedRateLimits); err != nil {
			return err
		}
	}
	for _, b := range heldListed {
		if err := h.saveBudget(b); err != nil {
			return err
		}
	}
	return nil
}

// writeRateLimitOf writes the rate limit a holder names, the listed copy when there is one, and
// returns its ID for the holder's column ("" when it names none).
func (h *liveHarness) writeRateLimitOf(id *string, nested *configstoreTables.TableRateLimit, listed map[string]configstoreTables.TableRateLimit) (*string, error) {
	switch {
	case nested != nil && nested.ID != "":
		if _, ok := listed[nested.ID]; !ok {
			if err := h.saveRateLimit(*nested); err != nil {
				return nil, err
			}
		}
		rlID := nested.ID
		return &rlID, nil
	case id != nil && *id != "":
		// A holder naming a rate limit no fixture spells out gets an empty row under that ID, the
		// least the reference needs to be stored.
		var n int64
		if err := h.db.Model(&configstoreTables.TableRateLimit{}).Where("id = ?", *id).Count(&n).Error; err != nil {
			return nil, err
		}
		if _, ok := listed[*id]; !ok && n == 0 {
			if err := h.saveRateLimit(configstoreTables.TableRateLimit{ID: *id}); err != nil {
				return nil, err
			}
		}
		return id, nil
	}
	return nil, nil
}

// writeHeldBudgets writes the budgets nested under one holder, each the listed copy when there is
// one, with set naming the holder on the row.
func (h *liveHarness) writeHeldBudgets(budgets []configstoreTables.TableBudget, listed map[string]configstoreTables.TableBudget, set func(*configstoreTables.TableBudget)) error {
	for _, b := range budgets {
		if l, ok := listed[b.ID]; ok {
			b = l
		}
		clearBudgetHolders(&b)
		set(&b)
		if err := h.saveBudget(b); err != nil {
			return err
		}
	}
	return nil
}

// writeCustomer writes a config.json customer as the gateway does: its record with its rate limit
// and budgets, including the listed budget its budget_id names.
func (h *liveHarness) writeCustomer(c *configstore.CustomerConfig, listedBudgets map[string]configstoreTables.TableBudget, listedRateLimits map[string]configstoreTables.TableRateLimit) error {
	budgets := slices.Clone(c.Budgets)
	if c.BudgetID != nil && !slices.ContainsFunc(budgets, func(b configstoreTables.TableBudget) bool { return b.ID == *c.BudgetID }) {
		budgets = append(budgets, configstoreTables.TableBudget{ID: *c.BudgetID})
	}
	record := &configstoreTables.TableEntity{EntityType: schemas.EntityTypeCustomer, ID: c.ID, Name: c.Name,
		CalendarAligned: c.CalendarAligned, ConfigHash: c.ConfigHash, Budgets: budgets, RateLimit: c.RateLimit}
	return h.writeRecord(record, c.RateLimitID, listedBudgets, listedRateLimits)
}

// writeTeam writes a config.json team as the gateway does: its record with its rate limit and
// budgets, and its primary link into its customer.
func (h *liveHarness) writeTeam(t *configstore.TeamConfig, listedBudgets map[string]configstoreTables.TableBudget, listedRateLimits map[string]configstoreTables.TableRateLimit) error {
	record := &configstoreTables.TableEntity{EntityType: schemas.EntityTypeTeam, ID: t.ID, Name: t.Name, SourceID: t.SourceID,
		CalendarAligned: t.CalendarAligned, DisableContentLogging: t.DisableContentLogging, ParsedProfile: t.ParsedProfile,
		ParsedConfig: t.ParsedConfig, ParsedClaims: t.ParsedClaims, ConfigHash: t.ConfigHash, Budgets: t.Budgets, RateLimit: t.RateLimit}
	if err := h.writeRecord(record, t.RateLimitID, listedBudgets, listedRateLimits); err != nil {
		return err
	}
	// The team's primary customer is replaced; links into other parents are left alone.
	stale := h.db.Where("child_type = ? AND child_id = ? AND parent_type = ? AND is_primary = ?", schemas.EntityTypeTeam, t.ID, schemas.EntityTypeCustomer, true)
	if t.CustomerID != nil {
		stale = stale.Where("parent_id <> ?", *t.CustomerID)
	}
	if err := stale.Delete(&configstoreTables.TableEntityLink{}).Error; err != nil {
		return err
	}
	if t.CustomerID == nil || *t.CustomerID == "" {
		return nil
	}
	link := teamInCustomer(t.ID, *t.CustomerID)
	return h.configStore.UpsertEntityLink(h.ctx, &link)
}

// writeEntity writes a record with the rate limit and budgets it holds.
func (h *liveHarness) writeEntity(record *configstoreTables.TableEntity, listedBudgets map[string]configstoreTables.TableBudget, listedRateLimits map[string]configstoreTables.TableRateLimit) error {
	return h.writeRecord(record, nil, listedBudgets, listedRateLimits)
}

// writeRecord writes a record's row, makes it the owner of its rate limit (record.RateLimit, else
// the one rateLimitID names) and of its budgets, and lets go of what it held before.
func (h *liveHarness) writeRecord(record *configstoreTables.TableEntity, rateLimitID *string, listedBudgets map[string]configstoreTables.TableBudget, listedRateLimits map[string]configstoreTables.TableRateLimit) error {
	row := *record
	row.Budgets, row.RateLimit = nil, nil
	var n int64
	if err := h.db.Model(&configstoreTables.TableEntity{}).Where("entity_type = ? AND id = ?", row.EntityType, row.ID).Count(&n).Error; err != nil {
		return err
	}
	if n == 0 {
		if err := h.db.Omit(clause.Associations).Create(&row).Error; err != nil {
			return err
		}
	} else if err := h.db.Model(&row).Select("*").Omit(clause.Associations).Updates(&row).Error; err != nil {
		return err
	}
	entityType, id := record.EntityType, record.ID
	rlID, err := h.writeRateLimitOf(rateLimitID, record.RateLimit, listedRateLimits)
	if err != nil {
		return err
	}
	release := h.db.Model(&configstoreTables.TableRateLimit{}).Where("owner_type = ? AND owner_id = ?", entityType, id)
	if rlID != nil {
		release = release.Where("id <> ?", *rlID)
	}
	if err := release.UpdateColumns(map[string]any{"owner_type": nil, "owner_id": nil}).Error; err != nil {
		return err
	}
	if rlID != nil {
		if err := h.db.Model(&configstoreTables.TableRateLimit{}).Where("id = ?", *rlID).
			UpdateColumns(map[string]any{"owner_type": entityType, "owner_id": id}).Error; err != nil {
			return err
		}
	}
	if err := h.db.Where("owner_type = ? AND owner_id = ?", entityType, id).Delete(&configstoreTables.TableBudget{}).Error; err != nil {
		return err
	}
	return h.writeHeldBudgets(record.Budgets, listedBudgets, func(b *configstoreTables.TableBudget) { b.OwnerType, b.OwnerID = &entityType, &id })
}

// configOwnerPair is the owner pair the first non-blank config.json per-kind owner field names.
func configOwnerPair(teamID, customerID, businessUnitID *string) (*string, *string) {
	for _, field := range []struct {
		ownerType string
		id        *string
	}{{schemas.EntityTypeTeam, teamID}, {schemas.EntityTypeCustomer, customerID}, {schemas.EntityTypeBusinessUnit, businessUnitID}} {
		if field.id != nil && *field.id != "" {
			ownerType, id := field.ownerType, *field.id
			return &ownerType, &id
		}
	}
	return nil, nil
}

// writeModelConfig writes a model config with its rate limit and budgets.
func (h *liveHarness) writeModelConfig(mc *configstoreTables.TableModelConfig, listedBudgets map[string]configstoreTables.TableBudget, listedRateLimits map[string]configstoreTables.TableRateLimit) error {
	row := *mc
	rlID, err := h.writeRateLimitOf(mc.RateLimitID, mc.RateLimit, listedRateLimits)
	if err != nil {
		return err
	}
	row.RateLimitID = rlID
	// A scope another build registers is refused by the row's validation here, so the row is
	// written under a known scope and then given the fixture's.
	foreignScope := row.Scope != "" && !configstoreTables.IsValidModelConfigScope(row.Scope)
	if foreignScope {
		placeholder := "scope-placeholder-" + row.ID
		row.Scope, row.ScopeID = configstoreTables.ModelConfigScopeVirtualKey, &placeholder
	}
	if err := h.upsertByID(&row, row.ID); err != nil {
		return err
	}
	if foreignScope {
		if err := h.db.Model(&configstoreTables.TableModelConfig{}).Where("id = ?", mc.ID).
			UpdateColumns(map[string]any{"scope": mc.Scope, "scope_id": mc.ScopeID}).Error; err != nil {
			return err
		}
	}
	if err := h.db.Where("model_config_id = ?", mc.ID).Delete(&configstoreTables.TableBudget{}).Error; err != nil {
		return err
	}
	id := mc.ID
	return h.writeHeldBudgets(mc.Budgets, listedBudgets, func(b *configstoreTables.TableBudget) { b.ModelConfigID = &id })
}

// writeProvider writes a provider's governance columns, creating the provider row when there is
// none, with its budget and rate limit.
func (h *liveHarness) writeProvider(p *configstoreTables.TableProvider, listedBudgets map[string]configstoreTables.TableBudget, listedRateLimits map[string]configstoreTables.TableRateLimit) error {
	rlID, err := h.writeRateLimitOf(p.RateLimitID, p.RateLimit, listedRateLimits)
	if err != nil {
		return err
	}
	budgetID := p.BudgetID
	if p.Budget != nil && p.Budget.ID != "" {
		if _, listed := listedBudgets[p.Budget.ID]; !listed {
			b := *p.Budget
			clearBudgetHolders(&b)
			if err := h.saveBudget(b); err != nil {
				return err
			}
		}
		id := p.Budget.ID
		budgetID = &id
	}
	var existing configstoreTables.TableProvider
	err = h.db.Select("id").Where("name = ?", p.Name).First(&existing).Error
	switch {
	case err == nil:
		return h.db.Model(&configstoreTables.TableProvider{}).Where("name = ?", p.Name).
			UpdateColumns(map[string]any{"budget_id": budgetID, "rate_limit_id": rlID}).Error
	case errors.Is(err, gorm.ErrRecordNotFound):
		row := configstoreTables.TableProvider{Name: p.Name, BudgetID: budgetID, RateLimitID: rlID, CustomProviderConfig: p.CustomProviderConfig}
		return h.db.Omit(clause.Associations).Create(&row).Error
	default:
		return err
	}
}

// writeVirtualKey writes a key and its child rows: provider configs with their keys, budgets and
// rate limits, MCP configs (creating the MCP clients they name), agent and relay grants (creating
// the agents and relays they name), and its own budgets and rate limit. A key that exists has its
// child rows replaced.
func (h *liveHarness) writeVirtualKey(vk *configstoreTables.TableVirtualKey, listedBudgets map[string]configstoreTables.TableBudget, listedRateLimits map[string]configstoreTables.TableRateLimit) error {
	if err := h.clearVirtualKeyChildren(vk.ID); err != nil {
		return err
	}
	row := *vk
	rlID, err := h.writeRateLimitOf(vk.RateLimitID, vk.RateLimit, listedRateLimits)
	if err != nil {
		return err
	}
	row.RateLimitID = rlID
	if row.OwnerType == nil {
		row.OwnerType, row.OwnerID = configOwnerPair(row.ConfigTeamID, row.ConfigCustomerID, row.ConfigBusinessUnitID)
	}
	if err := h.upsertByID(&row, row.ID); err != nil {
		return err
	}
	for i := range vk.ProviderConfigs {
		pc := vk.ProviderConfigs[i]
		pcRow := pc
		pcRow.VirtualKeyID = vk.ID
		if pcRow.RateLimitID, err = h.writeRateLimitOf(pc.RateLimitID, pc.RateLimit, listedRateLimits); err != nil {
			return err
		}
		if err := h.db.Omit(clause.Associations).Create(&pcRow).Error; err != nil {
			return err
		}
		for _, k := range pc.Keys {
			keyRowID, err := h.ensureProviderKey(pc.Provider, k)
			if err != nil {
				return err
			}
			if err := h.db.Create(&configstoreTables.TableVirtualKeyProviderConfigKey{TableVirtualKeyProviderConfigID: pcRow.ID, TableKeyID: keyRowID}).Error; err != nil {
				return err
			}
		}
		configID := pcRow.ID
		if err := h.writeHeldBudgets(pc.Budgets, listedBudgets, func(b *configstoreTables.TableBudget) { b.ProviderConfigID = &configID }); err != nil {
			return err
		}
	}
	for _, mc := range vk.MCPConfigs {
		clientRowID := mc.MCPClientID
		if mc.MCPClient.ClientID != "" {
			if clientRowID, err = h.ensureMCPClient(mc.MCPClient.ClientID, mc.MCPClient.Name, mc.MCPClient.EndpointSlug, mc.MCPClient.AllowByDefault); err != nil {
				return err
			}
		}
		if err := h.db.Omit(clause.Associations).Create(&configstoreTables.TableVirtualKeyMCPConfig{
			VirtualKeyID: vk.ID, MCPClientID: clientRowID, ToolsToExecute: mc.ToolsToExecute,
		}).Error; err != nil {
			return err
		}
	}
	for _, g := range vk.AgentGrants {
		// The registration exists for the grant's foreign key; whether it is enabled is the
		// fixture's to say, so one created here is then disabled (the column defaults to enabled).
		created := h.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&configstoreTables.TableAgentRegistration{Name: g.AgentName, AgentCardURL: "https://" + g.AgentName + ".example/card"})
		if created.Error != nil {
			return created.Error
		}
		if created.RowsAffected == 1 {
			if err := h.db.Model(&configstoreTables.TableAgentRegistration{}).Where("name = ?", g.AgentName).Update("enabled", false).Error; err != nil {
				return err
			}
		}
		if err := h.db.Omit(clause.Associations).Create(&configstoreTables.TableVirtualKeyAgentGrant{VirtualKeyID: vk.ID, AgentName: g.AgentName}).Error; err != nil {
			return err
		}
	}
	for _, g := range vk.DeclaredRelayConfigs() {
		if err := h.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&configstoreTables.TableRelay{Name: g.RelayName, ConfigJSON: "{}"}).Error; err != nil {
			return err
		}
		if err := h.db.Omit(clause.Associations).Create(&configstoreTables.TableVirtualKeyRelayGrant{VirtualKeyID: vk.ID, RelayName: g.RelayName, Routes: g.Routes}).Error; err != nil {
			return err
		}
	}
	id := vk.ID
	return h.writeHeldBudgets(vk.Budgets, listedBudgets, func(b *configstoreTables.TableBudget) { b.VirtualKeyID = &id })
}

// clearVirtualKeyChildren deletes a key's provider configs (with their key links and budgets), MCP
// configs, grants and own budgets, so writeVirtualKey can write them afresh.
func (h *liveHarness) clearVirtualKeyChildren(id string) error {
	var configIDs []uint
	if err := h.db.Model(&configstoreTables.TableVirtualKeyProviderConfig{}).Where("virtual_key_id = ?", id).Pluck("id", &configIDs).Error; err != nil {
		return err
	}
	if len(configIDs) > 0 {
		if err := h.db.Where("table_virtual_key_provider_config_id IN ?", configIDs).Delete(&configstoreTables.TableVirtualKeyProviderConfigKey{}).Error; err != nil {
			return err
		}
		if err := h.db.Where("provider_config_id IN ?", configIDs).Delete(&configstoreTables.TableBudget{}).Error; err != nil {
			return err
		}
	}
	for _, model := range []any{
		&configstoreTables.TableVirtualKeyProviderConfig{}, &configstoreTables.TableVirtualKeyMCPConfig{},
		&configstoreTables.TableVirtualKeyAgentGrant{}, &configstoreTables.TableVirtualKeyRelayGrant{}, &configstoreTables.TableBudget{},
	} {
		if err := h.db.Where("virtual_key_id = ?", id).Delete(model).Error; err != nil {
			return err
		}
	}
	return nil
}

// ensureProviderKey returns the row ID of the provider key with k's key ID, creating it (and its
// provider row) when it does not exist.
func (h *liveHarness) ensureProviderKey(provider string, k configstoreTables.TableKey) (uint, error) {
	var row configstoreTables.TableKey
	err := h.db.Select("id").Where("key_id = ?", k.KeyID).First(&row).Error
	if err == nil {
		return row.ID, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, err
	}
	var p configstoreTables.TableProvider
	err = h.db.Select("id").Where("name = ?", provider).First(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		p = configstoreTables.TableProvider{Name: provider}
		err = h.db.Omit(clause.Associations).Create(&p).Error
	}
	if err != nil {
		return 0, err
	}
	name := k.Name
	if name == "" {
		name = k.KeyID
	}
	key := configstoreTables.TableKey{
		Name: name, KeyID: k.KeyID, ProviderID: p.ID, Provider: provider, Value: *schemas.NewSecretVar("sk-" + k.KeyID),
		ModelsJSON: k.ModelsJSON,
	}
	if err := h.db.Omit(clause.Associations).Create(&key).Error; err != nil {
		return 0, err
	}
	return key.ID, nil
}

// saveBudget writes a budget's row, keeping the creation time the fixture gave it: a rolling
// budget's windows are anchored on it, and a zero one anchors them on the last reset.
// A fixture with no reset duration, which the row's validation refuses, is written with a
// placeholder that is then cleared, so the row holds what the fixture says.
func (h *liveHarness) saveBudget(b configstoreTables.TableBudget) error {
	createdAt, resetDuration := b.CreatedAt, b.ResetDuration
	if resetDuration == "" {
		b.ResetDuration = "1h"
	}
	if err := h.upsertByID(&b, b.ID); err != nil {
		return err
	}
	return h.db.Model(&configstoreTables.TableBudget{}).Where("id = ?", b.ID).
		UpdateColumns(map[string]any{"created_at": createdAt, "reset_duration": resetDuration}).Error
}

// saveRateLimit writes a rate limit's row, keeping its creation time as saveBudget does. Limits the
// row's validation refuses (a zero maximum, a maximum with no window) are written with placeholders
// that are then replaced by the fixture's values, so the row holds what the fixture says.
func (h *liveHarness) saveRateLimit(rl configstoreTables.TableRateLimit) error {
	exact := map[string]any{
		"created_at":             rl.CreatedAt,
		"token_max_limit":        rl.TokenMaxLimit,
		"token_reset_duration":   rl.TokenResetDuration,
		"request_max_limit":      rl.RequestMaxLimit,
		"request_reset_duration": rl.RequestResetDuration,
	}
	one, window := int64(1), "1m"
	if rl.TokenMaxLimit != nil {
		if *rl.TokenMaxLimit <= 0 {
			rl.TokenMaxLimit = &one
		}
		if rl.TokenResetDuration == nil {
			rl.TokenResetDuration = &window
		}
	}
	if rl.RequestMaxLimit != nil {
		if *rl.RequestMaxLimit <= 0 {
			rl.RequestMaxLimit = &one
		}
		if rl.RequestResetDuration == nil {
			rl.RequestResetDuration = &window
		}
	}
	if err := h.upsertByID(&rl, rl.ID); err != nil {
		return err
	}
	return h.db.Model(&configstoreTables.TableRateLimit{}).Where("id = ?", rl.ID).UpdateColumns(exact).Error
}

// upsertByID creates row, or updates every column of the row with this ID when it exists, without
// touching associations. Hooks run either way.
func (h *liveHarness) upsertByID(row any, id string) error {
	var n int64
	if err := h.db.Model(row).Where("id = ?", id).Count(&n).Error; err != nil {
		return err
	}
	if n == 0 {
		return h.db.Omit(clause.Associations).Create(row).Error
	}
	return h.db.Model(row).Select("*").Omit(clause.Associations).Updates(row).Error
}

// budgetHolderCount is how many holders a budget row names: its holder columns, or else its owner
// pair.
func budgetHolderCount(b *configstoreTables.TableBudget) int {
	n := 0
	for _, p := range []*string{b.VirtualKeyID, b.ModelConfigID} {
		if p != nil {
			n++
		}
	}
	if b.ProviderConfigID != nil {
		n++
	}
	if n == 0 && b.OwnerType != nil && b.OwnerID != nil {
		n++
	}
	return n
}

// clearBudgetHolders clears every holder column and the owner pair of a budget row.
func clearBudgetHolders(b *configstoreTables.TableBudget) {
	b.VirtualKeyID, b.ModelConfigID, b.ProviderConfigID = nil, nil, nil
	b.OwnerType, b.OwnerID = nil, nil
	b.ConfigTeamID, b.ConfigCustomerID, b.ConfigBusinessUnitID = nil, nil, nil
}

// virtualKeyRecord builds the record the live store would hold for vk from its table struct alone,
// for tests that hand a key straight to a function rather than resolving it from the store, with
// the given virtual MCPs assigned. Its grant set is interned in live, as a read of the key would.
// Budget IDs are taken from vk's nested budgets.
func virtualKeyRecord(live *livestore.Store, vk *configstoreTables.TableVirtualKey, virtualMCPIDs ...uint) *registry.VirtualKey {
	if vk == nil {
		return nil
	}
	clone := *vk
	clone.ProviderConfigs = slices.Clone(vk.ProviderConfigs)
	budgetIDs := make([]string, 0, len(vk.Budgets))
	for _, b := range vk.Budgets {
		budgetIDs = append(budgetIDs, b.ID)
	}
	rec := registry.VirtualKeyFromTable(&clone, budgetIDs, virtualMCPIDs)
	if rec.RateLimitID == "" && vk.RateLimit != nil {
		rec.RateLimitID = vk.RateLimit.ID
	}
	return rec
}

// fixtureStore is a governance store over a live store holding fixture's providers and MCP clients
// and no governance rows, for tests that hand keys to the store directly.
func fixtureStore(t testing.TB, fixture *liveFixture) *LocalGovernanceStore {
	t.Helper()
	return newLiveHarness(t, &configstore.GovernanceConfig{}, fixture).mustGovernanceStore(NewMockLogger(), nil)
}

// storedVirtualKey returns the record store holds for the key with this ID, failing the test when
// there is none.
func storedVirtualKey(t testing.TB, store *LocalGovernanceStore, id string) *registry.VirtualKey {
	t.Helper()
	rec, ok := store.live.Collections.VirtualKeys.Get(id)
	if !ok {
		t.Fatalf("virtual key %s is not in the live store", id)
	}
	return rec
}

// storedGrantSet returns the grant set of the key store holds with this ID, failing the test when
// there is no such key or it holds no set.
func storedGrantSet(t testing.TB, store *LocalGovernanceStore, id string) *registry.GrantSet {
	t.Helper()
	set := storedVirtualKey(t, store, id).Grants
	if set == nil {
		t.Fatalf("virtual key %s holds no grant set", id)
	}
	return set
}
