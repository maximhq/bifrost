package livestore

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/logstore"
	"gorm.io/gorm"
)

const (
	// KindProvider names the provider collection.
	KindProvider Kind = "provider"
	// KindProviderKey names the provider key collection, whose records are children of providers.
	KindProviderKey Kind = "provider_key"
)

// providerKeyListsTable names the table behind Views.ProviderKeyLists. It is in the store's
// internal range, so no component can create or drop a table under it.
const providerKeyListsTable = internalPrefix + "provider_key_lists"

const routerRankingGroupsTable = internalPrefix + "router_ranking_groups"
const routerRankingGroupsKey = "routers"

// KindMCPClient names the MCP client collection.
const KindMCPClient Kind = "mcp_client"

// KindMCPUserDiscovery names the collection of per-user MCP discoveries, and
// KindMCPUserDiscoveryContent the interned discoveries they hold.
const (
	KindMCPUserDiscovery        Kind = "mcp_user_discovery"
	KindMCPUserDiscoveryContent Kind = "mcp_user_discovery_content"
)

// Governance kinds: virtual keys, the teams and customers they sit under, the budgets and rate
// limits those hold, limits with their windows, the raised caps of consumers on those windows,
// model configs, and virtual MCPs.
const (
	KindVirtualKey    Kind = "virtual_key"
	KindTeam          Kind = "team"
	KindCustomer      Kind = "customer"
	KindBudget        Kind = "budget"
	KindRateLimit     Kind = "rate_limit"
	KindLimit         Kind = "limit"
	KindLimitOverride Kind = "limit_override"
	KindModelConfig   Kind = "model_config"
	KindVirtualMCP    Kind = "virtual_mcp"
)

// KindAgent names the agent-gateway registration collection.
const KindAgent Kind = "agent"

// KindRelay names the relay collection, keyed by relay name.
const KindRelay Kind = "relay"

// KindRelayRoute names the relay route collection, whose records are children of relays.
const KindRelayRoute Kind = "relay_route"

// KindPlugin names the plugin collection, keyed by plugin name.
const KindPlugin Kind = "plugin"

// KindModelRouter names the model router collection.
const KindModelRouter Kind = "model_router"

// KindPricingOverride names the pricing override collection.
const KindPricingOverride Kind = "pricing_override"

// KindWebhookEndpoint names the webhook endpoint collection.
const KindWebhookEndpoint Kind = "webhook_endpoint"

// KindFeatureFlag names the feature flag override collection.
const KindFeatureFlag Kind = "feature_flag"

// KindFolder, KindPrompt and KindPromptVersion name the prompt collections: folders, prompts, and
// their versions with their messages.
const (
	KindFolder        Kind = "folder"
	KindPrompt        Kind = "prompt"
	KindPromptVersion Kind = "prompt_version"
)

// KindGrantSet names the interned grant sets: what keys may use, stored once per content.
const KindGrantSet Kind = "grant_set"

// Settings kinds: each holds one record, under registry.SettingsID, built from the rows the
// config store keeps the settings in. Client settings carry the MCP settings among their columns.
const (
	KindClientSettings    Kind = "client_settings"
	KindFrameworkSettings Kind = "framework_settings"
	KindProxySettings     Kind = "proxy_settings"
	KindAuthSettings      Kind = "auth_settings"
)

// SettingsID is the ID of the one record each settings kind holds.
const SettingsID = registry.SettingsID

// Collections holds the typed collection of each config store table the live store loads. New
// registers every one of them, so a reader takes them from Store.Collections. The record types and
// the reads that load them are in the registry package.
type Collections struct {
	Providers          *Collection[registry.Provider]    // provider settings; their keys are ProviderKeys
	ProviderKeys       *Collection[registry.ProviderKey] // one record per key, children of Providers
	MCPClients         *Collection[registry.MCPClient]
	MCPUserDiscoveries *Collection[registry.MCPUserDiscovery]
	VirtualKeys        *Collection[registry.VirtualKey]
	Teams              *Collection[registry.Team]
	Customers          *Collection[registry.Customer]
	Budgets            *Collection[registry.Budget]
	RateLimits         *Collection[registry.RateLimit]
	Limits             *Collection[registry.Limit]         // every limit, each with its windows
	LimitOverrides     *Collection[registry.LimitOverride] // the raised caps of consumers
	ModelConfigs       *Collection[registry.ModelConfig]
	VirtualMCPs        *Collection[registry.VirtualMCP]
	Agents             *Collection[registry.Agent]
	Relays             *Collection[registry.Relay]  // every relay by name, its secrets decrypted
	Plugins            *Collection[registry.Plugin] // every saved plugin by name, its config decrypted
	ModelRouters       *Collection[registry.ModelRouter]
	// Folders holds every prompt folder; removing one removes the prompts in it.
	Folders *Collection[registry.Folder]
	Prompts *Collection[registry.Prompt]
	// PricingOverrides holds every pricing override; the model catalog prices requests with them.
	PricingOverrides *Collection[registry.PricingOverride]
	// WebhookEndpoints holds every webhook endpoint, by ID and by name, for async job submissions
	// and the delivery worker.
	WebhookEndpoints *Collection[registry.WebhookEndpoint]
	// FeatureFlags holds every saved feature flag override. The flag store (framework/featureflags)
	// lays config.json's pins over them and the code defaults under them; read a flag through it.
	FeatureFlags *Collection[registry.FeatureFlag]
	// PromptVersions holds every prompt version, by prompt and number and as each prompt's latest;
	// a prompt's refresh re-reads its versions and its removal removes them.
	PromptVersions *Collection[registry.PromptVersion]
	// grantSets holds the grant set of every key, once per content; VirtualKey.Grants holds the
	// key's shared copy.
	grantSets *Interned[registry.GrantSet]
	// mcpDiscoveries holds every per-user MCP discovery once per content; a binding's Discovery
	// holds its shared copy.
	mcpDiscoveries *Interned[registry.MCPUserDiscoveryContent]
	// relayRoutes holds every relay route by relay and ID, for the grants that name a route: an edit
	// that drops a route removes its record, which re-reads them.
	relayRoutes *Collection[registry.RelayRoute]
}

