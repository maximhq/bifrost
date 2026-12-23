// Package governance provides comprehensive governance plugin for Bifrost
package governance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"

	"sync"
	"time"
	"unsafe"

	"github.com/tidwall/gjson"

	"github.com/google/uuid"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/jobaccounting"
	"github.com/maximhq/bifrost/framework/mcpcatalog"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/usageticket"
	"gorm.io/gorm"
)

// PluginName is the name of the governance plugin
const PluginName = "governance"

const (
	governanceRejectedContextKey schemas.BifrostContextKey = "bf-governance-rejected"

	VirtualKeyPrefix = "sk-bf-"
)

// A team or a customer can carry budgets and a rate limit of its own. The enterprise build adds a
// second way to govern the same entity - an access profile attached to it - and the two cannot both
// apply, or the entity ends up with two caps on the same keys.
//
// Enterprise registers the check here, and the paths that write those limits ask before writing: the
// team and customer update handlers, and the config reconcile that applies governance.budgets from
// config.json. In the OSS build nothing is registered, so nothing is refused.
const (
	// The kinds of entity that can hold budgets and a rate limit of their own. Each may hold several
	// budgets, one per reset window, and one rate limit.
	LegacyLimitHolderTeam         = "team"
	LegacyLimitHolderCustomer     = "customer"
	LegacyLimitHolderBusinessUnit = "business_unit"
)

// LegacyLimitGuard names what already governs an entity's spend, or "" when nothing does. An error
// means the question could not be answered; callers fail closed rather than write a second cap. tx is
// the caller's transaction, so rows it wrote are seen; nil means the guard reads through its own
// connection.
type LegacyLimitGuard func(ctx context.Context, tx *gorm.DB, holderKind, holderID string) (governedBy string, err error)

var (
	legacyLimitGuardMu sync.RWMutex
	legacyLimitGuard   LegacyLimitGuard
)

// RegisterLegacyLimitGuard installs the guard for this process. Passing nil clears it, which is how a
// test puts the process back as it found it.
func RegisterLegacyLimitGuard(guard LegacyLimitGuard) {
	legacyLimitGuardMu.Lock()
	legacyLimitGuard = guard
	legacyLimitGuardMu.Unlock()
}

// LegacyLimitsGovernedBy names what already governs this entity's spend, or "" when nothing does -
// including every build where no guard is registered. With a tx the guard runs in a savepoint, so a
// failed lookup is returned without aborting the caller's transaction on Postgres.
func LegacyLimitsGovernedBy(ctx context.Context, tx *gorm.DB, holderKind, holderID string) (string, error) {
	legacyLimitGuardMu.RLock()
	guard := legacyLimitGuard
	legacyLimitGuardMu.RUnlock()
	if guard == nil || holderID == "" {
		return "", nil
	}
	var governedBy string
	err := configstore.RunInSavepoint(ctx, tx, "bifrost_legacy_limit_guard", func() error {
		var err error
		governedBy, err = guard(ctx, tx, holderKind, holderID)
		return err
	})
	if err != nil {
		return "", err
	}
	return governedBy, nil
}

// Config is the configuration for the governance plugin
type Config struct {
	IsVkMandatory         *bool     `json:"is_vk_mandatory"`
	RequiredHeaders       *[]string `json:"required_headers"` // Pointer to live config slice; changes are reflected immediately without restart
	IsEnterprise          bool      `json:"is_enterprise"`
	DisableAutoToolInject *bool     `json:"disable_auto_tool_inject"`
	// Reports the live client.enforce_vk_object_ownership; nil means on
	ObjectOwnershipEnforced func() bool `json:"-"`
}

// InMemoryStore is the deployment's live configuration as governance reads it.
//
// A provider configuration it hands out is published, not lent: its Keys slice, and each key's
// Aliases map, are never written after they are returned. A change publishes a new Keys slice (and a
// new map for any key whose aliases change). The key-alias rules depend on this: the alias-name index
// (modelcatalog.MayBeKeyAlias) is reused while the slice and its maps are the same, and only detects
// in-place edits that change a map's length.
type InMemoryStore interface {
	GetConfiguredProviders() map[schemas.ModelProvider]configstore.ProviderConfig
	GetConfiguredProviderNames() []string
	GetMCPClientsAllowedByDefault() map[string]string // clientID → clientName
	GetMCPClientNames() map[string]string             // clientID → clientName, every client
	// GetMCPClientBySlug resolves a client by its endpoint slug (for serving one client at /mcp/<slug>).
	GetMCPClientBySlug(slug string) (clientID, clientName string, ok bool)
	GetEnabledAgents() map[string]bool // agent name → allow by default
}

// singleProviderStore is an InMemoryStore that can hand back one provider's configuration without
// building the whole map, so a per-request model check stays free of allocations.
type singleProviderStore interface {
	GetConfiguredProvider(provider schemas.ModelProvider) (configstore.ProviderConfig, bool)
}

// configuredProvider returns one provider's configuration from store, read alone when the store
// supports it.
func configuredProvider(store InMemoryStore, provider schemas.ModelProvider) (configstore.ProviderConfig, bool) {
	if single, ok := store.(singleProviderStore); ok {
		return single.GetConfiguredProvider(provider)
	}
	config, ok := store.GetConfiguredProviders()[provider]
	return config, ok
}

// configuredBaseProvider is the provider whose implementation runs provider's requests: the base
// type of a custom provider, otherwise provider itself. It reads that one provider's configuration.
func configuredBaseProvider(store InMemoryStore, provider schemas.ModelProvider) schemas.ModelProvider {
	if store == nil {
		return provider
	}
	config, ok := configuredProvider(store, provider)
	if !ok || config.CustomProviderConfig == nil || config.CustomProviderConfig.BaseProviderType == "" {
		return provider
	}
	return config.CustomProviderConfig.BaseProviderType
}

type BaseGovernancePlugin interface {
	GetName() string
	Evaluate(ctx *schemas.BifrostContext, evaluationRequest *EvaluationRequest) (*EvaluationResult, *schemas.BifrostError)
	HTTPTransportPreHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error)
	HTTPTransportPostHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponse) error
	PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error)
	PostLLMHook(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error)
	PreMCPHook(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPRequest, *schemas.MCPPluginShortCircuit, error)
	PostMCPHook(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostMCPResponse, *schemas.BifrostError, error)
	Cleanup() error
	GetGovernanceStore() GovernanceStore
	// Routing collaboration: the routing plugin calls these after evaluating routing rules,
	// so the allowlist and the load balancer both act on the post-rule provider/model.
	// ResolveAccess answers what a request may reach, resolving it once and recording it on the
	// request's grant so every later reader sees the same answer. A request context that carries no
	// grant is a wiring fault, and is reported as one.
	// Listing surfaces that run outside the request pipeline ask for it directly. It takes the
	// request context concretely because resolution reads request-scoped values off it, which a
	// plain context.Context carrying the same request cannot provide.
	ResolveAccess(ctx *schemas.BifrostContext) (schemas.Access, error)
	// ResolveFallbackAccess is the access a fallback on provider will be matched against.
	ResolveFallbackAccess(ctx *schemas.BifrostContext, provider schemas.ModelProvider, requestType schemas.RequestType) (schemas.Access, error)
	GetBudgetAndRateLimitStatus(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string, budgetBaselines map[string]float64, tokenBaselines map[string]int64, requestBaselines map[string]int64) *BudgetAndRateLimitStatus
	PublishRoutingAllowlist(ctx *schemas.BifrostContext, modelStr string)
	LoadBalanceProvider(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error
	// IsMCPAllowedForUser reports whether the user may call the MCP client named mcpClientName,
	// so a dashboard surface can offer to connect their own credential to it.
	IsMCPAllowedForUser(ctx context.Context, mcpClientName, userID string) bool
}

// AttributeRoutingEmbeddingCostPlugin is an optional capability for governance
// plugins that account for embeddings generated by semantic routing.
type AttributeRoutingEmbeddingCostPlugin interface {
	AttributeRoutingEmbeddingCost(provider schemas.ModelProvider, model string, inputTokens int)
}

// GovernancePlugin implements the main governance plugin with hierarchical budget system
type GovernancePlugin struct {
	ctx              context.Context
	cancelFunc       context.CancelFunc
	wg               sync.WaitGroup    // Track active goroutines
	tickets          *usageticket.Book // Charges in flight and the freeze gate of a usage sync; see Tickets
	cleanupOnce      sync.Once         // Ensure cleanup happens only once
	resetWorkersOnce sync.Once         // Ensure reset processing starts only once
	lifecycleMutex   sync.Mutex        // Prevent reset startup and cleanup from overlapping
	cleanedUp        bool

	// Core components with clear separation of concerns
	store    GovernanceStore // Pure data access layer
	resolver *BudgetResolver // Pure decision engine for hierarchical governance
	tracker  *UsageTracker   // Business logic owner (updates, resets, persistence)

	// Dependencies
	configStore  configstore.ConfigStore
	modelCatalog *modelcatalog.ModelCatalog
	mcpCatalog   *mcpcatalog.MCPCatalog
	logger       schemas.Logger

	// Transport dependencies
	inMemoryStore InMemoryStore

	cfgMutex sync.RWMutex

	isVkMandatory         *bool
	requiredHeaders       *[]string // pointer to live config slice; lowercased at check time
	isEnterprise          bool
	disableAutoToolInject *bool

	objectOwnershipEnforcedFn func() bool
}

// Init initializes and returns a governance plugin instance.
//
// It wires the core components (store, resolver, tracker), performs a best-effort
// startup reset of expired limits when a persistent `configstore.ConfigStore` is
// provided, and establishes a cancellable plugin context used by background work.
//
// Behavior and defaults:
//   - Enables all governance features with optimized defaults.
//   - If `configStore` is nil, the plugin will use an in-memory LocalGovernanceStore
//     (no persistence). Init constructs a LocalGovernanceStore internally when
//     configStore is nil.
//   - If `modelCatalog` is nil, cost calculation is skipped.
//   - `config.IsVkMandatory` controls whether `x-bf-vk` is required in PreLLMHook.
//   - `inMemoryStore` is used by TransportInterceptor to validate configured providers
//     and build provider-prefixed models; it may be nil. When nil, transport-level
//     provider validation/routing is skipped and existing model strings are left
//     unchanged. This is safe and recommended when using the plugin directly from
//     the Go SDK without the HTTP transport.
//
// Parameters:
//   - ctx: base context for the plugin; a child context with cancel is created.
//   - config: plugin flags; may be nil.
//   - logger: logger used by all subcomponents.
//   - configStore: configuration store used for persistence; may be nil.
//   - governanceConfig: initial/seed governance configuration for the store.
//   - modelCatalog: optional model catalog to compute request cost.
//   - inMemoryStore: provider registry used for routing/validation in transports.
//
// Returns:
//   - *GovernancePlugin on success.
//   - error if the governance store fails to initialize.
//
// Side effects:
//   - Logs warnings when optional dependencies are missing.
//   - May perform startup resets via the usage tracker when `configStore` is non-nil.
//
// Alternative entry point:
//   - Use InitFromStore to inject a custom GovernanceStore implementation instead
//     of constructing a LocalGovernanceStore internally.
func Init(
	ctx context.Context,
	config *Config,
	logger schemas.Logger,
	configStore configstore.ConfigStore,
	governanceConfig *configstore.GovernanceConfig,
	modelCatalog *modelcatalog.ModelCatalog,
	mcpCatalog *mcpcatalog.MCPCatalog,
	inMemoryStore InMemoryStore,
) (*GovernancePlugin, error) {
	if configStore == nil {
		logger.Warn("governance plugin requires config store to persist data, running in memory only mode")
	}
	if modelCatalog == nil {
		logger.Warn("governance plugin requires model catalog to calculate cost, all LLM cost calculations will be skipped.")
	}
	if mcpCatalog == nil {
		logger.Warn("governance plugin requires MCP catalog to calculate cost, all MCP cost calculations will be skipped.")
	}

	// Handle nil config - use safe defaults
	var isVkMandatory *bool
	var requiredHeaders *[]string
	var disableAutoToolInject *bool
	var objectOwnershipEnforcedFn func() bool
	if config != nil {
		isVkMandatory = config.IsVkMandatory
		requiredHeaders = config.RequiredHeaders
		disableAutoToolInject = config.DisableAutoToolInject
		objectOwnershipEnforcedFn = config.ObjectOwnershipEnforced
	}

	newStoreStart := time.Now()
	governanceStore, err := NewLocalGovernanceStore(ctx, logger, configStore, governanceConfig, modelCatalog, inMemoryStore)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize governance store: %w", err)
	}
	logger.Info("[startup-timing] NewLocalGovernanceStore took %v", time.Since(newStoreStart))

	// Initialize components in dependency order with fixed, optimal settings
	// Resolver (pure decision engine for hierarchical governance, depends only on store)
	resolver := NewBudgetResolver(governanceStore, modelCatalog, logger, inMemoryStore)

	// 3. Tracker (business logic owner, depends on store and resolver)
	tracker := NewUsageTracker(ctx, governanceStore, resolver, configStore, logger)

	ctx, cancelFunc := context.WithCancel(ctx)
	plugin := &GovernancePlugin{
		tickets:               usageticket.NewBook(),
		ctx:                   ctx,
		cancelFunc:            cancelFunc,
		store:                 governanceStore,
		resolver:              resolver,
		tracker:               tracker,
		configStore:           configStore,
		modelCatalog:          modelCatalog,
		mcpCatalog:            mcpCatalog,
		logger:                logger,
		isVkMandatory:         isVkMandatory,
		cfgMutex:              sync.RWMutex{},
		requiredHeaders:       requiredHeaders,
		isEnterprise:          config != nil && config.IsEnterprise,
		disableAutoToolInject: disableAutoToolInject,
		inMemoryStore:         inMemoryStore,

		objectOwnershipEnforcedFn: objectOwnershipEnforcedFn,
	}
	return plugin, nil
}

