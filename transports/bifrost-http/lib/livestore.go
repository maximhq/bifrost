package lib

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
)

var (
	presetStoreMu sync.Mutex
	presetStore   *livestore.Store
)

// SetLiveStore hands LoadConfig the live store to load instead of a new one. A build that
// registers collections of its own creates the store with livestore.New, registers its own on it,
// and calls SetLiveStore before LoadConfig. Passing nil clears it. LoadConfig takes the preset
// once, so a later LoadConfig in the same process creates its own unless SetLiveStore is called
// again.
func SetLiveStore(store *livestore.Store) {
	presetStoreMu.Lock()
	presetStore = store
	presetStoreMu.Unlock()
}

// RoleLabel is the live-store label of what a table holds for the callers of one role, so a change to
// the role's permissions clears it with one Store.DeleteByLabel.
func RoleLabel(roleID uint) string {
	return livestore.EncodeKey("role", strconv.FormatUint(uint64(roleID), 10))
}

// LiveStoreLoadHook runs once LoadConfig has written everything it writes to the config store,
// right before the live store loads from it. Use it to prepare the tables that registered
// collections read, so the load finds them; its error fails LoadConfig. It does not run without a
// config store.
type LiveStoreLoadHook func(ctx context.Context, config *Config) error

var (
	liveStoreLoadHookMu sync.RWMutex
	liveStoreLoadHook   LiveStoreLoadHook
)

// RegisterLiveStoreLoadHook installs the hook LoadConfig calls before the live store loads. Must be
// called before LoadConfig. Passing nil clears it.
func RegisterLiveStoreLoadHook(fn LiveStoreLoadHook) {
	liveStoreLoadHookMu.Lock()
	liveStoreLoadHook = fn
	liveStoreLoadHookMu.Unlock()
}

// runLiveStoreLoadHook calls the registered hook, if any.
func runLiveStoreLoadHook(ctx context.Context, config *Config) error {
	liveStoreLoadHookMu.RLock()
	hook := liveStoreLoadHook
	liveStoreLoadHookMu.RUnlock()
	if hook == nil {
		return nil
	}
	return hook(ctx, config)
}

// takePresetStore returns the store SetLiveStore handed over, clearing it, or nil when there is
// none.
func takePresetStore() *livestore.Store {
	presetStoreMu.Lock()
	defer presetStoreMu.Unlock()
	store := presetStore
	presetStore = nil
	return store
}

// attachLiveStore gives config its live store, before anything that keeps state in it is built:
// the store SetLiveStore handed over, or a new one. It is empty until loadLiveStore fills it.
func attachLiveStore(config *Config) error {
	live := takePresetStore()
	if live == nil {
		var err error
		if live, err = livestore.New(); err != nil {
			return fmt.Errorf("failed to create live store: %w", err)
		}
	}
	return config.AttachLiveStore(live)
}

// loadLiveStore fills config's live store once everything LoadConfig writes to the config store has
// been written: from the config store when there is one, otherwise from config.json alone.
func loadLiveStore(ctx context.Context, config *Config) error {
	live := config.LiveStore
	if config.ConfigStore != nil {
		if err := runLiveStoreLoadHook(ctx, config); err != nil {
			return err
		}
		if err := live.LoadAll(ctx, config.ConfigStore.DB()); err != nil {
			return fmt.Errorf("failed to load live store: %w", err)
		}
	} else if err := config.boot.uniqueKeyIDs(); err != nil {
		return err
	} else if err := live.LoadRecords(ctx, config.boot.records(live)); err != nil {
		return fmt.Errorf("failed to load live store: %w", err)
	}
	config.boot = nil
	config.rebuildMCPHeaderAllowlist()
	return nil
}

// oauth2SigningKeyCache names the cache holding the OAuth2 signing key, and
// oauth2SigningKeyCacheKey is its one entry's key. The key is one config-store row, which by the
// live store's rule would be a collection; it is a cache only because the gateway has always read
// it on first use rather than at boot, and that is kept.
const (
	oauth2SigningKeyCache    = "oauth2_signing_key"
	oauth2SigningKeyCacheKey = "key"
)

// gatewaySignInsCache names the cache of gateway sign-ins by grant family, created by
// AttachLiveStore.
const gatewaySignInsCache = "gateway_sign_ins"