// FileRecords returns every record in fc, for LoadRecords: what a gateway without a config store
// loads from config.json.
func (c *Collections) FileRecords(fc *registry.FileRecords) []Record {
	recs := make([]Record, 0, len(fc.Providers)+len(fc.ProviderKeys)+len(fc.VirtualKeys)+len(fc.Teams)+
		len(fc.Customers)+len(fc.Budgets)+len(fc.RateLimits)+len(fc.ModelConfigs)+len(fc.PricingOverrides)+len(fc.Plugins))
	for _, p := range fc.Providers {
		recs = append(recs, Rec(c.Providers, p))
	}
	for _, k := range fc.ProviderKeys {
		recs = append(recs, Rec(c.ProviderKeys, k))
	}
	for _, k := range fc.VirtualKeys {
		recs = append(recs, Rec(c.VirtualKeys, k))
	}
	for _, t := range fc.Teams {
		recs = append(recs, Rec(c.Teams, t))
	}
	for _, cu := range fc.Customers {
		recs = append(recs, Rec(c.Customers, cu))
	}
	for _, b := range fc.Budgets {
		recs = append(recs, Rec(c.Budgets, b))
	}
	for _, r := range fc.RateLimits {
		recs = append(recs, Rec(c.RateLimits, r))
	}
	for _, m := range fc.ModelConfigs {
		recs = append(recs, Rec(c.ModelConfigs, m))
	}
	for _, o := range fc.PricingOverrides {
		recs = append(recs, Rec(c.PricingOverrides, o))
	}
	for _, p := range fc.Plugins {
		recs = append(recs, Rec(c.Plugins, p))
	}
	return recs
}

// Views holds the global derived tables: tables derived only from collections and read by more
// than one component across packages. New creates each one and keeps it current with a subscriber
// on the collections it is derived from, so a reader takes it from Store.Views and never writes
// it. A table one component derives or writes for itself stays with that component.
type Views struct {
	// ProviderKeyLists holds each provider's keys in creation order, keyed by provider name: the
	// keys the request path serves. It is state of KindProvider, so removing a provider drops its
	// entry, and a ProviderKeys subscriber rebuilds a provider's whole list once per publish that
	// changes its keys; a ProviderKeys subscriber registered after New runs after that rebuild. A
	// provider with no keys has no entry. The slice is shared by every reader and must not be
	// changed. Get allocates nothing.
	ProviderKeyLists *Table[string, *[]schemas.Key]
	// One immutable snapshot so a request can keep the same ownership
	// across both ranking periods while another publish replaces it.
	routerRankingGroups *Table[string, logstore.RouterRankingGroups]
}

// RouterRankingGroups returns the shared, read-only mapping of historical
// rule IDs to routers. It is empty when each router owns only its own ID.
func (v *Views) RouterRankingGroups() logstore.RouterRankingGroups {
	groups, _ := v.routerRankingGroups.Get(routerRankingGroupsKey)
	return groups
}

// Singletons holds the typed singleton of each settings kind. New registers every one of them, so a
// reader takes them from Store.Singletons.
type Singletons struct {
	// ClientSettings holds the MCP settings too. A running gateway always has a record: boot loads one,
	// nothing deletes it, and a re-read that finds no row keeps it. A component that reads it refuses a
	// store without one when it is built (ErrNoClientSettings), so its reads need no nil check.
	ClientSettings    *Singleton[configstore.ClientConfig]
	FrameworkSettings *Singleton[tables.TableFrameworkConfig]
	ProxySettings     *Singleton[tables.GlobalProxyConfig]
	AuthSettings      *Singleton[configstore.AuthConfig]
}