// InitFromStore initializes and returns a governance plugin instance with a custom store.
//
// This constructor allows providing a custom GovernanceStore implementation instead of
// creating a new LocalGovernanceStore. Use this when you need to:
//   - Inject a custom store implementation for testing
//   - Use a pre-configured store instance
//   - Integrate with non-standard storage backends
//
// Parameters are the same as Init, except governanceConfig is replaced by governanceStore.
// The governanceStore must not be nil, or an error is returned.
//
// See Init documentation for details on other parameters and behavior.
func InitFromStore(
	ctx context.Context,
	config *Config,
	logger schemas.Logger,
	governanceStore GovernanceStore,
	configStore configstore.ConfigStore,
	modelCatalog *modelcatalog.ModelCatalog,
	mcpCatalog *mcpcatalog.MCPCatalog,
	inMemoryStore InMemoryStore,
) (*GovernancePlugin, error) {
	if configStore == nil {
		logger.Warn("governance plugin requires config store to persist data, running in memory only mode")
	}
	if modelCatalog == nil {
		logger.Warn("governance plugin requires model catalog to calculate cost, all cost calculations will be skipped.")
	}
	if mcpCatalog == nil {
		logger.Warn("governance plugin requires MCP catalog to calculate cost, all MCP cost calculations will be skipped.")
	}
	if governanceStore == nil {
		return nil, fmt.Errorf("governance store is nil")
	}
	// Handle nil config - use safe defaults
	var isVkMandatory *bool
	var requiredHeaders *[]string
	var disableAutoToolInject *bool
	var objectOwnershipEnforcedFn func() bool
	if config != nil {
		isVkMandatory = config.IsVkMandatory
		requiredHeaders = config.RequiredHeaders
		disableAutoToolInject = config.DisableAutoToolInject
		objectOwnershipEnforcedFn = config.ObjectOwnershipEnforced
	}
	resolver := NewBudgetResolver(governanceStore, modelCatalog, logger, inMemoryStore)
	tracker := NewUsageTracker(ctx, governanceStore, resolver, configStore, logger)
	ctx, cancelFunc := context.WithCancel(ctx)
	plugin := &GovernancePlugin{
		tickets:               usageticket.NewBook(),
		ctx:                   ctx,
		cancelFunc:            cancelFunc,
		store:                 governanceStore,
		resolver:              resolver,
		tracker:               tracker,
		configStore:           configStore,
		modelCatalog:          modelCatalog,
		mcpCatalog:            mcpCatalog,
		logger:                logger,
		inMemoryStore:         inMemoryStore,
		isVkMandatory:         isVkMandatory,
		cfgMutex:              sync.RWMutex{},
		requiredHeaders:       requiredHeaders,
		isEnterprise:          config != nil && config.IsEnterprise,
		disableAutoToolInject: disableAutoToolInject,

		objectOwnershipEnforcedFn: objectOwnershipEnforcedFn,
	}
	return plugin, nil
}

// StartResetWorkers resets expired counters after all governance state has been hydrated,
// then starts periodic reset processing.
func (p *GovernancePlugin) StartResetWorkers(ctx context.Context) {
	p.resetWorkersOnce.Do(func() {
		p.lifecycleMutex.Lock()
		defer p.lifecycleMutex.Unlock()

		if p.cleanedUp {
			return
		}

		if p.configStore != nil {
			lockManager := configstore.NewDistributedLockManager(p.configStore, p.logger, configstore.WithDefaultTTL(30*time.Second))
			lock, err := lockManager.NewLock("governance_startup_reset")
			if err != nil {
				p.logger.Warn("failed to create governance startup reset lock: %v", err)
			} else {
				lockAcquired := true
				lockWaitStart := time.Now()
				if err := lock.LockWithRetry(ctx, 10); err != nil {
					p.logger.Warn("failed to acquire governance startup reset lock, skipping startup reset: %v", err)
					lockAcquired = false
				}
				p.logger.Info("[startup-timing] governance_startup_reset lock acquisition took %v (acquired=%t)", time.Since(lockWaitStart), lockAcquired)
				if lockAcquired {
					resetStart := time.Now()
					if err := p.tracker.PerformStartupResets(ctx); err != nil {
						p.logger.Warn("startup reset failed: %v", err)
					}
					p.logger.Info("[startup-timing] PerformStartupResets took %v", time.Since(resetStart))
					if err := lock.Unlock(ctx); err != nil && !errors.Is(err, configstore.ErrLockNotHeld) {
						p.logger.Warn("failed to release governance startup reset lock: %v", err)
					}
				}
			}
		}
		p.tracker.startWorkers(p.ctx)
	})
}

// GetName returns the name of the plugin
func (p *GovernancePlugin) GetName() string {
	return PluginName
}

// UpdateEnforceAuthOnInference updates the enforce auth on inference config
func (p *GovernancePlugin) UpdateEnforceAuthOnInference(enforceAuthOnInference bool) {
	p.cfgMutex.Lock()
	defer p.cfgMutex.Unlock()
	p.isVkMandatory = new(enforceAuthOnInference)
}

// objectOwnershipEnforced reports whether provider objects are restricted to the virtual key
// that created them (client.enforce_vk_object_ownership). It is on unless configured off. The
// transport's getter reads under the same lock config saves hold, so a save never races a request.
func (p *GovernancePlugin) objectOwnershipEnforced() bool {
	return p.objectOwnershipEnforcedFn == nil || p.objectOwnershipEnforcedFn()
}

// HTTPTransportPreAuthHook is a no-op: this plugin does no credential work, so it has
// nothing to do before the transport authenticates the request (HTTPTransportPlugin interface).
func (*GovernancePlugin) HTTPTransportPreAuthHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return nil, nil
}

// HTTPTransportPreHook is retained as a no-op so governance still satisfies the
// HTTPTransportPlugin interface (used by the enterprise wrapper's 503 gate delegation).
// All routing now flows through PreRequestHook: body-having requests via handleRequest,
// large-payload requests via PreRequestHook reading LargePayloadMetadata, and realtime WS
// upgrades via the realtime handler's explicit RunPreRequestHooks call.
func (p *GovernancePlugin) HTTPTransportPreHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return nil, nil
}

// HTTPTransportPostHook intercepts requests after they are processed (governance decision point)
// It modifies the response in-place and returns nil to continue
func (p *GovernancePlugin) HTTPTransportPostHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponse) error {
	return nil
}

// HTTPTransportResponseHeadersHook leaves response headers unchanged.
func (p *GovernancePlugin) HTTPTransportResponseHeadersHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, _ *schemas.HTTPResponseMetadata) error {
	return nil
}

// HTTPTransportStreamChunkHook passes through streaming chunks unchanged
func (p *GovernancePlugin) HTTPTransportStreamChunkHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, chunk *schemas.BifrostStreamChunk) (*schemas.BifrostStreamChunk, error) {
	return chunk, nil
}

// GetBudgetAndRateLimitStatus reports how close a request is to the limits it answers to, for a
// provider and model pair. Exposed so routing rules can test budget_used, tokens_used and request
// counts.
//
// It reads the request's access off its grant rather than taking a credential: what governs a
// request is what granted it, and a rule asking "how much room is left" wants the answer for every
// holder paying, which for a caller granted access by something other than a key is not answerable
// from a key at all. Nothing is passed, so nothing can be passed wrongly.
func (p *GovernancePlugin) GetBudgetAndRateLimitStatus(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string, budgetBaselines map[string]float64, tokenBaselines map[string]int64, requestBaselines map[string]int64) *BudgetAndRateLimitStatus {
	return p.store.GetBudgetAndRateLimitStatus(ctx, provider, model, budgetBaselines, tokenBaselines, requestBaselines)
}

// LoadBalanceProvider picks a weighted provider among those the request may reach for req.Model
// and mutates req.Provider/req.Model with the refined provider/model. Also populates req.Fallbacks
// from the remaining weighted providers if no fallbacks were configured by the caller.
//
// Candidacy comes from the request's grants, so a request that holds providers without presenting
// a key is balanced across them too. Everything it needs comes off the request: the grants say
// which providers may serve it, and the store says which of those can be paid for.
func (p *GovernancePlugin) LoadBalanceProvider(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	provider, modelStr, existingFallbacks := req.GetRequestFields()
	if modelStr == "" {
		return nil
	}

	if provider != "" {
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineGovernance, schemas.LogLevelInfo, fmt.Sprintf("Skipping load balancing for model %s: provider %s already set", modelStr, provider))
		return nil
	}

	ctx.AppendRoutingEngineLog(schemas.RoutingEngineGovernance, schemas.LogLevelInfo, fmt.Sprintf("Load balancing provider for model %s", modelStr))

	access, err := p.ResolveAccess(ctx)
	if err != nil {
		return err
	}
	if access == nil {
		// A request that carries no access enumerates no provider configs, so there is nothing to
		// balance across and the request is routed as it arrived. That is the ordinary key-less case,
		// not a misconfiguration, so it is named rather than warned about.
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineGovernance, schemas.LogLevelInfo, fmt.Sprintf("Request carries no access with provider configs to balance across for model %s, skipping load balancing", modelStr))
		return nil
	}

	// Every provider this request may use at all, before narrowing to the ones that serve
	// this model. Reported as-is because it is what makes the exclusions below readable.
	configuredProviders := access.GrantedProvidersForModel("")
	if len(configuredProviders) == 0 {
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineGovernance, schemas.LogLevelWarn, fmt.Sprintf("No providers are available to this request for model %s, skipping load balancing", modelStr))
		return nil
	}
	p.logger.Debug("[Governance] Request may use %d providers: %v", len(configuredProviders), configuredProviders)
	ctx.AppendRoutingEngineLog(schemas.RoutingEngineGovernance, schemas.LogLevelInfo, fmt.Sprintf("Load balancing model %s across %d available providers: %v", modelStr, len(configuredProviders), configuredProviders))

	// Candidates are the provider configs that permit this model: model allowance, blacklists
	// and composition already applied. Everything below is about which of them may serve the
	// request right now, and which one gets it.
	candidates := access.ProvidersForModel(modelStr)
	serving := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		serving[candidate.Provider] = struct{}{}
	}
	for _, availableProvider := range configuredProviders {
		if _, ok := serving[availableProvider]; !ok {
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineGovernance, schemas.LogLevelInfo, fmt.Sprintf("Provider %s excluded: model %s is not permitted", availableProvider, modelStr))
		}
	}

	eligible := make([]schemas.ProviderCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		// Whether a candidate can be afforded right now is the store's answer, because the store
		// owns what pays for it. Load balancing passes the candidate and does not need to know
		// whether a key, a team or something else is funding it.
		if decision, err := p.store.CheckProviderCandidateExclusion(ctx, access, candidate, modelStr); err != nil || decision != DecisionAllow {
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineGovernance, schemas.LogLevelInfo,
				fmt.Sprintf("Provider %s excluded: %s", candidate.Provider, candidateExclusionReason(decision, err)))
			continue
		}
		eligible = append(eligible, candidate)
	}

	var eligibleProviders []string
	for _, candidate := range eligible {
		eligibleProviders = append(eligibleProviders, candidate.Provider)
	}
	p.logger.Debug("[Governance] Allowed providers after filtering: %v", eligibleProviders)
	ctx.AppendRoutingEngineLog(schemas.RoutingEngineGovernance, schemas.LogLevelInfo, fmt.Sprintf("Allowed providers after filtering: %v", eligibleProviders))

	if len(eligible) == 0 {
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineGovernance, schemas.LogLevelInfo, fmt.Sprintf("No eligible providers remaining after filtering for model %s, skipping load balancing", modelStr))
		// TODO: Send proper error if (overall VK budget/rate limit) or (all provider budgets/rate limits) are violated
		return nil
	}

	// Only weighted candidates can be selected or offered as fallbacks, so a candidate without a
	// weight is as excluded as one a budget refused. Name it for the same reason every other
	// exclusion above is named: the counts below are otherwise impossible to reconcile from the trail.
	weighted := make([]schemas.ProviderCandidate, 0, len(eligible))
	for _, candidate := range eligible {
		if candidate.Weight == nil {
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineGovernance, schemas.LogLevelInfo, fmt.Sprintf("Provider %s excluded: no weight assigned for model %s", candidate.Provider, modelStr))
			continue
		}
		weighted = append(weighted, candidate)
	}

	if len(weighted) == 0 {
		// Everything survived the model-allowance / budget / rate-limit filters, but none of it
		// carries a weight: there is nothing to feed weighted selection. Say so explicitly, so
		// the routing trail explains why governance stops here instead of trailing off after
		// "Allowed providers after filtering: [...]".
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineGovernance, schemas.LogLevelInfo, fmt.Sprintf("No weighted providers for model %s: none of the allowed providers have a weight assigned; skipping load balancing", modelStr))
		return nil
	}

	var selectedProvider schemas.ModelProvider
	totalWeight := 0.0
	for _, candidate := range weighted {
		totalWeight += getWeight(candidate.Weight)
	}
	// Generate random number between 0 and totalWeight
	randomValue := rand.Float64() * totalWeight
	// Select provider based on weighted random selection
	currentWeight := 0.0
	for _, candidate := range weighted {
		currentWeight += getWeight(candidate.Weight)
		if randomValue <= currentWeight {
			selectedProvider = schemas.ModelProvider(candidate.Provider)
			break
		}
	}
	// Fallback: if no provider was selected (shouldn't happen but guard against FP issues)
	if selectedProvider == "" {
		selectedProvider = schemas.ModelProvider(weighted[0].Provider)
	}

	var weightedProviders []string
	for _, candidate := range weighted {
		weightedProviders = append(weightedProviders, candidate.Provider)
	}

	p.logger.Debug("[governance] Selected provider: %s", selectedProvider)
	// The pool selection actually ran over, which is `weighted` and not `eligible`: reporting the
	// wider set would describe candidates the roll could never have landed on, and would not
	// account for the fallbacks added below.
	ctx.AppendRoutingEngineLog(schemas.RoutingEngineGovernance, schemas.LogLevelInfo, fmt.Sprintf("Selected provider %s for model %s (from %d weighted: %v)", selectedProvider, modelStr, len(weighted), weightedProviders))

	refinedModel := modelStr
	// Refine the model for the selected provider
	if p.modelCatalog != nil {
		var err error
		refinedModel, err = p.modelCatalog.RefineModelForProvider(selectedProvider, modelStr)
		if err != nil {
			return err
		}
	}

	req.SetProvider(selectedProvider)
	req.SetModel(refinedModel)

	schemas.AppendToContextList(ctx, schemas.BifrostContextKeyRoutingEnginesUsed, schemas.RoutingEngineGovernance)

	if len(existingFallbacks) == 0 && len(weighted) > 1 {
		fallbackCandidates := append([]schemas.ProviderCandidate(nil), weighted...)
		sort.Slice(fallbackCandidates, func(i, j int) bool {
			return getWeight(fallbackCandidates[i].Weight) > getWeight(fallbackCandidates[j].Weight)
		})

		// Filter out the selected provider and create fallbacks array
		fallbacks := make([]schemas.Fallback, 0, len(fallbackCandidates)-1)
		for _, candidate := range fallbackCandidates {
			if candidate.Provider == string(selectedProvider) {
				continue
			}
			fbProvider := schemas.ModelProvider(candidate.Provider)
			fbModel := modelStr
			if p.modelCatalog != nil {
				refined, err := p.modelCatalog.RefineModelForProvider(fbProvider, modelStr)
				if err != nil {
					p.logger.Warn("failed to refine model for fallback, skipping fallback in governance plugin: %v", err)
					ctx.AppendRoutingEngineLog(schemas.RoutingEngineGovernance, schemas.LogLevelWarn, fmt.Sprintf("Fallback provider %s skipped: failed to refine model %s for this provider", fbProvider, modelStr))
					continue
				}
				fbModel = refined
			}
			fallbacks = append(fallbacks, schemas.Fallback{Provider: fbProvider, Model: fbModel})
		}
		req.SetFallbacks(fallbacks)
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineGovernance, schemas.LogLevelInfo, fmt.Sprintf("Added %d fallback providers", len(fallbacks)))
	}

	return nil
}