// GatewaySignInConfirmTTL is how long a sign-in found live is trusted before its grant family is read
// again, so a sign-out taken by another process is seen here within this window.
const GatewaySignInConfirmTTL = 30 * time.Second

// gatewaySignInReadTimeout bounds one read of a grant family; a read past it fails, and the request
// that needed it gets that error.
const gatewaySignInReadTimeout = 5 * time.Second

// gatewaySignIn is what a process knows about one sign-in's grant family: the caller its tokens
// were issued to, and whether the sign-in has ended.
type gatewaySignIn struct {
	mode      schemas.MCPAuthMode
	subject   string
	ended     bool
	readStart time.Time // when the read that found this began; a live sign-in is trusted for GatewaySignInConfirmTTL from then
}

// gatewaySignInRequest is what a load of one grant family needs: the family, the caller its tokens
// were issued to (stored on the entry so the caller's removal drops it), and the store that answers.
type gatewaySignInRequest struct {
	familyID string
	mode     schemas.MCPAuthMode
	subject  string
	checker  GrantFamilyLivenessChecker
}

// GrantFamilyLivenessChecker is the config store capability that says whether a grant family still
// holds a refresh token that is not revoked. RDBConfigStore implements it; with a store that does
// not, no sign-in is checked.
type GrantFamilyLivenessChecker interface {
	OAuth2RefreshTokenFamilyActive(ctx context.Context, familyID string) (bool, error)
}

// newGatewaySignInsCache creates the cache of gateway sign-ins on live. A live sign-in is kept for
// GatewaySignInConfirmTTL, an ended one for the access token lifetime c's settings give at the time
// it is stored, since no token of an ended sign-in outlives that. Each entry is filed under the
// caller its tokens name, so removing the caller, or changing its access, drops it.
//
// Retained memory: one entry per grant family a gateway token was checked for in the window: the
// family ID key (36 bytes), the caller's mode and subject, a flag and the read's start time, under
// 200 bytes with the table slot. A live entry is freed 30 seconds after its read began, an ended one after the access
// token lifetime (10 minutes by default), and either at once by a sign-out or a removal of its
// caller.
func (c *Config) newGatewaySignInsCache(live *livestore.Store) (*livestore.Cache[gatewaySignInRequest, gatewaySignIn], error) {
	// caller-keyed: gateway sign-ins
	return live.NewCache[gatewaySignInRequest, gatewaySignIn](context.Background(), gatewaySignInsCache,
		func(req gatewaySignInRequest) string { return req.familyID }, loadGatewaySignIn,
		livestore.WithCacheTTL(c.gatewaySignInTTL),
		livestore.WithCacheLabels(func(_ string, s gatewaySignIn) []string {
			if s.subject == "" {
				return nil
			}
			return []string{registry.CallerLabel(s.mode, s.subject)}
		}))
}

// gatewaySignInTTL is how long the cache keeps s. A live sign-in is trusted for
// GatewaySignInConfirmTTL from the start of the read that found it, not from when the read
// finished, so a sign-out that lands while the read runs is still seen within that window; a read
// that used up the window returns a negative TTL and is not stored (zero would mean no expiry). An
// ended sign-in is kept for the access token lifetime, since no token of it outlives that.
func (c *Config) gatewaySignInTTL(s gatewaySignIn) time.Duration {
	if s.ended {
		return c.accessTokenTTL()
	}
	if remaining := GatewaySignInConfirmTTL - time.Since(s.readStart); remaining > 0 {
		return remaining
	}
	return -1
}

// accessTokenTTL is the lifetime of the access tokens the OAuth2 server issues, from the client
// settings, or the default when none are set.
func (c *Config) accessTokenTTL() time.Duration {
	ttl := configstoreTables.DefaultAccessTokenTTL
	if cc := c.ClientSettings(); cc != nil && cc.OAuth2ServerConfig != nil && cc.OAuth2ServerConfig.AccessTokenTTL > 0 {
		ttl = cc.OAuth2ServerConfig.AccessTokenTTL
	}
	return time.Duration(ttl) * time.Second
}