// New returns a store with a collection registered for each config store table, a singleton for each
// settings kind and the views derived from them. It loads nothing: LoadAll fills the collections and
// singletons from the database, or LoadRecords from config.json when there is none, and the views
// follow every publish, the load included. A build that adds kinds registers them on the returned
// store before either runs.
// It fails when WithHooks was given a nil hook.
func New(opts ...StoreOption) (*Store, error) {
	var o storeOptions
	for _, opt := range opts {
		opt(&o)
	}
	for i, h := range o.hooks {
		if h == nil {
			return nil, fmt.Errorf("livestore: WithHooks was given a nil hook (hook %d of %d)", i+1, len(o.hooks))
		}
	}
	s := newStore()
	s.kindOptions = o.kinds
	s.hooks = o.hooks
	cols, err := registerCollections(s, &o)
	if err != nil {
		return nil, err
	}
	s.Collections = cols
	if s.Singletons, err = registerSingletons(s); err != nil {
		return nil, err
	}
	lists := newTable[string, *[]schemas.Key](providerKeyListsTable, tableOptions{})
	if err := s.addTable(providerKeyListsTable, lists, KindProvider); err != nil {
		return nil, err
	}
	groups := newTable[string, logstore.RouterRankingGroups](routerRankingGroupsTable, tableOptions{})
	if err := s.addTable(routerRankingGroupsTable, groups, ""); err != nil {
		return nil, err
	}
	s.Views = &Views{ProviderKeyLists: lists, routerRankingGroups: groups}
	cols.ModelRouters.Subscribe(s.rebuildRouterRankingGroups)
	cols.ProviderKeys.Subscribe(s.rebuildProviderKeyLists)
	return s, nil
}

// StoreOption configures the store New returns.
type StoreOption func(*storeOptions)

// GrantReferences links a kind whose records hold a grant set to the kinds the set names:
// providers, provider keys, MCP clients, agents, virtual MCPs, relays and relay routes. Deleting one
// of those deletes the grant rows naming it (a relay edit that drops a route prunes it from them), so
// removing it re-reads the records whose set names it (SetNull).
// Records share interned grant sets, so a removal checks each set once (referencesVia).
func GrantReferences[T any](grants func(*T) *registry.GrantSet) []Option[T] {
	return []Option[T]{
		referencesVia(KindProvider, grants, registry.GrantedProviders, SetNull),
		referencesVia(KindProviderKey, grants, registry.GrantedProviderKeys, SetNull),
		referencesVia(KindMCPClient, grants, registry.GrantedMCPClients, SetNull),
		referencesVia(KindAgent, grants, registry.GrantedAgents, SetNull),
		referencesVia(KindVirtualMCP, grants, registry.GrantedVirtualMCPs, SetNull),
		referencesVia(KindRelay, grants, registry.GrantedRelays, SetNull),
		referencesVia(KindRelayRoute, grants, registry.GrantedRelayRoutes, SetNull),
	}
}

// rowIDString is a row ID as a record's RowID names it: "" for 0, a record with no row.
func rowIDString(id uint) string {
	if id == 0 {
		return ""
	}
	return strconv.FormatUint(uint64(id), 10)
}

// ModelConfigScope makes the model configs of scope children of parent's records, which the
// configs' scope IDs name: refreshing a record re-reads the configs of its scope, and removing it
// removes them (Cascade). toParent turns a scope ID into the record ID of its parent and toScope
// turns a record ID back into a scope ID; nil keeps IDs as they are, for a parent whose records are
// keyed by the scope IDs.
func ModelConfigScope(parent Kind, scope string, toParent, toScope func(string) string) Option[registry.ModelConfig] {
	parentID := func(m *registry.ModelConfig) string {
		if m.Scope != scope || m.ScopeID == "" {
			return ""
		}
		if toParent == nil {
			return m.ScopeID
		}
		return toParent(m.ScopeID)
	}
	byParent := func(ctx context.Context, db *gorm.DB, parentIDs []string) ([]*registry.ModelConfig, error) {
		scopeIDs := parentIDs
		if toScope != nil {
			scopeIDs = make([]string, 0, len(parentIDs))
			for _, id := range parentIDs {
				if scopeID := toScope(id); scopeID != "" {
					scopeIDs = append(scopeIDs, scopeID)
				}
			}
		}
		return registry.ModelConfigsByScope(ctx, db, scope, scopeIDs)
	}
	return ChildOf(parent, parentID, byParent, Cascade)
}