// candidateExclusionReason is what a routing log says about a candidate governance would not fund.
//
// Routing logs are read by whoever made the request, so this says what happened in plain words rather
// than naming the decision that produced it. The store answers with a Decision because that is what its
// other checks answer with; turning one into a sentence belongs here, with the log.
func candidateExclusionReason(decision Decision, err error) string {
	switch {
	case isRateLimitViolation(decision):
		return "rate limit violated"
	case isBudgetViolation(decision):
		return "budget limit violated"
	case err != nil:
		return err.Error()
	default:
		return "governance would not fund it"
	}
}

// PublishRoutingAllowlist records, for downstream routing layers, which of the providers the
// request may reach permit modelStr. It is a coarse provider gate
// (BifrostContextKeyRoutingAllowedProviders) layered on top of the model catalog checks those
// layers already run: its purpose is to stop a later routing layer (load balancing,
// model-catalog resolution) from selecting a provider the request may not use for this model,
// even when governance itself couldn't pick one. An empty slice means "no provider is permitted"
// (fail-closed via the empty-provider validation in handleRequest); a request carrying no grants
// publishes nothing.
//
// The virtual key is not consulted: what the request may reach decides the allowlist, so a
// request holding grants without presenting a key is narrowed the same way one with a key is.
//
// Provider prefixes on the request model are already split into req.Provider + bare model at the
// HTTP layer (resolveModelAndProvider), so allowed and blocked model names are matched against
// bare names and plain membership checks are sufficient here.
func (p *GovernancePlugin) PublishRoutingAllowlist(ctx *schemas.BifrostContext, modelStr string) {
	access, err := p.ResolveAccess(ctx)
	if err != nil || access == nil {
		// Publishing nothing is not the same as publishing an empty list: an empty list means no
		// provider is permitted, and would fail-close a request that nothing has narrowed. A request
		// with no grant is refused by evaluation, which is the place to say so.
		return
	}
	ctx.SetValue(schemas.BifrostContextKeyRoutingAllowedProviders, modelProviders(access.GrantedProvidersForModel(modelStr)))
}

// namedProjectNothingScoped reports whether the request named a project and ended up scoped by
// none, and what it named it.
//
// The same shape as presentedGrantBearingCredential above, for the same reason: what the request
// asked for is read off its own input, and only comparing that against what resolution produced can
// tell "asked for nothing" from "asked for something that is not there". A project named with no
// resolved project behind it was not granted (it does not exist, or it does not admit this caller),
// and those are not told apart here, exactly as a credential that resolves to nothing does not say
// whether it never existed or was revoked.
//
// A header that arrived empty still counts as having asked. It named no project, so no project can
// be resolved from it, and treating it as not having asked would serve the request against the
// caller's own access instead of refusing a scope it could not be given.
//
// The resolved id rather than the scoping slot, because that id is set at exactly the moment a
// project is admitted. Reading the slot would answer this question wrongly the moment anything other
// than a project fills it.
func namedProjectNothingScoped(ctx *schemas.BifrostContext) (string, bool) {
	if bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceProjectID) != "" {
		return "", false
	}
	headers, _ := ctx.Value(schemas.BifrostContextKeyRequestHeaders).(map[string]string)
	for _, header := range []string{schemas.HeaderGovernanceProjectID, schemas.HeaderGovernanceProjectName} {
		if named, sent := headers[header]; sent {
			return strings.TrimSpace(named), true
		}
	}
	return "", false
}

// Evaluate is the governance verdict for a request: whether it may proceed, and why not when it
// may not. It is the one entry point: every hook and every caller outside the pipeline arrives
// here, which is also why it resolves what the request may reach if nothing has yet.
//
// The steps it runs are the plugin's own and stay private: a caller asks for the verdict, not for
// one level of it. Their order is load bearing and documented below.
//
// Parameters:
//   - ctx: The Bifrost context
//   - evaluationRequest: The evaluation request with VirtualKey, Provider, Model, and RequestID
//
// Returns:
//   - *EvaluationResult: The governance evaluation result
//   - *schemas.BifrostError: The error to return if request is not allowed, nil if allowed
func (p *GovernancePlugin) Evaluate(ctx *schemas.BifrostContext, evaluationRequest *EvaluationRequest) (*EvaluationResult, *schemas.BifrostError) {
	// Evaluation reads what a request may reach rather than working it out, and not every caller
	// arrives through a hook that has already worked it out. A request with no grant cannot be
	// evaluated at all: nothing settled who it is, so there is nothing to evaluate it as.
	access, err := p.ResolveAccess(ctx)
	if err != nil {
		return p.decide(ctx, &EvaluationResult{
			Decision: DecisionAccessUnresolved,
			Reason:   err.Error(),
		})
	}

	// This request now has the provider and model it will use, so the limits it answers to can be
	// settled and recorded on its grant. Doing it here rather than in a hook covers every path: the
	// streaming, realtime-turn and MCP pipelines run no request hook, and this is the funnel they
	// all pass through. Everything downstream, the checks below and the co-payers named for the
	// log, then reads one settled set instead of assembling its own.
	//
	// A settling error is held rather than refused on the spot: the ordering below puts identity
	// refusals first, and a caller whose credential is dead must be told that before anything about
	// how the request would have been funded.
	//
	// A model that runs as written (a literal batch item, a direct key, skip key selection) was admitted
	// by the literal access, so its limits are gathered from that access too: the alias-aware one
	// drops a permit whose blacklist names an alias target, and that permit's limits with it.
	limits, limitsErr := func() (schemas.Limits, error) {
		if evaluationRequest.LiteralModel {
			prev, _ := ctx.Value(literalLimitsContextKey).(bool)
			ctx.SetValue(literalLimitsContextKey, true)
			defer ctx.SetValue(literalLimitsContextKey, prev)
		}
		g := ctx.Grant()
		if g == nil {
			return nil, nil
		}
		access := g.Access()
		if access != nil && runsAsWritten(ctx) {
			access = literalAccessFor(access, p.modelCatalog, p.inMemoryStore, isCallerCredentialUsed(ctx, p.inMemoryStore, evaluationRequest.Provider, evaluationRequest.RequestType))
		}
		return resolveLimitsWith(ctx, p.store, access, evaluationRequest.Provider, evaluationRequest.Model)
	}()

	// The order of everything below is load bearing:
	//
	//   key identity -> is authentication even present -> access -> limits (key, provider/model,
	//   customer, team, user)
	//
	// Identity is FIRST because a key that may not be used is refused as a key, before anything
	// else speaks for it. Putting any limit ahead of it would answer a revoked key with somebody
	// else's exhausted budget, a 402 or 429 that tells the holder of a dead key which budgets
	// exist and were consulted.
	//
	// Access comes next, and runs for EVERY request, whether or not it presented a key. What a
	// request may reach is a property of the grants it carries and the store decides what those
	// are, so a request granted access by something other than a key is held to the same gates
	// rather than to a second implementation of them alongside. A request carrying no grants at
	// all is unrestricted here, which is what a key-less request has always been. It also runs
	// before any limit, so a caller reaching for something they were never granted is told that,
	// rather than that its budget ran out.
	//
	// Limits come last, in the order they can refuse: the deployment's own provider and model
	// limits, then the key's, then what the key rolls up into (customer, team), then the user.

	// Step 1: was any authentication presented at all? A credential that was presented and turned out to
	// grant nothing is a different answer, reported by the identity step below; telling a caller who
	// supplied a key to supply one is not a useful refusal.
	p.cfgMutex.RLock()
	if !presentedCredentialFor(ctx, evaluationRequest) && p.isVkMandatory != nil && *p.isVkMandatory {
		message := "virtual key is required. Provide a virtual key via the x-bf-vk header."
		if p.isEnterprise {
			message = "authentication is required. Provide a virtual key (x-bf-vk), API key, or user token."
		}
		p.cfgMutex.RUnlock()
		return nil, &schemas.BifrostError{
			Type:       new("virtual_key_required"),
			StatusCode: new(401),
			Error: &schemas.ErrorField{
				Message: message,
			},
			// Declared, like every other refusal here: left to ClassifyErrorType, a bare 401 reads
			// as the provider rejecting Bifrost's key.
			ExtraFields: schemas.BifrostErrorExtraFields{ErrorType: schemas.ErrorTypePolicyAccessDenied},
		}
	}
	p.cfgMutex.RUnlock()

	// Step 2: the access itself: may it be used at all? Whether a credential is real, active and
	// unexpired is settled when its permit is built, so this reads the answer off the permits rather
	// than resolving a key again. A caller that presented a credential no permit could be built for
	// is refused here: no permit means nothing authorised the request, which is a different answer
	// from having presented nothing.
	//
	// Two ways a request can end up with nothing where it expected something, and they are the same
	// question asked of each slot: it presented a credential and nothing granted it, or it named a
	// project and nothing scoped it. Neither is reported by whatever resolved it: a resolver answers
	// with what it found, and this is where not finding it becomes a refusal.
	//
	// The second is why a project the request may not use cannot simply be dropped: doing that would
	// serve the request against the caller's own access, which is more than they asked for and not
	// what they asked for. Like the first, it does not say which of "no such project" and "not
	// yours" it was, because a caller who may not use a project has no business learning it exists.
	//
	// This is the funnel every pipeline passes through, including the streaming, realtime-turn and
	// MCP ones that run no request hook, so refusing here is what makes the answer the same on all
	// of them.
	if refusal := unusablePermit(access); refusal != nil {
		return p.decide(ctx, refusal)
	}
	if access == nil && presentedGrantBearingCredential(ctx) && !ungrantedUserAdmitted(ctx) {
		return p.decide(ctx, &EvaluationResult{
			Decision: DecisionAccessNotFound,
			Reason:   "access not found. The provided credential does not exist or has been revoked.",
		})
	}
	// Blocked rather than not-found, though the shape of the question is the same. A credential that
	// resolves to nothing is an authentication failure and says so; a caller who authenticated fine
	// and named a project they may not have is being refused, not asked to identify themselves again.
	if named, nothingScoped := namedProjectNothingScoped(ctx); nothingScoped {
		return p.decide(ctx, &EvaluationResult{
			Decision: DecisionAccessBlocked,
			Reason:   fmt.Sprintf("project %q not found. It does not exist or does not admit this request.", named),
		})
	}

	// Step 3: what the request may reach.
	result := p.resolver.evaluateAccess(ctx, evaluationRequest, access)

	// A request whose payers could not be settled is refused before any limit is consulted: there
	// is no list to check, and serving it would spend money nothing agreed to spend. After the
	// access step, so a request that was never allowed to reach the pair is told that instead.
	// Skipped for a request that asked not to be checked against anything it answers to: it spends
	// nothing, so an unsettled payer list is not something it depends on either.
	if result.Decision == DecisionAllow && limitsErr != nil && !spendingChecksSkipped(ctx) {
		result = &EvaluationResult{
			Decision: DecisionAccessBlocked,
			Reason:   limitsErr.Error(),
		}
	}

	// Step 4: what the request can afford. One check over every limit covering this attempt, the
	// deployment's provider limits, the model configs that apply, and whatever the permits are
	// funded by, so no step here knows what kind of holder is paying.
	if result.Decision == DecisionAllow {
		result = p.resolver.evaluateLimits(ctx, evaluationRequest, limits)
	}

	// Check the actual MCP tools injected into the request against what the request may reach.
	// BifrostContextKeyMCPAddedTools is populated by AddToolsToRequest (which runs before
	// PreLLMHook), so it contains the real expanded tool names (e.g. "youtube-search") rather
	// than raw header patterns (e.g. "youtube-*"), giving us exact per-tool validation.
	if result.Decision == DecisionAllow && access != nil {
		if addedTools, ok := ctx.Value(schemas.BifrostContextKeyMCPAddedTools).([]string); ok && len(addedTools) > 0 {
			var disallowed []string
			var deniedBy []schemas.Permit
			for _, tool := range addedTools {
				if !access.IsMCPToolAllowed(tool) {
					disallowed = append(disallowed, tool)
					if deniedBy == nil {
						deniedBy = access.DeniedPermitsForMCPTool(tool)
					}
				}
			}
			if len(disallowed) > 0 {
				result = &EvaluationResult{
					Decision: DecisionMCPToolBlocked,
					Reason:   denialReason(fmt.Sprintf("MCP tools not allowed: %s", strings.Join(disallowed, ", ")), deniedBy),
				}
			}
		}
	}

	return p.decide(ctx, result)
}

// unusablePermit is the refusal for a request that carries a permit that may not be used: one that
// is inactive, or has expired. Whether it may be used is settled when the permit is built, so this
// reads the answer off it. Nil when every permit the request carries may be used, or it carries
// none, which the funnel answers separately by what was presented.
//
// Every slot is judged, because a request scoped by a second permit answers to both, and a permit
// that has been deactivated or has expired grants nothing whichever slot it sits in. Nothing in the
// fold reads either flag (it answers what a permit enumerates, not whether the permit may still be
// used), so a scoping permit nobody checked here would go on permitting everything it names.
func unusablePermit(access schemas.Access) *EvaluationResult {
	if access == nil {
		return nil
	}
	permits := make([]schemas.Permit, 0, len(access.Bases())+1)
	permits = append(permits, access.Bases()...)
	permits = append(permits, access.Scoping())
	for _, permit := range permits {
		if permit == nil {
			continue
		}
		if !permit.IsActive() {
			return &EvaluationResult{
				Decision: DecisionAccessBlocked,
				Reason:   fmt.Sprintf("%s is inactive", grant.PermitType(permit.Type()).PrettyString()),
			}
		}
		if permit.IsExpired() {
			return &EvaluationResult{
				Decision: DecisionAccessBlocked,
				Reason:   fmt.Sprintf("%s has expired", grant.PermitType(permit.Type()).PrettyString()),
			}
		}
	}
	return nil
}

// refusal builds the error a governance decision refuses a request with.
func refusal(result *EvaluationResult, statusCode int, errorType schemas.ErrorType) *schemas.BifrostError {
	return &schemas.BifrostError{
		// Type stays the raw decision: it is the client-visible error contract.
		Type:       new(string(result.Decision)),
		StatusCode: new(statusCode),
		Error: &schemas.ErrorField{
			Message: result.Reason,
		},
		ExtraFields: schemas.BifrostErrorExtraFields{ErrorType: errorType},
	}
}

