package handlers

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/relay"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// deleteReadFailures fails a database's reads while armed: left below zero fails every read.
type deleteReadFailures struct {
	left atomic.Int32
}

// install registers the failures on db's query callbacks.
func (f *deleteReadFailures) install(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:delete_read_failures", func(tx *gorm.DB) {
		for {
			left := f.left.Load()
			if left == 0 {
				return
			}
			if left < 0 || f.left.CompareAndSwap(left, left-1) {
				break
			}
		}
		_ = tx.AddError(errors.New("sql: database is closed"))
	}))
}

// errDeleteContractStep is the failure a manager whose removal read nothing reports after it, as a
// removal whose plugin is not loaded does.
var errDeleteContractStep = errors.New("plugin not loaded")

// deleteContractEnv is a config store and a live store loaded from it, with managers that make
// memory follow a delete the way the server does: the deleted record is removed in one refresh,
// through which the live store follows its links.
type deleteContractEnv struct {
	config *lib.Config
	store  configstore.ConfigStore
	live   *livestore.Store
	reads  *deleteReadFailures
	// fail makes the manager call fail after the commit: the re-reads of the records naming the
	// deleted one find the database unreadable, and a call that read nothing reports
	// errDeleteContractStep once its removal stands.
	fail bool
	// calls counts manager calls.
	calls int
}

// newDeleteContractEnv seeds a fresh config store with seed and loads a live store from it.
func newDeleteContractEnv(t *testing.T, seed func(t *testing.T, ctx context.Context, store configstore.ConfigStore)) *deleteContractEnv {
	t.Helper()
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	ctx := context.Background()
	store := setupPricingOverrideHandlerStore(t)
	if seed != nil {
		seed(t, ctx, store)
	}
	config := libtest.WithSettings(t, &lib.Config{ConfigStore: store}, libtest.Settings{Client: &configstore.ClientConfig{}})
	live := liveStoreForTest(t)
	require.NoError(t, config.AttachLiveStore(live))
	require.NoError(t, live.LoadAll(ctx, store.DB()))
	e := &deleteContractEnv{config: config, store: store, live: live, reads: &deleteReadFailures{}}
	e.reads.install(t, store.DB())
	return e
}

// refresh is the memory work of every manager call a delete route makes: refs in one refresh, with
// a failure after the commit when fail is set.
func (e *deleteContractEnv) refresh(ctx context.Context, refs ...livestore.Ref) error {
	e.calls++
	quick := livestore.RetryErrors(1, time.Millisecond)
	if !e.fail {
		return lib.RefreshLiveStore(ctx, e.live, refs, quick)
	}
	e.reads.left.Store(-1)
	defer e.reads.left.Store(0)
	if err := lib.RefreshLiveStore(ctx, e.live, refs, quick); err != nil {
		return err
	}
	return &lib.SavedNotAppliedError{Err: errDeleteContractStep}
}

// removeRef is the Remove ref of one record.
func removeRef(kind livestore.Kind, id string) livestore.Ref {
	return livestore.Ref{Kind: kind, ID: id, Remove: true}
}

// deleteContractGovernance is the governance manager of the delete routes.
type deleteContractGovernance struct {
	pricingOverrideTestGovernanceManager
	e *deleteContractEnv
}

// RemoveVirtualKey drops the key.
func (g deleteContractGovernance) RemoveVirtualKey(ctx context.Context, id string) error {
	return g.e.refresh(ctx, removeRef(livestore.KindVirtualKey, id))
}

// RemoveEntity drops the record.
func (g deleteContractGovernance) RemoveEntity(ctx context.Context, entityType, id string) error {
	return g.e.refresh(ctx, removeRef(livestore.KindEntity, registry.EntityKey(entityType, id)))
}

// RemoveEntityLink drops the link and re-reads the record it placed.
func (g deleteContractGovernance) RemoveEntityLink(ctx context.Context, linkID, childType, childID string) error {
	return g.e.refresh(ctx, removeRef(livestore.KindEntityLink, linkID), livestore.Ref{Kind: livestore.KindEntity, ID: registry.EntityKey(childType, childID)})
}

// RemoveModelConfig drops the model config.
func (g deleteContractGovernance) RemoveModelConfig(ctx context.Context, id string) error {
	return g.e.refresh(ctx, removeRef(livestore.KindModelConfig, id))
}