// LimitScope makes the limits with windows of scope children of parent's records, which the limits'
// scope IDs name, as ModelConfigScope does for model configs; toParent and toScope are its own.
func LimitScope(parent Kind, scope string, toParent, toScope func(string) string) Option[registry.Limit] {
	parentID := func(l *registry.Limit) string {
		if l.Scope != scope || l.ScopeID == nil {
			return ""
		}
		if toParent == nil {
			return *l.ScopeID
		}
		return toParent(*l.ScopeID)
	}
	byParent := func(ctx context.Context, db *gorm.DB, parentIDs []string) ([]*registry.Limit, error) {
		scopeIDs := parentIDs
		if toScope != nil {
			scopeIDs = make([]string, 0, len(parentIDs))
			for _, id := range parentIDs {
				if scopeID := toScope(id); scopeID != "" {
					scopeIDs = append(scopeIDs, scopeID)
				}
			}
		}
		return registry.LimitsByScope(ctx, db, scope, scopeIDs)
	}
	return ChildOf(parent, parentID, byParent, Cascade)
}

// LimitConsumer makes the raised caps of the consumers of consumerType children of consumer, the build's kind those
// consumers are records of: a consumer's refresh re-reads its own, and its removal drops them. recordID is the consumer's
// record ID by the ID an override names it by, "" for none, and consumerID the reverse.
func LimitConsumer(consumer Kind, consumerType string, recordID, consumerID func(string) string) Option[registry.LimitOverride] {
	return ChildIDsOf(consumer, func(o *registry.LimitOverride) string {
		if o.ConsumerType != consumerType {
			return ""
		}
		return recordID(o.ConsumerID)
	}, func(ctx context.Context, db *gorm.DB, consumers []string) ([]string, error) {
		ids := make([]string, len(consumers))
		for i, h := range consumers {
			ids[i] = consumerID(h)
		}
		return registry.LimitOverrideIDsByConsumers(ctx, db, consumerType, ids)
	}, Cascade)
}

// storeOptions holds what the StoreOptions given to New set: the owners of limits a build adds
// (LimitOwners), the options it adds to kinds (KindOptions) and the hooks the store calls as its
// memory changes (WithHooks).
type storeOptions struct {
	limits registry.LimitReads
	kinds  map[Kind][]any
	hooks  []Hook
}

// WithHooks gives the store hooks, which it calls as Hook says for as long as it lives; they cannot
// be changed or removed afterwards. Each call adds its hooks after those of the calls before it, so
// WithHooks(a), WithHooks(b) and WithHooks(a, b) both give a then b, and the store calls them in
// that order. New fails on a nil hook. New sets the store's hooks before it returns and nothing
// changes them after, so the store reads them without a lock.
func WithHooks(hooks ...Hook) StoreOption {
	return func(o *storeOptions) {
		o.hooks = append(o.hooks, hooks...)
	}
}

// KindOptions adds opts to the registration of kind, for a build that links its own kinds to a kind
// New registers, such as a References link from that kind to one of the build's. Register applies
// them after the kind's own options. New fails when kind's records are not T; a link to a kind no
// collection registers fails LoadAll.
func KindOptions[T any](kind Kind, opts ...Option[T]) StoreOption {
	return func(o *storeOptions) {
		if o.kinds == nil {
			o.kinds = make(map[Kind][]any)
		}
		for _, opt := range opts {
			o.kinds[kind] = append(o.kinds[kind], opt)
		}
	}
}

// LimitOwners adds a build's own owners of budgets and rate limits to the ones the registry knows,
// for a build whose own entities hold limits. Every read of budgets and rate limits reads them in
// the same query as the registry's own, and a limit no holder the registry knows holds is calendar
// aligned when one of these owners holds it with its flag on. An owner that names a Parent makes
// its limits children of that kind, which the build registers: a refresh of a holder re-reads the
// limits it holds, keeps one that moved to another holder of the kind, drops one no holder of the
// kind holds any more, and removing a holder removes its limits (Cascade), as for a key or a team.
// New fails on owners registry.LimitReads cannot link, and LoadAll on a Parent no collection
// registers. A read that fails, these owners' part included, fails the load or the refresh, so the
// records stay as they were.
func LimitOwners(budgets, rateLimits []registry.LimitOwner) StoreOption {
	return func(o *storeOptions) {
		o.limits = registry.LimitReads{BudgetOwners: budgets, RateLimitOwners: rateLimits}
	}
}