// decide turns a governance decision into what the caller gets back: the result, and the error to
// refuse the request with when it was not allowed. Every step of Evaluate ends here, so a refusal
// is marked on the request and mapped to a status in one place regardless of which step refused.
func (p *GovernancePlugin) decide(ctx *schemas.BifrostContext, result *EvaluationResult) (*EvaluationResult, *schemas.BifrostError) {
	// Mark request as rejected in context if not allowed
	if result.Decision != DecisionAllow {
		if ctx != nil {
			if _, ok := ctx.Value(governanceRejectedContextKey).(bool); !ok {
				ctx.SetValue(governanceRejectedContextKey, true)
			}
		}
	}

	// Handle decision
	switch result.Decision {
	case DecisionAllow:
		// Clear any prior rejection flag (e.g. from a failed primary attempt
		// before a fallback retry). Without this, PostLLMHook would see the
		// stale flag and skip budget/rate-limit ID collection for the
		// successful fallback attempt.
		if ctx != nil {
			ctx.ClearValue(governanceRejectedContextKey)
		}
		return result, nil

	case DecisionAccessNotFound:
		// The credential itself did not resolve, so this is a failure to authenticate rather than
		// a permission the caller lacks.
		return result, refusal(result, 401, schemas.ErrorTypePolicyAccessDenied)

	case DecisionAccessBlocked:
		return result, refusal(result, 403, schemas.ErrorTypePolicyAccessDenied)

	case DecisionModelBlocked:
		return result, refusal(result, 403, schemas.ErrorTypePolicyModelBlocked)

	case DecisionProviderBlocked:
		return result, refusal(result, 403, schemas.ErrorTypePolicyProviderBlocked)

	case DecisionRateLimited, DecisionTokenLimited, DecisionRequestLimited:
		return result, refusal(result, 429, schemas.ErrorTypePolicyRateLimited)

	case DecisionBudgetExceeded:
		return result, refusal(result, 402, schemas.ErrorTypePolicyBudgetExceeded)

	case DecisionMCPToolBlocked:
		return result, refusal(result, 403, schemas.ErrorTypePolicyToolBlocked)

	case DecisionAccessUnresolved:
		// A wiring fault, not a policy decision: the request reached evaluation without the grant
		// every transport installs, so the deployment is misassembled rather than the caller refused.
		return result, refusal(result, 500, schemas.ErrorTypeBifrostInternal)

	default:
		// Fallback to deny for unknown decisions
		return result, &schemas.BifrostError{
			Type: new(string(result.Decision)),
			Error: &schemas.ErrorField{
				Message: "Governance decision error",
			},
		}
	}
}

// ResolveAccess resolves what a request may reach and records it on the request's grant, once per
// request. Later calls find the answer already recorded and return it, so calling it wherever a
// request is first seen costs one read on all but the first.
//
// Once per request, not per attempt: what a request may reach is a fact about the caller, and a
// request that fails over changes its provider, not its caller. What an attempt answers to in
// limits is settled separately, once its provider and model are known (see resolveLimits).
//
// Resolving is the store's answer to what permits the request carries, folded under one
// composition mode. Because the store decides that, a deployment resolving permit holders beyond
// virtual keys answers for them here without this path changing.
//
// Two places call it. The request hook, because that is where a request's grant decisions start on
// the ordinary path. And evaluation, because it is the one funnel every evaluating caller passes
// through, including the streaming, realtime-turn and MCP pipelines, which never run the request
// hook, and callers that evaluate governance with no hook in front of them at all.
//
// Every request context carries a grant, installed by the transport that built it. One that does
// not is a wiring fault, and this reports it as such rather than working around it: nothing here
// installs a grant, because a grant nobody settled an identity on answers every question wrongly.
//
// A request that carries no permit at all resolves to nil rather than to access permitting nothing,
// and nothing is recorded for it: it is unrestricted, as a request nothing granted anything has
// always been, and consumers read the absence as that.
func (p *GovernancePlugin) ResolveAccess(ctx *schemas.BifrostContext) (schemas.Access, error) {
	if ctx == nil {
		return nil, errors.New("nil context")
	}
	g := ctx.Grant()
	if g == nil {
		return nil, errors.New("request carries no grant; the transport did not settle who the request is")
	}
	if access := g.Access(); access != nil {
		return access, nil
	}
	bases, levelMode, scoping, mode := p.store.ResolvePermits(ctx)
	if len(bases) == 0 && scoping == nil {
		return nil, nil
	}
	access := p.newAccess(ctx, bases, levelMode, scoping, mode)
	g.SetAccess(access)
	return access, nil
}

// ResolveFallbackAccess is the access a fallback on provider will be matched against, asked before
// the chain runs. Core drops the first attempt's direct key and key pins before any fallback, so none
// of them counts; a token that skips key selection stays (see isCallerCredentialUsed). A key the fallback
// itself pins is not known here, so an alias is judged over every key the permit allows.
func (p *GovernancePlugin) ResolveFallbackAccess(ctx *schemas.BifrostContext, provider schemas.ModelProvider, requestType schemas.RequestType) (schemas.Access, error) {
	access, err := p.ResolveAccess(ctx)
	if err != nil || access == nil {
		return access, err
	}
	if bifrost.GetBoolFromContext(ctx, schemas.BifrostContextKeySkipKeySelection) {
		return literalAccessFor(access, p.modelCatalog, p.inMemoryStore, bifrost.IsKeySkippingAllowed(configuredBaseProvider(p.inMemoryStore, provider), requestType)), nil
	}
	full, ok := access.(*grant.Access)
	if !ok {
		return access, nil
	}
	// WithModelMatcher copies, so the request's own access is left as it is. Without a context the
	// matcher and the alias targets see no direct key and no pin.
	return full.WithModelMatcher(nil).WithKeyScopedMatcher(p.modelMatcher(nil)).WithAliasTargets(p.aliasTargets(nil)), nil
}

// newAccess folds the permits into an access whose model checks resolve key aliases the way key
// selection will for this request: through the model catalog, over the keys that can serve it.
func (p *GovernancePlugin) newAccess(ctx *schemas.BifrostContext, bases []schemas.Permit, levelMode grant.CompositionMode, scoping schemas.Permit, mode grant.CompositionMode) *grant.Access {
	return grant.NewAccess(bases, levelMode, scoping, mode, nil).
		WithKeyScopedMatcher(p.modelMatcher(ctx)).
		WithAliasTargets(p.aliasTargets(ctx))
}

// modelMatcher is how an access resolves a model name against a provider's allowed-models list:
// through the model catalog, with the provider's own configuration, so cross-provider naming and
// provider-prefixed entries resolve exactly as they do everywhere else. Without a catalog, names
// are matched as written. A name that only a key alias makes allowed is judged over the keys that
// can serve this request (see allowedThroughKeys).
func (p *GovernancePlugin) modelMatcher(ctx *schemas.BifrostContext) grant.KeyScopedModelMatcher {
	if p.modelCatalog == nil {
		return nil
	}
	return func(provider, model string, allowed, keyIDs []string) bool {
		var providerConfig *configstore.ProviderConfig
		if p.inMemoryStore != nil {
			if config, ok := configuredProvider(p.inMemoryStore, schemas.ModelProvider(provider)); ok {
				providerConfig = &config
			}
		}
		return allowedThroughKeys(contextOf(ctx), p.modelCatalog, schemas.ModelProvider(provider), model, providerConfig, allowed, keyIDs)
	}
}

// contextOf is ctx as a context.Context, nil when ctx is. The access closures hold the concrete
// pointer, a word smaller than the interface, since they are built for every request.
func contextOf(ctx *schemas.BifrostContext) context.Context {
	if ctx == nil {
		return nil
	}
	return ctx
}

// allowedThroughKeys is IsModelAllowedForProvider with the key-alias rule held to the keys key
// selection can pick for this request: only keys the permit's key restriction allows, and the pinned
// key when the request pins one. providerConfig must be the caller's own copy.
//
// The pin is consulted only when the unpinned keys refuse the alias. Narrowing a set of keys that
// all map the name to an allowed model can only turn the answer into a refusal where the pin names
// no key that can serve the name, and core refuses that request at key selection anyway; so the
// common alias request reads nothing from the context. A request that runs as written (a direct key,
// skip key selection) never has an alias resolved, but is admitted on the literal access (see
// literalAccessFor), so this access never decides what such a request may use.
func allowedThroughKeys(ctx context.Context, catalog *modelcatalog.ModelCatalog, provider schemas.ModelProvider, model string, providerConfig *configstore.ProviderConfig, allowed, keyIDs []string) bool {
	if providerConfig == nil || !modelcatalog.HasKeyAliases(providerConfig.Keys) {
		return catalog.IsModelAllowedForProvider(provider, model, providerConfig, schemas.WhiteList(allowed))
	}
	keys := providerConfig.Keys
	providerConfig.Keys = nil // the direct match only; the alias rule runs below over the servable keys
	if catalog.IsModelAllowedForProvider(provider, model, providerConfig, schemas.WhiteList(allowed)) {
		return true
	}
	if !modelcatalog.MayBeKeyAlias(provider, model, keys) {
		return false
	}
	if catalog.KeyAliasesResolveToAllowed(provider, model, keys, schemas.WhiteList(keyIDs), schemas.WhiteList(allowed)) {
		return true
	}
	pinned, ok := pinnedKeys(ctx, keys)
	if !ok || len(pinned) == len(keys) || runsAsWritten(ctx) {
		return false
	}
	return catalog.KeyAliasesResolveToAllowed(provider, model, pinned, schemas.WhiteList(keyIDs), schemas.WhiteList(allowed))
}

// aliasTargets is how an access learns which models a requested name can become through the
// provider's key aliases, resolved only at key selection: over the pinned key when the request pins
// one, and over the keys the permit allows. A request that runs as written becomes nothing else.
func (p *GovernancePlugin) aliasTargets(ctx *schemas.BifrostContext) grant.AliasTargets {
	return func(provider, model string, keyIDs []string, visit func(target string)) {
		if p.inMemoryStore == nil {
			return
		}
		cfg, ok := configuredProvider(p.inMemoryStore, schemas.ModelProvider(provider))
		if !ok || !modelcatalog.HasKeyAliases(cfg.Keys) || !modelcatalog.MayBeKeyAlias(schemas.ModelProvider(provider), model, cfg.Keys) || runsAsWritten(contextOf(ctx)) {
			return
		}
		keys, ok := pinnedKeys(contextOf(ctx), cfg.Keys)
		if !ok {
			return
		}
		modelcatalog.KeyAliasTargets(model, keys, schemas.WhiteList(keyIDs), visit)
	}
}

// resolveLimits settles the limits an attempt answers to, now that the provider and model it will
// use are known, and records them on the request's grant for everything downstream.
//
// Until this runs, only the limits that can tell one provider from another are consulted, by load
// balancing, one candidate at a time. What funds a holder across every provider, and what a model
// costs, are settled here.
//
// The result is one list, not several sources a caller combines: what is checked, what is named as
// a co-payer on the log row, and what is charged all read the same answer, so they cannot disagree
// about which limits an attempt was subject to. It is replaced whole for the next attempt, which
// may use another provider.
//
// A request carrying no access is still subject to the deployment's own limits, and they are
// settled for it the same way. A context carrying no grant is a wiring fault evaluation has
// already refused by the time this runs; it settles nothing.
//
// What the list holds is the store's to assemble (see GovernanceStore.GatherLimits): a store that
// composes several possible payers settles there on who pays, and this only records the answer. An
// error is a request whose payers cannot be settled at all; nothing is recorded for it, and the
// funnel refuses it rather than serving it against half an answer.
func resolveLimits(ctx *schemas.BifrostContext, store GovernanceStore, provider schemas.ModelProvider, model string) (schemas.Limits, error) {
	g := ctx.Grant()
	if g == nil {
		return nil, nil
	}
	return resolveLimitsWith(ctx, store, g.Access(), provider, model)
}

// resolveLimitsWith is resolveLimits over a given access rather than the grant's own, for a request
// whose model check used a different one (see literalAccessFor). The grant is still where the
// settled limits are recorded.
func resolveLimitsWith(ctx *schemas.BifrostContext, store GovernanceStore, access schemas.Access, provider schemas.ModelProvider, model string) (schemas.Limits, error) {
	g := ctx.Grant()
	if g == nil {
		return nil, nil
	}
	budgets, rateLimits, err := store.GatherLimits(ctx, access, provider, model)
	if err != nil {
		return nil, err
	}
	limits := grant.NewLimits(budgets, rateLimits)
	g.SetLimits(limits)
	return limits, nil
}

// PreRequestHook is the per-request governance phase: it resolves the request's access, completes
// its identity on the grant for downstream plugins, and narrows the MCP tool list to what the
// access allows.
//
// It deliberately runs before the routing plugin so a routing rule evaluates against a fully
// stamped context. The provider allowlist and load balancing that used to live here now run
// from the routing plugin after rule evaluation, through PublishRoutingAllowlist and
// LoadBalanceProvider, because both must act on the post-rule model.
//
// Realtime + generic streaming bypass handleRequest (see core/bifrost.go
// RunRealtimeTurnPreHooks / RunStreamPreHooks) and are still handled at HTTPTransportPreHook.
func (p *GovernancePlugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	if req.RequestType == schemas.PassthroughRequest || req.RequestType == schemas.PassthroughStreamRequest {
		return nil
	}

	// The request's provider is a fact access resolution needs to apply provider-scoped grants, and it
	// rides on the request, not the context. Stamp it before resolving so the resolved access reflects
	// it. The /mcp path carries no request model and never stamps this, so a provider-scoped grant
	// stays inert there, which is the intended behaviour.
	if provider, _, _ := req.GetRequestFields(); provider != "" {
		ctx.SetValue(schemas.BifrostContextKeyGovernanceRequestProvider, string(provider))
	}

	// Resolve the request's access and record it before anything derives a decision from the
	// credential, so every consumer of this request reads the same answer instead of working out its
	// own, starting with the tool-list pruning just below. Resolving is also what completes this
	// request's identity, so nothing here reads the key a second time to do it.
	access, err := p.ResolveAccess(ctx)
	if err != nil {
		return err
	}

	// Whether the credential may be used at all is settled when its permit is built, so this reads
	// the answer off the permits. Asking the key again would answer a settled question from a second
	// source. Nothing is refused here: this hook only stamps and prunes, and the funnel refuses.
	if access == nil || unusablePermit(access) != nil {
		// A model call admitted on a direct key alone where a credential is required is served,
		// but no tool may run for it: a tool call needs a grant-bearing credential, so tools
		// attached here would only be refused mid-loop. The empty list means no tool is attached.
		if access == nil && p.directKeyOnlyUnderMandatoryAuth(ctx) {
			ctx.SetValue(schemas.MCPContextKeyIncludeTools, noMCPToolsIncludeList)
		}
		return nil
	}

	// A caller-provided include-tools list can only narrow the virtual key's
	// tool grant, never expand it — prune entries the key does not allow.
	includeToolsProvided := p.pruneMCPIncludeToolsFromContext(ctx, access)

	p.cfgMutex.RLock()
	autoInjectDisabled := p.disableAutoToolInject != nil && *p.disableAutoToolInject
	p.cfgMutex.RUnlock()
	// An include-clients filter opts the request into tool injection even when
	// auto-injection is disabled (see ParseAndAddToolsToRequest in core/mcp), so
	// the key's allowlist must be stamped on every path where injection can run.
	includeClientsPresent := ctx.Value(schemas.MCPContextKeyIncludeClients) != nil
	if !includeToolsProvided && (!autoInjectDisabled || includeClientsPresent) {
		// An access that lists nothing because it grants nothing stamps an empty list, which
		// downstream reads as no tool being permitted: that is the answer, and it belongs on ctx.
		if tools := access.MCPToolIncludeList(); tools != nil {
			ctx.SetValue(schemas.MCPContextKeyIncludeTools, tools)
		}
	}

	return nil
}

