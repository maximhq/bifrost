// Package routing provides model routers as a Bifrost plugin. It owns the routers' compiled
// conditions and the classifiers that give a request its complexity tier.
//
// The plugin runs in PreRequestHook, after governance has resolved the request's virtual key
// and stamped its scope on the context, and it drives the rest of the routing pipeline from
// there: routers decide provider, model, fallback chain and key pin, and only then does the
// virtual key's provider allowlist get published and its providers load balanced. Requests
// with no router enabled pay a single counter read before that materialization.
//
// Routing rules stored by earlier versions are converted into model routers by the config store
// migration routing_rules_to_model_routers when the gateway starts; nothing in this plugin reads
// them.
package routing

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/vectorstore"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/plugins/routing/rules"
)

// PluginName is the name of the routing plugin
const PluginName = "routing"

// Governance is what routing needs from the governance plugin. The two reads feed rule
// evaluation; the two writes materialize the virtual key's provider choice for the model the
// rules settled on, and run from the routing hook so they see post-rule values.
//
// It is satisfied by the registered governance plugin rather than by its store, so a
// deployment that swaps in its own governance implementation supplies its own load balancing
// through this same call.
type Governance interface {
	rules.GovernanceStore
	// ResolveAccess answers what the request may reach, and is what routing reads a request's
	// governance scope from: the identifiers it needs are stamped when the access is resolved.
	ResolveAccess(ctx *schemas.BifrostContext) (schemas.Access, error)
	PublishRoutingAllowlist(ctx *schemas.BifrostContext, modelStr string)
	LoadBalanceProvider(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error
}

const noSemanticClassifierLog = "Complexity analysis skipped: no embedding model is configured for the model router; continuing with existing routing path"

// Config is the configuration for the routing plugin
type Config struct {
	// Sessions is the table complexity session tiers live in, beside core's session
	// bindings: the host passes the same table it builds core's session affinity over.
	// Keys are strings the plugin builds, values are strings, and an entry expires
	// after its TTL (zero never expires). Runtime only; never serialized.
	Sessions *livestore.Table[string, string] `json:"-"`
	// Warm is the table exemplar warming is coordinated through (see
	// ComplexityWarmTable). Runtime only; never serialized.
	Warm *livestore.Table[string, string] `json:"-"`
	// ModelNames tells model names that name the same model apart from ones that
	// do not, for a router's inbound_model preference; nil compares base names
	// without a catalog. Runtime only; never serialized.
	ModelNames ModelNameMatcher `json:"-"`
}

// ModelNameMatcher reports whether two model names name the same model, such
// as a dated or provider-prefixed name and its base name, or a cloud host's
// model ID and the model it serves. The model catalog is one.
type ModelNameMatcher interface {
	IsSameModel(model1, model2 string) bool
}

// RoutingPlugin walks the model routers for every request.
type RoutingPlugin struct {
	sessions   *livestore.Table[string, string] // session tiers and continuation tiers
	modelNames ModelNameMatcher                 // compares model names for inbound_model; nil compares base names
	// capture samples classified requests' vectors for phrase suggestions;
	// see complexitycapture.go.
	capture *complexityCapture
	// suggestions runs phrase suggestions on their schedule; see
	// complexitysuggestions.go.
	suggestions *complexitySuggestions

	routers         atomic.Pointer[map[string]*modelRouterRuntime] // model routers by id, replaced whole under routersMu; see modelrouters.go
	routersMu       sync.Mutex
	routerMatcher   *rules.ModelRouterMatcher                   // enabled routers' routing; walks the ones that take a request
	routerRecords   *livestore.Collection[registry.ModelRouter] // saved routers: name, mode, targets and routing
	runtimeCtx      context.Context                             // with warmCoordinator and dimensionStore: what routers built later reuse
	warmCoordinator complexity.WarmCoordinator
	dimensionStore  complexity.EmbeddingDimensionStore
	// widths is dimensionStore's concrete store, whose table Cleanup drops; nil without a config
	// store, like dimensionStore.
	widths *persistentEmbeddingDimensionStore
	// live holds the plugin's runtime state tables.
	live *livestore.Store

	// governance supplies the virtual key, its live budget/rate-limit usage, and the provider
	// materialization that runs once rules have decided. Required: rules address budgets and
	// rate limits, and the scope chain is built from the virtual key hierarchy.
	governance  Governance
	configStore configstore.ConfigStore
	logger      schemas.Logger
	cleanupOnce sync.Once
	// generationsCancel stops the background registration and sweep that
	// reclaims exemplar generations no node is using; generationsWg lets
	// Cleanup wait for that loop to actually exit.
	generationsCancel context.CancelFunc
	generationsWg     sync.WaitGroup
	// generations answers what other nodes have claimed, so a manual deletion
	// can refuse a generation still in use elsewhere.
	generations *complexityGenerationRegistry

	// Wired by the HTTP server after the bifrost client exists; see
	// SetEmbeddingRequestExecutor / SetWarmupEmbedUsageObserver /
	// SetComplexityVectorStore in embedding.go.
	embeddingRequestExecutor atomic.Pointer[EmbeddingRequestExecutor]
	warmupEmbedUsageObserver atomic.Pointer[WarmupEmbedUsageObserver]
	complexityVectorStore    atomic.Pointer[vectorstore.VectorStore]

	// chatRequestExecutor is wired by the HTTP server after the bifrost client
	// exists (post-Init) via SetChatRequestExecutor, exactly like
	// embeddingRequestExecutor; the llm complexity classifier reads it on the
	// request hot path.
	chatRequestExecutor atomic.Pointer[ChatRequestExecutor]
	// responsesRequestExecutor is the Responses-API counterpart, wired the same
	// way via SetResponsesRequestExecutor. The llm classifier reads it only when
	// a chat completion is rejected because the judge model requires
	// /v1/responses; it stays nil until wired, in which case no fallback runs.
	responsesRequestExecutor atomic.Pointer[ResponsesRequestExecutor]
	decisionRequestExecutor  atomic.Pointer[DecisionRequestExecutor]
}

// Init initializes and returns a routing plugin instance.
//
// Parameters:
//   - ctx: base context, used for the plugin's background work.
//   - config: plugin flags; may be nil, in which case defaults apply.
//   - logger: logger used by the plugin.
//   - configStore: configuration store model routers are read from; may be nil.
//   - live: the live store holding the model routers and the plugin's runtime state; must not be nil.
//   - governancePlugin: virtual key state and provider materialization; must not be nil.
func Init(
	ctx context.Context,
	config *Config,
	logger schemas.Logger,
	configStore configstore.ConfigStore,
	live *livestore.Store,
	governancePlugin Governance,
) (*RoutingPlugin, error) {
	if logger == nil {
		return nil, fmt.Errorf("logger cannot be nil")
	}
	if live == nil {
		return nil, fmt.Errorf("live store cannot be nil")
	}
	if governancePlugin == nil {
		return nil, fmt.Errorf("governance store cannot be nil")
	}
	plugin := &RoutingPlugin{
		governance:  governancePlugin,
		configStore: configStore,
		logger:      logger,
		runtimeCtx:  ctx,
		live:        live,
	}
	if config != nil {
		plugin.sessions = config.Sessions
		plugin.modelNames = config.ModelNames
	}
	if config != nil && config.Warm != nil {
		// Peers sharing a vector store otherwise embed the same phrases against
		// the same namespace at the same time, because a configuration change
		// reaches every node at once and the marker that would let a late node
		// skip the work is written last. Absent a warm table this stays nil and
		// each process warms independently, exactly as before.
		if coordinator := newComplexityWarmCoordinator(config.Warm, newRoutingNodeID()); coordinator != nil {
			plugin.warmCoordinator = coordinator
		}
	}
	// Remembering the measured embedding width is what lets a restart adopt an
	// already-complete generation without calling the provider at all. It is
	// persisted rather than held in a live-store table because it has to survive every
	// node restarting at once, which is exactly when nothing is left in memory
	// to ask.
	dimensions, err := newPersistentEmbeddingDimensionStore(ctx, configStore, live, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize embedding width memory: %w", err)
	}
	if dimensions != nil {
		plugin.dimensionStore = dimensions
		plugin.widths = dimensions
	}
	// Retired generations are reclaimed in the background. A node-local store
	// drops its own immediately, but on a shared one a peer may still be serving
	// a generation this node has retired, so nodes register what they use and
	// only unclaimed namespaces are collected.
	if registry := newComplexityGenerationRegistry(configStore, logger, newRoutingNodeID(), plugin); registry != nil {
		registryCtx, cancel := context.WithCancel(ctx)
		plugin.generationsCancel = cancel
		// Each router's classifier announces the namespace it is building through
		// this (newModelRouterRuntime), so a peer's sweep can see a generation
		// under construction rather than only one already in service.
		plugin.generations = registry
		plugin.generationsWg.Add(1)
		go func() {
			defer plugin.generationsWg.Done()
			registry.Run(registryCtx)
		}()
	}

	// Before the first config is stored, so the suggestions block it carries
	// turns capture on.
	plugin.startComplexityCapture(ctx, captureUpkeepInterval, captureUpkeepFirstDelay)
	if err := plugin.startComplexitySuggestions(ctx, suggestionScheduleTick); err != nil {
		_ = plugin.Cleanup()
		return nil, fmt.Errorf("failed to start complexity suggestions: %w", err)
	}

	plugin.routerRecords = live.Collections.ModelRouters
	routerMatcher, err := rules.NewModelRouterMatcher(live)
	if err != nil {
		_ = plugin.Cleanup()
		return nil, fmt.Errorf("failed to initialize model router matching: %w", err)
	}
	plugin.routerMatcher = routerMatcher
	plugin.loadModelRouters()
	return plugin, nil
}

// GetName implements schemas.BasePlugin.
func (p *RoutingPlugin) GetName() string {
	return PluginName
}

// RearmComplexitySemanticClassifier restarts semantic warmup after the given
// provider's own configuration changed (key re-enabled, model list widened).
// The classifier decides whether the change is worth acting on.
func (p *RoutingPlugin) RearmComplexitySemanticClassifier(provider schemas.ModelProvider) {
	p.forEachRouterClassifiers(func(rt *modelRouterRuntime) { rt.semantic.RearmForProvider(provider) })
}

// ValidateComplexityAnalyzerConfig validates a router's classifier settings before a handler
// persists them, and checks that the runtime dependencies they need are wired: the embedding
// executor for semantic classification, the decision and chat executors for the decision and llm
// classifiers, and the session store for session routing. Keyword-only settings need none of them.
func (p *RoutingPlugin) ValidateComplexityAnalyzerConfig(config *complexity.AnalyzerConfig) error {
	resolved, err := complexity.ValidateAndNormalize(config)
	if err != nil {
		return err
	}
	usesSemantic := resolved.Classifier == complexity.ClassifierSemantic
	if usesSemantic && resolved.Semantic != nil && p.embeddingExecutor() == nil {
		return fmt.Errorf("semantic complexity embedding executor is unavailable")
	}
	usesDecision := resolved.Classifier == complexity.ClassifierDecision || (resolved.Semantic != nil && resolved.Semantic.Fallback == configstore.ComplexitySemanticFallbackDecision)
	if usesDecision && p.decisionExecutor() == nil {
		return fmt.Errorf("decision-model executor is unavailable")
	}
	if resolved.Classifier == complexity.ClassifierLLM && p.chatExecutor() == nil {
		return fmt.Errorf("llm complexity classifier executor is unavailable")
	}
	if resolved.SessionRoutingEnabled() && p.sessions == nil {
		return fmt.Errorf("complexity session routing requires a session store")
	}
	return nil
}

// ListComplexityGenerations reports the exemplar generations in the configured vector store and
// in every model router's own store, flagging each one some router serves. Routers with identical
// settings share a generation, so a namespace is listed once and is active if any router serves it.
// The configured store is listed itself, not only through the routers that use it: it keeps
// generations no router serves any more, which the sweep must still see to reclaim them.
func (p *RoutingPlugin) ListComplexityGenerations(ctx context.Context) ([]complexity.GenerationInfo, error) {
	generations, err := complexity.ListStoreGenerations(ctx, p.configuredComplexityStore())
	if err != nil {
		return nil, err
	}
	index := make(map[string]int, len(generations))
	for i, generation := range generations {
		index[generation.Namespace] = i
	}
	for _, rt := range p.allClassifiers() {
		if rt.semantic == nil {
			continue
		}
		listed, err := rt.semantic.ListGenerations(ctx)
		if err != nil {
			return nil, err
		}
		for _, generation := range listed {
			if i, seen := index[generation.Namespace]; seen {
				generations[i].Active = generations[i].Active || generation.Active
				continue
			}
			index[generation.Namespace] = len(generations)
			generations = append(generations, generation)
		}
	}
	return generations, nil
}

// configuredComplexityStore is the vector store wired by SetComplexityVectorStore, or nil.
func (p *RoutingPlugin) configuredComplexityStore() vectorstore.VectorStore {
	if ptr := p.complexityVectorStore.Load(); ptr != nil {
		return *ptr
	}
	return nil
}

// DeleteComplexityGeneration removes one retired exemplar generation.
func (p *RoutingPlugin) DeleteComplexityGeneration(ctx context.Context, namespace string) error {
	// A classifier can only see its own state, so on its own it would happily
	// delete a generation another node is serving. The registry knows what every
	// node has claimed, and is asked the same question the sweep asks before it
	// reclaims anything.
	//
	// The sweep must not come through here: it has already answered this
	// question and still holds the registry lock, so re-asking would deadlock on
	// its own lease. It calls deleteComplexityGenerationUnchecked instead.
	if p.generations != nil {
		// One operation under the lifecycle lock: a claim arriving between a
		// separate check and delete would be recorded against a namespace that
		// is already gone.
		return p.generations.DeleteIfUnclaimed(ctx, namespace)
	}
	return p.deleteComplexityGenerationUnchecked(ctx, namespace)
}

// deleteComplexityGenerationUnchecked removes a generation without consulting
// the claims registry.
//
// It exists for the sweep, which reaches this while holding the registry lock
// and having just established that nothing claims the namespace. Re-checking
// there would block on a lease this node already owns, and every reclamation
// would fail. The classifier's own guards — the serving generation, in-flight
// requests, a warm in progress — still apply.
//
// A generation one router serves is refused even when the router asked holds
// it retired, and each router whose store holds it deletes it: a shared vector
// store holds every router's, an embedded one only its own router's. One no
// router's classifier holds is deleted from the configured store directly.
func (p *RoutingPlugin) deleteComplexityGenerationUnchecked(ctx context.Context, namespace string) error {
	var holders []*complexity.SemanticClassifier
	for _, rt := range p.allClassifiers() {
		if rt.semantic == nil {
			continue
		}
		listed, err := rt.semantic.ListGenerations(ctx)
		if err != nil {
			return err
		}
		for _, generation := range listed {
			if generation.Namespace != namespace {
				continue
			}
			if generation.Active {
				return complexity.ErrGenerationActive
			}
			holders = append(holders, rt.semantic)
		}
	}
	if len(holders) == 0 {
		return complexity.DeleteStoreGeneration(ctx, p.configuredComplexityStore(), namespace)
	}
	for _, holder := range holders {
		if err := holder.DeleteGeneration(ctx, namespace); err != nil {
			return err
		}
	}
	return nil
}

// PreRequestHook walks the model routers, then materializes the virtual key's provider choice for
// whatever provider and model they settled on.
//
// The order inside this hook is load bearing: a router can rewrite provider, model and fallbacks,
// so the virtual key's provider allowlist and its load balancer must both see what it chose. Both
// of those belong to the governance plugin and are invoked from here rather than from governance's
// own hook, which runs earlier so that routers are walked against a fully stamped context.
//
// It handles both normal body-having requests (routing on req.Model) and large-payload
// streaming requests (routing on LargePayloadMetadata.Model from ctx, since the body is
// opaque mid-stream).
func (p *RoutingPlugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	if req.RequestType == schemas.PassthroughRequest || req.RequestType == schemas.PassthroughStreamRequest {
		return nil
	}

	scope, ok := p.resolveGovernanceScope(ctx)
	if !ok {
		return nil
	}

	// Large-payload mode: the body streams to the provider unparsed, so req.Model is
	// empty for routes where the model lives in the body (OpenAI/Anthropic chat,
	// responses, etc.). Route on LargePayloadMetadata.Model — the provider's
	// streaming body rewriter (ApplyLargePayloadRequestBodyWithModelNormalization)
	// reads metadata.Model when it rewrites the model field in the body prefix, so
	// mutating it here is what propagates the routing decision to the upstream call.
	if metadata, _ := ctx.Value(schemas.BifrostContextKeyLargePayloadMetadata).(*schemas.LargePayloadMetadata); metadata != nil && metadata.Model != "" {
		newModel, err := p.routeLargePayloadModel(ctx, scope, metadata.Model, req.RequestType)
		if err != nil {
			return err
		}
		if newModel != "" && newModel != metadata.Model {
			metadata.Model = newModel
		}
		return nil
	}

	// A safeguard classifier call keeps the classifier model the operator configured; routers
	// written for generation traffic do not apply to it. Access checks below still do.
	var chainFromRouter string
	if req.SafeguardStage() == 0 {
		// Model routers run before the virtual key's allowlist and load balancing, which must see
		// the model they choose.
		chainFromRouter = p.applyModelRouters(ctx, req, scope, false)
	}

	_, routedModel, routedFallbacks := req.GetRequestFields()
	// Here and not in the walk: the large-payload path routes a synthetic request and attaches
	// none of its fallbacks, so only this path carries a chain governance can refuse.
	if chainFromRouter != "" {
		p.warnFallbacksOutsideAccess(ctx, schemas.RoutingEngineModelRouter, "Model router", chainFromRouter, routedFallbacks)
	}

	// Downstream routing layers (load balancing, model-catalog resolution) intersect their
	// candidates with this allowlist, so a later layer does not select a provider the request may
	// not use for the routed model. Core never reads it: governance's PreLLMHook refuses a
	// disallowed provider or model on every routed LLM attempt. A request with no grant, or with no
	// permits, has nothing to allow or deny, and publishing is a no-op.
	p.governance.PublishRoutingAllowlist(ctx, routedModel)
	return p.governance.LoadBalanceProvider(ctx, req)
}

// routeLargePayloadModel wraps a model string in a synthetic BifrostRequest, runs the same
// model router walk and virtual key materialization as the main PreRequestHook path, and returns
// the resolved model (provider-prefixed when a provider was selected, plain model otherwise). Used
// by the large-payload branch where req.Model is empty because the body wasn't parsed.
//
// The synthetic request carries no messages, so a classifier router has nothing to classify here:
// it routes only on a tier the session already remembers, and otherwise passes the request on (see
// applyModelRouters). Only the model is read back, so a target's fallbacks are not attached; its
// key pin and first-token deadline are, since both live on ctx.
func (p *RoutingPlugin) routeLargePayloadModel(ctx *schemas.BifrostContext, scope rules.GovernanceScope, modelIn string, requestType schemas.RequestType) (string, error) {
	// Parse a provider-prefixed model string the same way the transport does for
	// body-having requests, so an explicit prefix like "openai/gpt-4o" lands in
	// ChatRequest.Provider and the routers see the caller's routing intent.
	providerIn, parsedModel := schemas.ParseModelString(modelIn, "")
	synthetic := &schemas.BifrostRequest{
		RequestType: requestType,
		ChatRequest: &schemas.BifrostChatRequest{Provider: providerIn, Model: parsedModel},
	}

	p.applyModelRouters(ctx, synthetic, scope, true)

	// Publish before load balancing, exactly as the body-having path does: the allowlist is
	// matched against the key's allowed/blacklisted model patterns, which are written against
	// caller-facing model names. Load balancing may replace the model with a provider-specific
	// one (RefineModelForProvider), and an allowlist computed from that refined name can come
	// back empty, which downstream layers read as "no provider permitted".
	_, routedModel, _ := synthetic.GetRequestFields()
	p.governance.PublishRoutingAllowlist(ctx, routedModel)

	if err := p.governance.LoadBalanceProvider(ctx, synthetic); err != nil {
		return modelIn, err
	}

	provider, model, _ := synthetic.GetRequestFields()
	if provider != "" {
		return string(provider) + "/" + model, nil
	}
	return model, nil
}

// PreLLMHook implements schemas.LLMPlugin (no-op).
func (p *RoutingPlugin) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}