// RemovePricingOverride drops the pricing override.
func (g deleteContractGovernance) RemovePricingOverride(ctx context.Context, id string) error {
	return g.e.refresh(ctx, removeRef(livestore.KindPricingOverride, id))
}

// RemoveVirtualMCP drops the Virtual MCP.
func (g deleteContractGovernance) RemoveVirtualMCP(ctx context.Context, id uint) error {
	return g.e.refresh(ctx, removeRef(livestore.KindVirtualMCP, registry.VirtualMCPKey(id)))
}

// deleteContractMCP is the MCP manager of the MCP client delete route.
type deleteContractMCP struct {
	MCPManager
	e *deleteContractEnv
}

// RemoveMCPClient drops the client.
func (m deleteContractMCP) RemoveMCPClient(ctx context.Context, id string) error {
	return m.e.refresh(ctx, removeRef(livestore.KindMCPClient, id))
}

// deleteContractProviders is the provider manager of the provider and provider key delete routes.
type deleteContractProviders struct {
	ProviderManager
	e *deleteContractEnv
}

// RemoveProvider drops the provider.
func (p deleteContractProviders) RemoveProvider(ctx context.Context, provider schemas.ModelProvider) error {
	return p.e.refresh(ctx, removeRef(livestore.KindProvider, string(provider)))
}

// RemoveProviderKey drops the key; the live store re-reads the keys that granted it.
func (p deleteContractProviders) RemoveProviderKey(ctx context.Context, _ schemas.ModelProvider, keyID string) error {
	return p.e.refresh(ctx, removeRef(livestore.KindProviderKey, keyID))
}

// deleteContractRouting is the routing manager of the model router delete route.
type deleteContractRouting struct {
	RoutingManager
	e *deleteContractEnv
}

// RemoveModelRouter drops the router.
func (r deleteContractRouting) RemoveModelRouter(ctx context.Context, id string) error {
	return r.e.refresh(ctx, removeRef(livestore.KindModelRouter, id))
}

// deleteContractWebhooks is the webhook manager of the webhook delete route.
type deleteContractWebhooks struct {
	WebhookEndpointManager
	e *deleteContractEnv
}

// RemoveWebhookEndpoint drops the endpoint.
func (w deleteContractWebhooks) RemoveWebhookEndpoint(ctx context.Context, id string) error {
	return w.e.refresh(ctx, removeRef(livestore.KindWebhookEndpoint, id))
}

// deleteContractRelays is the relay manager of the relay delete route.
type deleteContractRelays struct {
	e *deleteContractEnv
}

// ValidateRelay is not reached by a delete.
func (deleteContractRelays) ValidateRelay(*schemas.RelayConfig) error {
	return errors.New("not reached by a delete")
}

// ReloadRelay is not reached by a delete.
func (deleteContractRelays) ReloadRelay(context.Context, string, ...livestore.RefreshOption) error {
	return errors.New("not reached by a delete")
}

// ServeRelay is not reached by a delete.
func (deleteContractRelays) ServeRelay(*schemas.BifrostContext, relay.Request) (*relay.Result, *schemas.BifrostError) {
	return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "not reached by a delete"}}
}

// RemoveRelay drops the relay; the keys that granted it are re-read through the grant link.
func (r deleteContractRelays) RemoveRelay(ctx context.Context, name string) error {
	return r.e.refresh(ctx, removeRef(livestore.KindRelay, name))
}

// deleteContractPrompts is the prompt manager of the folder and prompt version delete routes.
type deleteContractPrompts struct {
	e *deleteContractEnv
}

// ReloadPrompts refreshes the named prompts.
func (p deleteContractPrompts) ReloadPrompts(ctx context.Context, promptIDs []string, _ ...livestore.RefreshOption) error {
	refs := make([]livestore.Ref, 0, len(promptIDs))
	for _, id := range promptIDs {
		refs = append(refs, livestore.Ref{Kind: livestore.KindPrompt, ID: id})
	}
	return p.e.refresh(ctx, refs...)
}

// RemovePrompt drops the prompt.
func (p deleteContractPrompts) RemovePrompt(ctx context.Context, id string) error {
	return p.e.refresh(ctx, removeRef(livestore.KindPrompt, id))
}