// PreLLMHook intercepts requests before they are processed (governance decision point)
// Parameters:
//   - ctx: The Bifrost context
//   - req: The Bifrost request to be processed
//
// Returns:
//   - *schemas.BifrostRequest: The processed request
//   - *schemas.LLMPluginShortCircuit: The plugin short circuit if the request is not allowed
//   - error: Any error that occurred during processing
func (p *GovernancePlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	// Validate required headers are present
	if headerErr := p.validateRequiredHeaders(ctx); headerErr != nil {
		return req, &schemas.LLMPluginShortCircuit{Error: headerErr}, nil
	}
	// Getting provider and mode from the request
	provider, model, _ := req.GetRequestFields()
	// Create request context for evaluation
	evaluationRequest := &EvaluationRequest{
		RequestType:      req.RequestType,
		Provider:         provider,
		Model:            model,
		OpaqueBatchInput: isOpaqueBatchInput(req),
	}
	// A passthrough body is forwarded as the provider reads it, and a task array (Runware) names a
	// model per task that the request itself may not carry. Every model the body names is
	// evaluated the way inline batch items are, before the request's own pass; a request naming
	// no model anywhere is marked so the model gate can refuse it under a restricted access. The
	// limits each body model settles are kept: usage is charged against the request's own pass,
	// so a body model's limit that pass does not settle would be checked and never charged.
	//
	// A server tool that names a model of its own (Anthropic's advisor) has the provider run that
	// model on the key's behalf within the same request, so it is a body model just the same.
	var bodyModelLimits map[string]string // limit id -> the body model that settled it
	isPassthrough := req.RequestType == schemas.PassthroughRequest || req.RequestType == schemas.PassthroughStreamRequest
	toolModels := serverToolModels(req)
	if isPassthrough || len(toolModels) > 0 {
		var bodyModels []string
		if isPassthrough {
			if p.bodyNamesModels(provider) {
				bodyModels = passthroughBodyModels(req)
			}
			evaluationRequest.ModelUnseen = model == "" && len(bodyModels) == 0
		}
		for _, toolModel := range toolModels {
			if !slices.Contains(bodyModels, toolModel) {
				bodyModels = append(bodyModels, toolModel)
			}
		}
		resourceNamed := p.namesModelsAsResources(provider)
		for _, bodyModel := range bodyModels {
			if resourceNamed {
				bodyModel = bareResourceModel(bodyModel)
			}
			if bodyModel == model {
				continue
			}
			bodyEvaluationRequest := *evaluationRequest
			bodyEvaluationRequest.Model = bodyModel
			_, bifrostError := p.Evaluate(ctx, &bodyEvaluationRequest)
			if bifrostError != nil {
				return req, &schemas.LLMPluginShortCircuit{
					Error: bifrostError,
				}, nil
			}
			if g := ctx.Grant(); g != nil && g.Limits() != nil {
				if bodyModelLimits == nil {
					bodyModelLimits = make(map[string]string)
				}
				for _, limit := range append(g.Limits().Budgets(), g.Limits().RateLimits()...) {
					if _, seen := bodyModelLimits[limit.ID]; !seen {
						bodyModelLimits[limit.ID] = bodyModel
					}
				}
			}
		}
	}
	// A batch create fans out to many completions, each naming its own model, so
	// every model it will run is evaluated before the request itself. Each pass
	// settles that model's limits on the access and checks them; the request's own
	// pass, last, leaves the access as it would be without the extra passes. Nothing
	// reached from here charges usage, so the passes cannot double-count it.
	if req.RequestType == schemas.BatchCreateRequest && req.BatchCreateRequest != nil && len(req.BatchCreateRequest.Requests) > 0 {
		itemModels := BatchItemModels(req)
		for _, batchModel := range BatchCreateModels(req, model) {
			batchEvaluationRequest := *evaluationRequest
			batchEvaluationRequest.Model = batchModel
			batchEvaluationRequest.LiteralModel = slices.Contains(itemModels, batchModel)
			_, bifrostError := p.Evaluate(ctx, &batchEvaluationRequest)
			if bifrostError != nil {
				return req, &schemas.LLMPluginShortCircuit{
					Error: bifrostError,
				}, nil
			}
		}
	}
	// Evaluate governance using common function
	_, bifrostError := p.Evaluate(ctx, evaluationRequest)
	// Convert BifrostError to LLMPluginShortCircuit if needed
	if bifrostError != nil {
		return req, &schemas.LLMPluginShortCircuit{
			Error: bifrostError,
		}, nil
	}
	if shortCircuit := refuseUnchargedBodyModelLimits(ctx, bodyModelLimits); shortCircuit != nil {
		return req, shortCircuit, nil
	}

	// A provider object addressed by id belongs to the virtual key that created it; see providerjobs.go.
	if shortCircuit := p.enforceProviderObjectOwnership(ctx, req); shortCircuit != nil {
		return req, shortCircuit, nil
	}

	return req, nil, nil
}

// refuseUnchargedBodyModelLimits refuses a passthrough request when a model its body names settled
// a limit that the request's own pass did not: usage is charged against that pass alone, and a mixed
// task array cannot be split by model, so the body model's budget or rate limit would be checked
// and never charged. The caller sends one model per request instead.
func refuseUnchargedBodyModelLimits(ctx *schemas.BifrostContext, bodyModelLimits map[string]string) *schemas.LLMPluginShortCircuit {
	if len(bodyModelLimits) == 0 {
		return nil
	}
	charged := map[string]struct{}{}
	if g := ctx.Grant(); g != nil && g.Limits() != nil {
		for _, limit := range append(g.Limits().Budgets(), g.Limits().RateLimits()...) {
			charged[limit.ID] = struct{}{}
		}
	}
	var models []string
	for id, model := range bodyModelLimits {
		if _, ok := charged[id]; !ok && !slices.Contains(models, model) {
			models = append(models, model)
		}
	}
	if len(models) == 0 {
		return nil
	}
	slices.Sort(models)
	ctx.SetValue(governanceRejectedContextKey, true)
	return &schemas.LLMPluginShortCircuit{Error: &schemas.BifrostError{
		Type:       bifrost.Ptr(string(DecisionModelLimitsUnattributable)),
		StatusCode: bifrost.Ptr(400),
		Error: &schemas.ErrorField{Message: fmt.Sprintf("the request body names models with budgets or rate limits of their own (%s) that one request cannot be charged against; send one model per request",
			strings.Join(models, ", "))},
	}}
}

// serverToolModels returns every distinct model the request's server tools name: the "model" of an
// advisor tool (Anthropic Messages, /v1/responses and the Go SDK all arrive as Responses requests).
// Every place a tool can ride to the provider is read, not only the parsed tools: ExtraParams
// "tools" (merged onto the wire when extra-params passthrough is on), a raw request body (sent
// verbatim when raw forwarding is on, and only set then), a passthrough body, and inline batch
// items. JSON is walked key by key so a duplicated or escaped "tools", "type" or "model" key names
// every model a provider's parser could pick. A provider prefix ("anthropic/<id>") is dropped the
// way the provider drops it before forwarding. A request without such a tool allocates nothing.
func serverToolModels(req *schemas.BifrostRequest) []string {
	var models []string
	add := func(m string) {
		m = strings.TrimSpace(m)
		if m == "" {
			return
		}
		if prefixProvider, bare := schemas.ParseModelString(m, ""); prefixProvider != "" {
			m = bare
		}
		if !slices.Contains(models, m) {
			// m may view a request body read without a copy (see jsonView); keep a copy of its own.
			models = append(models, strings.Clone(m))
		}
	}
	if rr := req.ResponsesRequest; rr != nil {
		if rr.Params != nil {
			for i := range rr.Params.Tools {
				if advisor := rr.Params.Tools[i].ResponsesToolAdvisor; advisor != nil {
					add(advisor.Model)
				}
			}
			addToolsValueModels(rr.Params.ExtraParams["tools"], add)
		}
		addBodyToolModels(rr.RawRequestBody, add)
	}
	if cr := req.ChatRequest; cr != nil {
		if cr.Params != nil {
			addToolsValueModels(cr.Params.ExtraParams["tools"], add)
		}
		addBodyToolModels(cr.RawRequestBody, add)
	}
	if req.PassthroughRequest != nil {
		addBodyToolModels(req.PassthroughRequest.Body, add)
	}
	if br := req.BatchCreateRequest; br != nil {
		for i := range br.Requests {
			addToolsValueModels(br.Requests[i].Body["tools"], add)
			addToolsValueModels(br.Requests[i].Params["tools"], add)
		}
		if len(br.RawRequestBody) > 0 {
			forEachKey(gjson.Parse(jsonView(br.RawRequestBody)), "requests", func(items gjson.Result) {
				items.ForEach(func(_, item gjson.Result) bool {
					forEachKey(item, "params", func(params gjson.Result) { addToolArrayModels(params, add) })
					forEachKey(item, "body", func(body gjson.Result) { addToolArrayModels(body, add) })
					return true
				})
			})
		}
	}
	return models
}

// addToolsValueModels adds the advisor models of a decoded "tools" value (ExtraParams, a batch
// item), whatever Go shape it arrived in, by reading the JSON it will be sent as.
func addToolsValueModels(tools any, add func(string)) {
	var raw []byte
	switch v := tools.(type) {
	case nil:
		return
	case json.RawMessage:
		raw = v
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	default:
		var err error
		if raw, err = schemas.Marshal(v); err != nil {
			return
		}
	}
	addToolListModels(gjson.Parse(jsonView(raw)), add)
}

// addBodyToolModels adds the advisor models of a JSON request body's "tools" arrays.
func addBodyToolModels(body []byte, add func(string)) {
	if len(body) > 0 {
		addToolArrayModels(gjson.Parse(jsonView(body)), add)
	}
}

// jsonView returns body as a string without copying it, for a read-only gjson scan that finishes
// before the hook returns; any string kept from the scan is cloned.
func jsonView(body []byte) string {
	return unsafe.String(unsafe.SliceData(body), len(body))
}

// addToolArrayModels adds the advisor models of every "tools" array of object.
func addToolArrayModels(object gjson.Result, add func(string)) {
	forEachKey(object, "tools", func(tools gjson.Result) { addToolListModels(tools, add) })
}

// addToolListModels adds the models of each advisor tool in a tools array.
func addToolListModels(tools gjson.Result, add func(string)) {
	if !tools.IsArray() {
		return
	}
	tools.ForEach(func(_, tool gjson.Result) bool {
		isAdvisor := false
		forEachKey(tool, "type", func(t gjson.Result) {
			if t.Type == gjson.String && strings.HasPrefix(t.Str, "advisor") {
				isAdvisor = true
			}
		})
		if isAdvisor {
			forEachKey(tool, "model", func(m gjson.Result) {
				if m.Type == gjson.String {
					add(m.Str)
				}
			})
		}
		return true
	})
}

// forEachKey calls fn with the value of every member of object named name, duplicates included.
func forEachKey(object gjson.Result, name string, fn func(gjson.Result)) {
	if !object.IsObject() {
		return
	}
	object.ForEach(func(key, value gjson.Result) bool {
		if key.Str == name {
			fn(value)
		}
		return true
	})
}

// passthroughBodyModels returns every distinct model a passthrough body names: the "model" of a
// JSON object body, or of each task in a JSON array body (Runware). The router has already
// refused malformed model keys, so a model that is not a string is simply not one here.
func passthroughBodyModels(req *schemas.BifrostRequest) []string {
	if req.PassthroughRequest == nil || len(req.PassthroughRequest.Body) == 0 || !gjson.ValidBytes(req.PassthroughRequest.Body) {
		return nil
	}
	root := gjson.ParseBytes(req.PassthroughRequest.Body)
	seen := make(map[string]struct{})
	var models []string
	add := func(object gjson.Result) bool {
		if value := object.Get("model"); value.Type == gjson.String {
			if m := strings.TrimSpace(value.Str); m != "" {
				if _, ok := seen[m]; !ok {
					seen[m] = struct{}{}
					models = append(models, m)
				}
			}
		}
		return true
	}
	switch {
	case root.IsObject():
		add(root)
	case root.IsArray():
		root.ForEach(func(_, task gjson.Result) bool {
			if task.IsObject() {
				add(task)
			}
			return true
		})
	}
	return models
}

// bodyNamesModels reports whether a passthrough body's "model" is a Bifrost model. SageMaker's is the
// container's own served name: the endpoint in the path is the model, and the router already set it.
func (p *GovernancePlugin) bodyNamesModels(provider schemas.ModelProvider) bool {
	return configuredBaseProvider(p.inMemoryStore, provider) != schemas.SageMaker
}

// namesModelsAsResources reports whether a provider name reaches Gemini or Vertex, whose bodies
// name a model by its resource name rather than its bare id.
func (p *GovernancePlugin) namesModelsAsResources(provider schemas.ModelProvider) bool {
	base := configuredBaseProvider(p.inMemoryStore, provider)
	return base == schemas.Gemini || base == schemas.Vertex
}

// bareResourceModel reduces a GenAI or Vertex model resource name ("models/<id>",
// "tunedModels/<id>", "publishers/google/models/<id>", "projects/<p>/locations/<l>/publishers/
// google/models/<id>") to the bare id, the way the router reduces the request model, so a body and
// the request it rides on are judged on the same name. Anything else is returned unchanged.
func bareResourceModel(model string) string {
	if !strings.HasPrefix(model, "models/") && !strings.HasPrefix(model, "tunedModels/") &&
		!strings.HasPrefix(model, "projects/") && !strings.HasPrefix(model, "publishers/") {
		return model
	}
	parts := strings.Split(model, "/")
	for i, part := range parts {
		if (part == "models" || part == "tunedModels") && i+1 < len(parts) {
			id := parts[i+1]
			if colon := strings.Index(id, ":"); colon > 0 {
				id = id[:colon]
			}
			if id = strings.TrimSpace(id); id != "" {
				return id
			}
			break
		}
	}
	return model
}