// PostLLMHook stamps routing-classification telemetry onto the response.
// Routing's post hook runs before governance's (post hooks run in reverse
// pre-hook order), so the stamp is visible to governance cost calculation and
// every later post-hook consumer.
func (p *RoutingPlugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if ctx != nil && resp != nil {
		final := false
		if extraFields := resp.GetExtraFields(); extraFields != nil {
			final = !bifrost.IsStreamRequestType(extraFields.RequestType) || bifrost.IsFinalChunk(ctx)
			stampRoutingMetadata(ctx, resp, extraFields.RequestType, final)
		}
		if bifrostErr == nil && final {
			p.persistComplexityTurnTier(ctx)
		}
	}
	return resp, bifrostErr, nil
}

// persistComplexityTurnTier refreshes session tier state only after a served turn.
func (p *RoutingPlugin) persistComplexityTurnTier(ctx *schemas.BifrostContext) {
	if p.sessions == nil || ctx == nil {
		return
	}
	sessionID, _ := ctx.Value(schemas.BifrostContextKeySessionID).(string)
	// Only a turn of the conversation sets the turn's tier; a side request routes on its own.
	if sessionID == "" || claudeCodeSideRequest(ctx) {
		return
	}
	// One request can be classified by several routers on its way through the walk. Each keeps
	// its own tier, so a continuation resumes each on the tier it gave this turn.
	tiers, _ := ctx.Value(modelRouterTiersKey{}).(map[string]routerTier)
	for routerID, entry := range tiers {
		if entry.result == nil || entry.result.Tier == "" {
			continue
		}
		if err := p.saveTurnTier(complexityTurnTierKeyFor(ctx, routerID), entry.result.Tier, complexityTurnTierTTL(ctx)); err != nil {
			p.logComplexitySessionError("persist continuation tier", err)
		}
	}
}

// Cleanup implements schemas.BasePlugin.
func (p *RoutingPlugin) Cleanup() error {
	p.cleanupOnce.Do(func() {
		if p.generationsCancel != nil {
			p.generationsCancel()
			p.generationsWg.Wait()
		}
		// A run this node is doing itself holds the classifier's serving
		// space, and capture's writer may still be writing to a store the
		// classifier owns: both stop before the classifier does.
		p.closeComplexitySuggestions()
		p.closeComplexityCapture()
		p.closeModelRouters()
		p.routerMatcher.Close()
		p.widths.close()
		p.logger.Debug("[Routing] plugin cleaned up")
	})
	return nil
}