// ReloadPromptFolder refreshes the folder.
func (p deleteContractPrompts) ReloadPromptFolder(ctx context.Context, id string, _ ...livestore.RefreshOption) error {
	return p.e.refresh(ctx, livestore.Ref{Kind: livestore.KindFolder, ID: id})
}

// RemovePromptFolder drops the folder.
func (p deleteContractPrompts) RemovePromptFolder(ctx context.Context, id string) error {
	return p.e.refresh(ctx, removeRef(livestore.KindFolder, id))
}

// seedVirtualKey commits a virtual key owned by the record of ownerType named ownerID, or by none
// when ownerID is empty.
func seedVirtualKey(t *testing.T, ctx context.Context, store configstore.ConfigStore, id, ownerType, ownerID string) {
	t.Helper()
	vk := &configstoreTables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: schemas.Ptr(true)}
	if ownerID != "" {
		vk.OwnerType, vk.OwnerID = &ownerType, &ownerID
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))
}

// seedRecord commits a record of entityType.
func seedRecord(t *testing.T, ctx context.Context, store configstore.ConfigStore, entityType, id, name string) {
	t.Helper()
	require.NoError(t, store.CreateEntity(ctx, &configstoreTables.TableEntity{EntityType: entityType, ID: id, Name: name, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
}

// heldRecord reports whether the live store holds the record.
func heldRecord(e *deleteContractEnv, entityType, id string) bool {
	_, ok := e.live.Collections.Entities.Get(registry.EntityKey(entityType, id))
	return ok
}

// deleteContractVirtualMCPID is the ID the Virtual MCP rows are seeded under.
const deleteContractVirtualMCPID = 7

// deleteContractRoute is one delete route checked by TestDeleteRoutesFollowTheDeleteRule.
type deleteContractRoute struct {
	name  string
	noun  string // the change SendReloadFailure names
	event string // the audit event the delete records
	ok    int    // the status a successful delete answers; 200 when unset
	// seed commits the row the route deletes and any record naming it, before the live store loads.
	seed func(t *testing.T, ctx context.Context, store configstore.ConfigStore)
	// call runs the route against the seeded row.
	call func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx)
	// held reports whether memory holds the deleted record.
	held func(e *deleteContractEnv) bool
	// names, when set, reports whether a record memory holds still names the deleted one: the
	// record the route seeds to name it, which the live store re-reads through its link. That
	// record missing from memory counts as naming it, so a delete that drops it fails the check.
	names func(e *deleteContractEnv) bool
	// stored reports whether the database still holds the deleted row.
	stored func(t *testing.T, e *deleteContractEnv) bool
	// drop deletes the row from the database alone, as a delete elsewhere does.
	drop func(t *testing.T, e *deleteContractEnv)
	// part marks a row that is part of another record, which its delete updates: when the re-read of
	// that record fails, memory keeps it as it was.
	part bool
}

// deleteContractRoutes lists every delete route the rule covers that a handler test can drive
// with these managers.
func deleteContractRoutes() []deleteContractRoute {
	governance := func(e *deleteContractEnv) *GovernanceHandler {
		return &GovernanceHandler{configStore: e.store, manager: deleteContractGovernance{e: e}}
	}
	routing := func(e *deleteContractEnv) *RoutingHandler {
		return &RoutingHandler{configStore: e.store, manager: deleteContractRouting{e: e}}
	}
	exists := func(err error) bool { return err == nil }
	return []deleteContractRoute{
		{
			name: "virtual key", noun: "Virtual key deleted", event: "virtual_key.deleted",
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				seedVirtualKey(t, ctx, store, "vk-del", "", "")
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("vk_id", "vk-del")
				governance(e).deleteVirtualKey(ctx)
			},
			held: func(e *deleteContractEnv) bool { _, ok := e.live.Collections.VirtualKeys.Get("vk-del"); return ok },
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				_, err := e.store.GetVirtualKey(context.Background(), "vk-del")
				return exists(err)
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeleteVirtualKey(context.Background(), "vk-del"))
			},
		},
		{
			name: "team", noun: "Team deleted", event: "team.deleted",
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				seedRecord(t, ctx, store, configstoreTables.EntityTypeTeam, "team-del", "Deleted team")
				seedVirtualKey(t, ctx, store, "vk-team", configstoreTables.EntityTypeTeam, "team-del")
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("entity_type", configstoreTables.EntityTypeTeam)
				ctx.SetUserValue("entity_id", "team-del")
				governance(e).deleteEntity(ctx)
			},
			held: func(e *deleteContractEnv) bool { return heldRecord(e, configstoreTables.EntityTypeTeam, "team-del") },
			names: func(e *deleteContractEnv) bool {
				vk, _ := e.live.Collections.VirtualKeys.Get("vk-team")
				return vk.OwnerID == "team-del"
			},
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				_, err := e.store.GetEntity(context.Background(), configstoreTables.EntityTypeTeam, "team-del")
				return exists(err)
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeleteEntity(context.Background(), configstoreTables.EntityTypeTeam, "team-del"))
			},
		},
		{
			name: "customer", noun: "Customer deleted", event: "customer.deleted",
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				seedRecord(t, ctx, store, configstoreTables.EntityTypeCustomer, "cust-del", "Deleted customer")
				seedRecord(t, ctx, store, configstoreTables.EntityTypeTeam, "team-cust", "Customer team")
				require.NoError(t, store.UpsertEntityLink(ctx, &configstoreTables.TableEntityLink{
					ChildType: configstoreTables.EntityTypeTeam, ChildID: "team-cust", ParentType: configstoreTables.EntityTypeCustomer, ParentID: "cust-del",
					IsPrimary: true, Source: "api", CreatedAt: time.Now(),
				}))
				seedVirtualKey(t, ctx, store, "vk-cust", configstoreTables.EntityTypeCustomer, "cust-del")
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("entity_type", configstoreTables.EntityTypeCustomer)
				ctx.SetUserValue("entity_id", "cust-del")
				governance(e).deleteEntity(ctx)
			},
			held: func(e *deleteContractEnv) bool {
				return heldRecord(e, configstoreTables.EntityTypeCustomer, "cust-del")
			},
			names: func(e *deleteContractEnv) bool {
				vk, _ := e.live.Collections.VirtualKeys.Get("vk-cust")
				linked := false
				e.live.Collections.EntityLinks.Range(func(l *registry.EntityLink) bool {
					linked = linked || l.ParentID == "cust-del"
					return !linked
				})
				return vk.OwnerID == "cust-del" || linked
			},
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				_, err := e.store.GetEntity(context.Background(), configstoreTables.EntityTypeCustomer, "cust-del")
				return exists(err)
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeleteEntity(context.Background(), configstoreTables.EntityTypeCustomer, "cust-del"))
			},
		},
		{
			name: "entity link", noun: "Link deleted", event: "team.customer_detached",
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				seedRecord(t, ctx, store, configstoreTables.EntityTypeCustomer, "cust-link", "Linked customer")
				seedRecord(t, ctx, store, configstoreTables.EntityTypeTeam, "team-link", "Linked team")
				require.NoError(t, store.UpsertEntityLink(ctx, &configstoreTables.TableEntityLink{
					ChildType: configstoreTables.EntityTypeTeam, ChildID: "team-link", ParentType: configstoreTables.EntityTypeCustomer, ParentID: "cust-link",
					IsPrimary: true, Source: "api", CreatedAt: time.Now(),
				}))
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("entity_type", configstoreTables.EntityTypeTeam)
				ctx.SetUserValue("entity_id", "team-link")
				ctx.SetUserValue("parent_type", configstoreTables.EntityTypeCustomer)
				ctx.SetUserValue("parent_id", "cust-link")
				governance(e).deleteEntityLink(ctx)
			},
			held: func(e *deleteContractEnv) bool {
				held := false
				e.live.Collections.EntityLinks.Range(func(l *registry.EntityLink) bool {
					held = held || (l.ChildID == "team-link" && l.ParentID == "cust-link")
					return !held
				})
				return held
			},
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				links, err := e.store.GetEntityLinks(context.Background(), configstore.EntityLinksQueryParams{
					ChildType: configstoreTables.EntityTypeTeam, ChildID: "team-link", ParentType: configstoreTables.EntityTypeCustomer, ParentID: "cust-link",
				})
				require.NoError(t, err)
				return len(links) > 0
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeleteEntityLink(context.Background(), configstoreTables.EntityTypeTeam, "team-link", configstoreTables.EntityTypeCustomer, "cust-link"))
			},
		},
		{
			name: "model config", noun: "Model config deleted", event: "model_config.deleted",
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				require.NoError(t, store.CreateModelConfig(ctx, &configstoreTables.TableModelConfig{ID: "mc-del", ModelName: "gpt-4o"}))
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("mc_id", "mc-del")
				governance(e).deleteModelConfig(ctx)
			},
			held: func(e *deleteContractEnv) bool { _, ok := e.live.Collections.ModelConfigs.Get("mc-del"); return ok },
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				_, err := e.store.GetModelConfigByID(context.Background(), "mc-del")
				return exists(err)
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeleteModelConfig(context.Background(), "mc-del"))
			},
		},
		{
			name: "provider governance", noun: "Provider governance deleted", event: "provider_governance.deleted",
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				require.NoError(t, store.AddProvider(ctx, schemas.OpenAI, configstore.ProviderConfig{}))
				require.NoError(t, store.CreateModelConfig(ctx, &configstoreTables.TableModelConfig{ID: "mc-provider", ModelName: configstoreTables.ModelConfigAllModels, Provider: schemas.Ptr("openai")}))
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("provider_name", "openai")
				governance(e).deleteProviderGovernance(ctx)
			},
			held: func(e *deleteContractEnv) bool {
				_, ok := e.live.Collections.ModelConfigs.Get("mc-provider")
				return ok
			},
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				_, err := e.store.GetModelConfigByID(context.Background(), "mc-provider")
				return exists(err)
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeleteModelConfig(context.Background(), "mc-provider"))
			},
		},
		{
			name: "pricing override", noun: "Pricing override deleted", event: "pricing_override.deleted",
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				now := time.Now().UTC()
				require.NoError(t, store.CreatePricingOverride(ctx, &configstoreTables.TablePricingOverride{
					ID: "override-del", Name: "Deleted override", ScopeKind: string(modelcatalog.ScopeKindGlobal),
					MatchType: string(modelcatalog.MatchTypeExact), Pattern: "gpt-4.1", CreatedAt: now, UpdatedAt: now,
					PricingPatchJSON: `{"input_cost_per_token":1}`, RequestTypes: []schemas.RequestType{schemas.ChatCompletionRequest},
				}))
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("id", "override-del")
				governance(e).deletePricingOverride(ctx)
			},
			held: func(e *deleteContractEnv) bool {
				_, ok := e.live.Collections.PricingOverrides.Get("override-del")
				return ok
			},
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				_, err := e.store.GetPricingOverrideByID(context.Background(), "override-del")
				return exists(err)
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeletePricingOverride(context.Background(), "override-del"))
			},
		},
		{
			name: "model router", noun: "Model router deleted", event: "model_router.deleted",
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				require.NoError(t, store.CreateModelRouter(ctx, &configstore.ModelRouter{ID: "router-del", Name: "Deleted router", ComplexityAnalyzerConfig: configstore.ComplexityAnalyzerConfig{
					Keywords: configstore.ComplexityEditableKeywordConfig{
						SimpleKeywords: []string{"hello"}, MediumKeywords: []string{"api"}, ComplexKeywords: []string{"tradeoffs"},
					},
				}}))
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("router_id", "router-del")
				routing(e).deleteModelRouter(ctx)
			},
			held: func(e *deleteContractEnv) bool { _, ok := e.live.Collections.ModelRouters.Get("router-del"); return ok },
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				_, err := e.store.GetModelRouter(context.Background(), "router-del")
				return exists(err)
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeleteModelRouter(context.Background(), "router-del"))
			},
		},
		{
			name: "webhook", noun: "Webhook deleted", event: "webhook.deleted",
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				require.NoError(t, store.CreateWebhookEndpoint(ctx, &configstoreTables.TableWebhookEndpoint{
					ID: "hook-del", Name: "Deleted hook", URL: "https://hooks.example/endpoint",
					Secret: schemas.NewSecretVar("whsec-test"),
				}))
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("id", "hook-del")
				(&WebhookHandler{store: e.config, manager: deleteContractWebhooks{e: e}}).deleteWebhookEndpoint(ctx)
			},
			held: func(e *deleteContractEnv) bool {
				_, ok := e.live.Collections.WebhookEndpoints.Get("hook-del")
				return ok
			},
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				_, err := e.store.GetWebhookEndpointByID(context.Background(), "hook-del")
				return exists(err)
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeleteWebhookEndpoint(context.Background(), "hook-del"))
			},
		},
		{
			name: "virtual MCP", noun: "Virtual MCP deleted", event: "virtual_mcp.deleted",
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				require.NoError(t, store.CreateVirtualMCP(ctx, &configstoreTables.TableVirtualMCP{ID: deleteContractVirtualMCPID, Name: "research", Enabled: true}))
				seedVirtualKey(t, ctx, store, "vk-vmcp", "", "")
				require.NoError(t, store.AttachVirtualMCPToVirtualKey(ctx, deleteContractVirtualMCPID, "vk-vmcp"))
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("id", strconv.Itoa(deleteContractVirtualMCPID))
				(&VirtualMCPHandler{store: e.config, governanceManager: deleteContractGovernance{e: e}, logger: &mockLogger{}}).deleteVirtualMCP(ctx)
			},
			held: func(e *deleteContractEnv) bool {
				_, ok := e.live.Collections.VirtualMCPs.Get(registry.VirtualMCPKey(deleteContractVirtualMCPID))
				return ok
			},
			names: func(e *deleteContractEnv) bool {
				vk, _ := e.live.Collections.VirtualKeys.Get("vk-vmcp")
				return slices.Contains(registry.GrantedVirtualMCPs(vk.Grants), registry.VirtualMCPKey(deleteContractVirtualMCPID))
			},
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				_, err := e.store.GetVirtualMCPByID(context.Background(), deleteContractVirtualMCPID)
				return exists(err)
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeleteVirtualMCP(context.Background(), deleteContractVirtualMCPID))
			},
		},
		{
			name: "MCP client", noun: "MCP client deleted", event: "mcp_client.deleted",
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				require.NoError(t, store.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
					ID: "mcp-del", Name: "deleted_client", ConnectionType: schemas.MCPConnectionTypeHTTP,
					ConnectionString: schemas.NewSecretVar("https://example.invalid/mcp"),
				}, nil))
				row, err := store.GetMCPClientByID(ctx, "mcp-del")
				require.NoError(t, err)
				seedVirtualKey(t, ctx, store, "vk-mcp", "", "")
				require.NoError(t, store.CreateVirtualKeyMCPConfig(ctx, &configstoreTables.TableVirtualKeyMCPConfig{VirtualKeyID: "vk-mcp", MCPClientID: row.ID, ToolsToExecute: []string{"*"}}))
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("id", "mcp-del")
				(&MCPHandler{store: e.config, manager: deleteContractMCP{e: e}, governanceManager: deleteContractGovernance{e: e}}).deleteMCPClient(ctx)
			},
			held: func(e *deleteContractEnv) bool { _, ok := e.live.Collections.MCPClients.Get("mcp-del"); return ok },
			names: func(e *deleteContractEnv) bool {
				vk, _ := e.live.Collections.VirtualKeys.Get("vk-mcp")
				return slices.Contains(registry.GrantedMCPClients(vk.Grants), "mcp-del")
			},
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				_, err := e.store.GetMCPClientByID(context.Background(), "mcp-del")
				return exists(err)
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeleteMCPClientConfig(context.Background(), "mcp-del"))
			},
		},
		{
			name: "provider", noun: "Provider deleted", event: "provider.deleted",
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				require.NoError(t, store.AddProvider(ctx, schemas.OpenAI, configstore.ProviderConfig{}))
				seedVirtualKey(t, ctx, store, "vk-provider", "", "")
				require.NoError(t, store.CreateVirtualKeyProviderConfig(ctx, &configstoreTables.TableVirtualKeyProviderConfig{VirtualKeyID: "vk-provider", Provider: "openai"}))
				require.NoError(t, store.CreateModelConfig(ctx, &configstoreTables.TableModelConfig{ID: "mc-openai", ModelName: "gpt-4o", Provider: schemas.Ptr("openai")}))
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("provider", "openai")
				(&ProviderHandler{config: e.config, manager: deleteContractProviders{e: e}}).deleteProvider(ctx)
			},
			held: func(e *deleteContractEnv) bool {
				_, provider := e.live.Collections.Providers.Get("openai")
				_, modelConfig := e.live.Collections.ModelConfigs.Get("mc-openai")
				return provider || modelConfig
			},
			names: func(e *deleteContractEnv) bool {
				vk, _ := e.live.Collections.VirtualKeys.Get("vk-provider")
				return slices.Contains(registry.GrantedProviders(vk.Grants), "openai")
			},
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				_, err := e.store.GetProvider(context.Background(), schemas.OpenAI)
				return exists(err)
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeleteProvider(context.Background(), schemas.OpenAI))
			},
		},
		{
			name: "provider key", noun: "Provider key deleted", event: "provider_key.deleted",
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				require.NoError(t, store.AddProvider(ctx, schemas.OpenAI, configstore.ProviderConfig{}))
				for _, id := range []string{"k-del", "k-kept"} {
					require.NoError(t, store.CreateProviderKey(ctx, schemas.OpenAI, schemas.Key{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-" + id), Models: schemas.WhiteList{"*"}, Weight: 1}))
				}
				seedVirtualKey(t, ctx, store, "vk-key", "", "")
				db := store.DB()
				var key configstoreTables.TableKey
				require.NoError(t, db.Where("key_id = ?", "k-del").First(&key).Error)
				pc := configstoreTables.TableVirtualKeyProviderConfig{VirtualKeyID: "vk-key", Provider: "openai"}
				require.NoError(t, db.Omit(clause.Associations).Create(&pc).Error)
				require.NoError(t, db.Omit(clause.Associations).Create(&configstoreTables.TableVirtualKeyProviderConfigKey{TableVirtualKeyProviderConfigID: pc.ID, TableKeyID: key.ID}).Error)
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("provider", "openai")
				ctx.SetUserValue("key_id", "k-del")
				attachBifrostClient(t, e.config)
				(&ProviderHandler{config: e.config, manager: deleteContractProviders{e: e}}).deleteProviderKey(ctx)
			},
			held: func(e *deleteContractEnv) bool { _, ok := e.live.Collections.ProviderKeys.Get("k-del"); return ok },
			names: func(e *deleteContractEnv) bool {
				vk, _ := e.live.Collections.VirtualKeys.Get("vk-key")
				return slices.Contains(registry.GrantedProviderKeys(vk.Grants), "k-del")
			},
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				var n int64
				require.NoError(t, e.store.DB().Model(&configstoreTables.TableKey{}).Where("key_id = ?", "k-del").Count(&n).Error)
				return n > 0
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeleteProviderKey(context.Background(), schemas.OpenAI, "k-del"))
			},
		},
		{
			name: "prompt folder", noun: "Folder deleted", event: "prompt_folder.deleted",
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				require.NoError(t, store.CreateFolder(ctx, &configstoreTables.TableFolder{ID: "folder-del", Name: "Deleted folder"}))
				require.NoError(t, store.CreatePrompt(ctx, &configstoreTables.TablePrompt{ID: "prompt-in-folder", Name: "In folder", FolderID: schemas.Ptr("folder-del")}))
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("id", "folder-del")
				(&PromptsHandler{store: e.store, manager: deleteContractPrompts{e: e}}).deleteFolder(ctx)
			},
			held: func(e *deleteContractEnv) bool {
				_, ok := e.live.Collections.Prompts.Get("prompt-in-folder")
				return ok
			},
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				_, err := e.store.GetFolderByID(context.Background(), "folder-del")
				return exists(err)
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeleteFolder(context.Background(), "folder-del"))
			},
		},
		{
			name: "prompt version", noun: "Prompt version deleted", event: "prompt_version.deleted", part: true,
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				require.NoError(t, store.CreatePrompt(ctx, &configstoreTables.TablePrompt{ID: "prompt-versions", Name: "Versions"}))
				for i := 0; i < 2; i++ {
					require.NoError(t, store.CreatePromptVersion(ctx, &configstoreTables.TablePromptVersion{PromptID: "prompt-versions", Messages: []configstoreTables.TablePromptVersionMessage{{Message: []byte(`{"role":"system","content":"hi"}`)}}}))
				}
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("id", "2")
				(&PromptsHandler{store: e.store, manager: deleteContractPrompts{e: e}}).deleteVersion(ctx)
			},
			held: func(e *deleteContractEnv) bool {
				_, ok := e.live.Collections.PromptVersions.Get(registry.NumericID(2))
				return ok
			},
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				_, err := e.store.GetPromptVersionByID(context.Background(), 2)
				return exists(err)
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeletePromptVersion(context.Background(), 2))
			},
		},
		{
			name: "relay", noun: "Relay deleted", event: "relay.deleted", ok: fasthttp.StatusNoContent,
			seed: func(t *testing.T, ctx context.Context, store configstore.ConfigStore) {
				require.NoError(t, store.CreateRelay(ctx, &schemas.RelayConfig{
					Name: "relay-del", BaseURL: "https://relay.example.com", Auth: schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer},
					Credential: &schemas.RelayCredential{Value: schemas.NewSecretVar("sk-relay")},
				}, ""))
				require.NoError(t, store.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
					ID: "vk-relay", Name: "vk-relay", Value: *schemas.NewSecretVar("sk-bf-vk-relay"), IsActive: schemas.Ptr(true),
					RelayConfigs: []configstoreTables.TableVirtualKeyRelayGrant{{VirtualKeyID: "vk-relay", RelayName: "relay-del"}},
				}))
			},
			call: func(t *testing.T, e *deleteContractEnv, ctx *fasthttp.RequestCtx) {
				ctx.SetUserValue("name", "relay-del")
				(&RelaysHandler{manager: deleteContractRelays{e: e}, config: e.config}).delete(ctx)
			},
			held: func(e *deleteContractEnv) bool { _, ok := e.live.Collections.Relays.Get("relay-del"); return ok },
			names: func(e *deleteContractEnv) bool {
				vk, ok := e.live.Collections.VirtualKeys.Get("vk-relay")
				return !ok || slices.Contains(registry.GrantedRelays(vk.Grants), "relay-del")
			},
			stored: func(t *testing.T, e *deleteContractEnv) bool {
				_, err := e.store.GetRelay(context.Background(), "relay-del")
				return exists(err)
			},
			drop: func(t *testing.T, e *deleteContractEnv) {
				require.NoError(t, e.store.DeleteRelay(context.Background(), "relay-del"))
			},
		},
	}
}