// isOpaqueBatchInput reports whether a batch create's work is an uploaded file or blob, so the
// models it will run are not visible on the request. Inline items beside a file do not make the
// batch inline: no provider runs them then. OpenAI, Azure and Bedrock submit the file and drop
// the items, Gemini and Vertex refuse the mix, so the items are at most a decoy for the model
// check and the file rule has to hold.
func isOpaqueBatchInput(req *schemas.BifrostRequest) bool {
	if req.RequestType != schemas.BatchCreateRequest || req.BatchCreateRequest == nil {
		return false
	}
	batch := req.BatchCreateRequest
	return batch.InputFileID != "" || (batch.InputBlob != nil && strings.TrimSpace(*batch.InputBlob) != "")
}

// BatchItemModels returns the distinct models the inline items of a batch create name. They reach
// the provider as written, unlike the request's own model, so governance holds them to the literal
// name.
func BatchItemModels(req *schemas.BifrostRequest) []string {
	if req.RequestType != schemas.BatchCreateRequest || req.BatchCreateRequest == nil {
		return nil
	}
	var models []string
	for _, item := range req.BatchCreateRequest.Requests {
		forEachItemModel(item, func(m string) {
			if !slices.Contains(models, m) {
				models = append(models, m)
			}
		})
	}
	return models
}

// forEachItemModel calls fn with every non-empty string "model" an inline batch item names, Body
// first and then Params. Providers disagree on which map they send (Anthropic sends Params and
// falls back to Body), so every model an item could run is visited rather than the first found.
func forEachItemModel(item schemas.BatchRequestItem, fn func(model string)) {
	for _, body := range [2]map[string]any{item.Body, item.Params} {
		if m, ok := body["model"].(string); ok && m != "" {
			fn(m)
		}
	}
}

// BatchCreateModels returns every distinct model an inline batch create will run,
// starting with the request's own model.
func BatchCreateModels(req *schemas.BifrostRequest, model string) []string {
	if req.RequestType != schemas.BatchCreateRequest || req.BatchCreateRequest == nil || len(req.BatchCreateRequest.Requests) == 0 {
		return []string{model}
	}
	seen := make(map[string]struct{})
	models := make([]string, 0, 1)
	add := func(m string) {
		if m == "" {
			return
		}
		if _, exists := seen[m]; exists {
			return
		}
		seen[m] = struct{}{}
		models = append(models, m)
	}
	add(model)
	for _, item := range req.BatchCreateRequest.Requests {
		forEachItemModel(item, add)
	}
	if len(models) == 0 {
		// No item named a model: fall back to the model-less evaluation so the
		// provider-level and virtual-key checks still run.
		return []string{model}
	}
	return models
}

// PostLLMHook processes the response and updates usage tracking (business logic execution)
// Parameters:
//   - ctx: The Bifrost context
//   - result: The Bifrost response to be processed
//   - err: The Bifrost error to be processed
//
// Returns:
//   - *schemas.BifrostResponse: The processed response
//   - *schemas.BifrostError: The processed error
//   - error: Any error that occurred during processing
func (p *GovernancePlugin) PostLLMHook(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if _, ok := ctx.Value(governanceRejectedContextKey).(bool); ok {
		return result, err, nil
	}

	if ctx.Grant() == nil {
		p.logger.Warn("PostLLMHook called with no grant in context")
		return result, err, nil
	}

	// Extract request type, provider, and model
	requestType, provider, requestedModel, _ := bifrost.GetResponseFields(result, err)

	// A list of provider objects is the provider's answer for the shared operator key; narrow it to
	// what this virtual key may see before anything downstream reads it, and remember which key a
	// freshly created object belongs to. See providerjobs.go.
	if err == nil && result != nil {
		if filterErr := p.filterProviderObjectList(ctx, string(provider), result); filterErr != nil {
			return nil, &schemas.BifrostError{
				StatusCode: bifrost.Ptr(500),
				Error:      &schemas.ErrorField{Message: filterErr.Error()},
				ExtraFields: schemas.BifrostErrorExtraFields{
					RequestType: requestType,
					Provider:    provider,
				},
			}, nil
		}
		p.recordProviderObjectLifecycle(ctx, requestType, string(provider), result)
	}

	requestID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyRequestID)
	billingNonce := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyBillingNonce)

	isFinalChunk := bifrost.IsFinalChunk(ctx)

	// What this request was admitted under, read rather than resolved: everything below reports on a
	// call that has already happened, and resolving now would answer for whatever configuration has
	// become in the meantime.
	access := ctx.Grant().Access()
	if access != nil && (requestType == schemas.ListModelsRequest || requestType == schemas.PassthroughRequest) && runsAsWritten(ctx) {
		access = literalAccessFor(access, p.modelCatalog, p.inMemoryStore, isCallerCredentialUsed(ctx, p.inMemoryStore, provider, requestType))
	}

	// A request that presented something sees only the models it may use, and a credential that
	// resolved to nothing lists nothing. A request that presented nothing is unrestricted and its
	// listing is left alone, as is an ungranted user the caller asked to have admitted.
	if requestType == schemas.ListModelsRequest && result != nil && result.ListModelsResponse != nil &&
		((presentedGrantBearingCredential(ctx) && !ungrantedUserAdmitted(ctx)) || access != nil) {
		result.ListModelsResponse.Data = p.filterModelsForAccess(access, result.ListModelsResponse.Data)
	}
	if requestType == schemas.PassthroughRequest && result != nil && result.PassthroughResponse != nil &&
		((presentedGrantBearingCredential(ctx) && !ungrantedUserAdmitted(ctx)) || access != nil) {
		p.filterPassthroughModelList(ctx, access, string(provider), result.PassthroughResponse)
	}

	// Build pricing scopes from context using the governance VK ID (not the raw VK token)
	pricingScopes := modelcatalog.PricingLookupScopesFromContext(ctx, string(provider))

	// A caller can ask for the holder's usage not to be counted, leaving what the deployment and the
	// user answer to still counted.
	skipHolderUsage := bifrost.GetBoolFromContext(ctx, schemas.BifrostContextKeySkipVirtualKeyUsageTracking)
	// A passthrough call is charged when the provider reported something billable on it, whether or
	// not a model was ever named. A Vertex custom endpoint names one nowhere — not in the path, which
	// carries an endpoint id, and not in the body — yet the limits it answers to were settled on its
	// grant before the call, and the holder's own limits never depended on a model to begin with:
	// HolderLimits takes no model at all.
	//
	// Reported usage, rather than the request type, is what admits it. The raw routes carry metadata
	// traffic too — a file retrieve, a job status poll — and those spend nothing, so counting them
	// would make polling consume a caller's request allowance for nothing. Charging what was measured
	// keeps the two apart without this having to know one provider's route shapes from another's.
	chargeablePassthrough := result != nil && result.PassthroughResponse != nil && result.PassthroughResponse.PassthroughUsage != nil
	// A request the transport marked as paid outside the gateway (a ChatGPT sign-in passthrough call
	// on a deployment that leaves those out of limits) is charged to nothing, and no budget or rate
	// limit id is recorded for it, so the usage sync never rebuilds a counter from its log row. Its
	// cost is still logged: the logging plugin prices it on its own.
	usageNotCharged := bifrost.GetBoolFromContext(ctx, schemas.BifrostContextKeyUsageNotCharged)
	if (requestedModel != "" || chargeablePassthrough) && !usageNotCharged {
		// Collect the affected budget and rate-limit IDs synchronously (fast in-memory
		// lookups) and attach them to the context. The logging plugin reads these keys
		// when building the log entry, enabling ghost-node usage reconciliation to
		// attribute cost/tokens to the correct governance entities.
		//
		// Read the limits settled on the grant, and only those. The grant is the one record of what
		// this attempt was subject to, so what is billed and what is recorded are the same list the
		// check used. A request that reached here without being evaluated answers to nothing and is
		// billed nothing, which is the only consistent answer: charging what was never checked is the
		// divergence this exists to prevent.
		var accountedBudgets, accountedRateLimits []schemas.Limit
		if limits := ctx.Grant().Limits(); limits != nil {
			accountedBudgets, accountedRateLimits = limits.Budgets(), limits.RateLimits()
		}
		accountedBudgets, accountedRateLimits = p.limitsForKeyThatRan(ctx, provider, requestedModel, accountedBudgets, accountedRateLimits)
		if skipHolderUsage {
			// The holder's usage is not being counted, so nothing it funds is billed or recorded. What
			// the deployment and the user fund still is: those are owed whatever granted the request,
			// and dropping them would let a caller spend against them without limit.
			accountedBudgets = grant.LimitsFrom(accountedBudgets, untrackedHolderKinds...)
			accountedRateLimits = grant.LimitsFrom(accountedRateLimits, untrackedHolderKinds...)
		}
		// The usage sync rebuilds counters from these IDs, so they must match what is billed below.
		budgetIDs, rateLimitIDs := limitIDsOf(accountedBudgets), limitIDsOf(accountedRateLimits)
		if len(budgetIDs) > 0 {
			ctx.SetValue(schemas.BifrostContextKeyGovernanceBudgetIDs, budgetIDs)
		}
		if len(rateLimitIDs) > 0 {
			ctx.SetValue(schemas.BifrostContextKeyGovernanceRateLimitIDs, rateLimitIDs)
		}

		// Attempt number distinguishes physical provider calls within one
		// logical request so each token-consuming attempt bills exactly once.
		// Set by core on every retry iteration.
		attemptNumber := bifrost.GetIntFromContext(ctx, schemas.BifrostContextKeyNumberOfRetries)
		// Each provider in the fallback chain restarts its retries at 0, so the attempt's place in
		// the chain is what tells a fallback's attempts from the primary's.
		fallbackIndex := bifrost.GetIntFromContext(ctx, schemas.BifrostContextKeyFallbackIndex)
		routingMetadata, _ := schemas.InitialAttemptRoutingMetadataFromContext(ctx)
		// A live session's continuation bills its usage but was already counted as a request at admission.
		sessionContinuation := isLiveSessionContinuation(ctx)

		// A streamed request charges only on its final chunk, so only that chunk takes a ticket.
		var ticket *usageticket.Ticket
		if !bifrost.IsStreamRequestType(requestType) || isFinalChunk {
			ticket = p.tickets.Enter(usageticket.ClaimOf(ctx), budgetIDs, rateLimitIDs)
			usageticket.Attach(ctx, ticket)
		}
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			defer ticket.Charged()
			// Recover so a billing panic (e.g. an unexpected nil deref) can never
			// crash the process and lose in-memory counters.
			defer func() {
				if r := recover(); r != nil {
					p.logger.Error("recovered from panic in governance postHookWorker: %v", r)
				}
			}()
			// Use the requested model for usage tracking
			p.postHookWorker(result, err, provider, requestedModel, requestType, requestID, billingNonce, isFinalChunk, attemptNumber, fallbackIndex, sessionContinuation, pricingScopes, accountedBudgets, accountedRateLimits, routingMetadata)
		}()
	}

	return result, err, nil
}

// PreMCPHook intercepts MCP tool execution requests before they are processed (governance decision point)
// Parameters:
//   - ctx: The Bifrost context
//   - req: The Bifrost MCP request to be processed
//
// Returns:
//   - *schemas.BifrostMCPRequest: The processed request
//   - *schemas.MCPPluginShortCircuit: The plugin short circuit if the request is not allowed
//   - error: Any error that occurred during processing
func (p *GovernancePlugin) PreMCPHook(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPRequest, *schemas.MCPPluginShortCircuit, error) {
	toolName := req.GetToolName()

	// Skip everything but tool executions and prompt or resource reads
	isRead := req.RequestType.IsPromptOrResourceRead()
	if !req.RequestType.IsExecuteTool() && !isRead {
		return req, nil, nil
	}

	// Validate required headers are present
	if headerErr := p.validateRequiredHeaders(ctx); headerErr != nil {
		return req, &schemas.MCPPluginShortCircuit{Error: headerErr}, nil
	}

	// Create request context for evaluation (MCP requests don't have provider/model)
	evaluationRequest := &EvaluationRequest{
		RequestType: schemas.MCPToolExecutionRequest,
	}

	// Evaluate governance using common function
	_, bifrostError := p.Evaluate(ctx, evaluationRequest)

	// Convert BifrostError to MCPPluginShortCircuit if needed
	if bifrostError != nil {
		return req, &schemas.MCPPluginShortCircuit{
			Error: bifrostError,
		}, nil
	}

	// A read has no tool to check: it may reach only the servers the access grants. Stamp the access's
	// tool list, as /mcp does before core; core checks the server it picked against it after the hooks,
	// so a direct Go caller is held to the grant too.
	if isRead {
		p.stampMCPToolAccessForCodemode(ctx)
		return req, nil, nil
	}

	// Codemode meta-tools are evaluated like any tool call, so a caller who may not
	// use tools at all is refused them too. They are in no grant's tool list, so
	// the per-tool check below does not apply; instead their discovery side
	// (listToolFiles, readToolFile, getToolDocs) enumerates tools through
	// GetToolPerClient(ctx), which only sees what ctx carries, so the access's tool
	// allow-list is stamped to scope that enumeration to the grant, exactly as the
	// LLM path and /mcp do.
	if bifrost.IsCodemodeTool(toolName) {
		p.stampMCPToolAccessForCodemode(ctx)
		return req, nil, nil
	}

	// The one question evaluation cannot answer: this specific tool. Evaluation checks the tools already
	// injected into the request, which is not the tool being executed now, so the execution-time
	// allow-list is enforced here.
	//
	// Whether the caller may be here at all is not rechecked. Evaluation has already refused a credential
	// that resolves to nothing, one that is inactive and one that has expired, reading each off the grant
	// since asking the key again would answer the same question from a second source, and the two could
	// disagree. What is left is a question about the tool, which the access answers whatever granted it.
	// A request carrying no access is unrestricted and may execute any tool, as it always could.
	access := ctx.Grant().Access()
	if access != nil && !mcpToolCallAllowed(ctx, req, access) {
		ctx.SetValue(governanceRejectedContextKey, true)
		return req, &schemas.MCPPluginShortCircuit{Error: &schemas.BifrostError{
			Type:       bifrost.Ptr(string(DecisionMCPToolBlocked)),
			StatusCode: bifrost.Ptr(403),
			Error: &schemas.ErrorField{
				Message: denialReason(fmt.Sprintf("MCP tool '%s' is not allowed", toolName), access.DeniedPermitsForMCPTool(toolName)),
			},
		}}, nil
	}

	return req, nil, nil
}