// GatewaySignInLive reports whether the sign-in whose grant family is familyID may still be used: its
// family holds a refresh token that is not revoked. mode and subject name the caller the sign-in's
// tokens were issued to. A hit is one cache load, with no store read and no allocation. A miss reads
// the family on its own deadline, and requests that miss it while that read runs share one
// follow-up read, as the cache's Get describes. checked is
// false, and live true, when the config store cannot say, so its tokens keep working until they
// expire. An error means the family could not be read; nothing is cached for it.
func (c *Config) GatewaySignInLive(ctx context.Context, familyID string, mode schemas.MCPAuthMode, subject string) (live, checked bool, err error) {
	if s, ok := c.gatewaySignIns.Peek(familyID); ok {
		return !s.ended, true, nil
	}
	checker, ok := c.ConfigStore.(GrantFamilyLivenessChecker)
	if !ok {
		return true, false, nil
	}
	s, err := c.gatewaySignIns.Get(ctx, gatewaySignInRequest{familyID: familyID, mode: mode, subject: subject, checker: checker})
	if err != nil {
		return false, true, err
	}
	return !s.ended, true, nil
}

// loadGatewaySignIn reads whether req's grant family still holds a refresh token that is not
// revoked, on its own deadline so one slow read does not outlive gatewaySignInReadTimeout whatever
// the waiting request's deadline is.
func loadGatewaySignIn(_ context.Context, req gatewaySignInRequest) (gatewaySignIn, string, error) {
	readStart := time.Now()
	readCtx, cancel := context.WithTimeout(context.Background(), gatewaySignInReadTimeout)
	defer cancel()
	active, err := req.checker.OAuth2RefreshTokenFamilyActive(readCtx, req.familyID)
	return gatewaySignIn{mode: req.mode, subject: req.subject, ended: !active, readStart: readStart}, "", err
}

// EvictGatewaySignIn drops what this process holds for the sign-in whose grant family is familyID,
// after a sign-out revoked it, so its tokens are checked against the store again on their next use.
// A read in flight when it runs is not stored.
func (c *Config) EvictGatewaySignIn(familyID string) {
	c.gatewaySignIns.Evict(familyID)
}

// AttachLiveStore makes live the config's live store, creates the shared tables and the signing
// key cache on it, and keeps the views derived from it current: a provider's "name/model" prefix is
// registered when its record is published and unregistered when it is removed, and the MCP header
// allowlist is rebuilt whenever a client changes. A refresh calls its subscribers before it
// returns, so a created provider routes by its prefix once AddProvider returns, before any reload
// or model discovery, and a provider written elsewhere routes once its refresh returns. Provider
// keys are served from live.Views.ProviderKeyLists, which the store itself keeps current. Call it
// once per live store, before live loads, so the configured providers are registered at boot too; a
// test that builds its own live store calls it the same way. The compiled header matcher follows
// the client settings record (see followClientSettings). It fails when live is nil or already
// holds these tables.
func (c *Config) AttachLiveStore(live *livestore.Store) error {
	if live == nil {
		return fmt.Errorf("failed to attach live store: %w", livestore.ErrNoLiveStore)
	}
	shared, err := newSharedTables(context.Background(), live)
	if err != nil {
		return err
	}
	// The key never changes once created, so a load that started before a caller's miss returns the
	// same key: callers arriving during the first load share it rather than load again after it.
	signingKey, err := live.NewCache[string, *configstoreTables.OAuth2SigningKey](context.Background(), oauth2SigningKeyCache,
		func(key string) string { return key }, c.loadOAuth2SigningKey,
		livestore.WithSharedFills[*configstoreTables.OAuth2SigningKey]())
	if err != nil {
		return err
	}
	signIns, err := c.newGatewaySignInsCache(live)
	if err != nil {
		return err
	}
	c.LiveStore = live
	c.SharedTables = shared
	c.oauth2SigningKey = signingKey
	c.gatewaySignIns = signIns
	live.Collections.Providers.Subscribe(func(_ context.Context, changes []livestore.Change[registry.Provider]) {
		for _, change := range changes {
			if change.New != nil {
				schemas.RegisterKnownProvider(change.New.Name)
			} else {
				schemas.UnregisterKnownProvider(schemas.ModelProvider(change.ID))
			}
		}
	})
	live.Collections.MCPClients.Subscribe(func(context.Context, []livestore.Change[registry.MCPClient]) {
		c.rebuildMCPHeaderAllowlist()
	})
	c.followClientSettings(live)
	c.rebuildMCPHeaderAllowlist()
	return nil
}