// TestDeleteRoutesFollowTheDeleteRule checks every delete route against the delete rule: a delete
// removes its record and the live store follows its links, so no record memory holds still names
// it; when the re-read of the records naming it fails after the delete committed, the route answers
// the saved-but-not-loaded 500, the row stays deleted, the deleted record is gone from memory and
// the delete is recorded; when the row is already gone from the database, the route answers 404,
// makes no manager call, records nothing and leaves memory as it is.
func TestDeleteRoutesFollowTheDeleteRule(t *testing.T) {
	for _, route := range deleteContractRoutes() {
		t.Run(route.name+"/a delete", func(t *testing.T) {
			e := newDeleteContractEnv(t, route.seed)
			require.True(t, route.held(e), "memory holds the record before the delete")
			if route.names != nil {
				require.True(t, route.names(e), "fixture check: a record in memory names the deleted one")
			}
			ctx := newTestRequestCtx("")
			route.call(t, e, ctx)

			want := fasthttp.StatusOK
			if route.ok != 0 {
				want = route.ok
			}
			requireStatus(t, ctx, want)
			requireSingleAuditChange(t, ctx, route.event)
			require.False(t, route.stored(t, e), "the row is deleted")
			require.False(t, route.held(e), "the record leaves memory")
			if route.names != nil {
				require.False(t, route.names(e), "the record naming the deleted one is re-read without it")
			}
		})
		t.Run(route.name+"/a failed re-read after the commit", func(t *testing.T) {
			e := newDeleteContractEnv(t, route.seed)
			require.True(t, route.held(e), "memory holds the record before the delete")
			e.fail = true
			ctx := newTestRequestCtx("")
			route.call(t, e, ctx)
			e.reads.left.Store(0)

			requireSavedNotLoaded(t, ctx, route.noun)
			requireSingleAuditChange(t, ctx, route.event)
			require.False(t, route.stored(t, e), "the delete stays")
			require.Equal(t, route.part, route.held(e), "a record of its own is removed whatever the re-read returned")
		})
		t.Run(route.name+"/a row already gone", func(t *testing.T) {
			e := newDeleteContractEnv(t, route.seed)
			route.drop(t, e)
			ctx := newTestRequestCtx("")
			route.call(t, e, ctx)

			requireStatus(t, ctx, fasthttp.StatusNotFound)
			require.Empty(t, liveAuditChanges(ctx), "nothing was deleted, so nothing is recorded")
			require.Zero(t, e.calls, "memory is not asked to follow a delete that did not happen")
			require.True(t, route.held(e), "memory is left as it is")
		})
	}
}