// stampMCPToolAccessForCodemode narrows the request's MCP include-tools list to
// the access's grant before a codemode meta-tool runs. A caller-provided list
// can only narrow the grant, never expand it; with none provided the grant
// itself is stamped. A request carrying no access is unrestricted and is left
// untouched, as it is everywhere else. A credential that resolves to nothing,
// or a context access cannot be resolved for at all (no grant installed), gets
// an empty list; evaluation refuses both before this runs, so that list only
// fails closed should it ever be reached. An ungranted user the caller asked to have admitted is
// the exception on both sides, served and shown everything, as a key-less
// request is.
func (p *GovernancePlugin) stampMCPToolAccessForCodemode(ctx *schemas.BifrostContext) {
	access, err := p.ResolveAccess(ctx)
	if err != nil {
		if ctx != nil {
			ctx.SetValue(schemas.MCPContextKeyIncludeTools, []string{})
		}
		return
	}
	if access == nil {
		if presentedGrantBearingCredential(ctx) && !ungrantedUserAdmitted(ctx) {
			ctx.SetValue(schemas.MCPContextKeyIncludeTools, []string{})
		}
		return
	}
	if p.pruneMCPIncludeToolsFromContext(ctx, access) {
		return
	}
	if tools := access.MCPToolIncludeList(); tools != nil {
		ctx.SetValue(schemas.MCPContextKeyIncludeTools, tools)
	}
}

// PostMCPHook processes the MCP response and updates usage tracking (business logic execution)
// Parameters:
//   - ctx: The Bifrost context
//   - resp: The Bifrost MCP response to be processed
//   - bifrostErr: The Bifrost error to be processed
//
// Returns:
//   - *schemas.BifrostMCPResponse: The processed response
//   - *schemas.BifrostError: The processed error
//   - error: Any error that occurred during processing
func (p *GovernancePlugin) PostMCPHook(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostMCPResponse, *schemas.BifrostError, error) {
	if _, ok := ctx.Value(governanceRejectedContextKey).(bool); ok {
		return resp, bifrostErr, nil
	}

	// Skip non tool-execute envelopes. The MCP gate stamps MCPRequestType on both
	// the success response (BifrostMCPResponse.ExtraFields) and the error
	// (BifrostError.ExtraFields), so a single check covers both paths.
	mcpReqType := schemas.MCPRequestType("")
	if resp != nil {
		mcpReqType = resp.ExtraFields.MCPRequestType
	} else if bifrostErr != nil {
		mcpReqType = bifrostErr.ExtraFields.MCPRequestType
	}
	if !mcpReqType.IsExecuteTool() && !mcpReqType.IsPromptOrResourceRead() {
		return resp, bifrostErr, nil
	}

	requestID := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyRequestID)
	billingNonce := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyBillingNonce)

	// Determine if request was successful
	success := (resp != nil && bifrostErr == nil)

	// Skip usage tracking for codemode tools
	if success && resp != nil && bifrost.IsCodemodeTool(resp.ExtraFields.ToolName) {
		return resp, bifrostErr, nil
	}

	// Calculate MCP tool cost from catalog if available
	var toolCost float64
	if success && resp != nil && p.mcpCatalog != nil && resp.ExtraFields.ClientName != "" && resp.ExtraFields.ToolName != "" {
		// Use separate client name and tool name fields
		if pricingEntry, ok := p.mcpCatalog.GetPricingData(resp.ExtraFields.ClientName, resp.ExtraFields.ToolName); ok {
			toolCost = pricingEntry.CostPerExecution
			p.logger.Debug("MCP tool cost for %s.%s: $%.6f", resp.ExtraFields.ClientName, resp.ExtraFields.ToolName, toolCost)
		}
	}

	// Create usage update for tracker (business logic) - MCP requests track request count and tool cost.
	//
	// Tool execution names no provider and no model, so what it answers to is whatever funds the
	// holder, read from the limits settled when the tool call was evaluated, the same list that
	// admitted it.
	//
	// Not gated on a credential. Skipping accounting when no key was presented would mean a request
	// the deployment does charge for goes unbilled, and asking the key here would be a second answer
	// to a question the grant already settled.
	var budgets, rateLimits []schemas.Limit
	if limits := ctx.Grant().Limits(); limits != nil {
		budgets, rateLimits = limits.Budgets(), limits.RateLimits()
	}
	if bifrost.GetBoolFromContext(ctx, schemas.BifrostContextKeySkipVirtualKeyUsageTracking) {
		// The holder's usage is not being counted; what the deployment and the user answer to still is.
		budgets = grant.LimitsFrom(budgets, untrackedHolderKinds...)
		rateLimits = grant.LimitsFrom(rateLimits, untrackedHolderKinds...)
	}
	// Record what the call answered to, the way PostLLMHook does for inference. The logging plugin
	// reads these keys when it completes the tool log, so a tool call is attributable to the same
	// budgets and rate limits it was billed against.
	budgetIDs, rateLimitIDs := limitIDsOf(budgets), limitIDsOf(rateLimits)
	if len(budgetIDs) > 0 {
		ctx.SetValue(schemas.BifrostContextKeyGovernanceBudgetIDs, budgetIDs)
	}
	if len(rateLimitIDs) > 0 {
		ctx.SetValue(schemas.BifrostContextKeyGovernanceRateLimitIDs, rateLimitIDs)
	}
	ticket := p.tickets.Enter(usageticket.ClaimOf(ctx), budgetIDs, rateLimitIDs)
	usageticket.Attach(ctx, ticket)
	usageUpdate := &UsageUpdate{
		Success:      success,
		Cost:         toolCost,
		RequestID:    requestID,
		BillingNonce: billingNonce,
		IsStreaming:  false,
		IsFinalChunk: true,
		HasUsageData: toolCost > 0, // Has usage data if we have a cost
		Budgets:      budgets,
		RateLimits:   rateLimits,
	}

	// Queue usage update asynchronously using tracker
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer ticket.Charged()
		p.tracker.UpdateUsage(p.ctx, usageUpdate)
	}()

	return resp, bifrostErr, nil
}

func (p *GovernancePlugin) defaultAgentPermit(identity schemas.Identity) schemas.Permit {
	if identity == nil || (identity.User() == nil && identity.VirtualKey() == nil) || p.inMemoryStore == nil {
		return nil
	}
	allowedByDefault := make([]string, 0)
	for agentName, allowByDefault := range p.inMemoryStore.GetEnabledAgents() {
		if allowByDefault {
			allowedByDefault = append(allowedByDefault, agentName)
		}
	}
	if len(allowedByDefault) == 0 {
		return nil
	}
	return grant.NewPermit("agent_default", "agent_default", "default agent access", true, false, nil, nil, grant.WithAgentPermits(allowedByDefault))
}

// PreA2AHook is the Agent Gateway governance decision point. It authorizes each decoded operation
// from the request's settled grant before any upstream effect. Anonymous requests pass through;
// identified requests resolve access through the same path as every other governed request.
// Identified is the test inference applies: a presented credential or a known user. An
// authenticating layer can name the user without recording what it verified, and that user is
// governed rather than passed through as anonymous.
func (p *GovernancePlugin) PreA2AHook(ctx *schemas.BifrostContext, req *schemas.BifrostA2ARequest) (*schemas.BifrostA2ARequest, *schemas.A2APluginShortCircuit, error) {
	if req == nil {
		return req, nil, nil
	}
	if ctx == nil || !presentedGrantBearingCredential(ctx) {
		return req, nil, nil
	}

	deny := func(decision Decision, message string) (*schemas.BifrostA2ARequest, *schemas.A2APluginShortCircuit, error) {
		ctx.SetValue(governanceRejectedContextKey, true)
		return req, &schemas.A2APluginShortCircuit{Error: &schemas.BifrostError{
			IsBifrostError: true,
			Type:           bifrost.Ptr(string(decision)),
			StatusCode:     bifrost.Ptr(403),
			Error:          &schemas.ErrorField{Message: message},
		}}, nil
	}

	enabledAgents := map[string]bool(nil)
	if p.inMemoryStore != nil {
		enabledAgents = p.inMemoryStore.GetEnabledAgents()
	}
	if _, enabled := enabledAgents[req.AgentName]; !enabled {
		return deny(DecisionAgentBlocked, fmt.Sprintf("Agent '%s' is disabled or unknown", req.AgentName))
	}

	access, err := p.ResolveAccess(ctx)
	if err != nil {
		return deny(DecisionAccessUnresolved, err.Error())
	}
	if defaultPermit := p.defaultAgentPermit(ctx.Grant().Identity()); defaultPermit != nil {
		bases := []schemas.Permit{defaultPermit}
		var scoping schemas.Permit
		var mode grant.CompositionMode
		if access != nil {
			// Only the granting permits decide agents (see grant.Access), so they're all this needs.
			bases = append(access.Bases(), defaultPermit)
			scoping = access.Scoping()
			mode = grant.CompositionMode(access.Mode())
		}
		access = p.newAccess(ctx, bases, "", scoping, mode)
	}
	if refusal := unusablePermit(access); refusal != nil {
		return deny(refusal.Decision, refusal.Reason)
	}
	if access == nil {
		return deny(DecisionAccessNotFound, "Access not found")
	}
	if !access.IsAgentAllowed(req.AgentName) {
		return deny(DecisionAgentBlocked, denialReason(fmt.Sprintf("Agent '%s' is not allowed", req.AgentName), access.DeniedPermitsForAgent(req.AgentName)))
	}
	return req, nil, nil
}

// PostA2AHook completes the Agent Gateway governance phase. It mirrors
// PostMCPHook's shape and is deliberately inert: Agent Gateway traffic has no
// metered unit (no tokens and no per-agent pricing catalog), so recording usage
// here would produce billing records that cannot be reconciled. PreA2AHook still
// sets the rejected-request context key used by the MCP billing path, allowing
// future A2A usage accounting without changing the call site. The operation and
// agent remain discriminable from ExtraFields, which the gate stamps on both the
// success response and the error.
func (p *GovernancePlugin) PostA2AHook(ctx *schemas.BifrostContext, resp *schemas.BifrostA2AResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostA2AResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// PreMCPConnectionHook resolves the caller's identity onto the BifrostContext
// before the connect-plugin gate releases control to the credential-store
// resolver. This is the only point in the MCP connect lifecycle where we can
// turn the raw x-bf-vk header into the resolved VK row ID — anything later
// (PreMCPHook / PostMCPHook) runs after the resolver has already needed that
// row ID, and per-user auth types (per_user_oauth, per_user_headers) key
// their stored credentials by it.
//
// The hook is intentionally narrow: it ONLY populates the identity context
// keys (VK row ID, name, team / customer fan-out). Policy checks (budget,
// rate limit, tool allow-list) stay on PreMCPHook for the actual CallTool —
// Connect is transport setup, not the gated operation.
//
// No short-circuit returned even when the VK isn't recognized: bad-VK
// rejection belongs on the tool-call path so the caller gets a stable
// error format. An unknown VK here simply leaves the row ID empty, and the
// resolver will surface the "requires an identity" error itself.
func (p *GovernancePlugin) PreMCPConnectionHook(ctx *schemas.BifrostContext, req *schemas.BifrostMCPConnectRequest) (*schemas.BifrostMCPConnectRequest, *schemas.MCPConnectionShortCircuit, error) {
	virtualKeyValue := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyVirtualKey)
	if virtualKeyValue == "" {
		return req, nil, nil
	}
	vk, ok := p.store.GetVirtualKey(ctx, virtualKeyValue)
	if !ok || vk == nil {
		// Unknown VK — leave identity unset; the resolver will surface the
		// appropriate error on the per-user auth path. For shared-connection
		// auth types this is a no-op (they don't read these keys).
		return req, nil, nil
	}
	ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, vk.ID)
	ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyName, vk.Name)
	// A tool call opens its connection after the request's access was resolved, and a decision
	// already on the context came from that resolution, which may have applied a project that
	// overrides the key's. Stamping the key's own decision again would put it back over the
	// project's, on the context and on the root span.
	if _, resolved := ctx.Value(schemas.BifrostContextKeyGovernanceDisableContentLogging).(bool); !resolved {
		stampVirtualKeyContentLogging(ctx, vk)
	}
	stampVirtualKeyMetadata(ctx, vk)
	if vk.Team != nil {
		ctx.SetValue(schemas.BifrostContextKeyGovernanceTeamID, vk.Team.ID)
		ctx.SetValue(schemas.BifrostContextKeyGovernanceTeamName, vk.Team.Name)
		if vk.Team.Customer != nil {
			ctx.SetValue(schemas.BifrostContextKeyGovernanceCustomerID, vk.Team.Customer.ID)
			ctx.SetValue(schemas.BifrostContextKeyGovernanceCustomerName, vk.Team.Customer.Name)
		}
	}
	if vk.Customer != nil {
		ctx.SetValue(schemas.BifrostContextKeyGovernanceCustomerID, vk.Customer.ID)
		ctx.SetValue(schemas.BifrostContextKeyGovernanceCustomerName, vk.Customer.Name)
	}
	return req, nil, nil
}

// PostMCPConnectionHook is a pass-through; the identity resolution that
// PreMCPConnectionHook performs is observation-only and has no post-connect
// cleanup. Implementing this satisfies MCPConnectionPlugin so the typed
// PreMCPConnectionHook is dispatched by the plugin pipeline.
func (p *GovernancePlugin) PostMCPConnectionHook(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPConnectResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostMCPConnectResponse, *schemas.BifrostError, error) {
	return resp, bifrostErr, nil
}

// Cleanup shuts down all components gracefully
func (p *GovernancePlugin) Cleanup() error {
	var cleanupErr error
	p.cleanupOnce.Do(func() {
		p.lifecycleMutex.Lock()
		defer p.lifecycleMutex.Unlock()

		p.cleanedUp = true
		if p.cancelFunc != nil {
			p.cancelFunc()
		}
		p.wg.Wait() // Wait for all background workers to complete
		if err := p.tracker.Cleanup(); err != nil {
			cleanupErr = err
		}
	})
	return cleanupErr
}

// responseSucceeded reports whether result counts as a successful request. A passthrough call
// relays the upstream's error status as a response rather than an error, so it is judged by that
// status: a call the provider refused does not count against request limits, the same as a refused
// inference request. Only the request count reads this; tokens and cost a refused call reported
// are still charged.
func responseSucceeded(result *schemas.BifrostResponse) bool {
	if result == nil {
		return false
	}
	if pt := result.PassthroughResponse; pt != nil && pt.StatusCode >= 400 {
		return false
	}
	return true
}

// readsStoredRun reports whether a request only read or cancelled a stored run that job accounting
// settles. Every such response repeats the run's full usage; its tokens are charged once, when the
// run settles.
func readsStoredRun(requestType schemas.RequestType, result *schemas.BifrostResponse) bool {
	switch requestType {
	case schemas.ResponsesRetrieveRequest, schemas.ResponsesCancelRequest:
		return result.ResponsesResponse != nil && result.ResponsesResponse.ProviderJob != nil
	case schemas.ResponsesRetrieveStreamRequest:
		stream := result.ResponsesStreamResponse
		return stream != nil && stream.Response != nil && stream.Response.ProviderJob != nil
	}
	return false
}