// bootConfig is the one place config.json content and settings wait between the section loaders
// and the live store. Everything config.json declares that becomes live-store data has a field
// here, and only here: content kinds, and the settings kinds (client, framework, proxy, auth and
// the complexity analyzer), which become one live-store record each. Settings read only at boot
// and never written by the API (server, websocket) stay on Config.
//
// The rule every section loader follows:
//  1. Parse and validate its section into its field below (merged with the config store's rows,
//     where the loader merges).
//  2. With a config store, sync that content into the database, so the row a settings kind's
//     loader reads holds what boot settled on.
//  3. Never write a live-store collection: loadLiveStore is the one place collections are filled,
//     with LoadAll from the database when there is a config store, and otherwise with LoadRecords
//     from the records this struct builds (records). It then drops the struct, so nothing reads it
//     after boot. Boot steps that run before the load read their content here, and the settings
//     accessors (ClientSettings and the rest) return these fields until the records are loaded.
//     Live-store tables are filled by their owners instead (initFeatureFlags,
//     loadDatasheetOverridesFromFile).
//
// It exists only while LoadConfig runs: a loader called outside it (a test, or a later reload)
// leaves it alone. Each field says what fills it and whether a gateway without a config store
// loads it. A kind skipped without a config store keeps its loader's early return and warning;
// loading it in that mode means adding it to records and dropping that early return.
type bootConfig struct {
	// providers is loadProviders' merged provider set. Loaded without a config store.
	providers map[schemas.ModelProvider]configstore.ProviderConfig
	// providerKeys is the keys of each provider in providers, in config.json order. Loaded
	// without a config store.
	providerKeys map[schemas.ModelProvider][]schemas.Key
	// mcpClients is the MCP client list loadMCPConfig hands the runtime. Skipped without a config
	// store: MCP needs one.
	mcpClients []*schemas.MCPClientConfig
	// virtualMCPs is config.json's virtual MCPs, set by loadMCPConfig. Skipped without a config store.
	virtualMCPs []schemas.VirtualMCPConfig
	// client is loadClientConfig's client settings, the MCP settings among them, as written to the
	// client config row. The client settings record without a config store.
	client *configstore.ClientConfig
	// framework is initFrameworkConfig's framework settings, as written to the framework config
	// row. The framework settings record without a config store.
	framework *configstoreTables.TableFrameworkConfig
	// proxy is the global proxy in effect after loadGlobalProxyConfig and loadProxyConfig: the
	// stored one, or config.json's once applied. The proxy settings record without a config store.
	proxy *configstoreTables.GlobalProxyConfig
	// governance is loadGovernanceConfig's entity lists (keys, teams, customers, budgets, rate
	// limits, model configs, provider governance and pricing overrides) and its settings: the
	// auth settings loadAuthConfig settles on. The lists are loaded without a config store; the
	// auth settings become the auth settings record without a config store.
	governance *configstore.GovernanceConfig
	// webhooks is config.json's webhook endpoints, set by loadWebhooksConfig. Skipped without a
	// config store.
	webhooks []*WebhookEndpointConfig
	// agents is config.json's agent registrations, set by loadAgentsConfig. Skipped without a
	// config store.
	agents []*AgentRegistrationFileConfig
	// relays is config.json's relays, set by loadRelaysConfig. Skipped without a config store.
	relays []*schemas.RelayConfig
	// modelRouters is config.json's model routers, set by syncModelRoutersFromFile. Skipped without a
	// config store.
	modelRouters []configstore.ModelRouter
	// datasheetOverrides is config.json's datasheet overrides, set by
	// loadDatasheetOverridesFromFile; the model catalog applies them in both modes.
	datasheetOverrides []DatasheetOverrideFileConfig
	// featureFlags is config.json's feature flag values, set by initFeatureFlags; the flag store
	// pins them in both modes.
	featureFlags *FeatureFlagsFileConfig
	// plugins is loadPlugins' merged plugin set: the stored plugins with config.json's merged in, or
	// config.json's alone when it is the source of truth. Loaded without a config store.
	plugins []*schemas.PluginConfig
}

// records builds the live store records a gateway without a config store loads, from b: the
// providers with their keys, the governance lists, the plugins and the settings records. Every other content
// kind is skipped in that mode, as its loader has always skipped it: MCP clients and virtual MCPs
// (loadMCPConfig warns that the MCP manager will not be initialized), webhooks, agents, relays,
// model routers and routing rules. Datasheet overrides and feature flags are tables their owners
// fill in both modes. Loading a skipped kind in this mode means adding its records here and
// dropping its loader's early return.
func (b *bootConfig) records(live *livestore.Store) []livestore.Record {
	files := live.Collections.FileRecords(registry.FromConfig(registry.FileInput{
		Providers: b.providers, ProviderKeys: b.providerKeys, Governance: b.governance, Plugins: b.plugins,
	}))
	return append(files, b.settingsRecords(live)...)
}