// registerCollections registers the collection of each config store table on s, with the
// registry's reads as its loader.
func registerCollections(s *Store, o *storeOptions) (*Collections, error) {
	c := &Collections{}
	var err error
	if c.grantSets, err = s.RegisterInterned[registry.GrantSet](KindGrantSet, func(g *registry.GrantSet) Hash { return Hash(g.PoolKey()) }); err != nil {
		return nil, err
	}
	if c.Providers, err = s.Register(KindProvider, []Kind{KindBudget, KindRateLimit}, Loader[registry.Provider]{
		ID:   registry.ProviderName,
		Page: registry.ProvidersPage,
		ByID: registry.ProvidersByName,
	}, RowID(func(p *registry.Provider) string { return rowIDString(p.RowID) })); err != nil {
		return nil, err
	}
	if c.ProviderKeys, err = s.Register(KindProviderKey, []Kind{KindProvider}, Loader[registry.ProviderKey]{
		ID:   registry.ProviderKeyID,
		Page: registry.ProviderKeysPage,
		ByID: registry.ProviderKeysByID,
	},
		ChildOf(KindProvider, registry.ProviderKeyProvider, registry.ProviderKeysByProviders, Cascade),
		RowID(func(k *registry.ProviderKey) string { return rowIDString(k.RowID) }),
	); err != nil {
		return nil, err
	}
	if c.MCPClients, err = s.Register(KindMCPClient, nil, Loader[registry.MCPClient]{
		ID:   registry.MCPClientID,
		Page: registry.MCPClientsPage,
		ByID: registry.MCPClientsByID,
	},
		UniqueIndex(registry.MCPClientByName, registry.MCPClientName),
		UniqueIndex(registry.MCPClientBySlug, registry.MCPClientSlug),
		RowID(func(c *registry.MCPClient) string { return rowIDString(c.RowID) }),
	); err != nil {
		return nil, err
	}
	if err := registerMCPUserDiscoveries(s, c); err != nil {
		return nil, err
	}
	if err := registerGovernance(s, c, o); err != nil {
		return nil, err
	}
	if c.Agents, err = s.Register(KindAgent, nil, Loader[registry.Agent]{
		ID:   registry.AgentName,
		Page: registry.AgentsPage,
		ByID: registry.AgentsByName,
	}, MultiIndex(registry.AgentsAllowedByDefault, registry.AgentAllowedByDefault)); err != nil {
		return nil, err
	}
	if c.Relays, err = s.Register(KindRelay, nil, Loader[registry.Relay]{
		ID:   registry.RelayName,
		Page: registry.RelaysPage,
		ByID: registry.RelaysByName,
	}); err != nil {
		return nil, err
	}
	if c.relayRoutes, err = s.Register(KindRelayRoute, []Kind{KindRelay}, Loader[registry.RelayRoute]{
		ID:   registry.RelayRouteID,
		Page: registry.RelayRoutesPage,
		ByID: registry.RelayRoutesByID,
	}, ChildOf(KindRelay, registry.RelayRouteRelay, registry.RelayRoutesByRelays, Cascade)); err != nil {
		return nil, err
	}
	if c.Plugins, err = s.Register(KindPlugin, nil, Loader[registry.Plugin]{
		ID:   registry.PluginName,
		Page: registry.PluginsPage,
		ByID: registry.PluginsByName,
	}); err != nil {
		return nil, err
	}
	if c.ModelRouters, err = s.Register(KindModelRouter, nil, Loader[registry.ModelRouter]{
		ID:   registry.ModelRouterID,
		Page: registry.ModelRoutersPage,
		ByID: registry.ModelRoutersByID,
	}, MultiIndex(registry.ModelRouterByRoutingRule, registry.ModelRouterRoutingRules)); err != nil {
		return nil, err
	}
	if c.PricingOverrides, err = s.Register(KindPricingOverride, nil, Loader[registry.PricingOverride]{
		ID:   registry.PricingOverrideID,
		Page: registry.PricingOverridesPage,
		ByID: registry.PricingOverridesByID,
	}); err != nil {
		return nil, err
	}
	if c.WebhookEndpoints, err = s.Register(KindWebhookEndpoint, nil, Loader[registry.WebhookEndpoint]{
		ID:   registry.WebhookEndpointID,
		Page: registry.WebhookEndpointsPage,
		ByID: registry.WebhookEndpointsByID,
	}, UniqueIndex(registry.WebhookEndpointByName, registry.WebhookEndpointName)); err != nil {
		return nil, err
	}
	if c.FeatureFlags, err = s.Register(KindFeatureFlag, nil, Loader[registry.FeatureFlag]{
		ID:   registry.FeatureFlagID,
		Page: registry.FeatureFlagsPage,
		ByID: registry.FeatureFlagsByID,
	}); err != nil {
		return nil, err
	}
	if c.Folders, err = s.Register(KindFolder, nil, Loader[registry.Folder]{
		ID:   registry.FolderID,
		Page: registry.FoldersPage,
		ByID: registry.FoldersByID,
	}); err != nil {
		return nil, err
	}
	if c.Prompts, err = s.Register(KindPrompt, nil, Loader[registry.Prompt]{
		ID:   registry.PromptID,
		Page: registry.PromptsPage,
		ByID: registry.PromptsByID,
	}, References(KindFolder, registry.PromptFolders, Cascade)); err != nil {
		return nil, err
	}
	if c.PromptVersions, err = s.Register(KindPromptVersion, []Kind{KindPrompt}, Loader[registry.PromptVersion]{
		ID:   registry.PromptVersionID,
		Page: registry.PromptVersionsPage,
		ByID: registry.PromptVersionsByID,
	},
		ChildOf(KindPrompt, registry.PromptVersionPrompt, registry.PromptVersionsByPrompts, Cascade),
		UniqueIndex(registry.PromptVersionByNumber, registry.PromptVersionNumberKey),
		MultiIndex(registry.PromptVersionLatest, registry.PromptVersionLatestKey),
	); err != nil {
		return nil, err
	}
	return c, nil
}