// postHookWorker is a worker function that processes the response and updates usage tracking
// It is used to avoid blocking the main thread when updating usage tracking
// Handles both cases: with virtual key and without virtual key (empty string)
// When virtualKey is empty, the tracker will only update provider-level and model-level usage
// Parameters:
//   - result: The Bifrost response to be processed
//   - provider: The provider of the request
//   - model: The model of the request
//   - requestType: The type of the request
//   - virtualKey: The raw virtual key token of the request (empty string if not present)
//   - selectedKeyID: The selected provider key ID used for scoped pricing overrides
//   - requestID: The request ID
//   - isCacheRead: Whether the request is a cache read
//   - isBatch: Whether the request is a batch request
//   - isFinalChunk: Whether the request is the final chunk
//   - skipRequestCount: Whether this is a session continuation that must not count as a request
//   - pricingScopes: Prebuilt pricing lookup scopes using governance VK ID (nil if not applicable)
func (p *GovernancePlugin) postHookWorker(result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError, provider schemas.ModelProvider, model string, requestType schemas.RequestType, requestID string, billingNonce string, isFinalChunk bool, attemptNumber int, fallbackIndex int, skipRequestCount bool, pricingScopes *modelcatalog.PricingLookupScopes, budgets, rateLimits []schemas.Limit, routingMetadata *schemas.BifrostRoutingMetadata) {
	success := responseSucceeded(result)
	billedReason := "success"

	// Streaming detection
	isStreaming := bifrost.IsStreamRequestType(requestType)

	if !isStreaming || (isStreaming && isFinalChunk) {
		var cost float64
		if p.modelCatalog != nil && result != nil {
			cost = p.modelCatalog.CalculateCost(result, pricingScopes)
		}
		tokensUsed := 0
		// The request failed/was cancelled but the provider still
		// processed tokens (carried on BifrostError.ExtraFields.BilledUsage).
		// Bill those tokens — Anthropic charges us for them regardless.
		if result == nil && bifrostErr != nil && bifrostErr.ExtraFields.BilledUsage != nil {
			billedUsage := bifrostErr.ExtraFields.BilledUsage
			tokensUsed = billedUsage.TotalTokens
			billedReason = "partial_usage_on_error"
			if p.modelCatalog != nil {
				routingInfo := bifrostErr.ExtraFields.RoutingInfo
				if routingInfo.Provider == "" {
					routingInfo.Provider = provider
				}
				if routingInfo.Model == "" {
					routingInfo.Model = model
				}
				cost = p.modelCatalog.CalculateCostForUsage(billedUsage, routingInfo, requestType, pricingScopes)
			}
		}
		if result != nil {
			switch {
			case result.TextCompletionResponse != nil && result.TextCompletionResponse.Usage != nil:
				tokensUsed = result.TextCompletionResponse.Usage.TotalTokens
			case result.ChatResponse != nil && result.ChatResponse.Usage != nil:
				tokensUsed = result.ChatResponse.Usage.TotalTokens
			case result.ResponsesResponse != nil && result.ResponsesResponse.Usage != nil:
				tokensUsed = result.ResponsesResponse.Usage.TotalTokens
			case result.ResponsesStreamResponse != nil && result.ResponsesStreamResponse.Response != nil && result.ResponsesStreamResponse.Response.Usage != nil:
				tokensUsed = result.ResponsesStreamResponse.Response.Usage.TotalTokens
			case result.EmbeddingResponse != nil && result.EmbeddingResponse.Usage != nil:
				tokensUsed = result.EmbeddingResponse.Usage.TotalTokens
			case result.SpeechResponse != nil && result.SpeechResponse.Usage != nil:
				tokensUsed = result.SpeechResponse.Usage.TotalTokens
			case result.SpeechStreamResponse != nil && result.SpeechStreamResponse.Usage != nil:
				tokensUsed = result.SpeechStreamResponse.Usage.TotalTokens
			case result.TranscriptionResponse != nil && result.TranscriptionResponse.Usage != nil && result.TranscriptionResponse.Usage.TotalTokens != nil:
				tokensUsed = *result.TranscriptionResponse.Usage.TotalTokens
			case result.TranscriptionStreamResponse != nil && result.TranscriptionStreamResponse.Usage != nil && result.TranscriptionStreamResponse.Usage.TotalTokens != nil:
				tokensUsed = *result.TranscriptionStreamResponse.Usage.TotalTokens
			case result.PassthroughResponse != nil:
				if su := result.PassthroughResponse.PassthroughUsage; su != nil && su.LLMUsage != nil {
					tokensUsed = su.LLMUsage.TotalTokens
				}
			}
			if readsStoredRun(requestType, result) {
				tokensUsed = 0
			}
		}
		// A successful response normally carries routing metadata and CalculateCost
		// includes it. When no response exists (or a later plugin recovered with a
		// fresh response after routing's post-hook), add the owned context snapshot
		// explicitly. This also composes with provider BilledUsage rather than
		// replacing the upstream cost. Each call's own CountTowardBudgets flag is
		// checked independently, so a request that made both a semantic embed and
		// an llm classification call bills whichever of the two (or both) opted in.
		if p.modelCatalog != nil && routingMetadata != nil &&
			(result == nil || result.GetExtraFields().RoutingMetadata == nil) {
			for _, call := range routingMetadata.Calls {
				if call.CountTowardBudgets {
					cost += p.modelCatalog.CalculateRoutingCallCost(call, pricingScopes)
				}
			}
		}

		// Create usage update for tracker (business logic)
		usageUpdate := &UsageUpdate{
			Success:          success,
			TokensUsed:       int64(tokensUsed),
			Cost:             cost,
			RequestID:        requestID,
			BillingNonce:     billingNonce,
			SkipRequestCount: skipRequestCount,
			IsStreaming:      isStreaming,
			IsFinalChunk:     isFinalChunk,
			HasUsageData:     tokensUsed > 0 || cost > 0,
			AttemptNumber:    attemptNumber,
			FallbackIndex:    fallbackIndex,
			BilledReason:     billedReason,
			Budgets:          budgets,
			RateLimits:       rateLimits,
		}

		// Queue usage update asynchronously using tracker
		// UpdateUsage handles empty virtual keys gracefully by only updating provider-level and model-level usage
		p.tracker.UpdateUsage(p.ctx, usageUpdate)
	}
}

// Tickets returns the node's usage ticket book. A usage sync enables it and freezes counters through it.
func (p *GovernancePlugin) Tickets() *usageticket.Book {
	return p.tickets
}

// GetGovernanceStore returns the governance store
func (p *GovernancePlugin) GetGovernanceStore() GovernanceStore {
	return p.store
}

// BeginUsage implements jobaccounting.UsageGate: a job settlement holds its counters through the aggregate
// row's write and its charge. Both bypass the log writer queue, so the ticket has no log part.
func (p *GovernancePlugin) BeginUsage(ctx context.Context, budgetIDs, rateLimitIDs []string) (context.Context, func()) {
	ticket := p.tickets.Enter(nil, budgetIDs, rateLimitIDs)
	ticket.Logged()
	return usageticket.ContextWith(ctx, ticket), ticket.Charged
}

func (p *GovernancePlugin) ReportUsage(ctx context.Context, usage jobaccounting.UsageReport) error {
	var errs []error

	if usage.Cost > 0 {
		for _, budgetID := range usage.BudgetIDs {
			billingKey := fmt.Sprintf("%s:budget:%s", usage.RequestID, budgetID)
			if usage.RequestID != "" && !p.tracker.tryClaimBatchBilling(billingKey) {
				continue
			}
			if err := p.store.BumpBudgetUsage(ctx, budgetID, usage.Cost); err != nil {
				p.tracker.releaseBatchBilling(billingKey)
				errs = append(errs, err)
			}
		}
	}

	for _, rateLimitID := range usage.RateLimitIDs {
		billingKey := fmt.Sprintf("%s:rate-limit:%s", usage.RequestID, rateLimitID)
		if usage.RequestID != "" && !p.tracker.tryClaimBatchBilling(billingKey) {
			continue
		}
		// BumpRateLimitUsage (not ...UsageBy) because it resets an expired window
		// before adding, the way BumpBudgetUsage does. A batch can settle hours
		// after it was created, so its window may well have rolled over in the
		// meantime; without the reset the usage lands on the stale window and is
		// then wiped by the reset worker. It adds tokensUsed and one request,
		// which is exactly what a settled batch contributes. A job whose create
		// already counted as a request (an interaction run) adds tokens only.
		if err := p.store.BumpRateLimitUsage(ctx, rateLimitID, usage.TokensUsed, true, !usage.SkipRequestCount); err != nil {
			p.tracker.releaseBatchBilling(billingKey)
			errs = append(errs, err)
		}
	}

	// The user's own limits are not a tier of their own here. What funds the user was gathered onto
	// the request's grant when the batch was created, alongside every other co-payer, so its ids are
	// already in BudgetIDs and RateLimitIDs and were bumped above. A second pass keyed by user would
	// bill the same limits twice.
	errs = append(errs, p.reportBatchModelUsage(ctx, usage)...)

	return errors.Join(errs...)
}

// reportBatchModelUsage charges the budgets and rate limits that are scoped to one
// specific model.
//
// They are missing from usage.BudgetIDs by construction: those ids were collected
// while the request was in flight, and a batch create carries no top-level model
// (each input-file row names its own), so only the all-models wildcards matched.
// A downstream consumer's per-model limits (e.g. an access profile's, registered via
// RegisterExtraScopedIDsResolver) materialise as configs naming exactly one model and
// provider, which is why a model-level budget never moved for a batch. Settlement does
// know the models, so each one is resolved and charged with its own share here.
//
// Ids already charged above are subtracted rather than skipped by construction: the
// wildcard tiers legitimately match both collections, and charging them twice would
// bill the batch's whole cost a second time.
func (p *GovernancePlugin) reportBatchModelUsage(ctx context.Context, usage jobaccounting.UsageReport) []error {
	if len(usage.ModelUsage) == 0 {
		return nil
	}
	alreadyCharged := make(map[string]bool)
	for _, id := range usage.BudgetIDs {
		alreadyCharged["budget:"+id] = true
	}
	for _, id := range usage.RateLimitIDs {
		alreadyCharged["rate-limit:"+id] = true
	}

	var errs []error
	// Every model here is one a result row actually ran, as written, so no alias target is charged.
	ctx = context.WithValue(ctx, literalLimitsContextKey, true)
	for _, modelUsage := range usage.ModelUsage {
		budgetIDs, rateLimitIDs := p.store.CollectModelScopedGovernanceIDs(ctx, usage.VirtualKeyID, usage.UserID, usage.Provider, modelUsage.Model)
		// These limits are known only now, so the ticket takes them in before they are charged. A job
		// settlement runs outside any request, so it has no claim.
		usageticket.From(ctx).Extend(nil, append(append([]string(nil), budgetIDs...), rateLimitIDs...))
		if modelUsage.Cost > 0 {
			for _, budgetID := range budgetIDs {
				if alreadyCharged["budget:"+budgetID] {
					continue
				}
				// Keyed per model: one budget reached by two models must take both shares.
				billingKey := fmt.Sprintf("%s:model-budget:%s:%s", usage.RequestID, modelUsage.Model, budgetID)
				if usage.RequestID != "" && !p.tracker.tryClaimBatchBilling(billingKey) {
					continue
				}
				if err := p.store.BumpBudgetUsage(ctx, budgetID, modelUsage.Cost); err != nil {
					p.tracker.releaseBatchBilling(billingKey)
					errs = append(errs, err)
				}
			}
		}
		for _, rateLimitID := range rateLimitIDs {
			if alreadyCharged["rate-limit:"+rateLimitID] {
				continue
			}
			billingKey := fmt.Sprintf("%s:model-rate-limit:%s:%s", usage.RequestID, modelUsage.Model, rateLimitID)
			if usage.RequestID != "" && !p.tracker.tryClaimBatchBilling(billingKey) {
				continue
			}
			if err := p.store.BumpRateLimitUsage(ctx, rateLimitID, modelUsage.TokensUsed, true, !usage.SkipRequestCount); err != nil {
				p.tracker.releaseBatchBilling(billingKey)
				errs = append(errs, err)
			}
		}
	}
	return errs
}

// limitsForKeyThatRan narrows the limits settled for an alias to the target of the key that ran.
//
// The check runs before key selection, so it answers to the limits of every model the eligible keys
// map the alias to. Only one of them ran, so charging the rest would spend limits of models that
// never ran. When the settled limits carried alias targets for this (provider, model) and core
// reports the key that ran (see keyThatRan), the limits are gathered again with that key's targets alone, and the
// settled list is kept only where the two agree: nothing is charged that was not checked. Without
// alias targets, or without a reported key, the settled list is returned as is. A request naming no
// alias pays one context read.
func (p *GovernancePlugin) limitsForKeyThatRan(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string, budgets, rateLimits []schemas.Limit) ([]schemas.Limit, []schemas.Limit) {
	settled, _ := ctx.Value(aliasLimitTargetsContext).(settledAliasTargets)
	if len(settled.targets) == 0 || settled.provider != provider || settled.model != model {
		return budgets, rateLimits
	}
	// The usual case: every eligible key maps the alias to one model, and the key that ran did.
	if ra := schemas.GetResolvedAlias(ctx); len(settled.targets) == 1 && ra != nil && ra.Config != nil && ra.Config.ModelID == settled.targets[0] {
		return budgets, rateLimits
	}
	keyID := keyThatRan(ctx)
	g := ctx.Grant()
	if keyID == "" || g == nil {
		return budgets, rateLimits
	}
	ctx.SetValue(chargedKeyContext, keyID)
	ranBudgets, ranRateLimits, err := p.store.GatherLimits(ctx, g.Access(), provider, model)
	ctx.ClearValue(chargedKeyContext)
	if err != nil {
		return budgets, rateLimits
	}
	return limitsAlsoIn(budgets, ranBudgets), limitsAlsoIn(rateLimits, ranRateLimits)
}

// keyThatRan is the key of the attempt being charged: the selected key, or, once core has cleared it
// after a final error (which can still carry billed usage), the key the attempt trail's last record
// names. Empty when neither says.
func keyThatRan(ctx *schemas.BifrostContext) string {
	if keyID, _ := ctx.Value(schemas.BifrostContextKeySelectedKeyID).(string); keyID != "" {
		return keyID
	}
	if trail, _ := ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord); len(trail) > 0 {
		return trail[len(trail)-1].KeyID
	}
	return ""
}

// limitsAlsoIn is the limits of settled whose IDs ran also names, in settled's order.
func limitsAlsoIn(settled, ran []schemas.Limit) []schemas.Limit {
	keep := make(map[string]bool, len(ran))
	for _, limit := range ran {
		keep[limit.ID] = true
	}
	out := make([]schemas.Limit, 0, len(settled))
	for _, limit := range settled {
		if keep[limit.ID] {
			out = append(out, limit)
		}
	}
	return out
}

// GenerateVirtualKey is a helper function
func GenerateVirtualKey() string {
	return VirtualKeyPrefix + uuid.NewString()
}