// FileOnlyRecords wraps the records a gateway without a config store loads into live, as
// registry.FromConfig builds them from config.json: settings-only provider records, a record per
// provider key ordered by its position in config.json, and the governance records. Tests outside
// lib load them the same way through libtest.
func FileOnlyRecords(live *livestore.Store, providers map[schemas.ModelProvider]configstore.ProviderConfig, keys map[schemas.ModelProvider][]schemas.Key, declared *configstore.GovernanceConfig) []livestore.Record {
	return live.Collections.FileRecords(registry.FromConfig(registry.FileInput{Providers: providers, ProviderKeys: keys, Governance: declared}))
}

// uniqueKeyIDs fails when two keys of b's providers share a key ID, naming the ID and both
// providers. The live store holds one record per key ID, so file-only boot, with no database to
// refuse the second key, would otherwise keep one of them and drop the other without an error.
// Providers are visited by name, so the error names the same pair on every boot.
func (b *bootConfig) uniqueKeyIDs() error {
	owners := make(map[string]schemas.ModelProvider)
	for _, name := range slices.Sorted(maps.Keys(b.providerKeys)) {
		for _, key := range b.providerKeys[name] {
			first, taken := owners[key.ID]
			switch {
			case !taken:
				owners[key.ID] = name
			case first == name:
				return fmt.Errorf("key ID %q is used by two keys of provider %s: give each key in config.json its own id", key.ID, name)
			default:
				return fmt.Errorf("key ID %q is used by providers %s and %s: give each key in config.json its own id", key.ID, first, name)
			}
		}
	}
	return nil
}

// RefreshRetry is the one set of refresh options every write's re-read uses, on the node that took
// the write and on a peer applying its message, and that a read of a row before a reload or of a
// whole table uses too: a read that fails with an error is retried
// livestore.DefaultWriteRetryWait apart until the context's deadline or, when it has none, as a
// *fasthttp.RequestCtx does not, for livestore.DefaultWriteRetryBudget; and a row the read does
// not find is read again DBLookupMaxRetries times, DBLookupDelay apart, when memory holds no record
// for it (a row written elsewhere may not be readable here yet), then its record is removed. A row
// whose record memory holds and that the read does not find was deleted, and its record is removed
// at once (livestore.RetryMissing). When the retries run out the refresh returns the read's error,
// the previous record stays, and the write answers 500. Callers spread it:
// Refresh(ctx, refs, RefreshRetry()...).
func RefreshRetry() []livestore.RefreshOption {
	return []livestore.RefreshOption{
		livestore.RetryMissing(DBLookupMaxRetries, DBLookupDelay),
		livestore.RetryErrorsWithin(livestore.DefaultWriteRetryBudget, livestore.DefaultWriteRetryWait),
	}
}

// RefreshLiveStore brings the rows a write just committed into the live store, with what refreshes
// with them: one Refresh of refs, retried with RefreshRetry unless opts are given, which then apply
// instead. When the read still fails, memory keeps the previous records and the error says the
// write was saved but not loaded: it is a *SavedNotAppliedError, and for a row a livestore.KeepMissing
// refresh did not find it also matches configstore.ErrNotFound. A nil live store is that error too: the write stands either
// way.
func RefreshLiveStore(ctx context.Context, live *livestore.Store, refs []livestore.Ref, opts ...livestore.RefreshOption) error {
	if live == nil {
		return &SavedNotAppliedError{Err: livestore.ErrNoLiveStore}
	}
	if len(opts) == 0 {
		opts = RefreshRetry()
	}
	err := live.Refresh(ctx, refs, opts...)
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*livestore.MissingError](err); ok {
		err = fmt.Errorf("%w: %w", configstore.ErrNotFound, err)
	}
	return &SavedNotAppliedError{Err: err}
}

// mcpClientExists reports whether b holds an MCP client with this name.
func (b *bootConfig) mcpClientExists(name string) bool {
	for _, client := range b.mcpClients {
		if client != nil && client.Name == name {
			return true
		}
	}
	return false
}