// SettingsLoader returns the loader of a settings kind, its one record read by read under SettingsID.
func SettingsLoader[T any](read registry.SettingsRead[T]) Loader[T] {
	return Loader[T]{
		ID:   registry.SettingsRecordID[T],
		Page: registry.SettingsPage(read),
		ByID: registry.SettingsByID(read),
	}
}

// registerSingletons registers the settings kinds on s, each read by the config store's read of its
// rows. A read never writes a row, so a kind with nothing stored has no value.
func registerSingletons(s *Store) (*Singletons, error) {
	v := &Singletons{}
	var err error
	if v.ClientSettings, err = s.RegisterSingleton(KindClientSettings, SettingsLoader(registry.ReadClientSettings)); err != nil {
		return nil, err
	}
	if v.FrameworkSettings, err = s.RegisterSingleton(KindFrameworkSettings, SettingsLoader(registry.ReadFrameworkSettings)); err != nil {
		return nil, err
	}
	if v.ProxySettings, err = s.RegisterSingleton(KindProxySettings, SettingsLoader(registry.ReadProxySettings)); err != nil {
		return nil, err
	}
	if v.AuthSettings, err = s.RegisterSingleton(KindAuthSettings, SettingsLoader(registry.ReadAuthSettings)); err != nil {
		return nil, err
	}
	return v, nil
}

// rebuildProviderKeyLists is the ProviderKeys subscriber behind Views.ProviderKeyLists. For every
// provider a publish touched, it rebuilds the provider's list from the collection, which already
// holds the publish's key records, sorts it by Order and then key ID, and stores it whole, so a
// publish that changes several keys swaps the list once; a provider with no keys left loses its
// entry. Publishes run one at a time, so two rebuilds never race.
func (s *Store) rebuildProviderKeyLists(_ context.Context, changes []Change[registry.ProviderKey]) {
	var providers []schemas.ModelProvider
	for _, ch := range changes {
		for _, rec := range []*registry.ProviderKey{ch.Old, ch.New} {
			if rec != nil && !slices.Contains(providers, rec.Provider) {
				providers = append(providers, rec.Provider)
			}
		}
	}
	for _, provider := range providers {
		recs := s.Collections.ProviderKeys.List(ParentIndex(KindProvider), string(provider))
		if len(recs) == 0 {
			s.Views.ProviderKeyLists.Delete(string(provider))
			continue
		}
		slices.SortFunc(recs, func(a, b *registry.ProviderKey) int {
			return cmp.Or(cmp.Compare(a.Order, b.Order), strings.Compare(a.Key.ID, b.Key.ID))
		})
		keys := make([]schemas.Key, len(recs))
		for i, rec := range recs {
			keys[i] = rec.Key
		}
		s.Views.ProviderKeyLists.Put(string(provider), &keys)
	}
}

// rebuildRouterRankingGroups resolves ownership after the rule index is updated.
// A router with the rule's ID wins, then the lowest ID among its split pieces.
// Adding or removing one router can change another's ownership, so publish
// all merged groups together. Single-ID routers need no mapping.
func (s *Store) rebuildRouterRankingGroups(_ context.Context, _ []Change[registry.ModelRouter]) {
	routers := s.Collections.ModelRouters
	groups := make(logstore.RouterRankingGroups)
	routers.Range(func(r *registry.ModelRouter) bool {
		rules := registry.ModelRouterRoutingRules(r)
		if len(rules) == 0 || len(rules) == 1 && rules[0] == r.Router.ID {
			return true
		}
		ids := make([]string, 0, len(rules)+1)
		seen := make(map[string]bool, len(rules))
		for _, rule := range rules {
			rule = strings.TrimSpace(rule)
			if rule == "" || seen[rule] {
				continue
			}
			seen[rule] = true
			owner, ok := routers.Get(rule)
			if !ok {
				owner, ok = routers.GetBy(registry.ModelRouterByRoutingRule, rule)
			}
			if ok && owner.Router.ID == r.Router.ID {
				ids = append(ids, rule)
			}
		}
		if !seen[r.Router.ID] {
			ids = append(ids, r.Router.ID)
		}
		if len(ids) > 1 {
			groups.Add(r.Router.ID, ids)
		}
		return true
	})
	if len(groups) == 0 {
		s.Views.routerRankingGroups.Delete(routerRankingGroupsKey)
		return
	}
	s.Views.routerRankingGroups.Put(routerRankingGroupsKey, groups)
}

// registerGovernance registers the governance collections on s. A limit follows its holder: a
// refresh of a key, team, customer, model config or provider re-reads the budgets and rate limits
// it holds, and removing the holder removes them. Keys and teams keep their records when the
// team or customer above them is removed, re-read with the reference cleared, and key-scoped
// model configs go with their key. Every read of keys goes through o's keyReads, interning the
// keys' grant sets, at most DefaultReadBatch keys at a time, since each key read binds the keys' IDs
// again in its grant preloads; and every read of budgets and rate limits reads o's limit owners with
// the registry's own. Limits (KindLimit) are read with their windows, found by a
// window's ID through registry.LimitByWindow and an owner's through registry.LimitByScope, and go with the provider they name; a build whose own kinds
// own limits links them with LimitScope. The raised caps of template
// consumers (KindLimitOverride) are records of their own, children of their limit: raising one consumer's cap
// reads one record, and a limit's refresh re-reads the ones on it, some of which its write may have ended.
func registerGovernance(s *Store, c *Collections, o *storeOptions) error {
	var err error
	if c.Customers, err = s.Register(KindCustomer, []Kind{KindBudget, KindRateLimit}, Loader[registry.Customer]{
		ID:   registry.CustomerID,
		Page: registry.CustomersPage,
		ByID: registry.CustomersByID,
	},
		UniqueIndex(registry.CustomerByName, registry.CustomerName),
	); err != nil {
		return err
	}
	if c.Teams, err = s.Register(KindTeam, []Kind{KindBudget, KindRateLimit, KindCustomer}, Loader[registry.Team]{
		ID:   registry.TeamID,
		Page: registry.TeamsPage,
		ByID: registry.TeamsByID,
	},
		ChildOf(KindCustomer, registry.TeamCustomerID, registry.TeamsByCustomers, SetNull),
	); err != nil {
		return err
	}
	keyOpts := append([]Option[registry.VirtualKey]{
		UniqueIndex(registry.VirtualKeyByValue, registry.VirtualKeyValue),
		MultiIndex(registry.VirtualKeyByPreviousValue, registry.VirtualKeyPreviousValue),
		MultiIndex(registry.VirtualKeyByCreator, func(k *registry.VirtualKey) []string { return []string{registry.VirtualKeyCreator(k)} }),
		MultiIndex(registry.VirtualKeyByBusinessUnit, func(k *registry.VirtualKey) []string { return []string{registry.VirtualKeyBusinessUnitID(k)} }),
		ReadInBatches[registry.VirtualKey](DefaultReadBatch),
		ChildIDsOf(KindTeam, registry.VirtualKeyTeamID, registry.VirtualKeyIDsByTeams, SetNull),
		ChildIDsOf(KindCustomer, registry.VirtualKeyCustomerID, registry.VirtualKeyIDsByCustomers, SetNull),
		Interns(c.grantSets, func(k *registry.VirtualKey) **registry.GrantSet { return &k.Grants }),
	}, GrantReferences(func(k *registry.VirtualKey) *registry.GrantSet { return k.Grants })...)
	if c.VirtualKeys, err = s.Register(KindVirtualKey, []Kind{KindBudget, KindRateLimit, KindTeam, KindCustomer, KindVirtualMCP}, Loader[registry.VirtualKey]{
		ID:   registry.VirtualKeyID,
		Page: registry.VirtualKeysPage,
		ByID: registry.VirtualKeysByID,
	}, keyOpts...); err != nil {
		return err
	}
	if c.ModelConfigs, err = s.Register(KindModelConfig, []Kind{KindBudget, KindRateLimit}, Loader[registry.ModelConfig]{
		ID:   registry.ModelConfigID,
		Page: registry.ModelConfigsPage,
		ByID: registry.ModelConfigsByID,
	},
		MultiIndex(registry.ModelConfigByScope, func(m *registry.ModelConfig) []string { return []string{registry.ModelConfigScope(m)} }),
		ModelConfigScope(KindVirtualKey, tables.ModelConfigScopeVirtualKey, nil, nil),
		References(KindProvider, registry.ModelConfigProviders, Cascade),
	); err != nil {
		return err
	}
	// The limits of a build's owner with a Parent are children of that kind too.
	budgetLinks, err := o.limits.BudgetLinks()
	if err != nil {
		return err
	}
	rateLimitLinks, err := o.limits.RateLimitLinks()
	if err != nil {
		return err
	}
	if c.Budgets, err = s.Register(KindBudget, nil, Loader[registry.Budget]{
		ID:   registry.BudgetID,
		Page: o.limits.BudgetsPage,
		ByID: o.limits.BudgetsByID,
	}, append([]Option[registry.Budget]{
		ChildOf(KindVirtualKey, registry.BudgetKeyID, o.limits.BudgetsByKeys, Cascade),
		ChildOf(KindTeam, registry.BudgetTeamID, o.limits.BudgetsByTeams, Cascade),
		ChildOf(KindCustomer, registry.BudgetCustomerID, o.limits.BudgetsByCustomers, Cascade),
		ChildOf(KindModelConfig, registry.BudgetModelConfigID, o.limits.BudgetsByModelConfigs, Cascade),
		ChildOf(KindProvider, registry.BudgetProvider, o.limits.BudgetsByProviders, Cascade),
	}, buildLimitLinks(budgetLinks)...)...); err != nil {
		return err
	}
	if c.RateLimits, err = s.Register(KindRateLimit, nil, Loader[registry.RateLimit]{
		ID:   registry.RateLimitID,
		Page: o.limits.RateLimitsPage,
		ByID: o.limits.RateLimitsByID,
	}, append([]Option[registry.RateLimit]{
		ChildOf(KindVirtualKey, registry.RateLimitKeyID, o.limits.RateLimitsByKeys, Cascade),
		ChildOf(KindTeam, registry.RateLimitTeamID, o.limits.RateLimitsByTeams, Cascade),
		ChildOf(KindCustomer, registry.RateLimitCustomerID, o.limits.RateLimitsByCustomers, Cascade),
		ChildOf(KindModelConfig, registry.RateLimitModelConfigID, o.limits.RateLimitsByModelConfigs, Cascade),
		ChildOf(KindProvider, registry.RateLimitProvider, o.limits.RateLimitsByProviders, Cascade),
	}, buildLimitLinks(rateLimitLinks)...)...); err != nil {
		return err
	}
	if c.Limits, err = s.Register(KindLimit, nil, Loader[registry.Limit]{
		ID:   registry.LimitID,
		Page: registry.LimitsPage,
		ByID: registry.LimitsByID,
	},
		MultiIndex(registry.LimitByWindow, registry.LimitWindowIDs),
		MultiIndex(registry.LimitByScope, registry.LimitScope),
		References(KindProvider, registry.LimitProviders, Cascade),
	); err != nil {
		return err
	}
	if c.LimitOverrides, err = s.Register(KindLimitOverride, []Kind{KindLimit}, Loader[registry.LimitOverride]{
		ID:   registry.LimitOverrideID,
		Page: registry.LimitOverridesPage,
		ByID: registry.LimitOverridesByID,
	},
		ReadInBatches[registry.LimitOverride](DefaultReadBatch),
		ChildIDsOf(KindLimit, registry.LimitOverrideLimit, registry.LimitOverrideIDsByLimits, Cascade),
	); err != nil {
		return err
	}
	if c.VirtualMCPs, err = s.Register(KindVirtualMCP, nil, Loader[registry.VirtualMCP]{
		ID:   registry.VirtualMCPID,
		Page: registry.VirtualMCPsPage,
		ByID: registry.VirtualMCPsByID,
	}); err != nil {
		return err
	}
	return nil
}

// buildLimitLinks declares each link of the limits a build's own kinds hold as a ChildIDsOf link,
// removed with its holder.
func buildLimitLinks[T any](links []registry.LimitLink[T]) []Option[T] {
	opts := make([]Option[T], 0, len(links))
	for _, l := range links {
		opts = append(opts, ChildIDsOf(Kind(l.Parent), l.ParentID, l.ChildIDs, Cascade))
	}
	return opts
}

// registerMCPUserDiscoveries registers the per-user MCP discoveries: bindings keyed by caller and
// client, read in batches, removed with their client and re-read when it is refreshed, listed by
// caller, removed with their virtual key (vk mode) through that listing, and holding their
// discovery's shared copy.
func registerMCPUserDiscoveries(s *Store, c *Collections) error {
	var err error
	poolKey := func(d *registry.MCPUserDiscoveryContent) Hash { return Hash(d.PoolKey()) }
	if c.mcpDiscoveries, err = s.RegisterInterned[registry.MCPUserDiscoveryContent](KindMCPUserDiscoveryContent, poolKey); err != nil {
		return err
	}
	c.MCPUserDiscoveries, err = s.Register(KindMCPUserDiscovery, []Kind{KindMCPClient}, Loader[registry.MCPUserDiscovery]{
		ID:   registry.MCPUserDiscoveryID,
		Page: registry.MCPUserDiscoveriesPage,
		ByID: registry.MCPUserDiscoveriesByID,
	},
		ReadInBatches[registry.MCPUserDiscovery](DefaultReadBatch),
		ChildIDsOf(KindMCPClient, registry.MCPUserDiscoveryClientID, registry.MCPUserDiscoveryIDsByClients, Cascade),
		MultiIndex(registry.MCPUserDiscoveryByCaller, registry.MCPUserDiscoveryCallers),
		ReferencesByIndex[registry.MCPUserDiscovery](KindVirtualKey, registry.MCPUserDiscoveryByCaller, registry.MCPUserDiscoveryVirtualKeyCaller, Cascade),
		Interns(c.mcpDiscoveries, func(d *registry.MCPUserDiscovery) **registry.MCPUserDiscoveryContent { return &d.Discovery }),
	)
	return err
}
