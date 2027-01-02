// Package bifrost provides the core implementation of the Bifrost system.
// Bifrost is a unified interface for interacting with various AI model providers,
// managing concurrent requests, and handling provider-specific configurations.
package bifrost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/google/uuid"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/maximhq/bifrost/core/agent"
	"github.com/maximhq/bifrost/core/internal/mcpattach"
	"github.com/maximhq/bifrost/core/keyselectors"
	"github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/mcp/codemode/starlark"
	"github.com/maximhq/bifrost/core/mcp/credstore"
	"github.com/maximhq/bifrost/core/providers/alchemy"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/azure"
	"github.com/maximhq/bifrost/core/providers/baseten"
	"github.com/maximhq/bifrost/core/providers/bedrock"
	"github.com/maximhq/bifrost/core/providers/bedrockmantle"
	"github.com/maximhq/bifrost/core/providers/byteplus"
	"github.com/maximhq/bifrost/core/providers/cerebras"
	"github.com/maximhq/bifrost/core/providers/cloudflare"
	"github.com/maximhq/bifrost/core/providers/cohere"
	"github.com/maximhq/bifrost/core/providers/coreweaveforge"
	"github.com/maximhq/bifrost/core/providers/databricks"
	"github.com/maximhq/bifrost/core/providers/deepseek"
	"github.com/maximhq/bifrost/core/providers/elevenlabs"
	"github.com/maximhq/bifrost/core/providers/fireworks"
	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/providers/githubcopilot"
	"github.com/maximhq/bifrost/core/providers/groq"
	"github.com/maximhq/bifrost/core/providers/huggingface"
	"github.com/maximhq/bifrost/core/providers/kimchi"
	"github.com/maximhq/bifrost/core/providers/machgen"
	"github.com/maximhq/bifrost/core/providers/minimax"
	"github.com/maximhq/bifrost/core/providers/mistral"
	"github.com/maximhq/bifrost/core/providers/nebius"
	"github.com/maximhq/bifrost/core/providers/ollama"
	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/providers/opencode"
	"github.com/maximhq/bifrost/core/providers/openrouter"
	"github.com/maximhq/bifrost/core/providers/parasail"
	"github.com/maximhq/bifrost/core/providers/perplexity"
	"github.com/maximhq/bifrost/core/providers/replicate"
	"github.com/maximhq/bifrost/core/providers/runware"
	"github.com/maximhq/bifrost/core/providers/runway"
	"github.com/maximhq/bifrost/core/providers/sagemaker"
	"github.com/maximhq/bifrost/core/providers/sarvam"
	"github.com/maximhq/bifrost/core/providers/sgl"
	"github.com/maximhq/bifrost/core/providers/soniox"
	"github.com/maximhq/bifrost/core/providers/typesafe"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/providers/vertex"
	"github.com/maximhq/bifrost/core/providers/vllm"
	"github.com/maximhq/bifrost/core/providers/wafer"
	"github.com/maximhq/bifrost/core/providers/xai"
	"github.com/maximhq/bifrost/core/relay"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/core/streamusage"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

// ChannelMessage represents a message passed through the request channel.
// It contains the request, response and error channels, and the request type.
type ChannelMessage struct {
	schemas.BifrostRequest
	Context        *schemas.BifrostContext
	Response       chan *schemas.BifrostResponse
	ResponseStream chan chan *schemas.BifrostStreamChunk
	Err            chan schemas.BifrostError
	queueSpan      schemas.SpanHandle // "queue-wait" span opened at enqueue, closed when a worker dequeues (or on release if the send never landed)
	sentAt         time.Time          // set by the worker immediately before sending the result/error, so tryRequest can measure the worker->caller goroutine-hop latency ("worker-handoff")
	enqueuedAt     time.Time          // set when the message is built, just before the caller starts its (possibly blocking) send; the worker reads it on dequeue to record the attempt's queue wait
	// firstTokenTimeout is this stream attempt's TTFT deadline, or 0 for none.
	// handleStreamRequest decides it per attempt (never on the last one), so it
	// travels on the message rather than on the context the attempts share.
	firstTokenTimeout  time.Duration
	streamPostHooksRan bool // the worker already ran this stream's error post-hooks
	// handoff arbitrates who owns the terminal value (result, error or stream).
	// Response/Err/ResponseStream are cap-1 channels drained on acquire, so the worker's send is
	// always ready; once the caller's context ends, ctx.Done() is ready too and a
	// select picks between them uniformly at random (#6972). The claim makes it
	// deterministic: the worker claims before it sends and the caller then must
	// receive, or the caller abandons first and the worker bills and releases.
	handoff atomic.Int32
}

const (
	handoffOpen      int32 = iota // neither side has committed
	handoffClaimed                // worker will send; tryRequest must receive
	handoffAbandoned              // tryRequest left on ctx.Done; worker owns the value and the message
)

// claimDelivery is called by the worker before it sends a terminal value. False
// means the caller (tryRequest or tryStreamRequest) already abandoned the message: nobody will read the channel,
// so the worker bills the value itself and releases the message.
func (m *ChannelMessage) claimDelivery() bool {
	return m.handoff.CompareAndSwap(handoffOpen, handoffClaimed)
}

// abandonDelivery is called by tryRequest and tryStreamRequest when the context ends before a value
// arrived. False means the worker already claimed delivery: the value is in (or
// about to enter) the buffer and the caller must receive it, since no one else
// will. After a successful abandon nobody on this side may touch the message
// again, this function included: the moment the CAS lands the worker owns the
// message and may release it (and nil its fields) concurrently, so everything the
// abandon needs is read before the swap.
func (m *ChannelMessage) abandonDelivery() bool {
	ctx := m.Context
	if !m.handoff.CompareAndSwap(handoffOpen, handoffAbandoned) {
		return false
	}
	// The worker still writes response attributes and plugin logs, so the transport
	// must not flush the trace yet. Set on the CAS so every abandonment marks it.
	if ctx != nil {
		if tracer, traceID, err := GetTracerFromContext(ctx); err == nil {
			tracer.DeferTraceCompletion(traceID)
		}
	}
	return true
}

// Bifrost manages providers and maintains specified open channels for concurrent processing.
// It handles request routing, provider management, and response processing.
type Bifrost struct {
	ctx                        *schemas.BifrostContext
	cancel                     context.CancelFunc
	account                    schemas.Account                       // account interface
	llmPlugins                 atomic.Pointer[[]schemas.LLMPlugin]   // list of llm plugins
	openAIQuotaGuard           atomic.Pointer[quotaGuardCache]       // free-only guard found in llmPlugins
	mcpPlugins                 atomic.Pointer[[]schemas.MCPPlugin]   // list of mcp plugins
	a2aPlugins                 atomic.Pointer[[]schemas.A2APlugin]   // list of a2a (agent gateway) plugins
	relayPlugins               atomic.Pointer[[]schemas.RelayPlugin] // list of Relays plugins
	providers                  atomic.Pointer[[]schemas.Provider]    // list of providers
	requestQueues              sync.Map                              // provider request queues (thread-safe), stores *ProviderQueue
	waitGroups                 sync.Map                              // wait groups for each provider (thread-safe)
	oldWorkerCleanups          sync.WaitGroup                        // tracks async cleanup of old workers after provider updates
	retiredWorkerWaits         sync.Map                              // provider old-worker cleanup wait groups (thread-safe), stores *sync.WaitGroup
	providerLifecycleMu        sync.RWMutex                          // prevents provider updates from racing with shutdown cleanup waits
	providerMutexes            sync.Map                              // mutexes for each provider to prevent concurrent updates (thread-safe)
	responsesOnlyChatModels    sync.Map                              // provider+model pairs whose chat requests with function tools and reasoning go through the Responses API, learned from provider 400s; one entry per pair, shared by all keys, kept for the process lifetime
	responsesOnlyChatLearned   atomic.Bool                           // set once responsesOnlyChatModels holds an entry; chat dispatch skips the lookup until then
	channelMessagePool         sync.Pool                             // Pool for ChannelMessage objects, initial pool size is set in Init
	responseChannelPool        sync.Pool                             // Pool for response channels, initial pool size is set in Init
	errorChannelPool           sync.Pool                             // Pool for error channels, initial pool size is set in Init
	responseStreamPool         sync.Pool                             // Pool for response stream channels, initial pool size is set in Init
	pluginPipelinePool         sync.Pool                             // Pool for PluginPipeline objects
	bifrostRequestPool         sync.Pool                             // Pool for BifrostRequest objects
	logger                     schemas.Logger                        // logger instance, default logger is used if not provided
	tracer                     atomic.Value                          // tracer for distributed tracing (stores schemas.Tracer, NoOpTracer if not configured)
	modelCatalog               schemas.ModelInfoProvider             // model pricing/capability catalog exposed to plugins via ctx.GetModelInfo (nil if not configured); set once from BifrostConfig at Init
	mcpManager                 *mcp.MCPManager                       // MCP runtime, reached only through the client's MCP methods (nil until MCP is configured)
	relayManager               *relay.Manager                        // relay runtime over the account's relays (nil without BifrostConfig.RelayConfig); reached only through the Relay methods
	agentManager               *agent.Manager                        // agent runtime over the account's agent registrations (nil without BifrostConfig.AgentConfig); reached only through the Agent methods
	mcpCredStore               schemas.MCPCredentialStore            // Per-call credential resolver for MCP tool execution (wraps oauth2Provider for OAuth-flavored auth types)
	mcpInProcessServerFactory  schemas.InProcessServerFactory        // Carried from MCPConfig so a lazily created manager still synthesizes openapi servers
	mcpSharedDiscoveryStore    schemas.MCPDiscoveryStore             // From BifrostConfig, so a lazily created manager still keeps shared discoveries there
	mcpPerUserDiscoveryStore   schemas.MCPDiscoveryStore             // From BifrostConfig, so a lazily created manager still serves per-user discoveries
	mcpInitOnce                sync.Once                             // Ensures MCP manager is initialized only once
	mcpFactoryMu               sync.Mutex                            // Orders factory registration against lazy MCP manager creation
	mcpDiscoveryChangeCallback mcpDiscoveryChangeFunc                // Installed on a lazily created or injected manager; guarded by mcpFactoryMu
	dropExcessRequests         atomic.Bool                           // If true, in cases where the queue is full, requests will not wait for the queue to be empty and will be dropped instead.
	keySelector                schemas.KeySelector                   // Custom key selector function
	keyPoolFilter              schemas.KeyPoolFilter                 // optional hook to veto keys before selection (nil = all eligible)
	sessionAffinity            schemas.SessionAffinity               // decides which route and key a session stays on; nil when none is configured
	streamForwarderDoneHook    func()                                // optional test hook invoked after the nil-ctx stream forwarder closes wrapped
}

// ProviderQueue wraps a provider's request channel with lifecycle management
// to prevent "send on closed channel" panics during provider removal/update.
// Producers must check the closing flag or select on the done channel before sending.
//
// Why pq.queue is NEVER closed:
//
// Closing a channel in Go causes any concurrent send to that channel to panic
// ("send on closed channel"). There is always a TOCTOU window between a
// producer's isClosing() check and its select { case pq.queue <- msg: ... }:
// the producer could pass isClosing() while the queue is open, get preempted,
// and resume only after the queue is closed. Go's selectgo evaluates select
// cases in a random order, so even having case <-pq.done: in the same select
// does not protect against this — if selectgo evaluates the send case first on
// a closed channel it panics immediately via goto sclose, before reaching done.
//
// To close pq.queue safely you would need a sender-side WaitGroup so that
// signalClosing could wait for every in-flight producer to finish. That adds
// non-trivial overhead on the hot request path.
//
// Instead, pq.done is the sole shutdown signal. Receiving from a closed channel
// is always safe (returns the zero value immediately), so:
//   - Workers exit via case <-pq.done: — safe
//   - Producers bail via case <-pq.done: — safe
//   - drainQueueWithErrors handles any messages that slip through the TOCTOU window
//
// pq.queue is garbage collected automatically:
//   - RemoveProvider calls requestQueues.Delete, dropping the map's reference.
//   - ReloadProvider calls requestQueues.Store with a new queue, dropping the
//     map's reference to oldPq. Shutdown does not Delete at all — the whole
//     Bifrost instance is torn down.
//     In all cases, once no producer goroutine holds a reference to the
//     ProviderQueue, both the struct and pq.queue are eligible for GC.
//     No explicit close is needed.
type ProviderQueue struct {
	queue      chan *ChannelMessage // the actual request queue channel — never closed, see above
	done       chan struct{}        // closed by signalClosing() to signal shutdown; never written to otherwise
	closing    uint32               // atomic: 0 = open, 1 = closing
	signalOnce sync.Once
}

func isLargePayloadPassthrough(ctx *schemas.BifrostContext) bool {
	if ctx == nil {
		return false
	}
	// Large payload mode intentionally skips JSON->Bifrost input materialization.
	// Example: a 400MB multipart/audio upload sets Input=nil by design; strict
	// non-nil validation here would reject valid passthrough requests.
	isLargePayload, _ := ctx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool)
	if !isLargePayload {
		return false
	}
	// Verify reader is present (flag and reader are always set together by middleware)
	reader := ctx.Value(schemas.BifrostContextKeyLargePayloadReader)
	return reader != nil
}

// signalClosing signals the closing of the provider queue.
// This is lock-free: uses atomic store and sync.Once to safely signal shutdown.
func (pq *ProviderQueue) signalClosing() {
	pq.signalOnce.Do(func() {
		atomic.StoreUint32(&pq.closing, 1)
		close(pq.done)
	})
}

// isClosing returns true if the provider queue is closing.
// Uses atomic load for lock-free checking.
func (pq *ProviderQueue) isClosing() bool {
	return atomic.LoadUint32(&pq.closing) == 1
}

// PluginPipeline encapsulates the execution of plugin PreHooks and PostHooks, tracks how many plugins ran, and manages short-circuiting and error aggregation.
type PluginPipeline struct {
	llmPlugins   []schemas.LLMPlugin
	mcpPlugins   []schemas.MCPPlugin
	a2aPlugins   []schemas.A2APlugin
	relayPlugins []schemas.RelayPlugin
	logger       schemas.Logger
	tracer       schemas.Tracer

	// Number of PreHooks that were executed (used to determine which PostHooks to run in reverse order)
	executedPreHooks int
	// Errors from PreHooks and PostHooks
	preHookErrors  []error
	postHookErrors []error

	// streamingMu guards the streaming post-hook accumulators below. Per-chunk
	// writes (accumulatePluginTiming) run in the provider goroutine while the
	// end-of-stream finalizer (FinalizeStreamingPostHookSpans) and
	// resetPluginPipeline can run in a different goroutine, so unsynchronised
	// access triggers "concurrent map read and map write" panics.
	streamingMu         sync.Mutex
	postHookTimings     map[string]*pluginTimingAccumulator // keyed by plugin name
	postHookPluginOrder []string                            // order in which post-hooks first ran
	chunkCount          int

	// Plugin logging: cached scoped contexts for streaming post-hooks (reused across chunks)
	streamScopedCtxs map[string]*schemas.BifrostContext
	streamSpanParent context.Context // parent of this stream's post-hook spans, resolved on first use
}

// pluginTimingAccumulator accumulates timing information for a plugin across streaming chunks
type pluginTimingAccumulator struct {
	totalDuration time.Duration
	invocations   int
	errors        int
	span          schemas.SpanHandle // the plugin's post-hook span, open until the stream is finalized
}

// tracerWrapper wraps a Tracer to ensure atomic.Value stores consistent types.
// This is necessary because atomic.Value.Store() panics if called with values
// of different concrete types, even if they implement the same interface.
type tracerWrapper struct {
	tracer schemas.Tracer
}

// INITIALIZATION

// Init initializes a new Bifrost instance with the given configuration.
// It sets up the account, plugins, object pools, and initializes providers.
// Returns an error if initialization fails.
// Initial Memory Allocations happens here as per the initial pool size.
func Init(ctx context.Context, config schemas.BifrostConfig) (*Bifrost, error) {
	if config.Account == nil {
		return nil, fmt.Errorf("account is required to initialize Bifrost")
	}

	if config.Logger == nil {
		config.Logger = NewDefaultLogger(schemas.LogLevelInfo)
	}
	providerUtils.SetLogger(config.Logger)

	// Initialize tracer (use NoOpTracer if not provided)
	tracer := config.Tracer
	if tracer == nil {
		tracer = schemas.DefaultTracer()
	}

	bifrostCtx, cancel := schemas.NewBifrostContextWithCancel(ctx)
	bifrost := &Bifrost{
		ctx:           bifrostCtx,
		cancel:        cancel,
		account:       config.Account,
		llmPlugins:    atomic.Pointer[[]schemas.LLMPlugin]{},
		mcpPlugins:    atomic.Pointer[[]schemas.MCPPlugin]{},
		a2aPlugins:    atomic.Pointer[[]schemas.A2APlugin]{},
		requestQueues: sync.Map{},
		waitGroups:    sync.Map{},
		keySelector:   config.KeySelector,
		keyPoolFilter: config.KeyPoolFilter,
		mcpCredStore:  credstore.NewCredStore(config.OAuth2Provider, config.MCPHeadersProvider, config.Logger),
		logger:        config.Logger,
		modelCatalog:  config.ModelCatalog,

		mcpSharedDiscoveryStore:  config.MCPSharedDiscoveryStore,
		mcpPerUserDiscoveryStore: config.MCPPerUserDiscoveryStore,
	}
	bifrost.tracer.Store(&tracerWrapper{tracer: tracer})
	if config.LLMPlugins == nil {
		config.LLMPlugins = make([]schemas.LLMPlugin, 0)
	}
	if config.MCPPlugins == nil {
		config.MCPPlugins = make([]schemas.MCPPlugin, 0)
	}
	if config.A2APlugins == nil {
		config.A2APlugins = make([]schemas.A2APlugin, 0)
	}
	if config.RelayPlugins == nil {
		config.RelayPlugins = make([]schemas.RelayPlugin, 0)
	}
	bifrost.llmPlugins.Store(&config.LLMPlugins)
	bifrost.mcpPlugins.Store(&config.MCPPlugins)
	bifrost.a2aPlugins.Store(&config.A2APlugins)
	bifrost.relayPlugins.Store(&config.RelayPlugins)

	// Initialize providers slice
	bifrost.providers.Store(&[]schemas.Provider{})

	bifrost.dropExcessRequests.Store(config.DropExcessRequests)
	bifrost.configureUsageEstimationTokenizers(config.UsageEstimationTokenizers)

	if bifrost.keySelector == nil {
		bifrost.keySelector = keyselectors.WeightedRandom
	}
	// Without one configured, session affinity is off: a request that carries a session id is
	// routed and keyed as if it carried none.
	bifrost.sessionAffinity = config.SessionAffinity
	if bifrost.sessionAffinity == nil {
		bifrost.logger.Warn("session affinity is not configured: requests that carry a session id are not kept on the route and key that served them")
	}

	// Initialize object pools
	bifrost.channelMessagePool = sync.Pool{
		New: func() interface{} {
			return &ChannelMessage{}
		},
	}
	bifrost.responseChannelPool = sync.Pool{
		New: func() interface{} {
			return make(chan *schemas.BifrostResponse, 1)
		},
	}
	bifrost.errorChannelPool = sync.Pool{
		New: func() interface{} {
			return make(chan schemas.BifrostError, 1)
		},
	}
	bifrost.responseStreamPool = sync.Pool{
		New: func() interface{} {
			return make(chan chan *schemas.BifrostStreamChunk, 1)
		},
	}
	bifrost.pluginPipelinePool = sync.Pool{
		New: func() interface{} {
			return &PluginPipeline{
				preHookErrors:  make([]error, 0),
				postHookErrors: make([]error, 0),
			}
		},
	}
	bifrost.bifrostRequestPool = sync.Pool{
		New: func() interface{} {
			return &schemas.BifrostRequest{}
		},
	}
	// Prewarm pools. The MCP request pool is owned by the mcp package now —
	// see core/mcp/exec.go.
	for range config.InitialPoolSize {
		// Create and put new objects directly into pools
		bifrost.channelMessagePool.Put(&ChannelMessage{})
		bifrost.responseChannelPool.Put(make(chan *schemas.BifrostResponse, 1))
		bifrost.errorChannelPool.Put(make(chan schemas.BifrostError, 1))
		bifrost.responseStreamPool.Put(make(chan chan *schemas.BifrostStreamChunk, 1))
		bifrost.pluginPipelinePool.Put(&PluginPipeline{
			preHookErrors:  make([]error, 0),
			postHookErrors: make([]error, 0),
		})
		bifrost.bifrostRequestPool.Put(&schemas.BifrostRequest{})
	}

	providerKeys, err := bifrost.account.GetConfiguredProviders()
	if err != nil {
		return nil, err
	}

	// The agent runtime goes first among the runtimes: it is the one whose build can fail Init, and
	// nothing else is running yet when it does.
	if config.AgentConfig != nil {
		bifrost.agentManager, err = bifrost.newAgentManager(config.AgentConfig)
		if err != nil {
			cancel()
			return nil, err
		}
	}

	// Initialize MCP manager if configured
	if config.MCPConfig != nil {
		bifrost.mcpInProcessServerFactory = config.MCPConfig.InProcessServerFactory
		bifrost.mcpInitOnce.Do(func() {
			// Set up plugin pipeline provider functions for executeCode tool hooks
			mcpConfig := *config.MCPConfig
			if mcpConfig.SharedDiscoveryStore == nil {
				mcpConfig.SharedDiscoveryStore = bifrost.mcpSharedDiscoveryStore
			}
			if mcpConfig.PerUserDiscoveryStore == nil {
				mcpConfig.PerUserDiscoveryStore = bifrost.mcpPerUserDiscoveryStore
			}
			mcpConfig.PluginPipelineProvider = func() interface{} {
				return bifrost.getPluginPipeline()
			}
			mcpConfig.ReleasePluginPipeline = func(pipeline interface{}) {
				if pp, ok := pipeline.(*PluginPipeline); ok {
					bifrost.releasePluginPipeline(pp)
				}
			}
			// Create Starlark CodeMode for code execution
			var codeModeConfig *mcp.CodeModeConfig
			if mcpConfig.ToolManagerConfig != nil {
				codeModeConfig = &mcp.CodeModeConfig{
					BindingLevel:         mcpConfig.ToolManagerConfig.CodeModeBindingLevel,
					ToolExecutionTimeout: time.Duration(mcpConfig.ToolManagerConfig.ToolExecutionTimeout),
					Limits:               mcpConfig.ToolManagerConfig.CodeModeLimits,
				}
			}
			codeMode := starlark.NewStarlarkCodeMode(codeModeConfig, bifrost.logger)
			bifrost.mcpManager = mcp.NewMCPManager(bifrostCtx, mcpConfig, bifrost.account, bifrost.mcpCredStore, bifrost.logger, codeMode)
			bifrost.logger.Info("MCP integration initialized successfully")
		})
	}

	if config.RelayConfig != nil {
		bifrost.relayManager = bifrost.newRelayManager(config.RelayConfig)
	}

	// Create buffered channels for each provider and start workers
	for _, providerKey := range providerKeys {
		if strings.TrimSpace(string(providerKey)) == "" {
			bifrost.logger.Warn("provider key is empty, skipping init")
			continue
		}

		config, err := bifrost.account.GetConfigForProvider(providerKey)
		if err != nil {
			bifrost.logger.Warn("failed to get config for provider %s, skipping init: %v", providerKey, err)
			continue
		}
		if config == nil {
			bifrost.logger.Warn("config is nil for provider %s, skipping init", providerKey)
			continue
		}

		// Lock the provider mutex during initialization
		providerMutex := bifrost.getProviderMutex(providerKey)
		providerMutex.Lock()
		err = bifrost.prepareProvider(providerKey, config)
		providerMutex.Unlock()

		if err != nil {
			bifrost.logger.Warn("failed to prepare provider %s: %v", providerKey, err)
		}
	}
	return bifrost, nil
}

// SetTracer sets the tracer for the Bifrost instance.
func (bifrost *Bifrost) SetTracer(tracer schemas.Tracer) {
	if tracer == nil {
		// Fall back to no-op tracer if not provided
		tracer = schemas.DefaultTracer()
	}
	bifrost.tracer.Store(&tracerWrapper{tracer: tracer})
}

// getTracer returns the tracer from atomic storage with type assertion.
func (bifrost *Bifrost) getTracer() schemas.Tracer {
	return bifrost.tracer.Load().(*tracerWrapper).tracer
}

// getModelCatalog returns the catalog supplied at Init, or nil if none was.
func (bifrost *Bifrost) getModelCatalog() schemas.ModelInfoProvider {
	return bifrost.modelCatalog
}

// setModelCatalogOnContext stamps the catalog handle onto a request context so
// plugin hooks can reach it. Scoped plugin contexts delegate Value lookups to
// the root (see BifrostContext.WithPluginScope), so stamping the root once is
// enough for every plugin in the pipeline.
//
// The no-catalog case clears rather than skips: reused long-lived contexts
// (realtime WS connections re-enter this per message) would otherwise keep
// serving a catalog that a later SetModelCatalog(nil) already retired.
// ClearValue is itself a no-op on a context with no values map, so SDK users
// who never wire a catalog still pay nothing.
func (bifrost *Bifrost) setModelCatalogOnContext(ctx *schemas.BifrostContext) {
	if ctx == nil {
		return
	}
	catalog := bifrost.getModelCatalog()
	if catalog == nil {
		ctx.ClearValue(schemas.BifrostContextKeyModelCatalog)
		return
	}
	ctx.SetValue(schemas.BifrostContextKeyModelCatalog, catalog)
}

// ReloadConfig reloads the config from DB
// Currently we update account, drop excess requests, and plugin lists
// We will keep on adding other aspects as required
func (bifrost *Bifrost) ReloadConfig(config schemas.BifrostConfig) error {
	bifrost.dropExcessRequests.Store(config.DropExcessRequests)
	bifrost.configureUsageEstimationTokenizers(config.UsageEstimationTokenizers)
	return nil
}

// PUBLIC API METHODS

// ListModelsRequest sends a list models request to the specified provider.
func (bifrost *Bifrost) ListModelsRequest(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "list models request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ListModelsRequest,
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for list models request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ListModelsRequest,
			},
		}
	}
	var reqCtx *schemas.BifrostContext
	if ctx == nil {
		var cancelCtx func()
		reqCtx, cancelCtx = bifrost.newRequestContext(nil)
		defer cancelCtx()
	} else {
		reqCtx = schemas.NewBifrostContext(ctx, schemas.NoDeadline)
	}
	reqCtx.SetValue(schemas.BifrostContextKeySkipBudgetAndRateLimits, true)

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ListModelsRequest
	bifrostReq.ListModelsRequest = req

	resp, err := bifrost.handleRequest(reqCtx, bifrostReq)
	if err != nil {
		return nil, err
	}

	return resp.ListModelsResponse, nil
}

// listAllModelsProviderTimeout bounds each page of a provider's live poll inside
// ListAllModels. The fan-out previously ran with no deadline, so a single
// unreachable provider held the aggregate response back until the shared
// request timeout (DefaultRequestTimeoutInSeconds, 300s by default) expired.
// Listing models is a metadata read and should not wait inference-scale
// timeouts. The bound is per page, not per provider: every page re-fetches the
// upstream catalog, so one deadline across the whole walk cut a large catalog
// off after its first page. 10s fits a slow healthy page (a HuggingFace page takes
// 3.5-4.8s alone). A var rather than a const so package tests can shrink it.
var listAllModelsProviderTimeout = 10 * time.Second

// providerModelLister is the optional model-catalog capability ListAllModels
// falls back on when a provider's live poll fails. The framework's
// modelcatalog.ModelCatalog implements it already; the public
// schemas.ModelInfoProvider interface is left untouched so third-party
// catalogs keep compiling.
type providerModelLister interface {
	GetModelsForProvider(provider schemas.ModelProvider) []string
	GetUnfilteredModelsForProvider(provider schemas.ModelProvider) []string
}

// lastKnownModelsFromCatalog returns catalog-backed entries for a provider
// whose live poll failed, or nil when no catalog with per-provider listings is
// configured or it has nothing for this provider. IDs use the same
// "<provider>/<model>" shape the live path produces, so downstream enrichment
// and pagination treat them identically.
func (bifrost *Bifrost) lastKnownModelsFromCatalog(providerKey schemas.ModelProvider, unfiltered bool) []schemas.Model {
	lister, ok := bifrost.getModelCatalog().(providerModelLister)
	if !ok {
		return nil
	}
	var names []string
	if unfiltered {
		names = lister.GetUnfilteredModelsForProvider(providerKey)
	} else {
		names = lister.GetModelsForProvider(providerKey)
	}
	if len(names) == 0 {
		return nil
	}
	models := make([]schemas.Model, 0, len(names))
	for _, name := range names {
		models = append(models, schemas.Model{ID: string(providerKey) + "/" + name})
	}
	return models
}

// listModelsContextKey keys core-internal list-models state on the context.
type listModelsContextKey string

// listAllModelsFallbackKey marks a per-provider poll started by ListAllModels, the only caller
// whose failed poll may be answered from the model catalog.
const listAllModelsFallbackKey listModelsContextKey = "list-all-models-catalog-fallback"

// listAllModelsLastKnownKey carries the failed poll (a *lastKnownPoll) for the last-known pass
// ListAllModels runs for a provider whose first-page poll it gave up on before the worker could
// answer. tryRequest answers that pass after the pre-hooks from the catalog listing of the
// provider the hooks selected, so the post-hooks narrow it and no provider call is made.
const listAllModelsLastKnownKey listModelsContextKey = "list-all-models-last-known"

// lastKnownPoll is the failed first-page poll a last-known pass stands in for.
type lastKnownPoll struct {
	provider schemas.ModelProvider // the provider the poll named; its failure status names it
	err      *schemas.BifrostError
}

// isExpectedListModelsError reports whether a per-provider list failure is one the aggregate
// stays silent about: the provider has no keys, does not support listing, or is blocked.
func isExpectedListModelsError(err *schemas.BifrostError) bool {
	if err == nil {
		return false
	}
	if err.Type != nil && *err.Type == "provider_blocked" {
		return true
	}
	if err.Error == nil {
		return false
	}
	return strings.Contains(err.Error.Message, "no keys found") || strings.Contains(err.Error.Message, "not supported")
}

// lastKnownListModelsResponse answers a failed first-page poll from ListAllModels with the
// provider's last-known models from the catalog, or returns nil to keep the error. It runs in
// the worker after retries and before the post-hooks, so plugins narrow the last-known list
// exactly as they narrow a live one: a virtual key's model allow and block lists still apply.
func (bifrost *Bifrost) lastKnownListModelsResponse(ctx *schemas.BifrostContext, providerKey schemas.ModelProvider, req *schemas.BifrostListModelsRequest, err *schemas.BifrostError) *schemas.BifrostResponse {
	if req == nil || req.PageToken != "" || isExpectedListModelsError(err) {
		return nil
	}
	if fallback, _ := ctx.Value(listAllModelsFallbackKey).(bool); !fallback {
		return nil
	}
	models := bifrost.lastKnownModelsFromCatalog(providerKey, req.Unfiltered)
	if len(models) == 0 {
		return nil
	}
	bifrost.logger.Warn("serving %d last-known models for provider %s from the model catalog after its live poll failed: %s", len(models), providerKey, err.GetErrorString())
	return &schemas.BifrostResponse{ListModelsResponse: lastKnownListModels(providerKey, models, err)}
}

// lastKnownListModels wraps a provider's last-known models with the failed poll's key statuses,
// or a provider-level list_models_failed status when the error carries none (a timeout), so the
// listing always tells the client this provider's part of it is not live.
func lastKnownListModels(providerKey schemas.ModelProvider, models []schemas.Model, err *schemas.BifrostError) *schemas.BifrostListModelsResponse {
	keyStatuses := err.ExtraFields.KeyStatuses
	if len(keyStatuses) == 0 {
		keyStatuses = []schemas.KeyStatus{{
			Provider: providerKey,
			Status:   schemas.KeyStatusListModelsFailed,
			Error:    err,
		}}
	}
	return &schemas.BifrostListModelsResponse{
		Data:        models,
		KeyStatuses: keyStatuses,
	}
}

// keyStatusesWithoutRaw returns statuses whose nested errors no longer carry the raw request or
// response the drop flags withhold from the client (a list-models fallback carries the whole poll
// error there). It copies the slice and each changed error instead of editing them in place,
// since the post-hooks that logged them may still hold the originals.
func keyStatusesWithoutRaw(statuses []schemas.KeyStatus, dropReq, dropResp bool) []schemas.KeyStatus {
	var out []schemas.KeyStatus
	for i, ks := range statuses {
		if ks.Error == nil || !(dropReq && ks.Error.ExtraFields.RawRequest != nil || dropResp && ks.Error.ExtraFields.RawResponse != nil) {
			continue
		}
		if out == nil {
			out = append([]schemas.KeyStatus(nil), statuses...)
		}
		errCopy := *ks.Error
		if dropReq {
			errCopy.ExtraFields.RawRequest = nil
		}
		if dropResp {
			errCopy.ExtraFields.RawResponse = nil
		}
		out[i].Error = &errCopy
	}
	if out == nil {
		return statuses
	}
	return out
}

// lastKnownListModelsShortCircuit answers a list-models request carrying listAllModelsLastKnownKey
// in place of a provider call: with the catalog's last-known listing of the provider the request
// names after the pre-hooks, or with the failed poll's error when the catalog has none for it.
func (bifrost *Bifrost) lastKnownListModelsShortCircuit(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) *schemas.LLMPluginShortCircuit {
	if req.RequestType != schemas.ListModelsRequest || req.ListModelsRequest == nil {
		return nil
	}
	poll, ok := ctx.Value(listAllModelsLastKnownKey).(*lastKnownPoll)
	if !ok || poll == nil {
		return nil
	}
	listReq := req.ListModelsRequest
	models := bifrost.lastKnownModelsFromCatalog(listReq.Provider, listReq.Unfiltered)
	if len(models) == 0 {
		errCopy := *poll.err
		return &schemas.LLMPluginShortCircuit{Error: &errCopy}
	}
	// The models are the selected provider's; the failure status stays the polled provider's.
	return &schemas.LLMPluginShortCircuit{Response: &schemas.BifrostResponse{ListModelsResponse: lastKnownListModels(poll.provider, models, poll.err)}}
}

// stripClientRawFields removes the raw request/response bytes that were captured only for
// storage (the drop flags on ctx) from a response or error about to reach the client, including
// the errors nested in list-models key statuses. It returns the error to hand the client: a copy
// when anything was dropped, because a post-hook (the logging plugin's error_details) may keep the
// original and serialize it later. The response is stripped in place: post-hooks copy what they
// keep from it (the logging plugin stores the model list and marshals the raw bytes up front).
func stripClientRawFields(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) *schemas.BifrostError {
	dropReq, _ := ctx.Value(schemas.BifrostContextKeyDropRawRequestFromClient).(bool)
	dropResp, _ := ctx.Value(schemas.BifrostContextKeyDropRawResponseFromClient).(bool)
	if !dropReq && !dropResp {
		return bifrostErr
	}
	if bifrostErr != nil {
		clientErr := *bifrostErr
		if dropReq {
			clientErr.ExtraFields.RawRequest = nil
		}
		if dropResp {
			clientErr.ExtraFields.RawResponse = nil
		}
		clientErr.ExtraFields.KeyStatuses = keyStatusesWithoutRaw(clientErr.ExtraFields.KeyStatuses, dropReq, dropResp)
		bifrostErr = &clientErr
	}
	if resp != nil {
		extraField := resp.GetExtraFields()
		if dropReq {
			extraField.RawRequest = nil
		}
		if dropResp {
			extraField.RawResponse = nil
		}
		if resp.ListModelsResponse != nil {
			resp.ListModelsResponse.KeyStatuses = keyStatusesWithoutRaw(resp.ListModelsResponse.KeyStatuses, dropReq, dropResp)
		}
	}
	return bifrostErr
}

// listLastKnownModels serves a provider's last-known catalog models for a first-page poll that
// failed without the worker answering it, or returns nil when the catalog has none or the pass
// fails. The listing goes through the request pipeline as a short-circuit, so the pre-hooks
// admit it and the post-hooks narrow it to what the caller may see exactly as for a live poll;
// the provider is not called again. The pass runs under its own request ID, so it never shares a
// log row with the poll, whose late reply may still land on the poll's own row; it names the poll
// as its parent request so the logs show it as that poll's last-known pass.
func (bifrost *Bifrost) listLastKnownModels(ctx *schemas.BifrostContext, pollRequestID string, req *schemas.BifrostListModelsRequest, pollErr *schemas.BifrostError) *schemas.BifrostListModelsResponse {
	// The abandoned poll's worker may still read req, and the pass's pre-hooks may write the
	// request they get, so the pass runs on its own copy, taken after the poll's pre-hooks routed it.
	// ExtraParams is copied too: a hook writing a key into it would otherwise write the map the
	// poll's provider reads.
	passReq := *req
	passReq.ExtraParams = maps.Clone(req.ExtraParams)
	req = &passReq
	// The catalog is read for the provider the pass's pre-hooks select, so only its presence is
	// checked here: the short-circuit answers with the poll's error when that listing is empty.
	if _, ok := bifrost.getModelCatalog().(providerModelLister); !ok {
		return nil
	}
	// The status names the provider the poll was sent to, which the poll's own pre-hooks may have
	// changed; the timeout error carries it.
	pollProvider := pollErr.ExtraFields.Provider
	if pollProvider == "" {
		pollProvider = req.Provider
	}
	passRequestID := uuid.New().String()
	lastKnownCtx := schemas.NewBifrostContext(ctx, time.Now().Add(listAllModelsProviderTimeout))
	defer lastKnownCtx.Cancel()
	lastKnownCtx.SetValue(schemas.BifrostContextKeyRequestID, passRequestID)
	lastKnownCtx.SetValue(schemas.BifrostContextKeyParentRequestID, pollRequestID)
	lastKnownCtx.SetValue(listAllModelsLastKnownKey, &lastKnownPoll{provider: pollProvider, err: pollErr})
	resp, err := bifrost.ListModelsRequest(lastKnownCtx, req)
	if err != nil {
		bifrost.logger.Warn("last-known pass %s for provider %s (poll %s) failed: %s", passRequestID, req.Provider, pollRequestID, err.GetErrorString())
		return nil
	}
	if resp == nil {
		return nil
	}
	bifrost.logger.Warn("last-known pass %s serving %d catalog models for provider %s after its live poll %s failed: %s", passRequestID, len(resp.Data), req.Provider, pollRequestID, pollErr.GetErrorString())
	return resp
}

// ListAllModels lists all models from all configured providers.
// It accumulates responses from all providers with a limit of 1000 per provider to get all results.
// Each page of a provider poll is bounded by listAllModelsProviderTimeout so one unreachable
// provider cannot block the aggregate, while a reachable provider still gets every page.
// A provider whose first-page poll fails contributes its last-known models from the model catalog
// (when one with per-provider listings is configured) instead, with a list_models_failed key status
// unless the poll's own key statuses already say so. The plugin post-hooks filter that list like a
// live listing, including when the page deadline cut the poll off before its worker could answer.
func (bifrost *Bifrost) ListAllModels(ctx *schemas.BifrostContext, req *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	if req == nil {
		req = &schemas.BifrostListModelsRequest{}
	}
	ctx, cancelCtx := bifrost.newRequestContext(ctx)
	if cancelCtx != nil {
		defer cancelCtx()
	}

	// A direct key is the caller's own credential for one provider. Every provider's poll below
	// would select it in place of that provider's keys and send it upstream, so a request carrying
	// one has to name the provider it belongs to.
	if _, ok := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key); ok {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			StatusCode:     schemas.Ptr(400),
			Error: &schemas.ErrorField{
				Message: "a request with a direct key must name its provider: listing models from every provider would send the key to each of them",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ListModelsRequest,
			},
		}
	}

	providerKeys, err := bifrost.GetConfiguredProviders()
	if err != nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: err.Error(),
				Error:   err,
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ListModelsRequest,
			},
		}
	}
	providerKeys = filterProvidersByContext(ctx, providerKeys)

	startTime := time.Now()

	// Result structure for collecting provider responses
	type providerResult struct {
		provider    schemas.ModelProvider
		models      []schemas.Model
		keyStatuses []schemas.KeyStatus
		err         *schemas.BifrostError
		fromCatalog bool // models are a last-known pass's catalog listing, not a live poll's
	}

	results := make(chan providerResult, len(providerKeys))
	var wg sync.WaitGroup

	// Launch concurrent requests for all providers
	for _, providerKey := range providerKeys {
		if strings.TrimSpace(string(providerKey)) == "" {
			continue
		}

		// Custom providers can disable list_models via allowed_requests; the call would
		// only bounce with "unsupported operation", so don't spend a request on it here.
		// Scoped to the fan-out: a direct ListModelsRequest still returns the error.
		if config, err := bifrost.account.GetConfigForProvider(providerKey); err == nil && config != nil &&
			config.CustomProviderConfig != nil &&
			!config.CustomProviderConfig.IsOperationAllowed(schemas.ListModelsRequest) {
			bifrost.logger.Debug("skipping provider %s in list all models: list_models is disabled via allowed_requests", providerKey)
			continue
		}

		wg.Add(1)
		go func(providerKey schemas.ModelProvider) {
			defer wg.Done()

			requestID := uuid.New().String()

			providerModels := make([]schemas.Model, 0)
			var providerKeyStatuses []schemas.KeyStatus
			var providerErr *schemas.BifrostError
			fromCatalog := false

			// Create request for this provider with limit of 1000
			providerRequest := &schemas.BifrostListModelsRequest{
				Provider:   providerKey,
				PageSize:   schemas.DefaultPageSize,
				Unfiltered: req.Unfiltered,
			}

			iterations := 0
			for {
				// Stop on cancellation, but still send what earlier pages collected.
				if ctx.Err() != nil {
					bifrost.logger.Warn("context cancelled for provider %s", providerKey)
					break
				}

				iterations++
				if iterations > schemas.MaxPaginationRequests {
					bifrost.logger.Warn("reached maximum pagination requests (%d) for provider %s, please increase the page size", schemas.MaxPaginationRequests, providerKey)
					break
				}

				// Bound each page so one unreachable provider cannot hold the
				// aggregate until the shared request timeout: at the deadline
				// tryRequest stops waiting on the worker (the in-flight HTTP call
				// is abandoned, not cancelled) and wg.Wait() finishes.
				pageCtx := schemas.NewBifrostContext(ctx, time.Now().Add(listAllModelsProviderTimeout))
				pageCtx.SetValue(schemas.BifrostContextKeyRequestID, requestID)
				pageCtx.SetValue(listAllModelsFallbackKey, true)
				response, bifrostErr := bifrost.ListModelsRequest(pageCtx, providerRequest)
				pageCtx.Cancel()
				if bifrostErr != nil {
					// Some per-provider failures are expected when fanning out across all
					// configured providers and must not be surfaced as a top-level error
					if !isExpectedListModelsError(bifrostErr) {
						bifrost.logger.Warn("failed to list models for provider %s: %s", providerKey, bifrostErr.GetErrorString())
						// The worker answers a failed first-page poll from the catalog only while
						// tryRequest still waits for it; a poll cut off by the page deadline gets
						// that answer here instead.
						if providerRequest.PageToken == "" {
							if lastKnown := bifrost.listLastKnownModels(ctx, requestID, providerRequest, bifrostErr); lastKnown != nil {
								providerModels = append(providerModels, lastKnown.Data...)
								providerKeyStatuses = append(providerKeyStatuses, lastKnown.KeyStatuses...)
								fromCatalog = true
								break
							}
						}
						providerErr = bifrostErr
					}
					// Collect key statuses from error (failure case)
					if len(bifrostErr.ExtraFields.KeyStatuses) > 0 {
						providerKeyStatuses = append(providerKeyStatuses, bifrostErr.ExtraFields.KeyStatuses...)
					}
					break
				}

				// Key statuses count even when the post-hooks filtered every model out, so a
				// last-known listing the caller may not see still reports the failed poll.
				if response != nil && len(response.KeyStatuses) > 0 {
					providerKeyStatuses = append(providerKeyStatuses, response.KeyStatuses...)
				}

				// An empty page does not end the listing: plugins (e.g. governance)
				// filter each page after the provider paginates, so a page whose
				// models were all filtered out can still carry a NextPageToken.
				if response == nil {
					break
				}

				providerModels = append(providerModels, response.Data...)

				// Check if there are more pages
				if response.NextPageToken == "" {
					break
				}

				// Set the page token for the next request
				providerRequest.PageToken = response.NextPageToken
			}

			results <- providerResult{
				provider:    providerKey,
				models:      providerModels,
				keyStatuses: providerKeyStatuses,
				err:         providerErr,
				fromCatalog: fromCatalog,
			}
		}(providerKey)
	}

	// Wait for all goroutines to complete
	wg.Wait()
	close(results)

	// Accumulate all models and key statuses from all providers
	allModels := make([]schemas.Model, 0)
	allKeyStatuses := make([]schemas.KeyStatus, 0)
	var firstError *schemas.BifrostError
	var catalogModels []schemas.Model

	for result := range results {
		if len(result.models) > 0 {
			if result.fromCatalog {
				catalogModels = append(catalogModels, result.models...)
			} else {
				allModels = append(allModels, result.models...)
			}
		}
		if len(result.keyStatuses) > 0 {
			allKeyStatuses = append(allKeyStatuses, result.keyStatuses...)
		}
		if result.err != nil && firstError == nil {
			firstError = result.err
		}
	}
	// A last-known pass a hook routed to another provider can list models that provider's live
	// poll also returned: each ID is listed once, and a live entry keeps its metadata.
	if len(catalogModels) > 0 {
		listed := make(map[string]struct{}, len(allModels)+len(catalogModels))
		for i := range allModels {
			listed[allModels[i].ID] = struct{}{}
		}
		for i := range catalogModels {
			if _, dup := listed[catalogModels[i].ID]; !dup {
				listed[catalogModels[i].ID] = struct{}{}
				allModels = append(allModels, catalogModels[i])
			}
		}
	}

	// If we couldn't get any models from any provider, return the first error
	if len(allModels) == 0 && firstError != nil {
		// Attach all key statuses to the error
		firstError.ExtraFields.KeyStatuses = allKeyStatuses
		return nil, firstError
	}

	// Sort models alphabetically by ID
	sort.Slice(allModels, func(i, j int) bool {
		return allModels[i].ID < allModels[j].ID
	})

	// Return aggregated response with accumulated latency and key statuses
	response := &schemas.BifrostListModelsResponse{
		Data:        allModels,
		KeyStatuses: allKeyStatuses,
		ExtraFields: schemas.BifrostResponseExtraFields{
			RequestType: schemas.ListModelsRequest,
			Latency:     time.Since(startTime).Milliseconds(),
		},
	}

	response = response.ApplyPagination(req.PageSize, req.PageToken)

	return response, nil
}

// ModelRetrieveRequest retrieves a single model's metadata from the specified provider.
func (bifrost *Bifrost) ModelRetrieveRequest(ctx *schemas.BifrostContext, req *schemas.BifrostModelRetrieveRequest) (*schemas.BifrostModelRetrieveResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "model retrieve request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ModelRetrieveRequest,
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for model retrieve request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ModelRetrieveRequest,
			},
		}
	}
	if req.Model == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "model is required for model retrieve request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				Provider:    req.Provider,
				RequestType: schemas.ModelRetrieveRequest,
			},
		}
	}
	var reqCtx *schemas.BifrostContext
	if ctx == nil {
		var cancelCtx func()
		reqCtx, cancelCtx = bifrost.newRequestContext(nil)
		defer cancelCtx()
	} else {
		reqCtx = schemas.NewBifrostContext(ctx, schemas.NoDeadline)
	}
	// Metadata lookup, no tokens spent.
	reqCtx.SetValue(schemas.BifrostContextKeySkipBudgetAndRateLimits, true)

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ModelRetrieveRequest
	bifrostReq.ModelRetrieveRequest = req

	resp, err := bifrost.handleRequest(reqCtx, bifrostReq)
	if err != nil {
		return nil, err
	}

	return resp.ModelRetrieveResponse, nil
}

func filterProvidersByContext(ctx *schemas.BifrostContext, providerKeys []schemas.ModelProvider) []schemas.ModelProvider {
	if ctx == nil {
		return providerKeys
	}

	rawAvailableProviders := ctx.Value(schemas.BifrostContextKeyAvailableProviders)
	if rawAvailableProviders == nil {
		return providerKeys
	}

	availableProviders, ok := rawAvailableProviders.([]schemas.ModelProvider)
	if !ok {
		return []schemas.ModelProvider{}
	}

	if len(availableProviders) == 0 || len(providerKeys) == 0 {
		return []schemas.ModelProvider{}
	}

	filteredProviders := make([]schemas.ModelProvider, 0, len(providerKeys))
	for _, providerKey := range providerKeys {
		if slices.Contains(availableProviders, providerKey) {
			filteredProviders = append(filteredProviders, providerKey)
		}
	}

	return filteredProviders
}

// TextCompletionRequest sends a text completion request to the specified provider.
func (bifrost *Bifrost) TextCompletionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostTextCompletionRequest) (*schemas.BifrostTextCompletionResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "text completion request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.TextCompletionRequest,
			},
		}
	}
	if (req.Input == nil || (req.Input.PromptStr == nil && req.Input.PromptArray == nil)) && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "prompt not provided for text completion request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.TextCompletionRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}
	// Preparing request
	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.TextCompletionRequest
	bifrostReq.TextCompletionRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	// TODO: Release the response
	return response.TextCompletionResponse, nil
}

// TextCompletionStreamRequest sends a streaming text completion request to the specified provider.
func (bifrost *Bifrost) TextCompletionStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostTextCompletionRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "text completion stream request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.TextCompletionStreamRequest,
			},
		}
	}
	if (req.Input == nil || (req.Input.PromptStr == nil && req.Input.PromptArray == nil)) && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "text not provided for text completion stream request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.TextCompletionStreamRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}
	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.TextCompletionStreamRequest
	bifrostReq.TextCompletionRequest = req
	return bifrost.handleStreamRequest(ctx, bifrostReq)
}

func (bifrost *Bifrost) makeChatCompletionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "chat completion request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ChatCompletionRequest,
			},
		}
	}
	if len(req.Input) == 0 && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "chats not provided for chat completion request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.ChatCompletionRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ChatCompletionRequest
	bifrostReq.ChatRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}

	return response.ChatResponse, nil
}

// ChatCompletionRequest sends a chat completion request to the specified provider.
func (bifrost *Bifrost) ChatCompletionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	// If ctx is nil, allocate an isolated request context anchored to bifrost.ctx
	// cancellation so sequential nil-ctx requests do not share state while MCP agent
	// turns keep one request context.
	ctx, cancelCtx := bifrost.newRequestContext(ctx)
	if cancelCtx != nil {
		defer cancelCtx()
	}

	response, err := bifrost.makeChatCompletionRequest(ctx, req)
	if err != nil {
		return nil, err
	}

	// Check if we should enter agent mode.
	if bifrost.mcpManager != nil && req.SafeguardStage == 0 {
		return bifrost.mcpManager.CheckAndExecuteAgentForChatRequest(
			ctx,
			req,
			response,
			bifrost.makeChatCompletionRequest,
		)
	}

	return response, nil
}

// ChatCompletionStreamRequest sends a chat completion stream request to the specified provider.
func (bifrost *Bifrost) ChatCompletionStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "chat completion stream request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ChatCompletionStreamRequest,
			},
		}
	}
	if len(req.Input) == 0 && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "chats not provided for chat completion request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.ChatCompletionStreamRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ChatCompletionStreamRequest
	bifrostReq.ChatRequest = req

	return bifrost.handleStreamRequest(ctx, bifrostReq)
}

func (bifrost *Bifrost) makeResponsesRequest(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "responses request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesRequest,
			},
		}
	}
	// In large payload mode, Input is intentionally nil — body streams directly to upstream
	if req.Input == nil {
		isLargePayload, _ := ctx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool)
		if !isLargePayload {
			return nil, &schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Message: "responses not provided for responses request",
				},
				ExtraFields: schemas.BifrostErrorExtraFields{
					RequestType:            schemas.ResponsesRequest,
					Provider:               req.Provider,
					OriginalModelRequested: req.Model,
					ResolvedModelUsed:      req.Model,
				},
			}
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ResponsesRequest
	bifrostReq.ResponsesRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.ResponsesResponse, nil
}

// ResponsesRequest sends a responses request to the specified provider.
func (bifrost *Bifrost) ResponsesRequest(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	// If ctx is nil, allocate an isolated request context anchored to bifrost.ctx
	// cancellation so sequential nil-ctx requests do not share state while MCP agent
	// turns keep one request context.
	ctx, cancelCtx := bifrost.newRequestContext(ctx)
	if cancelCtx != nil {
		defer cancelCtx()
	}

	response, err := bifrost.makeResponsesRequest(ctx, req)
	if err != nil {
		return nil, err
	}

	// Check if we should enter agent mode.
	if bifrost.mcpManager != nil {
		return bifrost.mcpManager.CheckAndExecuteAgentForResponsesRequest(
			ctx,
			req,
			response,
			bifrost.makeResponsesRequest,
		)
	}

	return response, nil
}

// ResponsesStreamRequest sends a responses stream request to the specified provider.
func (bifrost *Bifrost) ResponsesStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "responses stream request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesStreamRequest,
			},
		}
	}
	// In large payload mode, Input is intentionally nil — body streams directly to upstream
	if req.Input == nil {
		isLargePayload, _ := ctx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool)
		if !isLargePayload {
			return nil, &schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Message: "responses not provided for responses stream request",
				},
				ExtraFields: schemas.BifrostErrorExtraFields{
					RequestType:            schemas.ResponsesStreamRequest,
					Provider:               req.Provider,
					OriginalModelRequested: req.Model,
					ResolvedModelUsed:      req.Model,
				},
			}
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ResponsesStreamRequest
	bifrostReq.ResponsesRequest = req

	return bifrost.handleStreamRequest(ctx, bifrostReq)
}

// CountTokensRequest sends a count tokens request to the specified provider.
func (bifrost *Bifrost) CountTokensRequest(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRequest) (*schemas.BifrostCountTokensResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "count tokens request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.CountTokensRequest,
			},
		}
	}
	if req.Input == nil && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "input not provided for count tokens request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.CountTokensRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.CountTokensRequest
	bifrostReq.CountTokensRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}

	return response.CountTokensResponse, nil
}

// CompactionRequest compacts a conversation context window via providers that implement
// the OpenAI-compatible /v1/responses/compact flow (OpenAI, Azure OpenAI, xAI).
// Providers without compaction support return an unsupported-operation error.
func (bifrost *Bifrost) CompactionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostCompactionRequest) (*schemas.BifrostCompactionResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "compaction request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.CompactionRequest,
			},
		}
	}

	if len(req.Input) == 0 && req.PreviousResponseID == nil && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "input not provided for compaction request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.CompactionRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.CompactionRequest
	bifrostReq.CompactionRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}

	return response.CompactionResponse, nil
}

// ResponsesRetrieveRequest retrieves a stored response by ID (OpenAI GET /v1/responses/{id}).
func (bifrost *Bifrost) ResponsesRetrieveRequest(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRetrieveRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "responses retrieve request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesRetrieveRequest,
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for responses retrieve request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesRetrieveRequest,
				Provider:    req.Provider,
			},
		}
	}
	if req.ResponseID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "response_id is required for responses retrieve request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesRetrieveRequest,
				Provider:    req.Provider,
			},
		}
	}
	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ResponsesRetrieveRequest
	bifrostReq.ResponsesRetrieveRequest = req
	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.ResponsesResponse, nil
}

// ResponsesRetrieveStreamRequest replays a stored response as an SSE stream
// (OpenAI GET /v1/responses/{id}?stream=true).
func (bifrost *Bifrost) ResponsesRetrieveStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRetrieveRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "responses retrieve stream request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesRetrieveStreamRequest,
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for responses retrieve stream request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesRetrieveStreamRequest,
				Provider:    req.Provider,
			},
		}
	}
	if req.ResponseID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "response_id is required for responses retrieve stream request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesRetrieveStreamRequest,
				Provider:    req.Provider,
			},
		}
	}
	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ResponsesRetrieveStreamRequest
	bifrostReq.ResponsesRetrieveRequest = req
	return bifrost.handleStreamRequest(ctx, bifrostReq)
}

// ResponsesDeleteRequest deletes a stored response (OpenAI DELETE /v1/responses/{id}).
func (bifrost *Bifrost) ResponsesDeleteRequest(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesDeleteRequest) (*schemas.BifrostResponsesDeleteResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "responses delete request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesDeleteRequest,
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for responses delete request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesDeleteRequest,
			},
		}
	}
	if req.ResponseID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "response_id is required for responses delete request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesDeleteRequest,
				Provider:    req.Provider,
			},
		}
	}
	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ResponsesDeleteRequest
	bifrostReq.ResponsesDeleteRequest = req
	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.ResponsesDeleteResponse, nil
}

// ResponsesCancelRequest cancels an in-flight stored response (OpenAI POST /v1/responses/{id}/cancel).
func (bifrost *Bifrost) ResponsesCancelRequest(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesCancelRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "responses cancel request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesCancelRequest,
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for responses cancel request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesCancelRequest,
			},
		}
	}
	if req.ResponseID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "response_id is required for responses cancel request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesCancelRequest,
				Provider:    req.Provider,
			},
		}
	}
	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ResponsesCancelRequest
	bifrostReq.ResponsesCancelRequest = req
	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.ResponsesResponse, nil
}

// ResponsesInputItemsRequest lists input items for a stored response (OpenAI GET /v1/responses/{id}/input_items).
func (bifrost *Bifrost) ResponsesInputItemsRequest(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesInputItemsRequest) (*schemas.BifrostResponsesInputItemsResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "responses input items request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesInputItemsRequest,
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for responses input items request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesInputItemsRequest,
			},
		}
	}
	if req.ResponseID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "response_id is required for responses input items request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ResponsesInputItemsRequest,
				Provider:    req.Provider,
			},
		}
	}
	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ResponsesInputItemsRequest
	bifrostReq.ResponsesInputItemsRequest = req
	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.ResponsesInputItemsResponse, nil
}

// EmbeddingRequest sends an embedding request to the specified provider.
func (bifrost *Bifrost) EmbeddingRequest(ctx *schemas.BifrostContext, req *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "embedding request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.EmbeddingRequest,
			},
		}
	}
	if len(req.Input) == 0 && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "embedding input not provided for embedding request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.EmbeddingRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}
	if len(req.Input) > 0 {
		if err := schemas.ValidateEmbeddingInput(req.Input); err != nil {
			return nil, &schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Message: err.Error(),
				},
				ExtraFields: schemas.BifrostErrorExtraFields{
					RequestType:            schemas.EmbeddingRequest,
					Provider:               req.Provider,
					OriginalModelRequested: req.Model,
					ResolvedModelUsed:      req.Model,
				},
			}
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.EmbeddingRequest
	bifrostReq.EmbeddingRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	// TODO: Release the response
	return response.EmbeddingResponse, nil
}

// RerankRequest sends a rerank request to the specified provider.
func (bifrost *Bifrost) RerankRequest(ctx *schemas.BifrostContext, req *schemas.BifrostRerankRequest) (*schemas.BifrostRerankResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "rerank request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.RerankRequest,
			},
		}
	}
	if strings.TrimSpace(req.Query) == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "query not provided for rerank request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.RerankRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}
	if len(req.Documents) == 0 {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "documents not provided for rerank request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.RerankRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}
	for i, doc := range req.Documents {
		// A document carries either prose or a structured body; only an empty pair is unrankable.
		if strings.TrimSpace(doc.Text) == "" && len(doc.Data) == 0 {
			return nil, &schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Message: fmt.Sprintf("document has no text or data at index %d", i),
				},
				ExtraFields: schemas.BifrostErrorExtraFields{
					RequestType:            schemas.RerankRequest,
					Provider:               req.Provider,
					OriginalModelRequested: req.Model,
					ResolvedModelUsed:      req.Model,
				},
			}
		}
	}
	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.RerankRequest
	bifrostReq.RerankRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.RerankResponse, nil
}

// DecisionRequest sends an decision request to the specified provider.
func (bifrost *Bifrost) DecisionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "decision request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.DecisionRequest,
			},
		}
	}
	invalidDecisionRequest := func(message string) *schemas.BifrostError {
		return &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: message,
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.DecisionRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}
	// An empty input is forwarded as a null state: the TypeSafe SDKs allow it
	// and the endpoint decides whether it is acceptable.
	if len(req.Questions) == 0 {
		return nil, invalidDecisionRequest("questions not provided for decision request")
	}
	if err := req.Input.Validate(); err != nil {
		return nil, invalidDecisionRequest(err.Error())
	}
	if _, err := schemas.DecisionQuestionNames(req.Questions); err != nil {
		return nil, invalidDecisionRequest(err.Error())
	}
	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.DecisionRequest
	bifrostReq.DecisionRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.DecisionResponse, nil
}

// OCRRequest sends an OCR request to the specified provider.
func (bifrost *Bifrost) OCRRequest(ctx *schemas.BifrostContext, req *schemas.BifrostOCRRequest) (*schemas.BifrostOCRResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "ocr request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.OCRRequest,
			},
		}
	}
	if strings.TrimSpace(string(req.Document.Type)) == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "document type not provided for ocr request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.OCRRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}
	if req.Document.Type == schemas.OCRDocumentTypeDocumentURL && (req.Document.DocumentURL == nil || strings.TrimSpace(*req.Document.DocumentURL) == "") {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "document_url not provided for document_url type ocr request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.OCRRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}
	if req.Document.Type == schemas.OCRDocumentTypeImageURL && (req.Document.ImageURL == nil || strings.TrimSpace(*req.Document.ImageURL) == "") {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "image_url not provided for image_url type ocr request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.OCRRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}
	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.OCRRequest
	bifrostReq.OCRRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.OCRResponse, nil
}

// SpeechRequest sends a speech request to the specified provider.
func (bifrost *Bifrost) SpeechRequest(ctx *schemas.BifrostContext, req *schemas.BifrostSpeechRequest) (*schemas.BifrostSpeechResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "speech request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.SpeechRequest,
			},
		}
	}
	if (req.Input == nil || req.Input.Input == "") && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "speech input not provided for speech request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.SpeechRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.SpeechRequest
	bifrostReq.SpeechRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	// TODO: Release the response
	return response.SpeechResponse, nil
}

// SpeechStreamRequest sends a speech stream request to the specified provider.
func (bifrost *Bifrost) SpeechStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostSpeechRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "speech stream request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.SpeechStreamRequest,
			},
		}
	}
	if (req.Input == nil || req.Input.Input == "") && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "speech input not provided for speech stream request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.SpeechStreamRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.SpeechStreamRequest
	bifrostReq.SpeechRequest = req

	return bifrost.handleStreamRequest(ctx, bifrostReq)
}

// TranscriptionRequest sends a transcription request to the specified provider.
func (bifrost *Bifrost) TranscriptionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostTranscriptionRequest) (*schemas.BifrostTranscriptionResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "transcription request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.TranscriptionRequest,
			},
		}
	}
	if (req.Input == nil || req.Input.File == nil) && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "transcription input not provided for transcription request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.TranscriptionRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.TranscriptionRequest
	bifrostReq.TranscriptionRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	// TODO: Release the response
	return response.TranscriptionResponse, nil
}

// TranscriptionStreamRequest sends a transcription stream request to the specified provider.
func (bifrost *Bifrost) TranscriptionStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostTranscriptionRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "transcription stream request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.TranscriptionStreamRequest,
			},
		}
	}
	if (req.Input == nil || req.Input.File == nil) && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "transcription input not provided for transcription stream request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.TranscriptionStreamRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.TranscriptionStreamRequest
	bifrostReq.TranscriptionRequest = req

	return bifrost.handleStreamRequest(ctx, bifrostReq)
}

// ImageGenerationRequest sends an image generation request to the specified provider.
func (bifrost *Bifrost) ImageGenerationRequest(ctx *schemas.BifrostContext,
	req *schemas.BifrostImageGenerationRequest,
) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "image generation request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ImageGenerationRequest,
			},
		}
	}
	if (req.Input == nil || req.Input.Prompt == "") && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "prompt not provided for image generation request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.ImageGenerationRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ImageGenerationRequest
	bifrostReq.ImageGenerationRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	if response == nil || response.ImageGenerationResponse == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "received nil response from provider",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.ImageGenerationRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	return response.ImageGenerationResponse, nil
}

// ImageGenerationStreamRequest sends an image generation stream request to the specified provider.
func (bifrost *Bifrost) ImageGenerationStreamRequest(ctx *schemas.BifrostContext,
	req *schemas.BifrostImageGenerationRequest,
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "image generation stream request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ImageGenerationStreamRequest,
			},
		}
	}
	if (req.Input == nil || req.Input.Prompt == "") && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "prompt not provided for image generation stream request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.ImageGenerationStreamRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ImageGenerationStreamRequest
	bifrostReq.ImageGenerationRequest = req

	return bifrost.handleStreamRequest(ctx, bifrostReq)
}

// ImageEditRequest sends an image edit request to the specified provider.
func (bifrost *Bifrost) ImageEditRequest(ctx *schemas.BifrostContext, req *schemas.BifrostImageEditRequest) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "image edit request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ImageEditRequest,
			},
		}
	}
	if (req.Input == nil || req.Input.Images == nil || len(req.Input.Images) == 0) && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "images not provided for image edit request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.ImageEditRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}
	// Prompt is not required for certain operation types that work without a text prompt
	var imageEditParamsType *string
	if req.Params != nil {
		imageEditParamsType = req.Params.Type
	}
	if !isPromptOptionalImageEditType(imageEditParamsType) &&
		(req.Input == nil || req.Input.Prompt == "") && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "prompt not provided for image edit request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.ImageEditRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ImageEditRequest
	bifrostReq.ImageEditRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}

	if response == nil || response.ImageGenerationResponse == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "received nil response from provider",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.ImageEditRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	return response.ImageGenerationResponse, nil
}

// ImageEditStreamRequest sends an image edit stream request to the specified provider.
func (bifrost *Bifrost) ImageEditStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostImageEditRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "image edit stream request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ImageEditStreamRequest,
			},
		}
	}
	if (req.Input == nil || req.Input.Images == nil || len(req.Input.Images) == 0) && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "images not provided for image edit stream request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.ImageEditStreamRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}
	// Prompt is not required for certain operation types that work without a text prompt
	var imageEditStreamParamsType *string
	if req.Params != nil {
		imageEditStreamParamsType = req.Params.Type
	}
	if !isPromptOptionalImageEditType(imageEditStreamParamsType) &&
		(req.Input == nil || req.Input.Prompt == "") && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "prompt not provided for image edit stream request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.ImageEditStreamRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ImageEditStreamRequest
	bifrostReq.ImageEditRequest = req

	return bifrost.handleStreamRequest(ctx, bifrostReq)
}

// ImageVariationRequest sends an image variation request to the specified provider.
func (bifrost *Bifrost) ImageVariationRequest(ctx *schemas.BifrostContext, req *schemas.BifrostImageVariationRequest) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "image variation request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.ImageVariationRequest,
			},
		}
	}
	if (req.Input == nil || req.Input.Image.Image == nil || len(req.Input.Image.Image) == 0) && !isLargePayloadPassthrough(ctx) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "image not provided for image variation request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.ImageVariationRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ImageVariationRequest
	bifrostReq.ImageVariationRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}

	if response == nil || response.ImageGenerationResponse == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "received nil response from provider",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.ImageVariationRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	return response.ImageGenerationResponse, nil
}

// VideoGenerationRequest sends a video generation request to the specified provider.
func (bifrost *Bifrost) VideoGenerationRequest(ctx *schemas.BifrostContext,
	req *schemas.BifrostVideoGenerationRequest,
) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "video generation request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoGenerationRequest,
			},
		}
	}
	// Operations driven by an input asset (video upscale, image-to-3D) carry no prompt; the
	// provider rejects a combination its model cannot serve.
	if req.Input == nil || (req.Input.Prompt == "" && req.Input.InputReference == nil && req.Input.VideoURI == nil) {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "prompt, input_reference or video_uri not provided for video generation request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.VideoGenerationRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.VideoGenerationRequest
	bifrostReq.VideoGenerationRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	if response == nil || response.VideoGenerationResponse == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "received nil response from provider",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.VideoGenerationRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	return response.VideoGenerationResponse, nil
}

// VideoEditRequest sends a video edit request to the specified provider.
func (bifrost *Bifrost) VideoEditRequest(ctx *schemas.BifrostContext,
	req *schemas.BifrostVideoEditRequest,
) (*schemas.BifrostVideoEditResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "video edit request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoEditRequest,
			},
		}
	}
	if req.Input == nil ||
		(len(req.Input.Video.Video) == 0 && req.Input.Video.URL == "" && req.Input.Video.ID == "") {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "source video not provided for video edit request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.VideoEditRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}
	// Operations driven purely by the source video (upscale, background removal) carry no prompt.
	var videoEditParamsType *string
	if req.Params != nil {
		videoEditParamsType = req.Params.Type
	}
	if !isPromptOptionalVideoEditType(videoEditParamsType) && req.Input.Prompt == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "prompt not provided for video edit request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.VideoEditRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.VideoEditRequest
	bifrostReq.VideoEditRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	if response == nil || response.VideoGenerationResponse == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "received nil response from provider",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            schemas.VideoEditRequest,
				Provider:               req.Provider,
				OriginalModelRequested: req.Model,
				ResolvedModelUsed:      req.Model,
			},
		}
	}

	return response.VideoGenerationResponse, nil
}

func (bifrost *Bifrost) VideoRetrieveRequest(ctx *schemas.BifrostContext, req *schemas.BifrostVideoRetrieveRequest) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "video retrieve request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoRetrieveRequest,
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for video retrieve request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoRetrieveRequest,
			},
		}
	}
	if req.ID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "video_id is required for video retrieve request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoRetrieveRequest,
				Provider:    req.Provider,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.VideoRetrieveRequest
	bifrostReq.VideoRetrieveRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	if response == nil || response.VideoGenerationResponse == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "received nil response from provider",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoRetrieveRequest,
				Provider:    req.Provider,
			},
		}
	}
	return response.VideoGenerationResponse, nil
}

// VideoDownloadRequest downloads video content from the provider.
func (bifrost *Bifrost) VideoDownloadRequest(ctx *schemas.BifrostContext, req *schemas.BifrostVideoDownloadRequest) (*schemas.BifrostVideoDownloadResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "video download request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoDownloadRequest,
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for video download request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoDownloadRequest,
			},
		}
	}
	if req.ID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "video_id is required for video download request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoDownloadRequest,
				Provider:    req.Provider,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.VideoDownloadRequest
	bifrostReq.VideoDownloadRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.VideoDownloadResponse, nil
}

func (bifrost *Bifrost) VideoRemixRequest(ctx *schemas.BifrostContext, req *schemas.BifrostVideoRemixRequest) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "video remix request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoRemixRequest,
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for video remix request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoRemixRequest,
			},
		}
	}
	if req.ID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "video_id is required for video remix request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoRemixRequest,
				Provider:    req.Provider,
			},
		}
	}
	if req.Input == nil || req.Input.Prompt == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "prompt is required for video remix request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoRemixRequest,
				Provider:    req.Provider,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.VideoRemixRequest
	bifrostReq.VideoRemixRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	if response == nil || response.VideoGenerationResponse == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "received nil response from provider",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoRemixRequest,
				Provider:    req.Provider,
			},
		}
	}
	return response.VideoGenerationResponse, nil
}

func (bifrost *Bifrost) VideoListRequest(ctx *schemas.BifrostContext, req *schemas.BifrostVideoListRequest) (*schemas.BifrostVideoListResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "video list request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoListRequest,
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for video list request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoListRequest,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.VideoListRequest
	bifrostReq.VideoListRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.VideoListResponse, nil
}

func (bifrost *Bifrost) VideoDeleteRequest(ctx *schemas.BifrostContext, req *schemas.BifrostVideoDeleteRequest) (*schemas.BifrostVideoDeleteResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "video delete request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoDeleteRequest,
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for video delete request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoDeleteRequest,
			},
		}
	}
	if req.ID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "video_id is required for video delete request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.VideoDeleteRequest,
				Provider:    req.Provider,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.VideoDeleteRequest
	bifrostReq.VideoDeleteRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.VideoDeleteResponse, nil
}

// BatchCreateRequest creates a new batch job for asynchronous processing.
func (bifrost *Bifrost) BatchCreateRequest(ctx *schemas.BifrostContext, req *schemas.BifrostBatchCreateRequest) (*schemas.BifrostBatchCreateResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "batch create request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for batch create request",
			},
		}
	}
	hasInputBlob := req.InputBlob != nil && strings.TrimSpace(*req.InputBlob) != ""
	if req.InputFileID == "" && len(req.Requests) == 0 && !hasInputBlob {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "either input_file_id, input_blob, or requests is required for batch create request",
			},
		}
	}
	// A batch's work is named once. No provider runs inline requests beside a file: OpenAI, Azure
	// and Bedrock submit the file and drop them, Gemini and Vertex refuse the mix. Refusing it here
	// covers every route that creates a batch, the HTTP handler, the SDK integration routes and the
	// Go SDK alike, and keeps governance's file batch rule from being judged on items that would
	// never run.
	if (req.InputFileID != "" || hasInputBlob) && len(req.Requests) > 0 {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			StatusCode:     schemas.Ptr(400),
			Error: &schemas.ErrorField{
				Message: "input_file_id or input_blob and requests are exclusive: name the batch's work as a file, a blob, or inline requests, not both",
			},
		}
	}

	provider := bifrost.getProviderByKey(req.Provider)
	if provider == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider not found for batch create request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.BatchCreateRequest
	bifrostReq.BatchCreateRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.BatchCreateResponse, nil
}

// BatchListRequest lists batch jobs for the specified provider.
func (bifrost *Bifrost) BatchListRequest(ctx *schemas.BifrostContext, req *schemas.BifrostBatchListRequest) (*schemas.BifrostBatchListResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "batch list request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for batch list request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.BatchListRequest
	bifrostReq.BatchListRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.BatchListResponse, nil
}

// BatchRetrieveRequest retrieves a specific batch job.
func (bifrost *Bifrost) BatchRetrieveRequest(ctx *schemas.BifrostContext, req *schemas.BifrostBatchRetrieveRequest) (*schemas.BifrostBatchRetrieveResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "batch retrieve request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for batch retrieve request",
			},
		}
	}
	if req.BatchID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "batch_id is required for batch retrieve request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.BatchRetrieveRequest
	bifrostReq.BatchRetrieveRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.BatchRetrieveResponse, nil
}

// BatchCancelRequest cancels a batch job.
func (bifrost *Bifrost) BatchCancelRequest(ctx *schemas.BifrostContext, req *schemas.BifrostBatchCancelRequest) (*schemas.BifrostBatchCancelResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "batch cancel request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for batch cancel request",
			},
		}
	}
	if req.BatchID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "batch_id is required for batch cancel request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.BatchCancelRequest
	bifrostReq.BatchCancelRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.BatchCancelResponse, nil
}

// BatchDeleteRequest deletes a batch job.
func (bifrost *Bifrost) BatchDeleteRequest(ctx *schemas.BifrostContext, req *schemas.BifrostBatchDeleteRequest) (*schemas.BifrostBatchDeleteResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "batch delete request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for batch delete request",
			},
		}
	}
	if req.BatchID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "batch_id is required for batch delete request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.BatchDeleteRequest
	bifrostReq.BatchDeleteRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.BatchDeleteResponse, nil
}

// BatchResultsRequest retrieves results from a completed batch job.
func (bifrost *Bifrost) BatchResultsRequest(ctx *schemas.BifrostContext, req *schemas.BifrostBatchResultsRequest) (*schemas.BifrostBatchResultsResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "batch results request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.BatchResultsRequest,
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for batch results request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.BatchResultsRequest,
			},
		}
	}
	if req.BatchID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "batch_id is required for batch results request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.BatchResultsRequest,
				Provider:    req.Provider,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.BatchResultsRequest
	bifrostReq.BatchResultsRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.BatchResultsResponse, nil
}

// FileUploadRequest uploads a file to the specified provider.
func (bifrost *Bifrost) FileUploadRequest(ctx *schemas.BifrostContext, req *schemas.BifrostFileUploadRequest) (*schemas.BifrostFileUploadResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "file upload request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.FileUploadRequest,
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for file upload request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.FileUploadRequest,
			},
		}
	}

	if len(req.File) == 0 && req.FileSource == nil && req.Provider != schemas.Vertex {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "file content is required for file upload request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.FileUploadRequest,
				Provider:    req.Provider,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.FileUploadRequest
	bifrostReq.FileUploadRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.FileUploadResponse, nil
}

// FileListRequest lists files from the specified provider.
func (bifrost *Bifrost) FileListRequest(ctx *schemas.BifrostContext, req *schemas.BifrostFileListRequest) (*schemas.BifrostFileListResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "file list request is nil",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.FileListRequest,
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for file list request",
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType: schemas.FileListRequest,
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.FileListRequest
	bifrostReq.FileListRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.FileListResponse, nil
}

// FileRetrieveRequest retrieves file metadata from the specified provider.
func (bifrost *Bifrost) FileRetrieveRequest(ctx *schemas.BifrostContext, req *schemas.BifrostFileRetrieveRequest) (*schemas.BifrostFileRetrieveResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "file retrieve request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for file retrieve request",
			},
		}
	}
	if req.FileID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "file_id is required for file retrieve request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.FileRetrieveRequest
	bifrostReq.FileRetrieveRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.FileRetrieveResponse, nil
}

// FileDeleteRequest deletes a file from the specified provider.
func (bifrost *Bifrost) FileDeleteRequest(ctx *schemas.BifrostContext, req *schemas.BifrostFileDeleteRequest) (*schemas.BifrostFileDeleteResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "file delete request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for file delete request",
			},
		}
	}
	if req.FileID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "file_id is required for file delete request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.FileDeleteRequest
	bifrostReq.FileDeleteRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.FileDeleteResponse, nil
}

// FileContentRequest downloads file content from the specified provider.
func (bifrost *Bifrost) FileContentRequest(ctx *schemas.BifrostContext, req *schemas.BifrostFileContentRequest) (*schemas.BifrostFileContentResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "file content request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for file content request",
			},
		}
	}
	if req.FileID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "file_id is required for file content request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.FileContentRequest
	bifrostReq.FileContentRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.FileContentResponse, nil
}

// CachedContentCreateRequest creates a new cached content (Gemini / Vertex AI named cache lifecycle).
func (bifrost *Bifrost) CachedContentCreateRequest(ctx *schemas.BifrostContext, req *schemas.BifrostCachedContentCreateRequest) (*schemas.BifrostCachedContentCreateResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: "cached content create request is nil"}}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: "provider is required for cached content create request"}}
	}
	if req.Model == "" {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: "model is required for cached content create request"}}
	}
	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.CachedContentCreateRequest
	bifrostReq.CachedContentCreateRequest = req
	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.CachedContentCreateResponse, nil
}

// CachedContentListRequest lists cached contents.
func (bifrost *Bifrost) CachedContentListRequest(ctx *schemas.BifrostContext, req *schemas.BifrostCachedContentListRequest) (*schemas.BifrostCachedContentListResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: "cached content list request is nil"}}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: "provider is required for cached content list request"}}
	}
	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.CachedContentListRequest
	bifrostReq.CachedContentListRequest = req
	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.CachedContentListResponse, nil
}

// CachedContentRetrieveRequest retrieves a single cached content by name.
func (bifrost *Bifrost) CachedContentRetrieveRequest(ctx *schemas.BifrostContext, req *schemas.BifrostCachedContentRetrieveRequest) (*schemas.BifrostCachedContentRetrieveResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: "cached content retrieve request is nil"}}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: "provider is required for cached content retrieve request"}}
	}
	if req.Name == "" {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: "name is required for cached content retrieve request"}}
	}
	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.CachedContentRetrieveRequest
	bifrostReq.CachedContentRetrieveRequest = req
	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.CachedContentRetrieveResponse, nil
}

// CachedContentUpdateRequest updates expiration on a cached content.
func (bifrost *Bifrost) CachedContentUpdateRequest(ctx *schemas.BifrostContext, req *schemas.BifrostCachedContentUpdateRequest) (*schemas.BifrostCachedContentUpdateResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: "cached content update request is nil"}}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: "provider is required for cached content update request"}}
	}
	if req.Name == "" {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: "name is required for cached content update request"}}
	}
	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.CachedContentUpdateRequest
	bifrostReq.CachedContentUpdateRequest = req
	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.CachedContentUpdateResponse, nil
}

// CachedContentDeleteRequest deletes a cached content by name.
func (bifrost *Bifrost) CachedContentDeleteRequest(ctx *schemas.BifrostContext, req *schemas.BifrostCachedContentDeleteRequest) (*schemas.BifrostCachedContentDeleteResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: "cached content delete request is nil"}}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: "provider is required for cached content delete request"}}
	}
	if req.Name == "" {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: "name is required for cached content delete request"}}
	}
	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.CachedContentDeleteRequest
	bifrostReq.CachedContentDeleteRequest = req
	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.CachedContentDeleteResponse, nil
}

func (bifrost *Bifrost) Passthrough(
	ctx *schemas.BifrostContext,
	provider schemas.ModelProvider,
	req *schemas.BifrostPassthroughRequest,
) (*schemas.BifrostPassthroughResponse, *schemas.BifrostError) {
	if req == nil {
		sc := fasthttp.StatusBadRequest
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			StatusCode:     &sc,
			Error:          &schemas.ErrorField{Message: "passthrough request is nil"},
		}
	}

	req.Provider = provider

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.PassthroughRequest
	bifrostReq.PassthroughRequest = req

	resp, bifrostErr := bifrost.handleRequest(ctx, bifrostReq)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if resp == nil || resp.PassthroughResponse == nil {
		sc := fasthttp.StatusBadGateway
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			StatusCode:     &sc,
			Error:          &schemas.ErrorField{Message: "provider returned nil passthrough response"},
		}
	}
	return resp.PassthroughResponse, nil
}

func (bifrost *Bifrost) PassthroughStream(
	ctx *schemas.BifrostContext,
	provider schemas.ModelProvider,
	req *schemas.BifrostPassthroughRequest,
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if req == nil {
		sc := fasthttp.StatusBadRequest
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			StatusCode:     &sc,
			Error:          &schemas.ErrorField{Message: "passthrough request is nil"},
		}
	}

	req.Provider = provider

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.PassthroughStreamRequest
	bifrostReq.PassthroughRequest = req

	return bifrost.handleStreamRequest(ctx, bifrostReq)
}

// ensureMCPRawStorageContext sets BifrostContextKeyShouldStoreRawInLogs for standalone MCP
// tool executions so PostMCPHook consumers (e.g. the logging plugin) see an explicit value.
// In-pipeline tool calls already carry the key from the LLM request path (see the effective
// raw-storage computation in requestWorker), so an existing value is never overwritten. There is
// no provider config on the standalone path, so the default is false and only the per-request
// override is honored, mirroring the per-request half of the LLM pipeline's logic.
//
// Callers must only pass request-scoped contexts (caller-supplied or allocated via
// newRequestContext), never the shared instance context (bifrost.ctx): SetValue mutates the
// receiver's value map, so writing on a shared context would stamp the flag onto state shared
// by unrelated calls. Nil-ctx standalone executions run on an isolated context from
// newRequestContext, so they safely record the same explicit default here.
func ensureMCPRawStorageContext(ctx *schemas.BifrostContext) {
	if ctx == nil {
		return
	}
	if _, ok := ctx.Value(schemas.BifrostContextKeyShouldStoreRawInLogs).(bool); ok {
		return
	}
	effectiveStore := false
	if allowStorageOverride, _ := ctx.Value(schemas.BifrostContextKeyAllowPerRequestStorageOverride).(bool); allowStorageOverride {
		if override, ok := ctx.Value(schemas.BifrostContextKeyStoreRawRequestResponse).(bool); ok {
			effectiveStore = override
		}
	}
	ctx.SetValue(schemas.BifrostContextKeyShouldStoreRawInLogs, effectiveStore)
}

// ensureMCPTracerContext installs the tracer on a request-scoped context for MCP tool
// executions that skip the chat/responses flow (chiefly the inbound MCP-server path). A
// trace must already exist (created by the HTTP TracingMiddleware) for StartSpan to emit a
// span. Existing value never overwritten; nil ctx/tracer no-op.
func ensureMCPTracerContext(ctx *schemas.BifrostContext, tracer schemas.Tracer) {
	if ctx == nil || tracer == nil {
		return
	}
	if _, ok := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer); ok {
		return
	}
	ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
}

// ExecuteChatMCPTool executes an MCP tool call and returns the result as a chat message.
// This is the main public API for manual MCP tool execution in Chat format. All the
// real work — request pooling, plugin gate (PreMCPHook / PostMCPHook), short-circuit
// handling, error enrichment — lives on MCPManager.ExecuteChatTool.
func (bifrost *Bifrost) ExecuteChatMCPTool(ctx *schemas.BifrostContext, toolCall *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError) {
	ctx, cancelCtx := bifrost.newRequestContext(ctx)
	if cancelCtx != nil {
		defer cancelCtx()
	}
	ensureMCPRawStorageContext(ctx)
	ensureMCPTracerContext(ctx, bifrost.getTracer())
	bifrost.setModelCatalogOnContext(ctx)
	if bifrost.mcpManager == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error:          &schemas.ErrorField{Message: "mcp is not configured in this bifrost instance"},
			ExtraFields:    schemas.BifrostErrorExtraFields{RequestType: schemas.ChatCompletionRequest},
		}
	}
	return bifrost.mcpManager.ExecuteChatTool(ctx, toolCall)
}

// ExecuteResponsesMCPTool executes an MCP tool call and returns the result as a responses
// message. Thin delegator — see ExecuteChatMCPTool for the rationale.
func (bifrost *Bifrost) ExecuteResponsesMCPTool(ctx *schemas.BifrostContext, toolCall *schemas.ResponsesToolMessage) (*schemas.ResponsesMessage, *schemas.BifrostError) {
	ctx, cancelCtx := bifrost.newRequestContext(ctx)
	if cancelCtx != nil {
		defer cancelCtx()
	}
	ensureMCPRawStorageContext(ctx)
	ensureMCPTracerContext(ctx, bifrost.getTracer())
	bifrost.setModelCatalogOnContext(ctx)
	if bifrost.mcpManager == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error:          &schemas.ErrorField{Message: "mcp is not configured in this bifrost instance"},
			ExtraFields:    schemas.BifrostErrorExtraFields{RequestType: schemas.ResponsesRequest},
		}
	}
	return bifrost.mcpManager.ExecuteResponsesTool(ctx, toolCall)
}

// ContainerCreateRequest creates a new container.
func (bifrost *Bifrost) ContainerCreateRequest(ctx *schemas.BifrostContext, req *schemas.BifrostContainerCreateRequest) (*schemas.BifrostContainerCreateResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container create request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for container create request",
			},
		}
	}
	if req.Name == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "name is required for container create request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ContainerCreateRequest
	bifrostReq.ContainerCreateRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.ContainerCreateResponse, nil
}

// ContainerListRequest lists containers.
func (bifrost *Bifrost) ContainerListRequest(ctx *schemas.BifrostContext, req *schemas.BifrostContainerListRequest) (*schemas.BifrostContainerListResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container list request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for container list request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ContainerListRequest
	bifrostReq.ContainerListRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.ContainerListResponse, nil
}

// ContainerRetrieveRequest retrieves a specific container.
func (bifrost *Bifrost) ContainerRetrieveRequest(ctx *schemas.BifrostContext, req *schemas.BifrostContainerRetrieveRequest) (*schemas.BifrostContainerRetrieveResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container retrieve request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for container retrieve request",
			},
		}
	}
	if req.ContainerID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container_id is required for container retrieve request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ContainerRetrieveRequest
	bifrostReq.ContainerRetrieveRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.ContainerRetrieveResponse, nil
}

// ContainerDeleteRequest deletes a container.
func (bifrost *Bifrost) ContainerDeleteRequest(ctx *schemas.BifrostContext, req *schemas.BifrostContainerDeleteRequest) (*schemas.BifrostContainerDeleteResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container delete request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for container delete request",
			},
		}
	}
	if req.ContainerID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container_id is required for container delete request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ContainerDeleteRequest
	bifrostReq.ContainerDeleteRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.ContainerDeleteResponse, nil
}

// ContainerFileCreateRequest creates a file in a container.
func (bifrost *Bifrost) ContainerFileCreateRequest(ctx *schemas.BifrostContext, req *schemas.BifrostContainerFileCreateRequest) (*schemas.BifrostContainerFileCreateResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container file create request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for container file create request",
			},
		}
	}
	if req.ContainerID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container_id is required for container file create request",
			},
		}
	}
	if len(req.File) == 0 && (req.FileID == nil || strings.TrimSpace(*req.FileID) == "") && (req.Path == nil || strings.TrimSpace(*req.Path) == "") {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "one of file, file_id, or path is required for container file create request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ContainerFileCreateRequest
	bifrostReq.ContainerFileCreateRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.ContainerFileCreateResponse, nil
}

// ContainerFileListRequest lists files in a container.
func (bifrost *Bifrost) ContainerFileListRequest(ctx *schemas.BifrostContext, req *schemas.BifrostContainerFileListRequest) (*schemas.BifrostContainerFileListResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container file list request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for container file list request",
			},
		}
	}
	if req.ContainerID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container_id is required for container file list request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ContainerFileListRequest
	bifrostReq.ContainerFileListRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.ContainerFileListResponse, nil
}

// ContainerFileRetrieveRequest retrieves a file from a container.
func (bifrost *Bifrost) ContainerFileRetrieveRequest(ctx *schemas.BifrostContext, req *schemas.BifrostContainerFileRetrieveRequest) (*schemas.BifrostContainerFileRetrieveResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container file retrieve request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for container file retrieve request",
			},
		}
	}
	if req.ContainerID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container_id is required for container file retrieve request",
			},
		}
	}
	if req.FileID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "file_id is required for container file retrieve request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ContainerFileRetrieveRequest
	bifrostReq.ContainerFileRetrieveRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.ContainerFileRetrieveResponse, nil
}

// LiveSessionContentRequest downloads a stored GPT Live session's recording from the specified provider.
func (bifrost *Bifrost) LiveSessionContentRequest(ctx *schemas.BifrostContext, req *schemas.BifrostLiveContentRequest) (*schemas.LiveContentResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "live content request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for live content request",
			},
		}
	}
	if req.SessionID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "session_id is required for live content request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.LiveContentRequest
	bifrostReq.LiveContentRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.LiveContentResponse, nil
}

// ContainerFileContentRequest retrieves the content of a file from a container.
func (bifrost *Bifrost) ContainerFileContentRequest(ctx *schemas.BifrostContext, req *schemas.BifrostContainerFileContentRequest) (*schemas.BifrostContainerFileContentResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container file content request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for container file content request",
			},
		}
	}
	if req.ContainerID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container_id is required for container file content request",
			},
		}
	}
	if req.FileID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "file_id is required for container file content request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ContainerFileContentRequest
	bifrostReq.ContainerFileContentRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.ContainerFileContentResponse, nil
}

// ContainerFileDeleteRequest deletes a file from a container.
func (bifrost *Bifrost) ContainerFileDeleteRequest(ctx *schemas.BifrostContext, req *schemas.BifrostContainerFileDeleteRequest) (*schemas.BifrostContainerFileDeleteResponse, *schemas.BifrostError) {
	if req == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container file delete request is nil",
			},
		}
	}
	if req.Provider == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "provider is required for container file delete request",
			},
		}
	}
	if req.ContainerID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "container_id is required for container file delete request",
			},
		}
	}
	if req.FileID == "" {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "file_id is required for container file delete request",
			},
		}
	}

	bifrostReq := bifrost.getBifrostRequest()
	bifrostReq.RequestType = schemas.ContainerFileDeleteRequest
	bifrostReq.ContainerFileDeleteRequest = req

	response, err := bifrost.handleRequest(ctx, bifrostReq)
	if err != nil {
		return nil, err
	}
	return response.ContainerFileDeleteResponse, nil
}

// RemovePlugin removes a plugin from the server.
func (bifrost *Bifrost) RemovePlugin(name string, pluginTypes []schemas.PluginType) error {
	for _, pluginType := range pluginTypes {
		switch pluginType {
		case schemas.PluginTypeLLM:
			err := bifrost.removeLLMPlugin(name)
			if err != nil {
				return err
			}
		case schemas.PluginTypeMCP:
			err := bifrost.removeMCPPlugin(name)
			if err != nil {
				return err
			}
		case schemas.PluginTypeA2A:
			err := bifrost.removeA2APlugin(name)
			if err != nil {
				return err
			}
		case schemas.PluginTypeRelay:
			err := bifrost.removeRelayPlugin(name)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// removeLLMPlugin removes an LLM plugin from the server.
func (bifrost *Bifrost) removeLLMPlugin(name string) error {
	for {
		oldPlugins := bifrost.llmPlugins.Load()
		if oldPlugins == nil {
			return nil
		}
		var pluginToCleanup schemas.LLMPlugin
		found := false
		// Create new slice without the plugin to remove
		newPlugins := make([]schemas.LLMPlugin, 0, len(*oldPlugins))
		for _, p := range *oldPlugins {
			if p.GetName() == name {
				pluginToCleanup = p
				bifrost.logger.Debug("removing LLM plugin %s", name)
				found = true
			} else {
				newPlugins = append(newPlugins, p)
			}
		}
		if !found {
			return nil
		}
		// Atomic compare-and-swap
		if bifrost.llmPlugins.CompareAndSwap(oldPlugins, &newPlugins) {
			// Cleanup the old plugin
			err := pluginToCleanup.Cleanup()
			if err != nil {
				bifrost.logger.Warn("failed to cleanup old LLM plugin %s: %v", pluginToCleanup.GetName(), err)
			}
			return nil
		}
		// Retrying as swapping did not work
	}
}

// removeMCPPlugin removes an MCP plugin from the server.
func (bifrost *Bifrost) removeMCPPlugin(name string) error {
	for {
		oldPlugins := bifrost.mcpPlugins.Load()
		if oldPlugins == nil {
			return nil
		}
		var pluginToCleanup schemas.MCPPlugin
		found := false
		// Create new slice without the plugin to remove
		newPlugins := make([]schemas.MCPPlugin, 0, len(*oldPlugins))
		for _, p := range *oldPlugins {
			if p.GetName() == name {
				pluginToCleanup = p
				bifrost.logger.Debug("removing MCP plugin %s", name)
				found = true
			} else {
				newPlugins = append(newPlugins, p)
			}
		}
		if !found {
			return nil
		}
		// Atomic compare-and-swap
		if bifrost.mcpPlugins.CompareAndSwap(oldPlugins, &newPlugins) {
			// Cleanup the old plugin
			err := pluginToCleanup.Cleanup()
			if err != nil {
				bifrost.logger.Warn("failed to cleanup old MCP plugin %s: %v", pluginToCleanup.GetName(), err)
			}
			return nil
		}
		// Retrying as swapping did not work
	}
}

// removeA2APlugin removes an A2A plugin from the server.
func (bifrost *Bifrost) removeA2APlugin(name string) error {
	for {
		oldPlugins := bifrost.a2aPlugins.Load()
		if oldPlugins == nil {
			return nil
		}
		var pluginToCleanup schemas.A2APlugin
		found := false
		// Create new slice without the plugin to remove
		newPlugins := make([]schemas.A2APlugin, 0, len(*oldPlugins))
		for _, p := range *oldPlugins {
			if p.GetName() == name {
				pluginToCleanup = p
				bifrost.logger.Debug("removing A2A plugin %s", name)
				found = true
			} else {
				newPlugins = append(newPlugins, p)
			}
		}
		if !found {
			return nil
		}
		// Atomic compare-and-swap
		if bifrost.a2aPlugins.CompareAndSwap(oldPlugins, &newPlugins) {
			// Cleanup the old plugin
			err := pluginToCleanup.Cleanup()
			if err != nil {
				bifrost.logger.Warn("failed to cleanup old A2A plugin %s: %v", pluginToCleanup.GetName(), err)
			}
			return nil
		}
		// Retrying as swapping did not work
	}
}

// removeRelayPlugin removes a Relays plugin from the server.
func (bifrost *Bifrost) removeRelayPlugin(name string) error {
	for {
		oldPlugins := bifrost.relayPlugins.Load()
		if oldPlugins == nil {
			return nil
		}
		var pluginToCleanup schemas.RelayPlugin
		found := false
		// Create new slice without the plugin to remove
		newPlugins := make([]schemas.RelayPlugin, 0, len(*oldPlugins))
		for _, p := range *oldPlugins {
			if p.GetName() == name {
				pluginToCleanup = p
				bifrost.logger.Debug("removing Relays plugin %s", name)
				found = true
			} else {
				newPlugins = append(newPlugins, p)
			}
		}
		if !found {
			return nil
		}
		// Atomic compare-and-swap
		if bifrost.relayPlugins.CompareAndSwap(oldPlugins, &newPlugins) {
			// Cleanup the old plugin
			err := pluginToCleanup.Cleanup()
			if err != nil {
				bifrost.logger.Warn("failed to cleanup old Relays plugin %s: %v", pluginToCleanup.GetName(), err)
			}
			return nil
		}
		// Retrying as swapping did not work
	}
}

// ReloadPlugin reloads a plugin with new instance
// During the reload - it's stop the world phase where we take a global lock on the plugin mutex
func (bifrost *Bifrost) ReloadPlugin(plugin schemas.BasePlugin, pluginTypes []schemas.PluginType) error {
	for _, pluginType := range pluginTypes {
		switch pluginType {
		case schemas.PluginTypeLLM:
			llmPlugin, ok := plugin.(schemas.LLMPlugin)
			if !ok {
				return fmt.Errorf("plugin %s is not an LLMPlugin", plugin.GetName())
			}
			err := bifrost.reloadLLMPlugin(llmPlugin)
			if err != nil {
				return err
			}
		case schemas.PluginTypeMCP:
			mcpPlugin, ok := plugin.(schemas.MCPPlugin)
			if !ok {
				return fmt.Errorf("plugin %s is not an MCPPlugin", plugin.GetName())
			}
			err := bifrost.reloadMCPPlugin(mcpPlugin)
			if err != nil {
				return err
			}
		case schemas.PluginTypeA2A:
			a2aPlugin, ok := plugin.(schemas.A2APlugin)
			if !ok {
				return fmt.Errorf("plugin %s is not an A2APlugin", plugin.GetName())
			}
			err := bifrost.reloadA2APlugin(a2aPlugin)
			if err != nil {
				return err
			}
		case schemas.PluginTypeRelay:
			relaysPlugin, ok := plugin.(schemas.RelayPlugin)
			if !ok {
				return fmt.Errorf("plugin %s is not a RelayPlugin", plugin.GetName())
			}
			err := bifrost.reloadRelayPlugin(relaysPlugin)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// reloadLLMPlugin reloads an LLM plugin with new instance
func (bifrost *Bifrost) reloadLLMPlugin(plugin schemas.LLMPlugin) error {
	for {
		var pluginToCleanup schemas.LLMPlugin
		found := false
		oldPlugins := bifrost.llmPlugins.Load()

		// Create new slice with replaced plugin or initialize empty slice
		var newPlugins []schemas.LLMPlugin
		if oldPlugins == nil {
			// Initialize new empty slice for the first plugin
			newPlugins = make([]schemas.LLMPlugin, 0)
		} else {
			newPlugins = make([]schemas.LLMPlugin, len(*oldPlugins))
			copy(newPlugins, *oldPlugins)
		}

		for i, p := range newPlugins {
			if p.GetName() == plugin.GetName() {
				// Cleaning up old plugin before replacing it
				pluginToCleanup = p
				bifrost.logger.Debug("replacing LLM plugin %s with new instance", plugin.GetName())
				newPlugins[i] = plugin
				found = true
				break
			}
		}
		if !found {
			// This means that user is adding a new plugin
			bifrost.logger.Debug("adding new LLM plugin %s", plugin.GetName())
			newPlugins = append(newPlugins, plugin)
		}
		// Atomic compare-and-swap
		if bifrost.llmPlugins.CompareAndSwap(oldPlugins, &newPlugins) {
			// Cleanup the old plugin
			if found && pluginToCleanup != nil {
				err := pluginToCleanup.Cleanup()
				if err != nil {
					bifrost.logger.Warn("failed to cleanup old LLM plugin %s: %v", pluginToCleanup.GetName(), err)
				}
			}
			return nil
		}
		// Retrying as swapping did not work
	}
}

// reloadMCPPlugin reloads an MCP plugin with new instance
func (bifrost *Bifrost) reloadMCPPlugin(plugin schemas.MCPPlugin) error {
	for {
		var pluginToCleanup schemas.MCPPlugin
		found := false
		oldPlugins := bifrost.mcpPlugins.Load()
		if oldPlugins == nil {
			return nil
		}
		// Create new slice with replaced plugin
		newPlugins := make([]schemas.MCPPlugin, len(*oldPlugins))
		copy(newPlugins, *oldPlugins)
		for i, p := range newPlugins {
			if p.GetName() == plugin.GetName() {
				// Cleaning up old plugin before replacing it
				pluginToCleanup = p
				bifrost.logger.Debug("replacing MCP plugin %s with new instance", plugin.GetName())
				newPlugins[i] = plugin
				found = true
				break
			}
		}
		if !found {
			// This means that user is adding a new plugin
			bifrost.logger.Debug("adding new MCP plugin %s", plugin.GetName())
			newPlugins = append(newPlugins, plugin)
		}
		// Atomic compare-and-swap
		if bifrost.mcpPlugins.CompareAndSwap(oldPlugins, &newPlugins) {
			// Cleanup the old plugin
			if found && pluginToCleanup != nil {
				err := pluginToCleanup.Cleanup()
				if err != nil {
					bifrost.logger.Warn("failed to cleanup old MCP plugin %s: %v", pluginToCleanup.GetName(), err)
				}
			}
			return nil
		}
		// Retrying as swapping did not work
	}
}

// reloadA2APlugin reloads an A2A plugin with new instance
func (bifrost *Bifrost) reloadA2APlugin(plugin schemas.A2APlugin) error {
	for {
		var pluginToCleanup schemas.A2APlugin
		found := false
		oldPlugins := bifrost.a2aPlugins.Load()
		if oldPlugins == nil {
			return nil
		}
		// Create new slice with replaced plugin
		newPlugins := make([]schemas.A2APlugin, len(*oldPlugins))
		copy(newPlugins, *oldPlugins)
		for i, p := range newPlugins {
			if p.GetName() == plugin.GetName() {
				// Cleaning up old plugin before replacing it
				pluginToCleanup = p
				bifrost.logger.Debug("replacing A2A plugin %s with new instance", plugin.GetName())
				newPlugins[i] = plugin
				found = true
				break
			}
		}
		if !found {
			// This means that user is adding a new plugin
			bifrost.logger.Debug("adding new A2A plugin %s", plugin.GetName())
			newPlugins = append(newPlugins, plugin)
		}
		// Atomic compare-and-swap
		if bifrost.a2aPlugins.CompareAndSwap(oldPlugins, &newPlugins) {
			// Cleanup the old plugin
			if found && pluginToCleanup != nil {
				err := pluginToCleanup.Cleanup()
				if err != nil {
					bifrost.logger.Warn("failed to cleanup old A2A plugin %s: %v", pluginToCleanup.GetName(), err)
				}
			}
			return nil
		}
		// Retrying as swapping did not work
	}
}

// reloadRelayPlugin reloads a Relays plugin with new instance
func (bifrost *Bifrost) reloadRelayPlugin(plugin schemas.RelayPlugin) error {
	for {
		var pluginToCleanup schemas.RelayPlugin
		found := false
		oldPlugins := bifrost.relayPlugins.Load()
		if oldPlugins == nil {
			return nil
		}
		// Create new slice with replaced plugin
		newPlugins := make([]schemas.RelayPlugin, len(*oldPlugins))
		copy(newPlugins, *oldPlugins)
		for i, p := range newPlugins {
			if p.GetName() == plugin.GetName() {
				// Cleaning up old plugin before replacing it
				pluginToCleanup = p
				bifrost.logger.Debug("replacing Relays plugin %s with new instance", plugin.GetName())
				newPlugins[i] = plugin
				found = true
				break
			}
		}
		if !found {
			// This means that user is adding a new plugin
			bifrost.logger.Debug("adding new Relays plugin %s", plugin.GetName())
			newPlugins = append(newPlugins, plugin)
		}
		// Atomic compare-and-swap
		if bifrost.relayPlugins.CompareAndSwap(oldPlugins, &newPlugins) {
			// Cleanup the old plugin
			if found && pluginToCleanup != nil {
				err := pluginToCleanup.Cleanup()
				if err != nil {
					bifrost.logger.Warn("failed to cleanup old Relays plugin %s: %v", pluginToCleanup.GetName(), err)
				}
			}
			return nil
		}
		// Retrying as swapping did not work
	}
}

// ReorderPlugins reorders all plugin slices (LLM, MCP, A2A) to match the given
// base plugin name ordering. This should be called after SortAndRebuildPlugins
// on the config layer to sync the core's execution order.
// Plugins not in the ordering are appended at the end (defensive).
func (bifrost *Bifrost) ReorderPlugins(orderedNames []string) {
	pos := make(map[string]int, len(orderedNames))
	for i, name := range orderedNames {
		pos[name] = i
	}
	reorderAtomicSlice(&bifrost.llmPlugins, pos)
	reorderAtomicSlice(&bifrost.mcpPlugins, pos)
	reorderAtomicSlice(&bifrost.a2aPlugins, pos)
	reorderAtomicSlice(&bifrost.relayPlugins, pos)
}

// pluginWithName is satisfied by LLMPlugin, MCPPlugin, and A2APlugin.
type pluginWithName interface {
	GetName() string
}

// reorderAtomicSlice atomically reorders the plugin slice stored behind ptr
// so that plugins appear in the order given by pos (name → position).
// Uses CAS retry for lock-free safety.
func reorderAtomicSlice[T pluginWithName](ptr *atomic.Pointer[[]T], pos map[string]int) {
	for {
		old := ptr.Load()
		if old == nil || len(*old) == 0 {
			return
		}
		reordered := make([]T, len(*old))
		copy(reordered, *old)
		sort.SliceStable(reordered, func(i, j int) bool {
			iPos, iOk := pos[reordered[i].GetName()]
			jPos, jOk := pos[reordered[j].GetName()]
			if !iOk && !jOk {
				return false
			}
			if !iOk {
				return false
			}
			if !jOk {
				return true
			}
			return iPos < jPos
		})
		if ptr.CompareAndSwap(old, &reordered) {
			return
		}
	}
}

// GetConfiguredProviders returns the configured providers.
//
// Returns:
//   - []schemas.ModelProvider: List of configured providers
//   - error: Any error that occurred during the retrieval process
//
// Example:
//
//	providers, err := bifrost.GetConfiguredProviders()
//	if err != nil {
//		return nil, err
//	}
//	fmt.Println(providers)
func (bifrost *Bifrost) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	providers := bifrost.providers.Load()
	if providers == nil {
		return nil, fmt.Errorf("no providers configured")
	}
	modelProviders := make([]schemas.ModelProvider, len(*providers))
	for i, provider := range *providers {
		modelProviders[i] = provider.GetProviderKey()
	}
	return modelProviders, nil
}

// RemoveProvider stops the provider with this key, whatever the Account serves for it: it gracefully
// stops all workers for the provider, closes the request queue, and removes the provider from the
// providers slice. A provider the client holds no instance for is nothing to stop, and nil is
// returned; a retry after a removal that stopped the queue but could not update the slice finishes
// that removal. ReloadProvider stops a provider the Account no longer lists the same way.
//
// Parameters:
//   - providerKey: The provider to remove
//
// Returns:
//   - error: Any error that occurred during the removal process
func (bifrost *Bifrost) RemoveProvider(providerKey schemas.ModelProvider) error {
	providerMutex := bifrost.getProviderMutex(providerKey)
	providerMutex.Lock()
	defer providerMutex.Unlock()
	return bifrost.removeProviderLocked(providerKey)
}

// removeProviderLocked is RemoveProvider's body, for a caller that holds the provider's mutex.
func (bifrost *Bifrost) removeProviderLocked(providerKey schemas.ModelProvider) error {
	// Step 1: Load the ProviderQueue. A provider without one is not running; one an earlier removal
	// left in the providers slice, when that step failed, is taken out of it now.
	pqValue, exists := bifrost.requestQueues.Load(providerKey)
	if !exists {
		if !bifrost.providerInSlice(providerKey) {
			return nil
		}
		if err := bifrost.removeProviderFromSlice(providerKey); err != nil {
			return err
		}
		schemas.UnregisterKnownProvider(providerKey)
		return nil
	}
	bifrost.logger.Info("Removing provider %s", providerKey)
	pq := pqValue.(*ProviderQueue)

	// Step 2: Signal closing. Blocks new producers (isClosing() returns true) and
	// causes idle workers to drain remaining buffered requests with errors then exit.
	pq.signalClosing()
	bifrost.logger.Debug("signaled closing for provider %s", providerKey)

	// Step 3: Wait for all workers to finish in-flight requests and exit.
	waitGroup, exists := bifrost.waitGroups.Load(providerKey)
	if exists {
		waitGroup.(*sync.WaitGroup).Wait()
		bifrost.logger.Debug("all workers for provider %s have stopped", providerKey)
	}

	// Step 3b: Final drain sweep — see drainQueueWithErrors for full explanation.
	bifrost.drainQueueWithErrors(pq)

	// Step 3c: Wait for retired worker generations from earlier provider updates.
	// They are no longer tracked in bifrost.waitGroups after a new generation is
	// published, but removing the provider must still wait for their in-flight work.
	if retiredWaitValue, exists := bifrost.retiredWorkerWaits.Load(providerKey); exists {
		retiredWaitValue.(*sync.WaitGroup).Wait()
		bifrost.retiredWorkerWaits.Delete(providerKey)
		bifrost.logger.Debug("all retired workers for provider %s have stopped", providerKey)
	}

	// Step 4: Remove the provider from the request queues.
	bifrost.requestQueues.Delete(providerKey)

	// Step 5: Remove the provider from the wait groups.
	bifrost.waitGroups.Delete(providerKey)

	// Step 6: Remove the provider from the providers slice.
	if err := bifrost.removeProviderFromSlice(providerKey); err != nil {
		bifrost.logger.Error(
			"provider %s was removed from queues but could not be removed from the providers slice — "+
				"bifrost.providers is now inconsistent. "+
				"To recover: retry RemoveProvider(%s), or restart Bifrost if that fails.",
			providerKey, providerKey,
		)
		return err
	}

	bifrost.logger.Info("successfully removed provider %s", providerKey)
	schemas.UnregisterKnownProvider(providerKey)
	return nil
}

// ReloadProvider makes the provider with this key follow the configuration the Account serves for
// it, once that configuration changed there. A provider the Account lists is built when the client
// holds no instance for it, and otherwise rebuilt: the provider instance is recreated with the new
// settings, a new queue and new workers start, and the old workers are stopped. A provider the
// Account no longer lists (GetConfiguredProviders) is stopped with RemoveProvider, and one neither
// listed nor held is left alone. When the new instance cannot be built, the previous one keeps
// serving and the error is returned.
//
// Parameters:
//   - providerKey: The provider to reload
//
// Returns:
//   - error: Any error that occurred during the reload
//
// Note: This operation will temporarily pause request processing for the specified provider
// while the transition occurs. In-flight requests will complete before workers are stopped.
// Buffered requests in the old queue will be transferred to the new queue to prevent loss.
//
// Concurrency safety — update handoff:
// ReloadProvider holds a per-provider write lock only while reading the Account
// and publishing the new provider instance, queue, and workers. Reading the
// Account under that lock makes the reload that reads last decide last, so a
// stop never retires an instance a later reload built. It starts the new
// workers before the old queue is signalled closed, then releases the lock
// before old workers are waited on. This avoids high-load updates blocking new
// requests behind the provider read lock while slow in-flight old-worker
// requests finish.
func (bifrost *Bifrost) ReloadProvider(providerKey schemas.ModelProvider) error {
	bifrost.providerLifecycleMu.RLock()
	defer bifrost.providerLifecycleMu.RUnlock()
	providerMutex := bifrost.getProviderMutex(providerKey)
	providerMutex.Lock()
	defer providerMutex.Unlock()
	configured, err := bifrost.account.GetConfiguredProviders()
	if err != nil {
		return fmt.Errorf("failed to list the configured providers: %w", err)
	}
	if !slices.Contains(configured, providerKey) {
		return bifrost.removeProviderLocked(providerKey)
	}
	if bifrost.ctx.Err() != nil {
		return fmt.Errorf("bifrost is shutting down")
	}

	bifrost.logger.Info(fmt.Sprintf("Updating provider configuration for provider %s", providerKey))
	// Get the updated configuration from the account
	providerConfig, err := bifrost.account.GetConfigForProvider(providerKey)
	if err != nil {
		return fmt.Errorf("failed to get updated config for provider %s: %v", providerKey, err)
	}
	if providerConfig == nil {
		return fmt.Errorf("config is nil for provider %s", providerKey)
	}
	// The provider stays locked while the new runtime state is published. The slow
	// cleanup of old workers happens after unlock so new requests can route to newPq.

	// Check if provider currently exists
	oldPqValue, exists := bifrost.requestQueues.Load(providerKey)
	if !exists {
		bifrost.logger.Debug("provider %s not currently active, initializing with new configuration", providerKey)
		// If provider doesn't exist, just prepare it with new configuration
		return bifrost.prepareProvider(providerKey, providerConfig)
	}

	oldPq := oldPqValue.(*ProviderQueue)
	var oldWaitGroup *sync.WaitGroup
	if waitGroupValue, exists := bifrost.waitGroups.Load(providerKey); exists {
		oldWaitGroup = waitGroupValue.(*sync.WaitGroup)
	}

	bifrost.logger.Debug("gracefully replacing existing workers for provider %s", providerKey)

	// Step 1: Create provider instance before touching live routing state. If
	// provider construction fails, the old provider/queue continues serving.
	provider, err := bifrost.createBaseProvider(providerKey, providerConfig)
	if err != nil {
		return fmt.Errorf("provider update for %s failed during initialization; old provider is still active: %v", providerKey, err)
	}

	// Step 2: Create new ProviderQueue and wait group with updated settings.
	newPq := &ProviderQueue{
		queue:      make(chan *ChannelMessage, providerConfig.ConcurrencyAndBufferSize.BufferSize),
		done:       make(chan struct{}),
		signalOnce: sync.Once{},
	}
	newWaitGroup := &sync.WaitGroup{}

	// Step 3: Atomically replace the provider in the providers slice before new
	// workers start so all fresh worker executions use the updated provider.
	bifrost.logger.Debug("atomically replacing provider instance in providers slice for %s", providerKey)

	replacementAttempts := 0
	maxReplacementAttempts := 100 // Prevent infinite loops in high-contention scenarios

	for {
		replacementAttempts++
		if replacementAttempts > maxReplacementAttempts {
			return fmt.Errorf("failed to replace provider %s in providers slice after %d attempts; old provider is still active", providerKey, maxReplacementAttempts)
		}

		oldPtr := bifrost.providers.Load()
		var oldSlice []schemas.Provider
		if oldPtr != nil {
			oldSlice = *oldPtr
		}

		newSlice := make([]schemas.Provider, 0, len(oldSlice))
		oldProviderFound := false

		for _, existingProvider := range oldSlice {
			if existingProvider.GetProviderKey() != providerKey {
				newSlice = append(newSlice, existingProvider)
			} else {
				oldProviderFound = true
			}
		}

		newSlice = append(newSlice, provider)

		if bifrost.providers.CompareAndSwap(oldPtr, &newSlice) {
			if oldProviderFound {
				bifrost.logger.Debug("successfully replaced existing provider instance for %s in providers slice", providerKey)
			} else {
				bifrost.logger.Debug("successfully added new provider instance for %s to providers slice", providerKey)
			}
			break
		}
		// Retrying as swapping did not work (likely due to concurrent modification)
	}

	// Step 4: Publish the new queue/wait group and start new workers before old
	// workers are stopped. This avoids the update-induced no-worker window while
	// still preventing new producers from seeing partial state until unlock.
	bifrost.requestQueues.Store(providerKey, newPq)
	bifrost.waitGroups.Store(providerKey, newWaitGroup)
	bifrost.logger.Debug("stored new queue for provider %s, new producers will use it", providerKey)

	bifrost.logger.Debug("starting %d new workers for provider %s with buffer size %d",
		providerConfig.ConcurrencyAndBufferSize.Concurrency,
		providerKey,
		providerConfig.ConcurrencyAndBufferSize.BufferSize)
	for range providerConfig.ConcurrencyAndBufferSize.Concurrency {
		newWaitGroup.Add(1)
		go bifrost.requestWorker(provider, providerConfig, newPq, newWaitGroup)
	}

	// Step 5: Transfer buffered requests from the old queue to the new queue BEFORE
	// signalling workers to stop. Old workers are still running and may consume some
	// items concurrently — that is fine, they process them normally. Since new
	// workers are already running, successful transfers can be processed immediately.
	transferredCount := 0
	cancelledCount := 0
	for {
		select {
		case msg := <-oldPq.queue:
			select {
			case newPq.queue <- msg:
				transferredCount++
			default:
				// newPq is full — cancel this message and all remaining in oldPq.
				cancelMsg := func(r *ChannelMessage) {
					// Cancelling instead of transferring: close its queue-wait span.
					bifrost.endQueueWaitSpan(r)
					prov, mod, _ := r.BifrostRequest.GetRequestFields()
					select {
					case r.Err <- schemas.BifrostError{
						IsBifrostError: false,
						Error:          &schemas.ErrorField{Message: "request failed during provider concurrency update: queue full"},
						ExtraFields: schemas.BifrostErrorExtraFields{
							RequestType:            r.RequestType,
							Provider:               prov,
							OriginalModelRequested: mod,
						},
					}:
					case <-r.Context.Done():
					}
				}
				cancelMsg(msg)
				cancelledCount++
				for {
					select {
					case r := <-oldPq.queue:
						cancelMsg(r)
						cancelledCount++
					default:
						goto transferComplete
					}
				}
			}
		default:
			// No more buffered messages
			goto transferComplete
		}
	}

transferComplete:
	if transferredCount > 0 {
		bifrost.logger.Info("transferred %d buffered requests to new queue for provider %s", transferredCount, providerKey)
	}
	if cancelledCount > 0 {
		bifrost.logger.Warn("cancelled %d buffered requests during transfer for provider %s: new queue was full", cancelledCount, providerKey)
	}

	// Step 6: Register cleanup before signalling the old queue. Otherwise
	// Shutdown/RemoveProvider can observe no pending old-worker cleanup after the
	// old wait group is replaced, then return while old in-flight requests run.
	var retiredWaitGroup *sync.WaitGroup
	if oldWaitGroup != nil {
		retiredWaitGroup = bifrost.getRetiredWorkerWaitGroup(providerKey)
		retiredWaitGroup.Add(1)
		bifrost.oldWorkerCleanups.Add(1)
	}

	// Step 7: Signal the old queue is closing. Stale producers that still hold a
	// reference to oldPq will detect this via isClosing() and re-route to newPq.
	oldPq.signalClosing()
	bifrost.logger.Debug("signaled closing for old queue of provider %s", providerKey)

	// Step 8: Cleanup old workers asynchronously. Waiting here under the provider
	// lock caused high-load provider updates to block new requests until every slow
	// in-flight old-worker request completed.
	if oldWaitGroup != nil {
		go func(pq *ProviderQueue, wg *sync.WaitGroup, cleanupWg *sync.WaitGroup, key schemas.ModelProvider) {
			defer bifrost.oldWorkerCleanups.Done()
			defer cleanupWg.Done()
			wg.Wait()
			bifrost.logger.Debug("all old workers for provider %s have stopped", key)
			bifrost.drainQueueWithErrors(pq)
		}(oldPq, oldWaitGroup, retiredWaitGroup, providerKey)
	} else {
		bifrost.drainQueueWithErrors(oldPq)
	}

	bifrost.logger.Info("successfully updated provider configuration for provider %s", providerKey)
	return nil
}

// GetDropExcessRequests returns the current value of DropExcessRequests
func (bifrost *Bifrost) GetDropExcessRequests() bool {
	return bifrost.dropExcessRequests.Load()
}

// UpdateUsageEstimationTokenizers sets, at runtime, the embedded tokenizer
// vocabularies a cancelled stream's usage is estimated with.
func (bifrost *Bifrost) UpdateUsageEstimationTokenizers(families []string) {
	bifrost.configureUsageEstimationTokenizers(families)
	bifrost.logger.Info("usage_estimation_tokenizers updated to: %v", families)
}

// configureUsageEstimationTokenizers enables the listed tokenizer families and
// warns about names it does not know; transport validation rejects those first.
func (bifrost *Bifrost) configureUsageEstimationTokenizers(families []string) {
	if unknown := streamusage.Configure(families); len(unknown) > 0 && bifrost.logger != nil {
		bifrost.logger.Warn("ignoring unknown usage_estimation_tokenizers %v; supported: %v or %q", unknown, streamusage.Families, streamusage.FamilyAll)
	}
}

// getProviderMutex gets or creates a mutex for the given provider
func (bifrost *Bifrost) getProviderMutex(providerKey schemas.ModelProvider) *sync.RWMutex {
	mutexValue, _ := bifrost.providerMutexes.LoadOrStore(providerKey, &sync.RWMutex{})
	return mutexValue.(*sync.RWMutex)
}

// getRetiredWorkerWaitGroup gets or creates a wait group for retired worker
// generations for the given provider.
func (bifrost *Bifrost) getRetiredWorkerWaitGroup(providerKey schemas.ModelProvider) *sync.WaitGroup {
	waitGroupValue, _ := bifrost.retiredWorkerWaits.LoadOrStore(providerKey, &sync.WaitGroup{})
	return waitGroupValue.(*sync.WaitGroup)
}

// providerInSlice reports whether the providers slice holds an instance for providerKey, without
// building one.
func (bifrost *Bifrost) providerInSlice(providerKey schemas.ModelProvider) bool {
	if providers := bifrost.providers.Load(); providers != nil {
		for _, provider := range *providers {
			if provider.GetProviderKey() == providerKey {
				return true
			}
		}
	}
	return false
}

// removeProviderFromSlice atomically removes the provider with the given key
// from bifrost.providers using a CAS retry loop. Callers hold the per-provider
// write mutex so no concurrent goroutine can re-add this key — contention is
// only from other providers' CAS operations, so the loop converges in at most
// a few iterations under any concurrency level.
// Returns an error if the limit is hit (state will be inconsistent).
func (bifrost *Bifrost) removeProviderFromSlice(providerKey schemas.ModelProvider) error {
	const maxAttempts = 100
	for range maxAttempts {
		oldPtr := bifrost.providers.Load()
		if oldPtr == nil {
			return nil
		}
		oldSlice := *oldPtr
		newSlice := make([]schemas.Provider, 0, len(oldSlice))
		for _, p := range oldSlice {
			if p.GetProviderKey() != providerKey {
				newSlice = append(newSlice, p)
			}
		}
		if bifrost.providers.CompareAndSwap(oldPtr, &newSlice) {
			return nil
		}
	}
	return fmt.Errorf("failed to remove provider %s from providers slice after %d attempts", providerKey, maxAttempts)
}

// MCP PUBLIC API

// RegisterMCPTool registers a typed tool handler with the MCP integration.
// This allows developers to easily add custom tools that will be available
// to all LLM requests processed by this Bifrost instance.
//
// Parameters:
//   - name: Unique tool name
//   - description: Human-readable tool description
//   - handler: Function that handles tool execution
//   - toolSchema: Bifrost tool schema for function calling
//
// Returns:
//   - error: Any registration error
//
// Example:
//
//	type EchoArgs struct {
//	    Message string `json:"message"`
//	}
//
//	err := bifrost.RegisterMCPTool("echo", "Echo a message",
//	    func(args EchoArgs) (string, error) {
//	        return args.Message, nil
//	    }, toolSchema)
func (bifrost *Bifrost) RegisterMCPTool(name, description string, handler func(args any) (string, error), toolSchema schemas.ChatTool) error {
	if bifrost.mcpManager == nil {
		return fmt.Errorf("mcp is not configured in this bifrost instance")
	}

	return bifrost.mcpManager.RegisterTool(name, description, handler, toolSchema)
}

// IMPORTANT: Running the MCP client management operations (GetMCPClients, ReloadMCPClient, RemoveMCPClient)
// may temporarily increase latency for incoming requests while the operations are being processed.
// These operations involve network I/O and connection management that require mutex locks
// which can block briefly during execution.

// MCPClientRequiresPerCallConnection reports whether config resolves to a
// per-call connection (true) or a persistent shared one (false), taking auth
// type, connection type, and needs_session_stickiness into account together.
// Returns false (the persistent-connection default) if MCP is not configured.
func (bifrost *Bifrost) MCPClientRequiresPerCallConnection(config *schemas.MCPClientConfig) bool {
	if bifrost.mcpManager == nil {
		return false
	}
	return bifrost.mcpManager.RequiresPerCallConnection(config)
}

// SetMCPStateChangeCallback registers cb to be invoked on every reactive
// (non-admin-driven) MCP client connection-state transition — periodic
// checker transitions and reactive connect-failure classification into
// NeedsReauth. Pass nil to clear a previously registered callback. A no-op
// if MCP is not configured.
func (bifrost *Bifrost) SetMCPStateChangeCallback(cb func(clientID, name string, oldState, newState schemas.MCPConnectionState)) {
	if bifrost.mcpManager == nil {
		return
	}
	bifrost.mcpManager.SetStateChangeCallback(cb)
}

// mcpDiscoveryChangeFunc is the MCP manager's discovery-change callback.
type mcpDiscoveryChangeFunc = func(clientID, name string, discovery *schemas.MCPDiscovery)

// SetMCPDiscoveryChangeCallback registers cb to run whenever an MCP client's discovery changes.
// Persisting the discovery is the discovery store's job (BifrostConfig.MCPSharedDiscoveryStore); the
// callback is for reacting to the change, such as re-syncing a hosted MCP server. nil clears it. Kept
// for a manager created later, like the factory.
func (bifrost *Bifrost) SetMCPDiscoveryChangeCallback(cb func(clientID, name string, discovery *schemas.MCPDiscovery)) {
	bifrost.mcpFactoryMu.Lock()
	defer bifrost.mcpFactoryMu.Unlock()
	bifrost.mcpDiscoveryChangeCallback = cb
	if bifrost.mcpManager != nil {
		bifrost.mcpManager.SetDiscoveryChangeCallback(cb)
	}
}

// GetMCPClients returns all MCP clients managed by the Bifrost instance.
//
// Returns:
//   - []schemas.MCPClient: List of all MCP clients
//   - error: Any retrieval error
func (bifrost *Bifrost) GetMCPClients() ([]schemas.MCPClient, error) {
	if bifrost.mcpManager == nil {
		return nil, fmt.Errorf("mcp is not configured in this bifrost instance")
	}

	clients := bifrost.mcpManager.GetClients()
	clientsInConfig := make([]schemas.MCPClient, 0, len(clients))

	for _, client := range clients {
		// Client snapshots carry connection state only; the discovery comes from
		// the manager's discovery store. Read with the manager's own context: this
		// is the admin surface, which always shows the client-wide baseline.
		discovery := bifrost.mcpManager.GetClientDiscovery(bifrost.ctx, client.ExecutionConfig.ID)
		if discovery == nil {
			discovery = &schemas.MCPDiscovery{}
		}
		tools := make([]schemas.MCPClientTool, 0, len(discovery.Tools))
		for _, tool := range discovery.Tools {
			if tool.Function != nil {
				// A deep copy: the caller owns what it gets, annotations, icons and output schema included.
				tool = schemas.DeepCopyChatTool(tool)
				listed := schemas.MCPClientTool{ChatToolFunction: *tool.Function, Annotations: tool.Annotations}
				if tool.MCP != nil {
					listed.Title, listed.Icons, listed.OutputSchema = tool.MCP.Title, tool.MCP.Icons, tool.MCP.OutputSchema
				}
				// Remove the client prefix from the tool name
				listed.Name = strings.TrimPrefix(listed.Name, client.ExecutionConfig.Name+"-")
				tools = append(tools, listed)
			}
		}

		sort.Slice(tools, func(i, j int) bool {
			return tools[i].Name < tools[j].Name
		})

		clientsInConfig = append(clientsInConfig, schemas.MCPClient{
			Config:      client.ExecutionConfig,
			Tools:       tools,
			State:       client.State,
			LastFailure: client.LastFailure,
			// Copied so a caller that sorts or edits a list cannot change what is served; the
			// entries' nested fields are shared, since discoveries are replaced, never edited.
			Resources:         slices.Clone(discovery.Resources),
			ResourceTemplates: slices.Clone(discovery.ResourceTemplates),
			Prompts:           slices.Clone(discovery.Prompts),
		})
	}

	return clientsInConfig, nil
}

// GetAvailableTools returns the available tools for the given context.
//
// Returns:
//   - []schemas.ChatTool: List of available tools
func (bifrost *Bifrost) GetAvailableMCPTools(ctx *schemas.BifrostContext) []schemas.ChatTool {
	if bifrost.mcpManager == nil {
		return nil
	}
	return bifrost.mcpManager.GetAvailableTools(ctx)
}

// GetMCPServerInstructions returns the aggregated initialize `instructions` of every MCP
// client this request may see, ready to hand to a caller. Empty when nothing is visible,
// nothing advertises instructions, or no MCP manager is configured.
func (bifrost *Bifrost) GetMCPServerInstructions(ctx *schemas.BifrostContext) string {
	if bifrost.mcpManager == nil {
		return ""
	}
	return bifrost.mcpManager.GetAggregatedServerInstructions(ctx)
}

// ConnectConfiguredMCPClients dials the MCP clients the Account lists. Construction never
// connects, so callers invoke this after all plugins are registered (so every
// PreMCPConnectionHook participates in the connection). It returns once every client has been
// attempted; onClientDone, when not nil, is called as each attempt finishes, one call at a time,
// so a caller running the dial in the background can act on each client as soon as it is ready.
// No-op when the Account lists none.
func (bifrost *Bifrost) ConnectConfiguredMCPClients(ctx context.Context, onClientDone func(clientID string)) {
	ids, err := bifrost.account.GetConfiguredMCPClients()
	if err != nil {
		bifrost.logger.Warn("failed to list the configured MCP clients: %v", err)
		return
	}
	if len(ids) == 0 {
		return
	}
	// Init creates the manager only with an mcp block; clients the Account lists need one too.
	bifrost.ensureLazyMCPManager()
	if bifrost.mcpManager != nil {
		bifrost.mcpManager.ConnectConfiguredClients(ctx, onClientDone)
	}
}

// lazyMCPConfig is the MCPConfig used when the manager is created on first use
// rather than at Init (no mcp block in the config). It carries the same plugin
// pipeline hooks Init wires and the in-process server factory, so an openapi
// client added at runtime synthesizes its server exactly as a boot-time one would.
func (bifrost *Bifrost) lazyMCPConfig() schemas.MCPConfig {
	return schemas.MCPConfig{
		PluginPipelineProvider: func() interface{} {
			return bifrost.getPluginPipeline()
		},
		ReleasePluginPipeline: func(pipeline interface{}) {
			if pp, ok := pipeline.(*PluginPipeline); ok {
				bifrost.releasePluginPipeline(pp)
			}
		},
		InProcessServerFactory: bifrost.mcpInProcessServerFactory,
		SharedDiscoveryStore:   bifrost.mcpSharedDiscoveryStore,
		PerUserDiscoveryStore:  bifrost.mcpPerUserDiscoveryStore,
	}
}

// SetMCPInProcessServerFactory registers (or replaces) the factory that
// synthesizes in-process MCP servers for openapi clients. It applies to the
// running manager when one exists and to any manager created lazily afterwards,
// so callers that configure MCP after Init (the HTTP transport registers the
// framework factory this way) get the same behavior as passing it on MCPConfig.
//
// Registration and lazy manager creation (ensureLazyMCPManager) hold the same
// lock, so the setter either runs first and the new manager reads the factory,
// or runs after and finds the manager to forward it to.
func (bifrost *Bifrost) SetMCPInProcessServerFactory(factory schemas.InProcessServerFactory) {
	bifrost.mcpFactoryMu.Lock()
	defer bifrost.mcpFactoryMu.Unlock()
	bifrost.mcpInProcessServerFactory = factory
	if bifrost.mcpManager != nil {
		bifrost.mcpManager.SetInProcessServerFactory(factory)
	}
}

// ensureLazyMCPManager creates the MCP manager on first use when Init did not
// (no mcp block in the config). Callers run it before reading mcpManager, so
// the sync.Once publishes the manager to every caller; a manager core's tests
// attached (attachMCPManager) is kept.
func (bifrost *Bifrost) ensureLazyMCPManager() {
	bifrost.mcpInitOnce.Do(func() {
		bifrost.mcpFactoryMu.Lock()
		defer bifrost.mcpFactoryMu.Unlock()
		if bifrost.mcpManager != nil {
			return
		}
		bifrost.mcpManager = mcp.NewMCPManager(bifrost.ctx, bifrost.lazyMCPConfig(), bifrost.account, bifrost.mcpCredStore, bifrost.logger, starlark.NewStarlarkCodeMode(nil, bifrost.logger))
		if bifrost.mcpDiscoveryChangeCallback != nil {
			bifrost.mcpManager.SetDiscoveryChangeCallback(bifrost.mcpDiscoveryChangeCallback)
		}
	})
}

// ReloadMCPClient makes the MCP client with this ID follow the configuration the Account serves for
// it, once that configuration changed there: a client not running yet is connected (kept, unstable,
// with a connection checker retrying, when that connect fails), a running one is edited, and one
// the Account no longer serves is removed. An edit keeps the client's connection unless it enables
// the client, flips its session stickiness, changes the protocol version it negotiates, or changes
// what an OpenAPI client is built from; a change to the headers, TLS settings or credentials a
// running client dials with is applied by ReloadMCPClientCredentials, which redials it. The
// configuration is checked with mcp.ValidateClientConfig first, the check a write runs before
// storing it, so a configuration it refuses leaves a running client as it was and its error is
// returned.
//
// Example:
//
//	err := bifrost.ReloadMCPClient(ctx, "my-mcp-client-id")
func (bifrost *Bifrost) ReloadMCPClient(ctx context.Context, id string) error {
	// A client the Account lists needs a manager even when Init had no mcp block.
	bifrost.ensureLazyMCPManager()
	if bifrost.mcpManager == nil {
		return fmt.Errorf("MCP manager is not initialized")
	}
	return bifrost.mcpManager.ReloadClient(ctx, id)
}

// RemoveMCPClient removes an MCP client from the Bifrost instance.
// This allows for dynamic MCP client management at runtime.
//
// Parameters:
//   - id: ID of the client to remove
//
// Returns:
//   - error: Any removal error
//
// Example:
//
//	err := bifrost.RemoveMCPClient("my-mcp-client-id")
//	if err != nil {
//	    log.Fatalf("Failed to remove MCP client: %v", err)
//	}
func (bifrost *Bifrost) RemoveMCPClient(id string) error {
	if bifrost.mcpManager == nil {
		return fmt.Errorf("mcp is not configured in this bifrost instance")
	}

	return bifrost.mcpManager.RemoveClient(id)
}

// init registers attachMCPManager with core/internal/mcpattach, the one way core's own test packages
// run a client over a manager they built.
func init() {
	mcpattach.Register(func(client any, manager *mcp.MCPManager) error {
		b, ok := client.(*Bifrost)
		if !ok {
			return fmt.Errorf("mcpattach: %T is not a *Bifrost", client)
		}
		b.attachMCPManager(manager)
		return nil
	})
}

// attachMCPManager runs the client's MCP methods over manager, a manager core's own tests built and
// configured themselves (see core/internal/mcpattach); the client's public API builds its manager
// from BifrostConfig and never takes one. The in-process server factory and discovery callback
// already registered are forwarded to it, and the client's plugin pipeline is handed to its code
// mode, so nested tool calls run through the plugin hooks.
func (bifrost *Bifrost) attachMCPManager(manager *mcp.MCPManager) {
	// Under the factory lock, so a factory registered before or concurrently
	// with the injection reaches the injected manager.
	bifrost.mcpFactoryMu.Lock()
	bifrost.mcpManager = manager
	if manager != nil && bifrost.mcpInProcessServerFactory != nil {
		manager.SetInProcessServerFactory(bifrost.mcpInProcessServerFactory)
	}
	if manager != nil && bifrost.mcpDiscoveryChangeCallback != nil {
		manager.SetDiscoveryChangeCallback(bifrost.mcpDiscoveryChangeCallback)
	}
	bifrost.mcpFactoryMu.Unlock()
	// Inject Bifrost's plugin pipeline into the manager's CodeMode so that
	// nested tool calls (e.g. via Starlark executeCode) run through plugin hooks.
	if manager != nil {
		manager.SetPluginPipeline(
			func() mcp.PluginPipeline {
				pipeline := bifrost.getPluginPipeline()
				if pp, ok := any(pipeline).(mcp.PluginPipeline); ok {
					return pp
				}
				return nil
			},
			func(pipeline mcp.PluginPipeline) {
				if pp, ok := pipeline.(*PluginPipeline); ok {
					bifrost.releasePluginPipeline(pp)
				}
			},
		)
	}
}

// ReloadMCPClientCredentials reconnects an existing MCP client with the credentials its
// configuration in the Account now holds, so change them there first.
func (bifrost *Bifrost) ReloadMCPClientCredentials(id string) error {
	if bifrost.mcpManager == nil {
		return fmt.Errorf("mcp is not configured in this bifrost instance")
	}
	return bifrost.mcpManager.UpdateClientCredentials(id)
}

// ReconnectMCPClient attempts to reconnect an MCP client if it is disconnected.
//
// Parameters:
//   - id: ID of the client to reconnect
//
// Returns:
//   - error: Any reconnection error
func (bifrost *Bifrost) ReconnectMCPClient(id string) error {
	if bifrost.mcpManager == nil {
		return fmt.Errorf("mcp is not configured in this bifrost instance")
	}

	return bifrost.mcpManager.ReconnectClient(id)
}

// RefreshMCPClientTools re-discovers an MCP client's tools from its upstream
// server immediately, instead of waiting for the periodic connection
// checker's next tick. Applies to every client type, including the per-call
// ones ReconnectMCPClient rejects.
//
// Parameters:
//   - ctx: Context bounding the discovery attempt
//   - id: ID of the client to refresh
//
// Returns:
//   - int: Number of tools the client is serving after the refresh
//   - error: Any discovery error
func (bifrost *Bifrost) RefreshMCPClientTools(ctx context.Context, id string) (int, error) {
	if bifrost.mcpManager == nil {
		return 0, fmt.Errorf("mcp is not configured in this bifrost instance")
	}

	return bifrost.mcpManager.RefreshClientTools(ctx, id)
}

// CloseAndMarkNeedsReauth closes a shared MCP client's live upstream
// connection and flips it to needs_reauth, without attempting a new dial.
// Used after OAuth credential rotation.
//
// Parameters:
//   - id: ID of the client to close and flip to needs_reauth
//
// Returns:
//   - error: if the client does not exist or has no persistent connection
func (bifrost *Bifrost) CloseAndMarkNeedsReauth(id string) error {
	if bifrost.mcpManager == nil {
		return fmt.Errorf("mcp is not configured in this bifrost instance")
	}
	return bifrost.mcpManager.CloseAndMarkNeedsReauth(id)
}

// VerifyMCPClient checks that an MCP client configuration connects, as a build of it would, without
// adding the client or keeping a connection, and returns what the server offered. A write runs it
// before it stores a client or a change to how one connects, so a configuration the upstream refuses
// is never stored. A stdio client is not started: its command is looked up on PATH, a command
// not found being an error wrapping schemas.ErrMCPStdioCommandUnavailable, and nil discovery is
// returned for one found. It answers nil, nil for a client a build would not dial (see
// mcp.MCPManager.VerifyClient).
func (bifrost *Bifrost) VerifyMCPClient(ctx context.Context, config *schemas.MCPClientConfig) (*schemas.MCPDiscovery, error) {
	bifrost.ensureLazyMCPManager()
	if bifrost.mcpManager == nil {
		return nil, fmt.Errorf("MCP manager is not initialized")
	}
	return bifrost.mcpManager.VerifyClient(ctx, config)
}

// VerifyPerUserOAuthConnection delegates to the MCP manager to verify an MCP
// server using a temporary access token and discover available tools. The
// connection is closed after verification. If the MCP manager is not yet
// initialized, it is lazily created (same as ReloadMCPClient).
func (bifrost *Bifrost) VerifyPerUserOAuthConnection(ctx context.Context, config *schemas.MCPClientConfig, accessToken string) (*schemas.MCPDiscovery, error) {
	// Ensure MCP manager is initialized (lazy init, same pattern as ReloadMCPClient)
	bifrost.ensureLazyMCPManager()
	if bifrost.mcpManager == nil {
		return nil, fmt.Errorf("MCP manager is not initialized")
	}
	return bifrost.mcpManager.VerifyPerUserOAuthConnection(ctx, config, accessToken)
}

// VerifyHeadersConnection delegates to the MCP manager to verify an MCP
// server using caller-supplied header values (admin sample or user-submitted)
// and discover available tools. Mirrors VerifyPerUserOAuthConnection's lazy
// MCP-manager init.
func (bifrost *Bifrost) VerifyHeadersConnection(ctx context.Context, config *schemas.MCPClientConfig, userHeaders map[string]string) (*schemas.MCPDiscovery, error) {
	bifrost.ensureLazyMCPManager()
	if bifrost.mcpManager == nil {
		return nil, fmt.Errorf("MCP manager is not initialized")
	}
	return bifrost.mcpManager.VerifyHeadersConnection(ctx, config, userHeaders)
}

// SetClientDiscovery installs discovery on an existing MCP client.
func (bifrost *Bifrost) SetClientDiscovery(clientID string, discovery *schemas.MCPDiscovery) {
	if bifrost.mcpManager != nil {
		bifrost.mcpManager.SetClientDiscovery(clientID, discovery)
	}
}

// UpdateToolManagerConfig updates the tool manager config for the MCP manager.
// This allows for hot-reloading of the tool manager config at runtime.
// Pass the current value of disableAutoToolInject whenever only other fields change, so it
// is not silently reset to its zero value.
func (bifrost *Bifrost) UpdateToolManagerConfig(maxAgentDepth int, toolExecutionTimeoutInSeconds int, codeModeBindingLevel string, disableAutoToolInject bool, maxInstructionsPerClient int, maxInstructionsTotal int) error {
	if bifrost.mcpManager == nil {
		return fmt.Errorf("mcp is not configured in this bifrost instance")
	}

	bifrost.mcpManager.UpdateToolManagerConfig(&schemas.MCPToolManagerConfig{
		MaxAgentDepth:            maxAgentDepth,
		ToolExecutionTimeout:     schemas.Duration(time.Duration(toolExecutionTimeoutInSeconds) * time.Second),
		CodeModeBindingLevel:     schemas.CodeModeBindingLevel(codeModeBindingLevel),
		DisableAutoToolInject:    disableAutoToolInject,
		MaxInstructionsPerClient: maxInstructionsPerClient,
		MaxInstructionsTotal:     maxInstructionsTotal,
	})
	return nil
}

// UpdateCodeModeLimits hot-reloads the per-execution code mode limits. Zero fields
// use their defaults and nil restores all defaults; invalid limits are rejected by
// the code mode, which keeps its current limits.
func (bifrost *Bifrost) UpdateCodeModeLimits(limits *schemas.MCPCodeModeLimits) error {
	if bifrost.mcpManager == nil {
		return fmt.Errorf("mcp is not configured in this bifrost instance")
	}
	if limits == nil {
		limits = &schemas.MCPCodeModeLimits{}
	}
	if err := limits.Validate(); err != nil {
		return err
	}
	bifrost.mcpManager.UpdateCodeModeLimits(limits)
	return nil
}

// UpdateMCPToolSyncInterval hot-reloads the global MCP tool sync interval and
// re-times the periodic checkers of every client that follows the global
// setting. Pass a non-positive interval to fall back to the built-in default.
func (bifrost *Bifrost) UpdateMCPToolSyncInterval(interval time.Duration) error {
	if bifrost.mcpManager == nil {
		return fmt.Errorf("mcp is not configured in this bifrost instance")
	}
	bifrost.mcpManager.UpdateToolSyncInterval(interval)
	return nil
}

// GetAvailableMCPPrompts lists the upstream prompts ctx may reach, names prefixed with the client name.
func (bifrost *Bifrost) GetAvailableMCPPrompts(ctx *schemas.BifrostContext) []mcpgo.Prompt {
	if bifrost.mcpManager != nil {
		return bifrost.mcpManager.GetAvailablePrompts(ctx)
	}
	return nil
}

// GetAvailableMCPResources lists the upstream resources ctx may reach.
func (bifrost *Bifrost) GetAvailableMCPResources(ctx *schemas.BifrostContext) []mcpgo.Resource {
	if bifrost.mcpManager != nil {
		return bifrost.mcpManager.GetAvailableResources(ctx)
	}
	return nil
}

// GetAvailableMCPResourceTemplates lists the upstream resource templates ctx may reach.
func (bifrost *Bifrost) GetAvailableMCPResourceTemplates(ctx *schemas.BifrostContext) []mcpgo.ResourceTemplate {
	if bifrost.mcpManager != nil {
		return bifrost.mcpManager.GetAvailableResourceTemplates(ctx)
	}
	return nil
}

// GetMCPPrompt runs prompts/get on the upstream that owns the prefixed prompt name.
func (bifrost *Bifrost) GetMCPPrompt(ctx *schemas.BifrostContext, name string, arguments map[string]string) (*mcpgo.GetPromptResult, *schemas.BifrostError) {
	served, bErr := bifrost.mcpServing(ctx)
	if bErr != nil {
		return nil, bErr
	}
	return served.GetPrompt(ctx, name, arguments)
}

// ReadMCPResource runs resources/read on the upstream that owns the URI.
func (bifrost *Bifrost) ReadMCPResource(ctx *schemas.BifrostContext, uri string) (*mcpgo.ReadResourceResult, *schemas.BifrostError) {
	served, bErr := bifrost.mcpServing(ctx)
	if bErr != nil {
		return nil, bErr
	}
	return served.ReadResource(ctx, uri)
}

// CompleteMCPArgument runs completion/complete on the upstream that owns the reference.
func (bifrost *Bifrost) CompleteMCPArgument(ctx *schemas.BifrostContext, params mcpgo.CompleteParams) (*mcpgo.CompleteResult, *schemas.BifrostError) {
	served, bErr := bifrost.mcpServing(ctx)
	if bErr != nil {
		return nil, bErr
	}
	return served.Complete(ctx, params)
}

// mcpServing prepares ctx for a call to an upstream's prompts or resources.
func (bifrost *Bifrost) mcpServing(ctx *schemas.BifrostContext) (*mcp.MCPManager, *schemas.BifrostError) {
	served := bifrost.mcpManager
	if served == nil {
		return nil, newBifrostErrorFromMsg("mcp is not configured in this bifrost instance")
	}
	ensureMCPTracerContext(ctx, bifrost.getTracer())
	return served, nil
}

// UpdateMCPMaxProtocolVersion hot-reloads the global max MCP protocol version ("" or "auto" =
// newest supported) and renegotiates the clients that follow it. The initial value comes from
// MCPConfig.MaxProtocolVersion, as for the other global MCP settings.
func (bifrost *Bifrost) UpdateMCPMaxProtocolVersion(version string) error {
	if err := schemas.ValidateMCPMaxProtocolVersion("max protocol version", version); err != nil {
		return err
	}
	if bifrost.mcpManager == nil {
		return fmt.Errorf("mcp is not configured in this bifrost instance")
	}
	bifrost.mcpManager.UpdateMaxProtocolVersion(version)
	return nil
}

// PROVIDER MANAGEMENT

// createBaseProvider creates a provider based on the base provider type
func (bifrost *Bifrost) createBaseProvider(providerKey schemas.ModelProvider, config *schemas.ProviderConfig) (schemas.Provider, error) {
	// Determine which provider type to create
	targetProviderKey := providerKey

	if config.CustomProviderConfig != nil {
		// Validate custom provider config
		if config.CustomProviderConfig.BaseProviderType == "" {
			return nil, fmt.Errorf("custom provider config missing base provider type")
		}

		// Validate that base provider type is supported
		if !IsSupportedBaseProvider(config.CustomProviderConfig.BaseProviderType) {
			return nil, fmt.Errorf("unsupported base provider type: %s", config.CustomProviderConfig.BaseProviderType)
		}

		// Automatically set the custom provider key to the provider name
		config.CustomProviderConfig.CustomProviderKey = string(providerKey)

		targetProviderKey = config.CustomProviderConfig.BaseProviderType
	}

	switch targetProviderKey {
	case schemas.OpenAI:
		return openai.NewOpenAIProvider(config, bifrost.logger), nil
	case schemas.Anthropic:
		return anthropic.NewAnthropicProvider(config, bifrost.logger), nil
	case schemas.Bedrock:
		return bedrock.NewBedrockProvider(config, bifrost.logger)
	case schemas.BedrockMantle:
		return bedrockmantle.NewBedrockMantleProvider(config, bifrost.logger)
	case schemas.SageMaker:
		return sagemaker.NewSageMakerProvider(config, bifrost.logger)
	case schemas.Cohere:
		return cohere.NewCohereProvider(config, bifrost.logger)
	case schemas.Azure:
		return azure.NewAzureProvider(config, bifrost.logger)
	case schemas.Vertex:
		return vertex.NewVertexProvider(config, bifrost.logger)
	case schemas.Mistral:
		return mistral.NewMistralProvider(config, bifrost.logger), nil
	case schemas.Ollama:
		return ollama.NewOllamaProvider(config, bifrost.logger)
	case schemas.Groq:
		return groq.NewGroqProvider(config, bifrost.logger)
	case schemas.OpencodeGo:
		return opencode.NewOpencodeGoProvider(config, bifrost.logger)
	case schemas.OpencodeZen:
		return opencode.NewOpencodeZenProvider(config, bifrost.logger)
	case schemas.GithubCopilot:
		return githubcopilot.NewGithubCopilotProvider(config, bifrost.logger)
	case schemas.SGL:
		return sgl.NewSGLProvider(config, bifrost.logger)
	case schemas.Parasail:
		return parasail.NewParasailProvider(config, bifrost.logger)
	case schemas.Perplexity:
		return perplexity.NewPerplexityProvider(config, bifrost.logger)
	case schemas.Cerebras:
		return cerebras.NewCerebrasProvider(config, bifrost.logger)
	case schemas.DeepSeek:
		return deepseek.NewDeepSeekProvider(config, bifrost.logger)
	case schemas.Wafer:
		return wafer.NewWaferProvider(config, bifrost.logger)
	case schemas.MiniMax:
		return minimax.NewMiniMaxProvider(config, bifrost.logger)
	case schemas.BytePlus:
		return byteplus.NewBytePlusProvider(config, bifrost.logger)
	case schemas.Baseten:
		return baseten.NewBasetenProvider(config, bifrost.logger)
	case schemas.Kimchi:
		return kimchi.NewKimchiProvider(config, bifrost.logger)
	case schemas.CoreWeaveForge:
		return coreweaveforge.NewCoreWeaveForgeProvider(config, bifrost.logger)
	case schemas.Alchemy:
		return alchemy.NewAlchemyProvider(config, bifrost.logger)
	case schemas.Cloudflare:
		return cloudflare.NewCloudflareProvider(config, bifrost.logger)
	case schemas.Gemini:
		return gemini.NewGeminiProvider(config, bifrost.logger), nil
	case schemas.OpenRouter:
		return openrouter.NewOpenRouterProvider(config, bifrost.logger), nil
	case schemas.Elevenlabs:
		return elevenlabs.NewElevenlabsProvider(config, bifrost.logger), nil
	case schemas.Soniox:
		return soniox.NewSonioxProvider(config, bifrost.logger)
	case schemas.Nebius:
		return nebius.NewNebiusProvider(config, bifrost.logger)
	case schemas.HuggingFace:
		return huggingface.NewHuggingFaceProvider(config, bifrost.logger), nil
	case schemas.XAI:
		return xai.NewXAIProvider(config, bifrost.logger)
	case schemas.Replicate:
		return replicate.NewReplicateProvider(config, bifrost.logger)
	case schemas.VLLM:
		return vllm.NewVLLMProvider(config, bifrost.logger)
	case schemas.Runway:
		return runway.NewRunwayProvider(config, bifrost.logger)
	case schemas.MachGen:
		return machgen.NewMachGenProvider(config, bifrost.logger)
	case schemas.Runware:
		return runware.NewRunwareProvider(config, bifrost.logger)
	case schemas.Fireworks:
		return fireworks.NewFireworksProvider(config, bifrost.logger)
	case schemas.Sarvam:
		return sarvam.NewSarvamProvider(config, bifrost.logger)
	case schemas.Databricks:
		return databricks.NewDatabricksProvider(config, bifrost.logger)
	case schemas.Typesafe:
		return typesafe.NewTypesafeProvider(config, bifrost.logger)
	default:
		return nil, fmt.Errorf("unsupported provider: %s", targetProviderKey)
	}
}

// prepareProvider sets up a provider with its configuration, keys, and worker channels.
// It initializes the request queue and starts worker goroutines for processing requests.
// Note: This function assumes the caller has already acquired the appropriate mutex for the provider.
func (bifrost *Bifrost) prepareProvider(providerKey schemas.ModelProvider, config *schemas.ProviderConfig) error {
	// The instance is built before the queue is stored, so a provider that cannot be built leaves no
	// queue behind for a request to wait on with no worker reading it.
	provider, err := bifrost.createBaseProvider(providerKey, config)
	if err != nil {
		return fmt.Errorf("failed to create provider for the given key: %v", err)
	}

	// Create ProviderQueue with lifecycle management
	pq := &ProviderQueue{
		queue:      make(chan *ChannelMessage, config.ConcurrencyAndBufferSize.BufferSize),
		done:       make(chan struct{}),
		signalOnce: sync.Once{},
	}
	currentWaitGroup := &sync.WaitGroup{}
	bifrost.requestQueues.Store(providerKey, pq)
	bifrost.waitGroups.Store(providerKey, currentWaitGroup)

	// Atomically append provider to the providers slice
	for {
		oldPtr := bifrost.providers.Load()
		var oldSlice []schemas.Provider
		if oldPtr != nil {
			oldSlice = *oldPtr
		}
		newSlice := make([]schemas.Provider, len(oldSlice)+1)
		copy(newSlice, oldSlice)
		newSlice[len(oldSlice)] = provider
		if bifrost.providers.CompareAndSwap(oldPtr, &newSlice) {
			break
		}
	}

	schemas.RegisterKnownProvider(providerKey)

	for range config.ConcurrencyAndBufferSize.Concurrency {
		currentWaitGroup.Add(1)
		go bifrost.requestWorker(provider, config, pq, currentWaitGroup)
	}

	return nil
}

// getProviderQueue returns the ProviderQueue for a given provider key.
// If the queue doesn't exist, it creates one at runtime and initializes the provider,
// given the provider config is provided in the account interface implementation.
// This function uses read locks to prevent race conditions during provider updates.
// Callers must check the closing flag or select on the done channel before sending.
func (bifrost *Bifrost) getProviderQueue(providerKey schemas.ModelProvider) (*ProviderQueue, error) {
	// Use read lock to allow concurrent reads but prevent concurrent updates
	providerMutex := bifrost.getProviderMutex(providerKey)
	providerMutex.RLock()

	if pqValue, exists := bifrost.requestQueues.Load(providerKey); exists {
		pq := pqValue.(*ProviderQueue)
		providerMutex.RUnlock()
		return pq, nil
	}

	// Provider doesn't exist, need to create it
	// Upgrade to write lock for creation
	providerMutex.RUnlock()
	providerMutex.Lock()
	defer providerMutex.Unlock()

	// Double-check after acquiring write lock (another goroutine might have created it)
	if pqValue, exists := bifrost.requestQueues.Load(providerKey); exists {
		pq := pqValue.(*ProviderQueue)
		return pq, nil
	}
	bifrost.logger.Debug("Creating new request queue for provider %s at runtime", providerKey)
	config, err := bifrost.account.GetConfigForProvider(providerKey)
	if err != nil {
		return nil, fmt.Errorf("failed to get config for provider %s: %v", providerKey, err)
	}
	if config == nil {
		return nil, fmt.Errorf("config is nil for provider %s", providerKey)
	}
	if err := bifrost.prepareProvider(providerKey, config); err != nil {
		return nil, err
	}
	pqValue, ok := bifrost.requestQueues.Load(providerKey)
	if !ok {
		return nil, fmt.Errorf("request queue not found for provider %s", providerKey)
	}
	pq := pqValue.(*ProviderQueue)
	return pq, nil
}

// GetProviderByKey returns the provider instance for the given provider key.
// Returns nil if no provider with the given key exists.
func (bifrost *Bifrost) GetProviderByKey(providerKey schemas.ModelProvider) schemas.Provider {
	return bifrost.getProviderByKey(providerKey)
}

// SelectKeyForProviderRequestType selects an API key for the given provider, request type, and model.
// Used by WebSocket handlers that need a key for upstream connections while honoring request-specific
// AllowedRequests gates such as realtime-only support.
// additionalModels narrows the pool to keys that also serve those models, for sessions where the
// provider calls several models on one key (GPT Live's voice model and its Responses backend).
// The chosen key's content-logging decision is stamped on the caller's context.
func (bifrost *Bifrost) SelectKeyForProviderRequestType(ctx *schemas.BifrostContext, requestType schemas.RequestType, providerKey schemas.ModelProvider, model string, additionalModels ...string) (schemas.Key, error) {
	requestCtx := ctx
	if ctx == nil {
		ctx = bifrost.ctx
	}
	key, err := bifrost.selectKeyForProviderRequestType(ctx, requestType, providerKey, model, additionalModels...)
	// The session's turns are logged on the caller's context, so the key's content-logging decision
	// is stamped there. Never on bifrost.ctx: that context outlives every request.
	if err == nil && requestCtx != nil && key.DisableContentLogging != nil {
		schemas.StampContentLoggingDecision(requestCtx, schemas.BifrostContextKeyProviderKeyDisableContentLogging, *key.DisableContentLogging)
	}
	return key, err
}

// selectKeyForProviderRequestType picks the key SelectKeyForProviderRequestType returns, without
// stamping anything on the context.
func (bifrost *Bifrost) selectKeyForProviderRequestType(ctx *schemas.BifrostContext, requestType schemas.RequestType, providerKey schemas.ModelProvider, model string, additionalModels ...string) (schemas.Key, error) {
	baseProvider := bifrost.baseProviderType(providerKey)
	supportedKeys, canRotate, err := bifrost.selectKeyFromProviderForModelWithPool(ctx, requestType, providerKey, model, baseProvider, additionalModels...)
	if err != nil {
		return schemas.Key{}, err
	}
	if len(supportedKeys) == 0 {
		return schemas.Key{}, nil
	}
	// A fixed pool, a pin or a session's key with the rest of the pool behind it, is served by
	// its first key: the rest only matters to a request that can retry on another key.
	if len(supportedKeys) == 1 || !canRotate {
		return supportedKeys[0], nil
	}
	return bifrost.keySelector(ctx, supportedKeys, providerKey, model)
}

// KeySupportsModel reports whether key may serve model under the same rules key selection applies.
// Used to re-check a session's pinned key when the session switches models mid-flight.
func (bifrost *Bifrost) KeySupportsModel(providerKey schemas.ModelProvider, key schemas.Key, model string) bool {
	return keySupportsModel(bifrost.baseProviderType(providerKey), &key, model)
}

// baseProviderType returns the provider type a custom provider is built on, or providerKey itself.
func (bifrost *Bifrost) baseProviderType(providerKey schemas.ModelProvider) schemas.ModelProvider {
	if config, err := bifrost.account.GetConfigForProvider(providerKey); err == nil && config != nil &&
		config.CustomProviderConfig != nil && config.CustomProviderConfig.BaseProviderType != "" {
		return config.CustomProviderConfig.BaseProviderType
	}
	return providerKey
}

// ComputeRawStorageForProvider determines whether raw request/response payloads should be
// captured and stored in log records for the given provider. This is the same computation
// performed inside executeRequest (lines 5675-5713), exported for callers that bypass
// the normal inference path (e.g. realtime WebSocket/WebRTC sessions).
func (bifrost *Bifrost) ComputeRawStorageForProvider(ctx *schemas.BifrostContext, providerKey schemas.ModelProvider) bool {
	if ctx == nil {
		ctx = bifrost.ctx
	}
	if ctx == nil {
		return false
	}
	config, err := bifrost.account.GetConfigForProvider(providerKey)
	if err != nil || config == nil {
		return false
	}
	effectiveStore := config.StoreRawRequestResponse
	allowStorageOverride, _ := ctx.Value(schemas.BifrostContextKeyAllowPerRequestStorageOverride).(bool)
	if allowStorageOverride {
		if override, ok := ctx.Value(schemas.BifrostContextKeyStoreRawRequestResponse).(bool); ok {
			effectiveStore = override
		}
	}
	return effectiveStore
}

// RawErrorsOnlyForProvider reports whether the provider's raw_request_response_mode is
// errors_only, for callers that bypass the normal inference path (realtime sessions).
func (bifrost *Bifrost) RawErrorsOnlyForProvider(providerKey schemas.ModelProvider) bool {
	config, err := bifrost.account.GetConfigForProvider(providerKey)
	return err == nil && config != nil && config.RawRequestResponseMode == schemas.RawRequestResponseModeErrorsOnly
}

// WSStreamHooks holds the post-hook runner and cleanup function returned by RunStreamPreHooks.
// Call PostHookRunner for each streaming chunk, setting StreamEndIndicator on the final chunk.
// Call Cleanup when done to release the pipeline back to the pool.
// If ShortCircuitResponse is non-nil, a plugin short-circuited with a cached response —
// the caller should write this response to the client and skip the upstream call.
type WSStreamHooks struct {
	PostHookRunner       schemas.PostHookRunner
	Cleanup              func()
	ShortCircuitResponse *schemas.BifrostResponse
	Request              *schemas.BifrostRequest // the request as the pre-hooks left it; a relay forwards a body plugins rewrote from here
}

// RealtimeTurnHooks mirrors RunStreamPreHooks but is explicitly scoped to a
// single realtime turn rather than one long-lived transport connection.
type RealtimeTurnHooks struct {
	PostHookRunner schemas.PostHookRunner
	Cleanup        func()
}

// RunPreRequestHooks acquires a plugin pipeline and runs PreRequestHook on each LLM plugin
// for callers that do not flow through handleRequest/handleStreamRequest — primarily realtime
// WebSocket upgrades, where the upgrade itself is the routing decision (once per WS connection)
// but the per-turn pipeline handles PreLLMHook/PostLLMHook separately.
//
// Mutations to req.Provider/req.Model/req.Fallbacks made by PreRequestHook plugins are committed
// to the shared *BifrostRequest. Plugin errors are non-blocking — they are logged as warnings
// and the pipeline continues to the next plugin (same semantics as RunLLMPreHooks). Callers
// should validate req.Provider after this returns if a provider is required.
func (bifrost *Bifrost) RunPreRequestHooks(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) {
	ctx, cancelCtx := bifrost.newRequestContext(ctx)
	if cancelCtx != nil {
		defer cancelCtx()
	}
	provider, _, _ := req.GetRequestFields()
	bifrost.attachOpenAIQuotaGuard(ctx, provider, false)

	if _, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string); !ok {
		ctx.SetValue(schemas.BifrostContextKeyRequestID, uuid.New().String())
	}
	bifrost.setModelCatalogOnContext(ctx)
	// Record what the caller asked for before a hook rewrites it. When the transport hands this
	// context to the inference path next, that path skips the hooks and keeps this route as the
	// requested one instead of the rewritten provider/model the request now carries.
	if req != nil {
		provider, model, _ := req.GetRequestFields()
		stampRequestedRoute(ctx, schemas.Route{Provider: provider, Model: model})
	}

	pipeline := bifrost.getPluginPipeline()
	defer bifrost.releasePluginPipeline(pipeline)
	pipeline.RunPreRequestHooks(ctx, req)
	// A transport that hands this context to the inference path next must not route it twice.
	ctx.MarkPreRequestHooksDone()
	// This path has no downstream post-hook cleanup, so drain any plugin logs
	// emitted by PreRequestHook here to avoid them bleeding into a later request
	// on a reused/long-lived context (e.g. realtime WS connections).
	flushPluginLogs(ctx)
}

// turnProcessingRegion returns the processing region of the upstream connection serving a
// WebSocket or realtime turn. A connection outlives configuration changes and can reach an
// endpoint the provider is not configured for (chatgpt.com for a Codex turn), so the region its
// transport recorded when it dialed wins; without one, the provider's current configuration
// decides.
func (bifrost *Bifrost) turnProcessingRegion(ctx *schemas.BifrostContext, provider schemas.ModelProvider) schemas.ProcessingRegion {
	if region, ok := schemas.ProcessingRegionFromContext(ctx); ok {
		return region
	}
	return schemas.ProviderProcessingRegion(bifrost.getProviderByKey(provider))
}

// RunStreamPreHooks acquires a plugin pipeline, sets up tracing context, runs PreLLMHooks,
// and returns a PostHookRunner for per-chunk post-processing.
// Used by WebSocket handlers that bypass the normal inference path but still need plugin hooks.
func (bifrost *Bifrost) RunStreamPreHooks(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*WSStreamHooks, *schemas.BifrostError) {
	ctx, cancelCtx := bifrost.newRequestContext(ctx)
	initialProvider, _, _ := req.GetRequestFields()
	if refusal := bifrost.CheckOpenAIQuotaRoute(ctx, initialProvider, req.RequestType); refusal != nil {
		if cancelCtx != nil {
			cancelCtx()
		}
		return nil, refusal
	}

	if _, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string); !ok {
		ctx.SetValue(schemas.BifrostContextKeyRequestID, uuid.New().String())
	}

	tracer := bifrost.getTracer()
	ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
	bifrost.setModelCatalogOnContext(ctx)

	// Create a trace so the logging plugin can accumulate streaming chunks.
	// The traceID is used as the accumulator key in ProcessStreamingChunk.
	if _, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); !ok {
		traceID := tracer.CreateTrace("")
		if traceID != "" {
			ctx.SetValue(schemas.BifrostContextKeyTraceID, traceID)
			// No traceparent on this path, so the exported W3C trace ID equals the store handle.
			ctx.SetValue(schemas.BifrostContextKeyExportTraceID, traceID)
		}
	}

	// Mark as streaming context so RunPostLLMHooks uses accumulated timing
	ctx.SetValue(schemas.BifrostContextKeyStreamStartTime, time.Now())

	pipeline := bifrost.getPluginPipeline()

	cleanup := func() {
		if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && traceID != "" {
			tracer.CleanupStreamAccumulator(traceID)
		}
		bifrost.releasePluginPipeline(pipeline)
		if cancelCtx != nil {
			cancelCtx()
		}
	}

	// Capture provider/model from the original request for early-exit paths below.
	// RequestType, Provider, OriginalModelRequested, and ResolvedModelUsed are always
	// overwritten around RunPostLLMHooks — plugin modifications to these 4 fields are
	// no-ops by design; proper request metadata is preserved and tampering is discouraged.
	reqProvider, reqModel, _ := req.GetRequestFields()

	requestStartedAt := time.Now()
	ctx.SetValue(schemas.BifrostContextKeyRequestStartTime, requestStartedAt)
	preReq, shortCircuit, preCount := pipeline.RunLLMPreHooks(ctx, req)
	if preReq == nil && shortCircuit == nil {
		bifrostErr := newBifrostErrorFromMsg("bifrost request after plugin hooks cannot be nil")
		bifrostErr.PopulateExtraFields(req.RequestType, reqProvider, reqModel, reqModel)
		_, bifrostErr = pipeline.RunPostLLMHooks(ctx, nil, bifrostErr, preCount)
		if bifrostErr != nil {
			bifrostErr.PopulateExtraFields(req.RequestType, reqProvider, reqModel, reqModel)
		}
		drainAndAttachPluginLogs(ctx)
		if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && strings.TrimSpace(traceID) != "" {
			tracer.CompleteAndFlushTrace(strings.TrimSpace(traceID))
		}
		cleanup()
		return nil, bifrostErr
	}
	if shortCircuit != nil {
		if shortCircuit.Error != nil {
			shortCircuit.Error.PopulateExtraFields(req.RequestType, reqProvider, reqModel, reqModel)
			_, bifrostErr := pipeline.RunPostLLMHooks(ctx, nil, shortCircuit.Error, preCount)
			if bifrostErr != nil {
				bifrostErr.PopulateExtraFields(req.RequestType, reqProvider, reqModel, reqModel)
			}
			drainAndAttachPluginLogs(ctx)
			if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && strings.TrimSpace(traceID) != "" {
				tracer.CompleteAndFlushTrace(strings.TrimSpace(traceID))
			}
			cleanup()
			if bifrostErr != nil {
				return nil, bifrostErr
			}
			return nil, shortCircuit.Error
		}
		if shortCircuit.Response != nil {
			shortCircuit.Response.PopulateExtraFields(req.RequestType, reqProvider, reqModel, reqModel)
			resp, bifrostErr := pipeline.RunPostLLMHooks(ctx, shortCircuit.Response, nil, preCount)
			if bifrostErr != nil {
				bifrostErr.PopulateExtraFields(req.RequestType, reqProvider, reqModel, reqModel)
			} else if resp != nil {
				resp.PopulateExtraFields(req.RequestType, reqProvider, reqModel, reqModel)
			}
			drainAndAttachPluginLogs(ctx)
			if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && strings.TrimSpace(traceID) != "" {
				tracer.CompleteAndFlushTrace(strings.TrimSpace(traceID))
			}
			cleanup()
			if bifrostErr != nil {
				return nil, bifrostErr
			}
			return &WSStreamHooks{
				Cleanup:              func() {},
				ShortCircuitResponse: resp,
			}, nil
		}
	}

	wsProvider, wsModel, _ := preReq.GetRequestFields()
	if refusal := bifrost.CheckOpenAIQuotaRoute(ctx, wsProvider, preReq.RequestType); refusal != nil {
		// Pre-hooks have run, so their post-hooks must too. The policy refusal stands
		// whatever they return: no hook may turn it into a served response.
		refusal.PopulateExtraFields(preReq.RequestType, wsProvider, wsModel, wsModel)
		_, _ = pipeline.RunPostLLMHooks(ctx, nil, refusal, preCount)
		// No final chunk follows, so end the post-hook spans with their timing before the flush.
		pipeline.FinalizeStreamingPostHookSpans(ctx)
		drainAndAttachPluginLogs(ctx)
		if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && strings.TrimSpace(traceID) != "" {
			tracer.CompleteAndFlushTrace(strings.TrimSpace(traceID))
		}
		cleanup()
		return nil, refusal
	}
	wsProcessingRegion := bifrost.turnProcessingRegion(ctx, wsProvider)
	postHookRunner := func(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		ctx.SetValue(schemas.BifrostContextKeyRequestStartTime, requestStartedAt)
		// Populate extra fields before RunPostLLMHooks so plugins (e.g. logging)
		// can read requestType/provider/model from the chunk or error.
		if result != nil {
			result.PopulateExtraFields(req.RequestType, wsProvider, wsModel, wsModel)
			result.ApplyProcessingRegion(wsProcessingRegion)
		}
		if err != nil {
			err.PopulateExtraFields(req.RequestType, wsProvider, wsModel, wsModel)
			err.ApplyProcessingRegion(wsProcessingRegion)
		}
		resp, bifrostErr := pipeline.RunPostLLMHooks(ctx, result, err, preCount)
		if IsFinalChunk(ctx) {
			drainAndAttachPluginLogs(ctx)
			if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && strings.TrimSpace(traceID) != "" {
				tracer.CompleteAndFlushTrace(strings.TrimSpace(traceID))
			}
		}
		if bifrostErr != nil {
			bifrostErr.PopulateExtraFields(req.RequestType, wsProvider, wsModel, wsModel)
			return nil, bifrostErr
		} else if resp != nil {
			resp.PopulateExtraFields(req.RequestType, wsProvider, wsModel, wsModel)
		}
		return resp, nil
	}

	return &WSStreamHooks{
		PostHookRunner: postHookRunner,
		Cleanup:        cleanup,
		Request:        preReq,
	}, nil
}

// RunRealtimeTurnPreHooks acquires a plugin pipeline and runs LLM pre-hooks for
// a single turn of a long-lived session: a realtime turn, or a GPT Live billing
// unit. The request type comes from req. Unlike generic stream hooks, turns do not
// support short-circuit responses in v1 because the transports cannot yet emit a
// fully synthetic assistant turn without an upstream generation.
func (bifrost *Bifrost) RunRealtimeTurnPreHooks(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*RealtimeTurnHooks, *schemas.BifrostError) {
	if req == nil {
		bifrostErr := newBifrostErrorFromMsg("realtime turn request is nil")
		bifrostErr.ExtraFields.RequestType = schemas.RealtimeRequest
		return nil, bifrostErr
	}
	ctx, cancelCtx := bifrost.newRequestContext(ctx)
	initialProvider, _, _ := req.GetRequestFields()
	if refusal := bifrost.CheckOpenAIQuotaRoute(ctx, initialProvider, schemas.RealtimeRequest); refusal != nil {
		if cancelCtx != nil {
			cancelCtx()
		}
		return nil, refusal
	}

	if _, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string); !ok {
		ctx.SetValue(schemas.BifrostContextKeyRequestID, uuid.New().String())
	}

	tracer := bifrost.getTracer()
	ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
	bifrost.setModelCatalogOnContext(ctx)

	if _, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); !ok {
		traceID := tracer.CreateTrace("")
		if traceID != "" {
			ctx.SetValue(schemas.BifrostContextKeyTraceID, traceID)
			// No traceparent on this path, so the exported W3C trace ID equals the store handle.
			ctx.SetValue(schemas.BifrostContextKeyExportTraceID, traceID)
		}
	}

	requestType := req.RequestType
	pipeline := bifrost.getPluginPipeline()
	cleanup := func() {
		if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && traceID != "" {
			tracer.CleanupStreamAccumulator(traceID)
		}
		bifrost.releasePluginPipeline(pipeline)
		if cancelCtx != nil {
			cancelCtx()
		}
	}
	provider, model, _ := req.GetRequestFields()

	requestStartedAt, _ := ctx.Value(schemas.BifrostContextKeyStreamStartTime).(time.Time)
	if req.RequestType == schemas.LiveRequest {
		// All billing units in a Live session share one log row.
		if sessionStartedAt, ok := ctx.Value(schemas.BifrostContextKeyRequestStartTime).(time.Time); ok {
			requestStartedAt = sessionStartedAt
		}
	}
	if requestStartedAt.IsZero() {
		requestStartedAt = time.Now()
	}
	ctx.SetValue(schemas.BifrostContextKeyRequestStartTime, requestStartedAt)
	preReq, shortCircuit, preCount := pipeline.RunLLMPreHooks(ctx, req)
	if preReq == nil && shortCircuit == nil {
		bifrostErr := newBifrostErrorFromMsg("bifrost request after plugin hooks cannot be nil")
		bifrostErr.PopulateExtraFields(requestType, provider, model, model)
		_, bifrostErr = pipeline.RunPostLLMHooks(ctx, nil, bifrostErr, preCount)
		drainAndAttachPluginLogs(ctx)
		if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && strings.TrimSpace(traceID) != "" {
			tracer.CompleteAndFlushTrace(strings.TrimSpace(traceID))
		}
		cleanup()
		return nil, bifrostErr
	}
	if shortCircuit != nil {
		if shortCircuit.Error != nil {
			shortCircuit.Error.PopulateExtraFields(requestType, provider, model, model)
			_, bifrostErr := pipeline.RunPostLLMHooks(ctx, nil, shortCircuit.Error, preCount)
			drainAndAttachPluginLogs(ctx)
			if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && strings.TrimSpace(traceID) != "" {
				tracer.CompleteAndFlushTrace(strings.TrimSpace(traceID))
			}
			cleanup()
			if bifrostErr != nil {
				return nil, bifrostErr
			}
			return nil, shortCircuit.Error
		}
		if shortCircuit.Response != nil {
			// Short-circuit responses are not supported for realtime turns (v1).
			// Treat this like an error turn so plugins can close pending state cleanly.
			bifrostErr := newBifrostErrorFromMsg("realtime turn short-circuit responses are not supported")
			bifrostErr.PopulateExtraFields(requestType, provider, model, model)
			_, bifrostErr = pipeline.RunPostLLMHooks(ctx, nil, bifrostErr, preCount)
			drainAndAttachPluginLogs(ctx)
			if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && strings.TrimSpace(traceID) != "" {
				tracer.CompleteAndFlushTrace(strings.TrimSpace(traceID))
			}
			cleanup()
			return nil, bifrostErr
		}
	}

	// Transports settle the unit on a fresh context. Attach pre-hook logs now,
	// since its copied values do not include the context's private log store.
	drainAndAttachPluginLogs(ctx)
	provider, model, _ = preReq.GetRequestFields()
	if refusal := bifrost.CheckOpenAIQuotaRoute(ctx, provider, schemas.RealtimeRequest); refusal != nil {
		// Same as the WebSocket path: post-hooks run, the policy refusal stands.
		refusal.PopulateExtraFields(requestType, provider, model, model)
		_, _ = pipeline.RunPostLLMHooks(ctx, nil, refusal, preCount)
		drainAndAttachPluginLogs(ctx)
		if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && strings.TrimSpace(traceID) != "" {
			tracer.CompleteAndFlushTrace(strings.TrimSpace(traceID))
		}
		cleanup()
		return nil, refusal
	}
	processingRegion := bifrost.turnProcessingRegion(ctx, provider)

	return &RealtimeTurnHooks{
		PostHookRunner: func(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			ctx.SetValue(schemas.BifrostContextKeyRequestStartTime, requestStartedAt)
			resolvedModel := model
			// Live admits aliases before selecting its session key; the meter supplies the
			// pinned key's resolution when the unit settles, as normal inference does.
			if requestType == schemas.LiveRequest {
				if alias := schemas.GetResolvedAlias(ctx); alias != nil && alias.Config != nil && alias.Key == model {
					resolvedModel = alias.Config.ModelID
				}
			}
			if result != nil {
				result.PopulateExtraFields(requestType, provider, model, resolvedModel)
				result.ApplyProcessingRegion(processingRegion)
			}
			if err != nil {
				err.PopulateExtraFields(requestType, provider, model, resolvedModel)
				err.ApplyProcessingRegion(processingRegion)
			}
			resp, bifrostErr := pipeline.RunPostLLMHooks(ctx, result, err, preCount)
			drainAndAttachPluginLogs(ctx)
			if bifrostErr != nil {
				bifrostErr.PopulateExtraFields(requestType, provider, model, resolvedModel)
				return resp, bifrostErr
			} else if resp != nil {
				resp.PopulateExtraFields(requestType, provider, model, resolvedModel)
			}
			return resp, nil
		},
		Cleanup: cleanup,
	}, nil
}

// getProviderByKey retrieves a provider instance from the providers array by its provider key.
// Returns the provider if found, or nil if no provider with the given key exists.
func (bifrost *Bifrost) getProviderByKey(providerKey schemas.ModelProvider) schemas.Provider {
	providers := bifrost.providers.Load()
	if providers == nil {
		return nil
	}
	// Checking if provider is in the memory
	for _, provider := range *providers {
		if provider.GetProviderKey() == providerKey {
			return provider
		}
	}
	// Could happen when provider is not initialized yet, check if provider config exists in account and if so, initialize it
	config, err := bifrost.account.GetConfigForProvider(providerKey)
	if err != nil || config == nil {
		if slices.Contains(dynamicallyConfigurableProviders, providerKey) {
			bifrost.logger.Info(fmt.Sprintf("initializing provider %s with default config", providerKey))
			// If no config found, use default config
			config = &schemas.ProviderConfig{
				NetworkConfig:            schemas.DefaultNetworkConfig,
				ConcurrencyAndBufferSize: schemas.DefaultConcurrencyAndBufferSize,
			}
		} else {
			return nil
		}
	}
	// Lock the provider mutex to avoid races
	providerMutex := bifrost.getProviderMutex(providerKey)
	providerMutex.Lock()
	defer providerMutex.Unlock()
	// Double-check after acquiring the lock
	providers = bifrost.providers.Load()
	if providers != nil {
		for _, p := range *providers {
			if p.GetProviderKey() == providerKey {
				return p
			}
		}
	}
	// Preparing provider
	if err := bifrost.prepareProvider(providerKey, config); err != nil {
		return nil
	}
	// Return newly prepared provider without recursion
	providers = bifrost.providers.Load()
	if providers != nil {
		for _, p := range *providers {
			if p.GetProviderKey() == providerKey {
				return p
			}
		}
	}
	return nil
}

// CORE INTERNAL LOGIC

// shouldTryFallbacks handles the primary error and returns true if we should proceed with fallbacks, false if we should return immediately
//
// A chain Bifrost inferred on its own (Fallback.Inferred, set by the model-catalog resolver
// when it promotes every other provider serving a bare model) does not run after a primary
// error classed as FailureClassCallerFault: a 400/409/413/415/422 with a provider error body,
// or a 404 naming a request field. That error says the request itself is malformed, so the
// caller gets it back instead of an answer from a provider nobody asked for. A model this
// provider cannot reach (FailureClassModelAccess, e.g. 404 model_not_found), a primary whose
// key pool has no key for the model (no_key_supports_model, a 400 built before any upstream
// call that says nothing about the request), a rejected key,
// a rate limit, a 5xx or a network failure still falls back, since another provider can
// succeed. Chains the caller or a routing config named keep falling back on any error.
// The extra cost is one bool load on the first fallback, and classification only on that path.
func (bifrost *Bifrost) shouldTryFallbacks(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, primaryErr *schemas.BifrostError) bool {
	// If no primary error, we succeeded
	if primaryErr == nil {
		bifrost.logger.Debug("no primary error, we should not try fallbacks")
		return false
	}

	// Handle request cancellation
	if primaryErr.Error != nil && primaryErr.Error.Type != nil && *primaryErr.Error.Type == schemas.RequestCancelled {
		bifrost.logger.Debug("request cancelled, we should not try fallbacks")
		return false
	}

	// Check if this is a short-circuit error that doesn't allow fallbacks
	// Note: AllowFallbacks = nil is treated as true (allow fallbacks by default)
	if primaryErr.AllowFallbacks != nil && !*primaryErr.AllowFallbacks {
		bifrost.logger.Debug("allowFallbacks is false, we should not try fallbacks")
		return false
	}

	// If no fallbacks configured, return primary error
	_, _, fallbacks := req.GetRequestFields()
	if len(fallbacks) == 0 {
		bifrost.logger.Debug("no fallbacks configured, we should not try fallbacks")
		return false
	}

	if fallbacks[0].Inferred && !isNoKeySupportsModel(primaryErr) && ClassifyFailure(primaryErr) == schemas.FailureClassCallerFault {
		bifrost.logger.Debug("primary refused the request itself, not trying %d inferred fallbacks", len(fallbacks))
		if ctx != nil {
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelInfo, fmt.Sprintf("Primary refused the request itself (%s); skipping %d model-catalog fallback(s) the caller did not name", routingErrorSummary(primaryErr), len(fallbacks)))
		}
		return false
	}

	// Should proceed with fallbacks
	return true
}

// isNoKeySupportsModel reports whether the error is the key pool's refusal for a model none of
// the provider's keys can serve.
func isNoKeySupportsModel(err *schemas.BifrostError) bool {
	return err.Type != nil && *err.Type == schemas.NoKeySupportsModel
}

// prepareFallbackRequest creates a fallback request and validates the provider config
// Returns the fallback request or nil if this fallback should be skipped
func (bifrost *Bifrost) prepareFallbackRequest(req *schemas.BifrostRequest, fallback schemas.Fallback) *schemas.BifrostRequest {
	// Check if we have config for this fallback provider
	_, err := bifrost.account.GetConfigForProvider(fallback.Provider)
	if err != nil {
		bifrost.logger.Warn("config not found for provider %s, skipping fallback: %v", fallback.Provider, err)
		return nil
	}

	// Create a new request with the fallback provider and model
	fallbackReq := *req

	if req.TextCompletionRequest != nil {
		tmp := *req.TextCompletionRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.TextCompletionRequest = &tmp
	}

	if req.ChatRequest != nil {
		tmp := *req.ChatRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.ChatRequest = &tmp
	}

	if req.ResponsesRequest != nil {
		tmp := *req.ResponsesRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.ResponsesRequest = &tmp
	}

	if req.CountTokensRequest != nil {
		tmp := *req.CountTokensRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.CountTokensRequest = &tmp
	}

	if req.CompactionRequest != nil {
		tmp := *req.CompactionRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.CompactionRequest = &tmp
	}

	if req.EmbeddingRequest != nil {
		tmp := *req.EmbeddingRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.EmbeddingRequest = &tmp
	}
	if req.RerankRequest != nil {
		tmp := *req.RerankRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.RerankRequest = &tmp
	}
	if req.DecisionRequest != nil {
		tmp := *req.DecisionRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.DecisionRequest = &tmp
	}
	if req.OCRRequest != nil {
		tmp := *req.OCRRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.OCRRequest = &tmp
	}

	if req.SpeechRequest != nil {
		tmp := *req.SpeechRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.SpeechRequest = &tmp
	}

	if req.TranscriptionRequest != nil {
		tmp := *req.TranscriptionRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.TranscriptionRequest = &tmp
	}
	if req.ImageGenerationRequest != nil {
		tmp := *req.ImageGenerationRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.ImageGenerationRequest = &tmp
	}
	if req.VideoGenerationRequest != nil {
		tmp := *req.VideoGenerationRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.VideoGenerationRequest = &tmp
	}
	if req.VideoEditRequest != nil {
		tmp := *req.VideoEditRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.VideoEditRequest = &tmp
	}
	if req.ImageEditRequest != nil {
		tmp := *req.ImageEditRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.ImageEditRequest = &tmp
	}
	if req.ImageVariationRequest != nil {
		tmp := *req.ImageVariationRequest
		tmp.Provider = fallback.Provider
		tmp.Model = fallback.Model
		fallbackReq.ImageVariationRequest = &tmp
	}
	// A sub-request type without an arm above keeps the primary's pointer through the
	// shallow copy, so the "fallback" would be routed back to the primary while
	// RoutingInfo reports it as a fallback (#6966). Skip it loudly instead of silently
	// re-running the primary; the caller treats nil as a skipped fallback.
	if provider, model, _ := fallbackReq.GetRequestFields(); provider != fallback.Provider || model != fallback.Model {
		bifrost.logger.Warn("fallback %s/%s skipped: request type has no arm in prepareFallbackRequest (request still targets %s/%s)", fallback.Provider, fallback.Model, provider, model)
		return nil
	}
	return &fallbackReq
}

// shouldContinueWithFallbacks processes errors from fallback attempts
// Returns true if we should continue with more fallbacks, false if we should stop
func (bifrost *Bifrost) shouldContinueWithFallbacks(fallback schemas.Fallback, fallbackErr *schemas.BifrostError) bool {
	if fallbackErr == nil {
		return false
	}

	if fallbackErr.Error != nil && fallbackErr.Error.Type != nil && *fallbackErr.Error.Type == schemas.RequestCancelled {
		return false
	}

	// Check if it was a short-circuit error that doesn't allow fallbacks
	if fallbackErr.AllowFallbacks != nil && !*fallbackErr.AllowFallbacks {
		return false
	}

	bifrost.logger.Debug("Fallback provider %s failed: %s", fallback.Provider, fallbackErr.GetErrorString())
	return true
}

// populateLatencyExtraFields stamps upstream and overhead onto resp's ExtraFields,
// deriving overhead from the request-start time on ctx. No-ops when unmeasured, so
// absent stays distinct from zero. Call before RunPostLLMHooks so logging sees it.
func populateLatencyExtraFields(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse) {
	if resp == nil {
		return
	}
	resp.PopulateUpstreamLatency(ctx)
	if start, ok := ctx.Value(schemas.BifrostContextKeyRequestStartTime).(time.Time); ok {
		resp.PopulateOverheadLatency(ctx, time.Since(start))
	}
}

// shutdownCancelContext forwards cancellation and deadline from bifrost.ctx
// without exposing any values stored on the instance or Init parent context,
// ensuring nil-context SDK calls start with clean request and trace state.
type shutdownCancelContext struct {
	parent context.Context
}

func (c shutdownCancelContext) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c shutdownCancelContext) Done() <-chan struct{}       { return c.parent.Done() }
func (c shutdownCancelContext) Err() error                  { return c.parent.Err() }
func (c shutdownCancelContext) Value(any) any               { return nil }

// newRequestContext returns ctx unchanged with a nil cancel func when
// caller-supplied, or allocates a fresh request-scoped BifrostContext anchored
// to bifrost.ctx cancellation along with its Cancel function so callers can
// release the underlying cancellation watcher once the operation finishes.
func (bifrost *Bifrost) newRequestContext(ctx *schemas.BifrostContext) (*schemas.BifrostContext, func()) {
	if ctx != nil {
		return ctx, nil
	}
	var reqCtx *schemas.BifrostContext
	if bifrost.ctx == nil {
		reqCtx = schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	} else {
		reqCtx = schemas.NewBifrostContext(shutdownCancelContext{parent: bifrost.ctx}, schemas.NoDeadline)
	}
	return reqCtx, func() { reqCtx.Cancel() }
}

// liveContentCancelBody transfers ownership of a nil-context call's cancellation
// function onto LiveContentResponse.Body so the request context stays live while the
// caller reads the recording, and is canceled once Body.Close finishes. If closed
// before EOF, ending the context first lets LargeResponseReader abandon the stream
// instead of draining an unconsumed recording.
type liveContentCancelBody struct {
	io.ReadCloser
	cancelOnce sync.Once
	cancel     func()
	eof        atomic.Bool
}

func (b *liveContentCancelBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.eof.Store(true)
	}
	return n, err
}

func (b *liveContentCancelBody) Close() error {
	if !b.eof.Load() {
		b.endContext()
	}
	err := b.ReadCloser.Close()
	b.endContext()
	return err
}

func (b *liveContentCancelBody) endContext() {
	if b.cancel != nil {
		b.cancelOnce.Do(b.cancel)
	}
}

// quotaGuardCache caches the guard found in one LLM plugin snapshot, so the
// default-off request path costs two atomic loads and a pointer comparison.
type quotaGuardCache struct {
	plugins *[]schemas.LLMPlugin
	guard   schemas.OpenAIQuotaGuard
}

func (bifrost *Bifrost) configuredOpenAIQuotaGuard() schemas.OpenAIQuotaGuard {
	plugins := bifrost.llmPlugins.Load()
	if cached := bifrost.openAIQuotaGuard.Load(); cached != nil && cached.plugins == plugins {
		return cached.guard
	}
	snapshot := &quotaGuardCache{plugins: plugins}
	if plugins != nil {
		for _, plugin := range *plugins {
			if source, ok := plugin.(interface {
				OpenAIQuotaGuard() schemas.OpenAIQuotaGuard
			}); ok {
				if guard := source.OpenAIQuotaGuard(); guard != nil {
					snapshot.guard = guard
					break
				}
			}
		}
	}
	bifrost.openAIQuotaGuard.Store(snapshot)
	return snapshot.guard
}

// attachOpenAIQuotaGuard also covers internal requests that skip plugin hooks.
// Read the instance's current plugin snapshot; never use process-global policy.
// newRequest starts a new logical request: a caller may reuse one context for
// independent requests, and an earlier OpenAI call must not protect a later one.
func (bifrost *Bifrost) attachOpenAIQuotaGuard(ctx *schemas.BifrostContext, provider schemas.ModelProvider, newRequest bool) {
	guard := bifrost.configuredOpenAIQuotaGuard()
	if guard == nil {
		return
	}
	if ctx.Value(schemas.OpenAIQuotaGuardContextKey) == nil {
		ctx.SetValue(schemas.OpenAIQuotaGuardContextKey, guard)
	}
	if newRequest {
		schemas.ResetOpenAIQuotaProtection(ctx)
	} else {
		schemas.InitOpenAIQuotaProtection(ctx)
	}
	if provider == schemas.OpenAI {
		schemas.ProtectOpenAIQuota(ctx)
	}
}

// CheckOpenAIQuotaRoute rejects an unaccounted OpenAI route before any upstream
// contact. Transports must pass the actual destination, before dialing or copying
// request context values. The same check also runs at worker dispatch.
func (bifrost *Bifrost) CheckOpenAIQuotaRoute(ctx *schemas.BifrostContext, actualProvider schemas.ModelProvider, requestType schemas.RequestType) *schemas.BifrostError {
	if bifrost.configuredOpenAIQuotaGuard() == nil && (ctx == nil || ctx.Value(schemas.OpenAIQuotaGuardContextKey) == nil) {
		return nil
	}
	ctx, cancelCtx := bifrost.newRequestContext(ctx)
	if cancelCtx != nil {
		defer cancelCtx()
	}
	bifrost.attachOpenAIQuotaGuard(ctx, actualProvider, false)
	return enforceOpenAIQuotaDispatch(ctx, actualProvider, requestType)
}

// enforceOpenAIQuotaDispatch uses the actual queue destination, not the provider
// field that a late plugin may have changed after the queue was selected.
// A request is only ever protected after a guard was attached, so a context
// without a guard returns after one lookup.
func enforceOpenAIQuotaDispatch(ctx *schemas.BifrostContext, provider schemas.ModelProvider, operation schemas.RequestType) *schemas.BifrostError {
	if ctx.Value(schemas.OpenAIQuotaGuardContextKey) == nil {
		return nil
	}
	if provider != schemas.OpenAI {
		if schemas.IsOpenAIQuotaProtected(ctx) {
			return schemas.NewFreeOnlyError("free_only_route", "paid fallback from free-only OpenAI is forbidden")
		}
		return nil
	}
	schemas.ProtectOpenAIQuota(ctx)
	switch operation {
	case schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest, schemas.ResponsesRequest, schemas.ResponsesStreamRequest:
	default:
		return schemas.NewFreeOnlyError("free_only_route", "this OpenAI operation is not verified for complimentary usage")
	}
	if large, _ := ctx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool); large {
		return schemas.NewFreeOnlyError("free_only_route", "unbounded large-payload passthrough is not permitted on a free-only route")
	}
	return nil
}

// handleRequest handles the request to the provider based on the request type
// It handles plugin hooks, request validation, response processing, and fallback providers.
// If the primary provider fails, it will try each fallback provider in order until one succeeds.
// It is the wrapper for all non-streaming public API methods.
func (bifrost *Bifrost) handleRequest(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) {
	defer bifrost.releaseBifrostRequest(req)
	provider, model, fallbacks := req.GetRequestFields()

	// Derive an isolated request context anchored to instance shutdown when omitted.
	ctx, cancelCtx := bifrost.newRequestContext(ctx)
	if cancelCtx != nil {
		defer func() {
			if resp != nil && resp.LiveContentResponse != nil && resp.LiveContentResponse.Body != nil {
				resp.LiveContentResponse.Body = &liveContentCancelBody{
					ReadCloser: resp.LiveContentResponse.Body,
					cancel:     cancelCtx,
				}
				return
			}
			cancelCtx()
		}()
	}
	bifrost.attachOpenAIQuotaGuard(ctx, provider, agentContinuationRoute(ctx) == nil)

	// What the caller asked for, before any hook rewrites it: the name under which a session
	// remembers where these requests were served. Reported back with how the request ended.
	requested := schemas.Route{Provider: provider, Model: model}
	// An MCP agent loop's later turn continues a request that was already routed: it keeps
	// turn 1's requested route rather than stamping the rewritten model it now carries.
	continuation := agentContinuationRoute(ctx)
	// A transport that already ran the hooks (Bifrost.RunPreRequestHooks) stamped the caller's
	// route before they rewrote it; keep that one.
	transportRouted := continuation == nil && ctx.PreRequestHooksDone()
	if continuation != nil || transportRouted {
		requested = requestedRouteFromContext(ctx)
	}
	// Read now: the first fallback clears a direct key from the context.
	_, directKey := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key)
	var served *schemas.Route
	servedFallback := false
	defer func() {
		bifrost.observeSessionOutcome(ctx, requested, served, servedFallback, directKey, bifrostErr)
	}()
	if continuation == nil && !transportRouted {
		stampRequestedRoute(ctx, requested)
	}

	// Reset first on turn 1 so a reused caller context starts clean. A later agent turn
	// keeps turn 1's totals so earlier turns' provider time is not counted as overhead.
	if continuation == nil {
		ctx.ResetUpstreamLatency()
		// Whole-request start for top-down overhead (total minus upstream). On ctx so
		// tryRequest can stamp the response before post-hooks, where logging reads it.
		ctx.SetValue(schemas.BifrostContextKeyRequestStartTime, time.Now())
	}
	var deliveryAbandoned bool
	// Backstop for the returned body if a post-hook replaced the response.
	defer func() {
		if !deliveryAbandoned {
			ctx.StampUpstreamLatency()
		}
		populateLatencyExtraFields(ctx, resp)
	}()

	if continuation != nil && continuation.Provider != "" && continuation.Model != "" {
		resp, bifrostErr = bifrost.continueOnServedRoute(ctx, req, continuation, &deliveryAbandoned)
		if bifrostErr == nil {
			served = &schemas.Route{Provider: continuation.Provider, Model: continuation.Model}
			servedFallback = continuation.IsFallback
		}
		return resp, bifrostErr
	}

	// Try the primary provider first
	ctx.SetValue(schemas.BifrostContextKeyFallbackIndex, 0)
	// Ensure request ID is set in context before PreHooks
	if _, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string); !ok {
		requestID := uuid.New().String()
		ctx.SetValue(schemas.BifrostContextKeyRequestID, requestID)
	}
	// "handle-setup" overhead phase: model-catalog publish + the pre-request hook
	// pipeline glue. Per-plugin work nests as its own spans; this bucket is the
	// remaining core-side setup.
	setupSpan := bifrost.startCoreSpan(ctx, "handle-setup")

	// Expose the model catalog to plugins (ctx.GetModelInfo / ctx.CalculateCost)
	// before any hook runs.
	bifrost.setModelCatalogOnContext(ctx)

	// PreRequestHook: once-per-request phase where plugins decide provider/model/fallbacks
	// (and may mutate other request fields). Mutations commit to req and are observed by
	// all downstream phases and fallbacks. Plugin errors are non-blocking (logged + skipped).
	preReqPipeline := bifrost.getPluginPipeline()
	preReqPipeline.RunPreRequestHooks(ctx, req)
	bifrost.releasePluginPipeline(preReqPipeline)
	provider, _, _ = req.GetRequestFields()
	bifrost.attachOpenAIQuotaGuard(ctx, provider, false)
	// The session has the last word on the chain the hooks produced.
	bifrost.resolveSessionRoute(ctx, requested, req)
	bifrost.endCoreSpan(setupSpan)
	// "miscellaneous" phase: pre-dispatch glue (field re-read + validation) on no other
	// span. Closed before tryRequest so pipeline-pre stays a separate bucket.
	preDispatchSpan := bifrost.startCoreSpan(ctx, "miscellaneous")
	// Re-read after PreRequestHook — provider/model/fallbacks may have changed.
	provider, model, fallbacks = req.GetRequestFields()
	// Empty provider/model after PreRequestHook means no plugin
	// could pick a provider for this model — the caller's input is unresolvable.
	validateErr := validateRequestAfterPreRequestHooks(req)
	bifrost.endCoreSpan(preDispatchSpan)
	if validateErr != nil {
		// Returning before tryRequest skips the downstream log drain, so flush
		// any PreRequestHook-emitted plugin logs here.
		flushPluginLogs(ctx)
		validateErr.PopulateExtraFields(req.RequestType, provider, model, model)
		return nil, validateErr
	}

	bifrost.logger.Debug("primary provider %s with model %s and %d fallbacks", provider, model, len(fallbacks))

	primaryResult, primaryErr := bifrost.tryRequest(ctx, req, &deliveryAbandoned)
	primaryHeaders, _ := ctx.Value(schemas.BifrostContextKeyProviderResponseHeaders).(map[string]string)
	if primaryErr != nil {
		// GetErrorString, not %v on the error itself: BifrostError.String marshals the
		// whole struct, and ExtraFields.RawRequest/RawResponse carry the outbound provider
		// payload, which holds the Authorization header, or the ?key=<api-key> query
		// param on Vertex/Gemini. Debug logs are not a place to put credentials.
		bifrost.logger.Debug("primary provider %s with model %s returned error: %s", provider, model, primaryErr.GetErrorString())
		if len(fallbacks) > 0 {
			bifrost.logger.Debug("check if we should try %d fallbacks", len(fallbacks))
		}
	}

	// Policy remains terminal even when post-hooks were skipped.
	if primaryErr != nil && schemas.IsOpenAIQuotaProtected(ctx) {
		primaryErr.AllowFallbacks = schemas.Ptr(false)
	}
	// Check if we should proceed with fallbacks
	shouldTryFallbacks := bifrost.shouldTryFallbacks(ctx, req, primaryErr)
	if !shouldTryFallbacks {
		if primaryErr == nil {
			served = &schemas.Route{Provider: provider, Model: model}
		}
		return primaryResult, primaryErr
	}

	// Core is about to make routing decisions of its own (fallback transitions)
	// — record it on the request's used-engines list so the audit trail closes
	// the loop on whatever plugin-level engine selected the primary upstream.
	schemas.AppendToContextList(ctx, schemas.BifrostContextKeyRoutingEnginesUsed, schemas.RoutingEngineCore)
	ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelInfo, fmt.Sprintf("Primary %s/%s failed (%s); evaluating %d configured fallback(s)", provider, model, routingErrorSummary(primaryErr), len(fallbacks)))

	// Tracks the most recent failure so each fallback transition log carries
	// the error that triggered it (primary error for the first iteration, the
	// prior fallback's error for subsequent iterations).
	lastErr := primaryErr
	// What became of each fallback, for the primary's error should the whole chain fail.
	var fallbackAttempts []schemas.FallbackAttempt

	// Try fallbacks in order
	for i, fallback := range fallbacks {
		if checkClientDisconnect(ctx) {
			break
		}
		ctx.SetValue(schemas.BifrostContextKeyFallbackIndex, i+1)
		bifrost.logger.Debug("trying fallback provider %s with model %s", fallback.Provider, fallback.Model)
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelInfo, fmt.Sprintf("Trying fallback %d/%d: %s/%s (previous attempt failed: %s)", i+1, len(fallbacks), fallback.Provider, fallback.Model, routingErrorSummary(lastErr)))
		ctx.SetValue(schemas.BifrostContextKeyFallbackRequestID, uuid.New().String())
		clearCtxForFallback(ctx)
		// Re-pin after the clear: RunPreRequestHooks, which commits a target's pin, runs once per request, not per fallback.
		if keyID := strings.TrimSpace(fallback.KeyID); keyID != "" {
			ctx.SetFallbackPinnedAPIKeyID(keyID)
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelInfo, fmt.Sprintf("Fallback %d/%d pinned to provider key %s", i+1, len(fallbacks), keyID))
		}

		// Start span for fallback attempt
		tracer := bifrost.getTracer()
		spanCtx, handle := tracer.StartSpan(ctx, fmt.Sprintf("fallback.%s.%s", fallback.Provider, fallback.Model), schemas.SpanKindFallback)
		tracer.SetAttribute(handle, schemas.AttrProviderName, schemas.OTelProviderName(fallback.Provider))
		tracer.SetAttribute(handle, schemas.AttrBifrostProviderName, string(fallback.Provider)) // raw Bifrost short name, mirrors canonical gen_ai.provider.name
		tracer.SetAttribute(handle, schemas.AttrRequestModel, fallback.Model)
		tracer.SetAttribute(handle, "fallback.index", i+1)
		ctx.SetValue(schemas.BifrostContextKeySpanID, spanCtx.Value(schemas.BifrostContextKeySpanID))

		fallbackReq := bifrost.prepareFallbackRequest(req, fallback)
		if fallbackReq == nil {
			bifrost.logger.Debug("fallback provider %s with model %s is nil", fallback.Provider, fallback.Model)
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelWarn, fmt.Sprintf("Fallback %s/%s skipped: missing provider config or unsupported request type", fallback.Provider, fallback.Model))
			fallbackAttempts = append(fallbackAttempts, fallbackAttemptOf(fallback, nil))
			tracer.SetAttribute(handle, "error", "fallback request preparation failed")
			tracer.EndSpan(handle, schemas.SpanStatusError, "fallback request preparation failed")
			continue
		}

		// Try the fallback provider
		result, fallbackErr := bifrost.tryRequest(ctx, fallbackReq, &deliveryAbandoned)
		// Layer on Primary/IsFallback — the per-attempt code populates only
		// attempt-level RoutingInfo (Provider/Model/Key/ResolvedKeyAlias);
		// fallback-relative signals belong to the orchestrator scope.
		result.SetFallbackRoutingInfo(provider, model)
		fallbackErr.SetFallbackRoutingInfo(provider, model)
		if fallbackErr == nil {
			bifrost.logger.Debug("successfully used fallback provider %s with model %s", fallback.Provider, fallback.Model)
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelInfo, fmt.Sprintf("Request served by fallback %s/%s (attempt %d/%d)", fallback.Provider, fallback.Model, i+1, len(fallbacks)))
			tracer.EndSpan(handle, schemas.SpanStatusOk, "")
			served = &schemas.Route{Provider: fallback.Provider, Model: fallback.Model}
			servedFallback = true
			return result, nil
		}

		// End span with error status
		if fallbackErr.Error != nil {
			tracer.SetAttribute(handle, "error", fallbackErr.Error.Message)
		}
		tracer.EndSpan(handle, schemas.SpanStatusError, "fallback failed")

		// Check if we should continue with more fallbacks
		if !bifrost.shouldContinueWithFallbacks(fallback, fallbackErr) {
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelError, fmt.Sprintf("Fallback %s/%s failed (%s); halting further fallbacks", fallback.Provider, fallback.Model, routingErrorSummary(fallbackErr)))
			return nil, fallbackErr
		}

		lastErr = fallbackErr
		fallbackAttempts = append(fallbackAttempts, fallbackAttemptOf(fallback, fallbackErr))
	}

	ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelError, fmt.Sprintf("All %d fallback(s) exhausted; returning primary error (%s)", len(fallbacks), routingErrorSummary(primaryErr)))
	// All providers failed, return the original error, with the provider headers it came with
	restoreProviderResponseHeaders(ctx, primaryHeaders)
	// The caller sees only the primary's error, so it carries the fallbacks' outcomes: one refused
	// before reaching its provider would otherwise look like a fallback that never ran (#3261).
	// A copy carries them, because a post-hook may still hold primaryErr (raw logging serializes it
	// on another goroutine), and writing to it here would race that read.
	exhaustedErr := *primaryErr
	exhaustedErr.ExtraFields.FallbackAttempts = fallbackAttempts
	return nil, &exhaustedErr
}

// continueOnServedRoute sends a later turn of an MCP agent loop to the provider/model that
// served the loop's first turn. Routing already ran for this request on turn 1, so the
// PreRequestHooks (model routers, load balancing, catalog resolution) and session routing are
// not run again and no fallback chain is tried: re-running them would route the rewritten
// model a second time, and a primary that turn 1 fell back from would be retried, failing or
// answering from a different model mid-conversation. Key pins committed on turn 1 are still on
// the context and apply as they did then. PreLLMHooks run as on every attempt.
//
// When turn 1 was served by a fallback, the turn keeps that fallback's index and identity, and
// gets its own fallback request ID so it is logged as its own attempt rather than over turn 1's.
func (bifrost *Bifrost) continueOnServedRoute(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, servedRoute *schemas.RoutingInfo, deliveryAbandoned *bool) (*schemas.BifrostResponse, *schemas.BifrostError) {
	if !servedRoute.IsFallback {
		ctx.SetValue(schemas.BifrostContextKeyFallbackIndex, 0)
	} else {
		if fallbackIndex, _ := ctx.Value(schemas.BifrostContextKeyFallbackIndex).(int); fallbackIndex <= 0 {
			ctx.SetValue(schemas.BifrostContextKeyFallbackIndex, 1)
		}
		ctx.SetValue(schemas.BifrostContextKeyFallbackRequestID, uuid.New().String())
	}
	if _, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string); !ok {
		ctx.SetValue(schemas.BifrostContextKeyRequestID, uuid.New().String())
	}
	bifrost.setModelCatalogOnContext(ctx)
	req.SetProvider(servedRoute.Provider)
	req.SetModel(servedRoute.Model)
	req.SetFallbacks(nil)
	ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelInfo, fmt.Sprintf("MCP agent continuation pinned to %s/%s, the route that served the first turn", servedRoute.Provider, servedRoute.Model))

	result, bifrostErr := bifrost.tryRequest(ctx, req, deliveryAbandoned)
	if servedRoute.IsFallback {
		var primaryProvider schemas.ModelProvider
		var primaryModel string
		if servedRoute.PrimaryProvider != nil {
			primaryProvider = *servedRoute.PrimaryProvider
		}
		if servedRoute.PrimaryModel != nil {
			primaryModel = *servedRoute.PrimaryModel
		}
		result.SetFallbackRoutingInfo(primaryProvider, primaryModel)
		bifrostErr.SetFallbackRoutingInfo(primaryProvider, primaryModel)
	}
	return result, bifrostErr
}

// handleStreamRequest handles the stream request to the provider based on the request type
// It handles plugin hooks, request validation, response processing, and fallback providers.
// If the primary provider fails, it will try each fallback provider in order until one succeeds.
// It is the wrapper for all streaming public API methods.
func (bifrost *Bifrost) handleStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (stream chan *schemas.BifrostStreamChunk, bifrostErr *schemas.BifrostError) {
	defer bifrost.releaseBifrostRequest(req)
	provider, model, fallbacks := req.GetRequestFields()

	// Derive an isolated request context anchored to instance shutdown when omitted.
	ctx, cancelCtx := bifrost.newRequestContext(ctx)
	if cancelCtx != nil {
		defer func() {
			if stream == nil {
				cancelCtx()
				return
			}
			// Release the internally owned cancellation watcher once the output stream finishes.
			wrapped := make(chan *schemas.BifrostStreamChunk, cap(stream))
			rawStream := stream
			stream = wrapped
			onDone := bifrost.streamForwarderDoneHook
			go func() {
				defer func() {
					cancelCtx()
					close(wrapped)
					if onDone != nil {
						onDone()
					}
				}()
				for {
					if ctx.Err() != nil {
						return
					}
					var chunk *schemas.BifrostStreamChunk
					var ok bool
					select {
					case <-ctx.Done():
						return
					case chunk, ok = <-rawStream:
						if !ok {
							return
						}
					}
					select {
					case wrapped <- chunk:
					case <-ctx.Done():
						return
					}
				}
			}()
		}()
	}
	bifrost.attachOpenAIQuotaGuard(ctx, provider, true)

	// What the caller asked for, before any hook rewrites it: the name under which a session
	// remembers where these requests were served. Reported back with how the request ended.
	requested := schemas.Route{Provider: provider, Model: model}
	// A transport that already ran the hooks (Bifrost.RunPreRequestHooks, e.g. the WebSocket
	// Responses HTTP bridge) stamped the caller's route before they rewrote it; keep that one.
	transportRouted := ctx.PreRequestHooksDone()
	if transportRouted {
		requested = requestedRouteFromContext(ctx)
	}
	// Read now: the first fallback clears a direct key from the context.
	_, directKey := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key)
	var served *schemas.Route
	servedFallback := false
	defer func() {
		bifrost.observeSessionOutcome(ctx, requested, served, servedFallback, directKey, bifrostErr)
	}()
	if !transportRouted {
		stampRequestedRoute(ctx, requested)
	}

	ctx.ResetUpstreamLatency()
	ctx.ResetStreamOverhead()
	// Whole-request start for overhead on the streaming short-circuit path; the
	// normal path derives its total from the final chunk.
	ctx.SetValue(schemas.BifrostContextKeyRequestStartTime, time.Now())

	// Try the primary provider first
	ctx.SetValue(schemas.BifrostContextKeyFallbackIndex, 0)
	// Ensure request ID is set in context before PreHooks
	if _, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string); !ok {
		requestID := uuid.New().String()
		ctx.SetValue(schemas.BifrostContextKeyRequestID, requestID)
	}
	// Expose the model catalog to plugins (ctx.GetModelInfo / ctx.CalculateCost)
	// before any hook runs.
	bifrost.setModelCatalogOnContext(ctx)

	// PreRequestHook: once-per-request phase. See handleRequest for semantics.
	preReqPipeline := bifrost.getPluginPipeline()
	preReqPipeline.RunPreRequestHooks(ctx, req)
	bifrost.releasePluginPipeline(preReqPipeline)
	provider, _, _ = req.GetRequestFields()
	bifrost.attachOpenAIQuotaGuard(ctx, provider, false)
	// The session has the last word on the chain the hooks produced.
	bifrost.resolveSessionRoute(ctx, requested, req)
	// "miscellaneous" phase: pre-dispatch glue (field re-read + validation) on no other
	// span. Mirrors handleRequest so streaming classifies this cost too.
	preDispatchSpan := bifrost.startCoreSpan(ctx, "miscellaneous")
	// Re-read after PreRequestHook — provider/model/fallbacks may have changed.
	provider, model, fallbacks = req.GetRequestFields()
	// Empty provider after PreRequestHook means no plugin
	// could pick a provider for this model — the caller's input is unresolvable.
	validateErr := validateRequestAfterPreRequestHooks(req)
	bifrost.endCoreSpan(preDispatchSpan)
	if validateErr != nil {
		// Returning before tryStreamRequest skips the downstream log drain, so
		// flush any PreRequestHook-emitted plugin logs here.
		flushPluginLogs(ctx)
		validateErr.PopulateExtraFields(req.RequestType, provider, model, model)
		return nil, validateErr
	}

	bifrost.logger.Debug("primary provider %s with model %s and %d fallbacks", provider, model, len(fallbacks))

	// TTFT deadline: every attempt but the last gets it, so a slow provider hands
	// over to the next fallback while the last one always runs to an answer.
	firstTokenTimeout, _ := ctx.Value(schemas.BifrostContextKeyStreamFirstTokenTimeout).(time.Duration)
	attemptFirstTokenTimeout := func(hasLaterFallback bool) time.Duration {
		if !hasLaterFallback || firstTokenTimeout <= 0 {
			return 0
		}
		return firstTokenTimeout
	}

	primaryResult, primaryErr := bifrost.tryStreamRequest(ctx, req, attemptFirstTokenTimeout(len(fallbacks) > 0))
	primaryHeaders, _ := ctx.Value(schemas.BifrostContextKeyProviderResponseHeaders).(map[string]string)
	if primaryErr != nil {
		// GetErrorString, not %v on the error itself: BifrostError.String marshals the
		// whole struct, and ExtraFields.RawRequest/RawResponse carry the outbound provider
		// payload, which holds the Authorization header, or the ?key=<api-key> query
		// param on Vertex/Gemini. Debug logs are not a place to put credentials.
		bifrost.logger.Debug("primary provider %s with model %s returned error: %s", provider, model, primaryErr.GetErrorString())
		if len(fallbacks) > 0 {
			bifrost.logger.Debug("check if we should try %d fallbacks", len(fallbacks))
		}
	}

	// Policy remains terminal even when post-hooks were skipped.
	if primaryErr != nil && schemas.IsOpenAIQuotaProtected(ctx) {
		primaryErr.AllowFallbacks = schemas.Ptr(false)
	}
	// Check if we should proceed with fallbacks
	shouldTryFallbacks := bifrost.shouldTryFallbacks(ctx, req, primaryErr)
	if !shouldTryFallbacks {
		if primaryErr == nil {
			served = &schemas.Route{Provider: provider, Model: model}
		}
		return primaryResult, primaryErr
	}

	// Mirror handleRequest: register core on the engines-used list and post
	// the primary-failure entry to the routing engine log trail before
	// iterating fallbacks. See handleRequest for the rationale.
	schemas.AppendToContextList(ctx, schemas.BifrostContextKeyRoutingEnginesUsed, schemas.RoutingEngineCore)
	ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelInfo, fmt.Sprintf("Primary %s/%s failed (%s); evaluating %d configured fallback(s)", provider, model, routingErrorSummary(primaryErr), len(fallbacks)))

	lastErr := primaryErr
	// What became of each fallback, for the primary's error should the whole chain fail.
	var fallbackAttempts []schemas.FallbackAttempt

	// Try fallbacks in order
	for i, fallback := range fallbacks {
		if checkClientDisconnect(ctx) {
			break
		}
		ctx.SetValue(schemas.BifrostContextKeyFallbackIndex, i+1)
		ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelInfo, fmt.Sprintf("Trying fallback %d/%d: %s/%s (previous attempt failed: %s)", i+1, len(fallbacks), fallback.Provider, fallback.Model, routingErrorSummary(lastErr)))
		ctx.SetValue(schemas.BifrostContextKeyFallbackRequestID, uuid.New().String())
		clearCtxForFallback(ctx)
		// Re-pin after the clear: RunPreRequestHooks, which commits a target's pin, runs once per request, not per fallback.
		if keyID := strings.TrimSpace(fallback.KeyID); keyID != "" {
			ctx.SetFallbackPinnedAPIKeyID(keyID)
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelInfo, fmt.Sprintf("Fallback %d/%d pinned to provider key %s", i+1, len(fallbacks), keyID))
		}

		// Start span for fallback attempt
		tracer := bifrost.getTracer()
		spanCtx, handle := tracer.StartSpan(ctx, fmt.Sprintf("fallback.%s.%s", fallback.Provider, fallback.Model), schemas.SpanKindFallback)
		tracer.SetAttribute(handle, schemas.AttrProviderName, schemas.OTelProviderName(fallback.Provider))
		tracer.SetAttribute(handle, schemas.AttrBifrostProviderName, string(fallback.Provider)) // raw Bifrost short name, mirrors canonical gen_ai.provider.name
		tracer.SetAttribute(handle, schemas.AttrRequestModel, fallback.Model)
		tracer.SetAttribute(handle, "fallback.index", i+1)
		ctx.SetValue(schemas.BifrostContextKeySpanID, spanCtx.Value(schemas.BifrostContextKeySpanID))

		fallbackReq := bifrost.prepareFallbackRequest(req, fallback)
		if fallbackReq == nil {
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelWarn, fmt.Sprintf("Fallback %s/%s skipped: missing provider config or unsupported request type", fallback.Provider, fallback.Model))
			fallbackAttempts = append(fallbackAttempts, fallbackAttemptOf(fallback, nil))
			tracer.SetAttribute(handle, "error", "fallback request preparation failed")
			tracer.EndSpan(handle, schemas.SpanStatusError, "fallback request preparation failed")
			continue
		}

		// Try the fallback provider
		result, fallbackErr := bifrost.tryStreamRequest(ctx, fallbackReq, attemptFirstTokenTimeout(i < len(fallbacks)-1))
		// Layer on Primary/IsFallback on errors. For the success case the
		// result is a chan of stream chunks emitted asynchronously — those
		// chunks already carry per-attempt RoutingInfo populated upstream,
		// but Primary/IsFallback aren't reachable from here without wrapping
		// the channel. See SetFallbackRoutingInfo doc.
		fallbackErr.SetFallbackRoutingInfo(provider, model)
		if fallbackErr == nil {
			// Layer Primary/IsFallback onto the ctx-stashed RoutingInfo (mirrors
			// SetFallbackRoutingInfo) — chunks can't carry it (see above), but the
			// transport's pre-stream response headers can. Use SetRoutingInfoSnapshot
			// (bypasses the restricted-writes guard) so this write isn't dropped when it
			// races the streaming response's async per-chunk post-hooks.
			if ri, ok := ctx.Value(schemas.BifrostContextKeyRoutingInfo).(schemas.RoutingInfo); ok {
				ri.IsFallback = true
				if provider != "" {
					ri.PrimaryProvider = Ptr(provider)
				}
				if model != "" {
					ri.PrimaryModel = Ptr(model)
				}
				ctx.SetRoutingInfoSnapshot(ri)
			}
			bifrost.logger.Debug("successfully used fallback provider %s with model %s", fallback.Provider, fallback.Model)
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelInfo, fmt.Sprintf("Request served by fallback %s/%s (attempt %d/%d)", fallback.Provider, fallback.Model, i+1, len(fallbacks)))
			tracer.EndSpan(handle, schemas.SpanStatusOk, "")
			served = &schemas.Route{Provider: fallback.Provider, Model: fallback.Model}
			servedFallback = true
			return result, nil
		}

		// End span with error status
		if fallbackErr.Error != nil {
			tracer.SetAttribute(handle, "error", fallbackErr.Error.Message)
		}
		tracer.EndSpan(handle, schemas.SpanStatusError, "fallback failed")

		// Check if we should continue with more fallbacks
		if !bifrost.shouldContinueWithFallbacks(fallback, fallbackErr) {
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelError, fmt.Sprintf("Fallback %s/%s failed (%s); halting further fallbacks", fallback.Provider, fallback.Model, routingErrorSummary(fallbackErr)))
			return nil, fallbackErr
		}

		lastErr = fallbackErr
		fallbackAttempts = append(fallbackAttempts, fallbackAttemptOf(fallback, fallbackErr))
	}

	ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelError, fmt.Sprintf("All %d fallback(s) exhausted; returning primary error (%s)", len(fallbacks), routingErrorSummary(primaryErr)))
	// All providers failed, return the original error, with the provider headers it came with
	restoreProviderResponseHeaders(ctx, primaryHeaders)
	// The caller sees only the primary's error, so it carries the fallbacks' outcomes: one refused
	// before reaching its provider would otherwise look like a fallback that never ran (#3261).
	// A copy carries them, because a post-hook may still hold primaryErr (raw logging serializes it
	// on another goroutine), and writing to it here would race that read.
	exhaustedErr := *primaryErr
	exhaustedErr.ExtraFields.FallbackAttempts = fallbackAttempts
	return nil, &exhaustedErr
}

// tryRequest is a generic function that handles common request processing logic
// It consolidates queue setup, plugin pipeline execution, enqueue logic, and response handling
func (bifrost *Bifrost) tryRequest(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, deliveryAbandoned *bool) (*schemas.BifrostResponse, *schemas.BifrostError) {
	// Each attempt gets its own log row; mark where its window begins.
	ctx.MarkAttemptStart()
	provider, model, _ := req.GetRequestFields()
	pq, err := bifrost.getProviderQueue(provider)
	if err != nil {
		bifrostErr := newBifrostError(err)
		bifrostErr.PopulateExtraFields(req.RequestType, provider, model, model)
		return nil, bifrostErr
	}

	// Add MCP tools to request if MCP is configured and requested.
	// Timed as "miscellaneous": the tool-definition merge sits on no other span.
	if bifrost.mcpManager != nil && req.SafeguardStage() == 0 {
		mcpSpan := bifrost.startCoreSpan(ctx, "miscellaneous")
		req = bifrost.mcpManager.AddToolsToRequest(ctx, req)
		bifrost.endCoreSpan(mcpSpan)
	}

	tracer := bifrost.getTracer()
	if tracer == nil {
		bifrostErr := newBifrostErrorFromMsg("tracer not found in context")
		bifrostErr.PopulateExtraFields(req.RequestType, provider, model, model)
		return nil, bifrostErr
	}

	// Store tracer in context BEFORE calling requestHandler, so streaming goroutines
	// have access to it for completing deferred spans when the stream ends.
	// The streaming goroutine captures the context when it starts, so these values
	// must be set before requestHandler() is called.
	ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)

	// "pipeline-pre" overhead phase: the LLM pre-hook pipeline glue (loop + pool
	// around the per-plugin spans that nest inside it), previously part of the residual.
	prePipeSpan := bifrost.startCoreSpan(ctx, "pipeline-pre")
	pipeline := bifrost.getPluginPipeline()
	defer bifrost.releasePluginPipeline(pipeline)

	// RequestType, Provider, OriginalModelRequested, and ResolvedModelUsed are always
	// overwritten around RunPostLLMHooks — plugin modifications to these 4 fields are
	// no-ops by design; proper request metadata is preserved and tampering is discouraged.
	preReq, shortCircuit, preCount := pipeline.RunLLMPreHooks(ctx, req)
	bifrost.endCoreSpan(prePipeSpan)
	// A plugin's own short-circuit wins; past the pre-hooks, a ListAllModels last-known pass is
	// answered here without a provider call.
	if shortCircuit == nil && preReq != nil {
		if shortCircuit = bifrost.lastKnownListModelsShortCircuit(ctx, preReq); shortCircuit != nil {
			// The listing is the catalog's for the provider the pre-hooks selected, so the
			// response names that provider.
			provider, model, _ = preReq.GetRequestFields()
		}
	}
	if shortCircuit != nil {
		// Handle short-circuit with response (success case)
		if shortCircuit.Response != nil {
			shortCircuit.Response.PopulateExtraFields(req.RequestType, provider, model, model)
			// Cache hit / short-circuit: upstream 0, overhead is the whole request.
			// Stamp before post-hooks for logging.
			populateLatencyExtraFields(ctx, shortCircuit.Response)
			resp, bifrostErr := pipeline.RunPostLLMHooks(ctx, shortCircuit.Response, nil, preCount)
			if bifrostErr != nil {
				bifrostErr.PopulateExtraFields(req.RequestType, provider, model, model)
			} else if resp != nil {
				resp.PopulateExtraFields(req.RequestType, provider, model, model)
			}
			drainAndAttachPluginLogs(ctx)
			bifrostErr = stripClientRawFields(ctx, resp, bifrostErr)
			if bifrostErr != nil {
				return nil, bifrostErr
			}
			return resp, nil
		}
		// Handle short-circuit with error
		if shortCircuit.Error != nil {
			shortCircuit.Error.PopulateExtraFields(req.RequestType, provider, model, model)
			resp, bifrostErr := pipeline.RunPostLLMHooks(ctx, nil, shortCircuit.Error, preCount)
			if bifrostErr != nil {
				bifrostErr.PopulateExtraFields(req.RequestType, provider, model, model)
			} else if resp != nil {
				resp.PopulateExtraFields(req.RequestType, provider, model, model)
			}
			drainAndAttachPluginLogs(ctx)
			bifrostErr = stripClientRawFields(ctx, resp, bifrostErr)
			if bifrostErr != nil {
				return nil, bifrostErr
			}
			return resp, nil
		}
	}
	if preReq == nil {
		bifrostErr := newBifrostErrorFromMsg("bifrost request after plugin hooks cannot be nil")
		bifrostErr.PopulateExtraFields(req.RequestType, provider, model, model)
		return nil, bifrostErr
	}

	// "miscellaneous" phase: field re-read + channel-message setup before enqueue.
	preEnqueueSpan := bifrost.startCoreSpan(ctx, "miscellaneous")
	provider, model, _ = preReq.GetRequestFields()

	msg := bifrost.getChannelMessage(*preReq)
	msg.Context = ctx
	bifrost.endCoreSpan(preEnqueueSpan)

	// Open the queue-wait span; the worker closes it when it dequeues the message.
	startQueueWaitSpan(ctx, tracer, msg)

	// If the queue is closing, check whether the provider was updated (new queue
	// available) or removed. On update, transparently re-route to the new queue
	// so in-flight producers don't get spurious errors. On removal, error out.
	//
	// Use a direct sync.Map lookup instead of getProviderQueue to avoid the
	// lazy-creation path: getProviderQueue can resurrect a provider that was
	// just removed by RemoveProvider if the account config still exists.
	if pq.isClosing() {
		var reroutedPq *ProviderQueue
		if val, ok := bifrost.requestQueues.Load(provider); ok {
			if candidate := val.(*ProviderQueue); candidate != pq && !candidate.isClosing() {
				reroutedPq = candidate
			}
		}
		if reroutedPq == nil {
			return bifrost.rejectUnqueuedRequest(ctx, pipeline, preCount, msg, req.RequestType, provider, model, newBifrostErrorFromMsg("provider is shutting down"))
		}
		pq = reroutedPq
	}

	// Use select with done channel to detect shutdown during send
	select {
	case pq.queue <- msg:
		// Message was sent successfully
	case <-pq.done:
		return bifrost.rejectUnqueuedRequest(ctx, pipeline, preCount, msg, req.RequestType, provider, model, newBifrostErrorFromMsg("provider is shutting down"))
	case <-ctx.Done():
		return bifrost.rejectUnqueuedRequest(ctx, pipeline, preCount, msg, req.RequestType, provider, model, newBifrostCtxDoneError(ctx, "while waiting for queue space"))
	default:
		if bifrost.dropExcessRequests.Load() {
			bifrost.logger.Warn("request dropped: queue is full, please increase the queue size or set dropExcessRequests to false")
			return bifrost.rejectUnqueuedRequest(ctx, pipeline, preCount, msg, req.RequestType, provider, model, newBifrostQueueFullError())
		}
		// Re-check closing flag before blocking send (lock-free atomic check)
		if pq.isClosing() {
			return bifrost.rejectUnqueuedRequest(ctx, pipeline, preCount, msg, req.RequestType, provider, model, newBifrostErrorFromMsg("provider is shutting down"))
		}
		select {
		case pq.queue <- msg:
			// Message was sent successfully
		case <-pq.done:
			return bifrost.rejectUnqueuedRequest(ctx, pipeline, preCount, msg, req.RequestType, provider, model, newBifrostErrorFromMsg("provider is shutting down"))
		case <-ctx.Done():
			return bifrost.rejectUnqueuedRequest(ctx, pipeline, preCount, msg, req.RequestType, provider, model, newBifrostCtxDoneError(ctx, "while waiting for queue space"))
		}
	}

	var result *schemas.BifrostResponse
	var resp *schemas.BifrostResponse
	pluginCount := len(*bifrost.llmPlugins.Load())
	// onResult / onError finish a terminal value: the normal receive path, and the
	// path tryRequest takes on ctx.Done when the worker has already claimed delivery.
	onResult := func(result *schemas.BifrostResponse) (*schemas.BifrostResponse, *schemas.BifrostError) {
		// Worker->caller goroutine-hop latency: measure the instant we receive so the
		// breakdown carves this scheduling gap out of the residual into "worker-handoff".
		if !msg.sentAt.IsZero() {
			msg.Context.StampWorkerHandoff(time.Since(msg.sentAt))
		}
		// "pipeline-post" overhead phase: everything from here to return (latency stamp,
		// post-hook pipeline glue, raw-field stripping, message release). The defer is
		// function-scoped and this case ends by returning, so it times exactly the post
		// block; per-plugin post-hook spans nest inside and subtract out.
		if ph := bifrost.startCoreSpan(msg.Context, "pipeline-post"); ph.h != nil {
			defer bifrost.endCoreSpan(ph)
		}
		// Accumulator is complete once the provider returns; stamp before post-hooks
		// so logging reads it off ExtraFields.
		populateLatencyExtraFields(msg.Context, result)
		resp, bifrostErr := pipeline.RunPostLLMHooks(msg.Context, result, nil, pluginCount)
		if bifrostErr != nil {
			bifrostErr.PopulateExtraFields(req.RequestType, provider, model, model)
		} else if resp != nil {
			resp.PopulateExtraFields(req.RequestType, provider, model, model)
		}
		drainAndAttachPluginLogs(msg.Context)
		if bifrostErr != nil {
			bifrost.releaseChannelMessage(msg)
			// A post-hook can turn the reply into an error; strip it like any other.
			bifrostErr = stripClientRawFields(ctx, nil, bifrostErr)
			return nil, bifrostErr
		}
		bifrost.releaseChannelMessage(msg)
		// Strip raw fields that were captured for logging but should not reach the client.
		stripClientRawFields(ctx, resp, nil)
		return resp, nil
	}
	onError := func(bifrostErrVal schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		bifrostErrPtr := &bifrostErrVal
		// Worker->caller goroutine-hop latency on the error path too.
		if !msg.sentAt.IsZero() {
			msg.Context.StampWorkerHandoff(time.Since(msg.sentAt))
		}
		// "pipeline-post" overhead phase on the error path (see the success case above).
		if ph := bifrost.startCoreSpan(msg.Context, "pipeline-post"); ph.h != nil {
			defer bifrost.endCoreSpan(ph)
		}
		resp, bifrostErrPtr = pipeline.RunPostLLMHooks(msg.Context, nil, bifrostErrPtr, pluginCount)
		if bifrostErrPtr != nil {
			bifrostErrPtr.PopulateExtraFields(req.RequestType, provider, model, model)
		} else if resp != nil {
			resp.PopulateExtraFields(req.RequestType, provider, model, model)
		}
		drainAndAttachPluginLogs(msg.Context)
		bifrost.releaseChannelMessage(msg)
		// Strip raw fields on error path too.
		bifrostErrPtr = stripClientRawFields(ctx, resp, bifrostErrPtr)
		if bifrostErrPtr != nil {
			return nil, bifrostErrPtr
		}
		return resp, nil
	}
	select {
	case result = <-msg.Response:
		return onResult(result)
	case bifrostErrVal := <-msg.Err:
		return onError(bifrostErrVal)
	case <-ctx.Done():
		if !msg.abandonDelivery() {
			// The worker claimed delivery first: the value is in (or about to enter)
			// the buffer and nobody else will read it. Take it and finish normally so
			// it is billed and logged exactly once (#6972). The send is buffered and
			// the worker is committed, so this cannot block.
			select {
			case result = <-msg.Response:
				return onResult(result)
			case bifrostErrVal := <-msg.Err:
				return onError(bifrostErrVal)
			}
		}
		// The worker owns the message and final trace timing. It bills the terminal
		// value when it arrives and returns the message to the pool, so it must not be
		// touched here (releasing it now would let the next request reuse channels
		// the worker is still about to write to). provider and model are the
		// post-hook request's, the target the worker was polling, as on its own errors.
		*deliveryAbandoned = true
		bifrostErr := newBifrostCtxDoneError(ctx, "waiting for provider response")
		bifrostErr.PopulateExtraFields(req.RequestType, provider, model, model)
		return nil, bifrostErr
	}
}

// tryStreamRequest is a generic function that handles common request processing logic
// It consolidates queue setup, plugin pipeline execution, enqueue logic, and response handling
//
// firstTokenTimeout is this attempt's TTFT deadline; 0 disables it.
func (bifrost *Bifrost) tryStreamRequest(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, firstTokenTimeout time.Duration) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	// Each attempt gets its own log row; mark where its window begins.
	ctx.MarkAttemptStart()
	ctx.MarkStreamAttemptStart()
	provider, model, _ := req.GetRequestFields()
	pq, err := bifrost.getProviderQueue(provider)
	if err != nil {
		bifrostErr := newBifrostError(err)
		bifrostErr.PopulateExtraFields(req.RequestType, provider, model, model)
		return nil, bifrostErr
	}

	// Add MCP tools to request if MCP is configured and requested.
	// Timed as "miscellaneous": the tool-definition merge sits on no other span.
	if req.RequestType != schemas.SpeechStreamRequest && req.RequestType != schemas.TranscriptionStreamRequest && bifrost.mcpManager != nil {
		mcpSpan := bifrost.startCoreSpan(ctx, "miscellaneous")
		req = bifrost.mcpManager.AddToolsToRequest(ctx, req)
		bifrost.endCoreSpan(mcpSpan)
	}

	tracer := bifrost.getTracer()
	if tracer == nil {
		bifrostErr := newBifrostErrorFromMsg("tracer not found in context")
		bifrostErr.PopulateExtraFields(req.RequestType, provider, model, model)
		return nil, bifrostErr
	}

	// Store tracer in context BEFORE calling RunLLMPreHooks, so plugins and streaming goroutines
	// have access to it for completing deferred spans when the stream ends.
	// The streaming goroutine captures the context when it starts, so these values
	// must be set before requestHandler() is called.
	ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)

	// Ensure traceID exists so the logging plugin can create a stream accumulator
	// in PreLLMHook and accumulate chunks in PostLLMHook. For HTTP handler requests the
	// tracing middleware already sets this; for WebSocket bridge and Go SDK callers it
	// may be absent.
	if _, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); !ok {
		traceID := tracer.CreateTrace("")
		if traceID != "" {
			ctx.SetValue(schemas.BifrostContextKeyTraceID, traceID)
			// No traceparent on this path, so the exported W3C trace ID equals the store handle.
			ctx.SetValue(schemas.BifrostContextKeyExportTraceID, traceID)
		}
	}

	pipeline := bifrost.getPluginPipeline()
	releasePipeline := true
	defer func() {
		if releasePipeline {
			bifrost.releasePluginPipeline(pipeline)
		}
	}()

	// "pipeline-pre" overhead phase: the LLM pre-hook pipeline glue (loop + pool
	// around the per-plugin spans that nest inside it), mirroring tryRequest.
	prePipeSpan := bifrost.startCoreSpan(ctx, "pipeline-pre")
	// RequestType, Provider, OriginalModelRequested, and ResolvedModelUsed are always
	// overwritten around RunPostLLMHooks — plugin modifications to these 4 fields are
	// no-ops by design; proper request metadata is preserved and tampering is discouraged.
	preReq, shortCircuit, preCount := pipeline.RunLLMPreHooks(ctx, req)
	bifrost.endCoreSpan(prePipeSpan)
	if shortCircuit != nil {
		// A stream's headers are written from the routing info a provider worker records for each
		// attempt, and a plugin's answer runs on no worker. On a fallback the previous attempt's
		// record would still stand and the headers would name the provider that failed, so the
		// answered attempt is recorded here. A primary the plugin answered keeps no record, as before.
		// Not BuildRoutingInfo: it reads the resolved key alias, which on a fallback still holds the
		// failed attempt's, and no provider key served this answer. The target is read from preReq,
		// since a hook that ran before the answering plugin may have moved it.
		if shortCircuit.Response != nil || shortCircuit.Stream != nil {
			if fallbackIndex, _ := ctx.Value(schemas.BifrostContextKeyFallbackIndex).(int); fallbackIndex > 0 {
				answered := schemas.RoutingInfo{Provider: provider, Model: model}
				if preReq != nil {
					answered.Provider, answered.Model, _ = preReq.GetRequestFields()
				}
				answered.ApplyRequestRouting(ctx)
				layerFallbackIdentity(ctx, &answered)
				ctx.SetRoutingInfoSnapshot(answered)
			}
		}
		// Handle short-circuit with response (success case)
		if shortCircuit.Response != nil {
			shortCircuit.Response.PopulateExtraFields(req.RequestType, provider, model, model)
			// Cache hit / short-circuit: upstream 0, overhead is the whole request.
			// Stamp before post-hooks for logging.
			populateLatencyExtraFields(ctx, shortCircuit.Response)
			resp, bifrostErr := pipeline.RunPostLLMHooks(ctx, shortCircuit.Response, nil, preCount)
			if bifrostErr != nil {
				bifrostErr.PopulateExtraFields(req.RequestType, provider, model, model)
			} else if resp != nil {
				resp.PopulateExtraFields(req.RequestType, provider, model, model)
			}
			drainAndAttachPluginLogs(ctx)
			if bifrostErr != nil {
				return nil, bifrostErr
			}
			return newBifrostMessageChan(resp), nil
		}
		// Handle short-circuit with stream
		if shortCircuit.Stream != nil {
			outputStream := make(chan *schemas.BifrostStreamChunk)
			releasePipeline = false // pipeline is released inside the goroutine after stream drains

			// Snapshot RequestType before the closure. The *BifrostRequest is released
			// back to bifrostRequestPool when handleStreamRequest returns (via defer);
			// a concurrent request can reuse it and overwrite RequestType.
			shortCircuitRequestType := req.RequestType
			// Create a post hook runner cause pipeline object is put back in the pool on defer
			pipelinePostHookRunner := func(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				if result != nil {
					result.PopulateExtraFields(shortCircuitRequestType, provider, model, model)
				}
				if err != nil {
					err.PopulateExtraFields(shortCircuitRequestType, provider, model, model)
				}
				resp, bifrostErr := pipeline.RunPostLLMHooks(ctx, result, err, preCount)
				if IsFinalChunk(ctx) {
					drainAndAttachPluginLogs(ctx)
				}
				if bifrostErr != nil {
					bifrostErr.PopulateExtraFields(shortCircuitRequestType, provider, model, model)
					return nil, bifrostErr
				} else if resp != nil {
					resp.PopulateExtraFields(shortCircuitRequestType, provider, model, model)
				}
				return resp, nil
			}

			go func() {
				defer func() {
					drainAndAttachPluginLogs(ctx) // ensure logs are drained even if stream closes without a final chunk
					pipeline.FinalizeStreamingPostHookSpans(ctx)
					bifrost.releasePluginPipeline(pipeline)
				}()
				defer providerUtils.CloseStream(ctx, outputStream)

				for streamMsg := range shortCircuit.Stream {
					if streamMsg == nil {
						continue
					}

					bifrostResponse := &schemas.BifrostResponse{}
					if streamMsg.BifrostTextCompletionResponse != nil {
						bifrostResponse.TextCompletionResponse = streamMsg.BifrostTextCompletionResponse
					}
					if streamMsg.BifrostChatResponse != nil {
						bifrostResponse.ChatResponse = streamMsg.BifrostChatResponse
					}
					if streamMsg.BifrostResponsesStreamResponse != nil {
						bifrostResponse.ResponsesStreamResponse = streamMsg.BifrostResponsesStreamResponse
					}
					if streamMsg.BifrostSpeechStreamResponse != nil {
						bifrostResponse.SpeechStreamResponse = streamMsg.BifrostSpeechStreamResponse
					}
					if streamMsg.BifrostTranscriptionStreamResponse != nil {
						bifrostResponse.TranscriptionStreamResponse = streamMsg.BifrostTranscriptionStreamResponse
					}
					if streamMsg.BifrostImageGenerationStreamResponse != nil {
						bifrostResponse.ImageGenerationStreamResponse = streamMsg.BifrostImageGenerationStreamResponse
					}

					// Run post hooks on the stream message
					processedResponse, processedError := pipelinePostHookRunner(ctx, bifrostResponse, streamMsg.BifrostError)

					// Build the client-facing chunk via the shared helper, which strips raw
					// request/response fields when in logging-only mode without mutating the
					// shared processedResponse or processedError objects.
					streamResponse := providerUtils.BuildClientStreamChunk(ctx, processedResponse, processedError)

					// Guarded send: if the consumer abandons outputStream (client
					// disconnect, ctx cancel), drain the upstream shortCircuit.Stream
					// so its producer can exit cleanly instead of blocking on its send.
					// GateSendChunk routes through the pause/resume gate when a plugin
					// has engaged it; otherwise it's a bare ctx-guarded channel send.
					if !providerUtils.GateSendChunk(ctx, streamResponse, outputStream) {
						for range shortCircuit.Stream {
						}
						return
					}

					// TODO: Release the processed response immediately after use
				}
			}()

			return outputStream, nil
		}
		// Handle short-circuit with error
		if shortCircuit.Error != nil {
			shortCircuit.Error.PopulateExtraFields(req.RequestType, provider, model, model)
			resp, bifrostErr := pipeline.RunPostLLMHooks(ctx, nil, shortCircuit.Error, preCount)
			if bifrostErr != nil {
				bifrostErr.PopulateExtraFields(req.RequestType, provider, model, model)
			} else if resp != nil {
				resp.PopulateExtraFields(req.RequestType, provider, model, model)
			}
			drainAndAttachPluginLogs(ctx)
			if bifrostErr != nil {
				return nil, bifrostErr
			}
			return newBifrostMessageChan(resp), nil
		}
	}
	if preReq == nil {
		bifrostErr := newBifrostErrorFromMsg("bifrost request after plugin hooks cannot be nil")
		bifrostErr.PopulateExtraFields(req.RequestType, provider, model, model)
		return nil, bifrostErr
	}

	// "miscellaneous" phase: field re-read + channel-message setup before enqueue.
	preEnqueueSpan := bifrost.startCoreSpan(ctx, "miscellaneous")
	provider, model, _ = preReq.GetRequestFields()

	msg := bifrost.getChannelMessage(*preReq)
	msg.Context = ctx
	msg.firstTokenTimeout = firstTokenTimeout
	bifrost.endCoreSpan(preEnqueueSpan)

	// Open the queue-wait span; the worker closes it when it dequeues the message.
	startQueueWaitSpan(ctx, tracer, msg)

	// If the queue is closing, check whether the provider was updated (new queue
	// available) or removed. On update, transparently re-route to the new queue
	// so in-flight producers don't get spurious errors. On removal, error out.
	//
	// Use a direct sync.Map lookup instead of getProviderQueue to avoid the
	// lazy-creation path: getProviderQueue can resurrect a provider that was
	// just removed by RemoveProvider if the account config still exists.
	if pq.isClosing() {
		var reroutedPq *ProviderQueue
		if val, ok := bifrost.requestQueues.Load(provider); ok {
			if candidate := val.(*ProviderQueue); candidate != pq && !candidate.isClosing() {
				reroutedPq = candidate
			}
		}
		if reroutedPq == nil {
			return bifrost.rejectUnqueuedStreamRequest(ctx, pipeline, preCount, msg, req.RequestType, provider, model, newBifrostErrorFromMsg("provider is shutting down"))
		}
		pq = reroutedPq
	}

	// Use select with done channel to detect shutdown during send
	select {
	case pq.queue <- msg:
		// Message was sent successfully
	case <-pq.done:
		return bifrost.rejectUnqueuedStreamRequest(ctx, pipeline, preCount, msg, req.RequestType, provider, model, newBifrostErrorFromMsg("provider is shutting down"))
	case <-ctx.Done():
		return bifrost.rejectUnqueuedStreamRequest(ctx, pipeline, preCount, msg, req.RequestType, provider, model, newBifrostCtxDoneError(ctx, "while waiting for queue space"))
	default:
		if bifrost.dropExcessRequests.Load() {
			bifrost.logger.Warn("request dropped: queue is full, please increase the queue size or set dropExcessRequests to false")
			return bifrost.rejectUnqueuedStreamRequest(ctx, pipeline, preCount, msg, req.RequestType, provider, model, newBifrostQueueFullError())
		}
		// Re-check closing flag before blocking send (lock-free atomic check)
		if pq.isClosing() {
			return bifrost.rejectUnqueuedStreamRequest(ctx, pipeline, preCount, msg, req.RequestType, provider, model, newBifrostErrorFromMsg("provider is shutting down"))
		}
		select {
		case pq.queue <- msg:
			// Message was sent successfully
		case <-pq.done:
			return bifrost.rejectUnqueuedStreamRequest(ctx, pipeline, preCount, msg, req.RequestType, provider, model, newBifrostErrorFromMsg("provider is shutting down"))
		case <-ctx.Done():
			return bifrost.rejectUnqueuedStreamRequest(ctx, pipeline, preCount, msg, req.RequestType, provider, model, newBifrostCtxDoneError(ctx, "while waiting for queue space"))
		}
	}

	onStream := func(stream chan *schemas.BifrostStreamChunk) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
		bifrost.releaseChannelMessage(msg)
		return stream, nil
	}
	onError := func(bifrostErrVal schemas.BifrostError) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
		if bifrostErrVal.Error != nil {
			bifrost.logger.Debug("error while executing stream request: %s", bifrostErrVal.Error.Message)
		} else {
			bifrost.logger.Debug("error while executing stream request: %+v", bifrostErrVal)
		}
		if msg.streamPostHooksRan {
			bifrostErrVal.PopulateExtraFields(req.RequestType, provider, model, model)
			bifrost.releaseChannelMessage(msg)
			return nil, &bifrostErrVal
		}
		// Marking final chunk
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		// On error we will complete post-hooks
		recoveredResp, recoveredErr := pipeline.RunPostLLMHooks(ctx, nil, &bifrostErrVal, len(*bifrost.llmPlugins.Load()))
		if recoveredErr != nil {
			recoveredErr.PopulateExtraFields(req.RequestType, provider, model, model)
		} else if recoveredResp != nil {
			recoveredResp.PopulateExtraFields(req.RequestType, provider, model, model)
		}
		drainAndAttachPluginLogs(ctx)
		bifrost.releaseChannelMessage(msg)
		if recoveredErr != nil {
			return nil, recoveredErr
		}
		if recoveredResp != nil {
			return newBifrostMessageChan(recoveredResp), nil
		}
		return nil, &bifrostErrVal
	}
	select {
	case stream := <-msg.ResponseStream:
		return onStream(stream)
	case bifrostErrVal := <-msg.Err:
		return onError(bifrostErrVal)
	case <-ctx.Done():
		if !msg.abandonDelivery() {
			// The worker claimed delivery first, so the value is (or is about to be)
			// buffered and only this side will read it. Same handoff as tryRequest.
			select {
			case stream := <-msg.ResponseStream:
				return onStream(stream)
			case bifrostErrVal := <-msg.Err:
				return onError(bifrostErrVal)
			}
		}
		// Abandoned: the worker now owns the message and ends the request for plugins.
		// Do NOT release it here, see the identical note in tryRequest.
		return nil, newBifrostCtxDoneError(ctx, "while waiting for stream response")
	}
}

// errAllKeysDead is returned by a keyProvider closure when every key in the configured pool
// has been marked permanently dead via deadKeyIDs (or, for a fixed/sticky key, when that key
// is itself dead). executeRequestWithRetries detects this via errors.Is and, when the pool
// died of account-level failures within the configured retry budget, surfaces it as a
// synthetic 502 upstream_credentials_exhausted rather than bubbling the raw 401/403 which
// would falsely suggest the *caller's* Bifrost API key is bad. A key the caller brought itself
// (x-bf-direct-key) keeps the provider's own error, since that key is the caller's. Any other
// error from the keyProvider (custom selector failure, etc.) is propagated unchanged.
var errAllKeysDead = errors.New("all configured keys returned permanent per-key errors")

// errAllKeysFiltered is returned by a keyProvider closure when healthy (non-dead) keys exist but
// the KeyPoolFilter hook suppressed all of them. Unlike errAllKeysDead this is a transient
// condition (the filter/circuit breaker self-heals), so it surfaces as a 503 rather than a 502.
var errAllKeysFiltered = errors.New("all eligible keys are temporarily suppressed by the key pool filter")

// pickFromRotatingPool picks a key for one attempt of a request whose key can rotate: a weighted
// choice among the pool's keys that are neither dead nor already tried this round, through the key
// pool filter. When that leaves nothing, a new round starts over every live key the filter admits,
// since a key rate-limited earlier may have quota again, and usedKeyIDs is cleared for it. It
// returns errAllKeysFiltered when live keys remain but the filter suppressed all of them, and
// errAllKeysDead when none is live.
func (bifrost *Bifrost) pickFromRotatingPool(ctx *schemas.BifrostContext, pool []schemas.Key, provider schemas.ModelProvider, model string, usedKeyIDs, deadKeyIDs map[string]bool) (schemas.Key, error) {
	available := make([]schemas.Key, 0, len(pool))
	for _, k := range pool {
		if deadKeyIDs[k.ID] || usedKeyIDs[k.ID] {
			continue
		}
		available = append(available, k)
	}
	if bifrost.keyPoolFilter != nil {
		if filtered, err := bifrost.keyPoolFilter(ctx, provider, model, available); err != nil {
			bifrost.logger.Warn("key pool filter failed for provider %s, using unfiltered keys: %v", provider, err)
		} else {
			available = filtered
		}
	}
	if len(available) == 0 {
		// No non-dead keys remain in this cycle. If every key has been
		// marked permanently dead, give up — retrying won't help.
		// Otherwise reset usedKeyIDs and start a fresh weighted round
		// across the still-live (non-dead) keys; a previously
		// rate-limited key may have free quota by now.
		for _, k := range pool {
			if !deadKeyIDs[k.ID] {
				available = append(available, k)
			}
		}
		liveCount := len(available) // non-dead keys before the filter runs
		if bifrost.keyPoolFilter != nil {
			if filtered, err := bifrost.keyPoolFilter(ctx, provider, model, available); err != nil {
				bifrost.logger.Warn("key pool filter failed for provider %s, using unfiltered keys: %v", provider, err)
			} else {
				available = filtered
			}
		}
		if len(available) == 0 {
			if liveCount > 0 {
				return schemas.Key{}, fmt.Errorf("%w: provider %s", errAllKeysFiltered, provider)
			}
			return schemas.Key{}, fmt.Errorf("%w: provider %s", errAllKeysDead, provider)
		}
		for id := range usedKeyIDs {
			delete(usedKeyIDs, id)
		}
	}
	return bifrost.keySelector(ctx, available, provider, model)
}

// executeRequestWithRetries is a generic function that handles common request processing logic.
// It consolidates retry logic, backoff calculation, error handling, and key rotation.
// It is not a bifrost method because interface methods in go cannot be generic.
//
// keyProvider, when non-nil, is called on the first attempt and again whenever a per-key error
// triggers a rotation. Failures are classified by ClassifyFailure. It receives two sets of key
// IDs to exclude:
//   - usedKeyIDs: keys that hit a rate limit. When the pool is exhausted of non-dead keys, the
//     provider resets this set and starts a fresh weighted round; a previously rate-limited key
//     may have free quota by then.
//   - deadKeyIDs: keys that hit a permanent per-key failure (a rejected credential, a model the
//     key cannot reach, an exhausted quota, a retired model, a region block). These are NEVER
//     reset within a single request: waiting changes nothing for them. Each such failure also
//     grants one attempt beyond max_retries, so a pool is walked even at the default of 0.
//
// Network/5xx errors reuse the same key since they are transient server issues, not per-key.
// settleAttemptAbort ends one stream attempt's TTFT deadline once its
// first-chunk check has settled, and returns the attempt's error.
//
// A header wait the deadline cut short surfaces from the provider as whatever
// its client made of the closed socket (a network error, or a cancellation on
// net/http). It is relabelled as the TTFT miss it is, so the retry loop stops
// and the next fallback runs. The handle is cleared only now: the first-chunk
// check has waited for a cut-off stream to drain, so no provider goroutine of
// this attempt can still be looking for it.
func settleAttemptAbort(ctx *schemas.BifrostContext, abort *providerUtils.AttemptAbort, bifrostError *schemas.BifrostError, providerKey schemas.ModelProvider, model string) *schemas.BifrostError {
	abort.Disarm()
	ctx.ClearValue(schemas.BifrostContextKeyStreamAttemptAbort)
	if bifrostError == nil || !abort.Fired() {
		return bifrostError
	}
	if !isFirstTokenTimeoutError(bifrostError) {
		bifrostError = providerUtils.NewFirstTokenTimeoutError(abort.Timeout())
	}
	if trail, ok := ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord); ok && len(trail) > 0 {
		reason := schemas.FirstTokenTimeoutErrorCode
		trail[len(trail)-1].FailReason = &reason
		ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, trail)
	}
	ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelWarn, fmt.Sprintf("TTFT timeout: %s/%s produced no first token within %s; cutting off the attempt", providerKey, model, abort.Timeout()))
	return bifrostError
}

// isFirstTokenTimeoutError reports whether err is a TTFT miss.
func isFirstTokenTimeoutError(err *schemas.BifrostError) bool {
	return err != nil && err.Error != nil && err.Error.Code != nil && *err.Error.Code == schemas.FirstTokenTimeoutErrorCode
}

// stampEndedAttempt labels the trail record of an attempt Bifrost itself ended: a timeout (the
// provider's, the request's deadline or a TTFT miss) or the caller cancelling. The retry loop
// stops on these before it classifies, so without this their record says nothing about why the
// attempt ended. A timeout carries FailReason request_timed_out (a TTFT miss keeps the
// ttft_timeout settleAttemptAbort wrote). A cancellation carries none: FailReason is what
// consumers read as "this key failed" (a load balancer counts it against the key, telemetry
// marks the key down), and a caller leaving says nothing about the key. Any other
// error, and a record already classified, is left alone.
func stampEndedAttempt(ctx *schemas.BifrostContext, bifrostError *schemas.BifrostError) {
	class := ClassifyFailure(bifrostError)
	status := 0
	switch class {
	case schemas.FailureClassTimeout:
		status = 504
	case schemas.FailureClassCancelled:
		status = 499
	default:
		return
	}
	trail, ok := ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord)
	if !ok || len(trail) == 0 {
		return
	}
	last := &trail[len(trail)-1]
	if last.FailureClass != "" {
		return
	}
	last.FailureClass = class
	if bifrostError.StatusCode != nil {
		status = *bifrostError.StatusCode
	}
	last.StatusCode = &status
	if class == schemas.FailureClassTimeout && last.FailReason == nil {
		reason := schemas.RequestTimedOut
		last.FailReason = &reason
	}
	ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, trail)
}

// stampEndedStreamAttempt labels the record of a stream attempt that ends after the retry loop has
// returned it: a caller leaving or the request deadline passing once output has flowed reaches only
// the stream's post-hooks, which logging and telemetry read the trail in. While the attempt's TTFT
// abort is still armed the retry loop owns the record: a TTFT cut can surface here first as the
// closed socket's cancellation, and labelling it would freeze it as cancelled before
// settleAttemptAbort calls it the ttft_timeout it is.
func stampEndedStreamAttempt(ctx *schemas.BifrostContext, bifrostError *schemas.BifrostError) {
	if ctx.Value(schemas.BifrostContextKeyStreamAttemptAbort) != nil {
		return
	}
	stampEndedAttempt(ctx, bifrostError)
}

// streamHoldsStartupEvents reports whether a stream attempt's startup events are
// held until real output arrives. Azure and OpenAI upstreams (including custom
// providers built on them, whatever their model ids) and OpenAI models on any
// other host (Bedrock, Bedrock Mantle, Vertex) may emit startup events
// (response.created, in_progress, an empty role delta) before an overload or
// throttle error. An attempt with a TTFT deadline holds them on every provider:
// only real output (text, reasoning, tool calls, audio, images, a finish reason
// or usage) counts as the first token.
func streamHoldsStartupEvents(ctx *schemas.BifrostContext, providerKey schemas.ModelProvider, model string) bool {
	baseProvider := schemas.ResolveBaseProvider(ctx, providerKey)
	return baseProvider == schemas.Azure || baseProvider == schemas.OpenAI ||
		schemas.IsOpenAIModelFamily(ctx, model) || providerUtils.AttemptAbortFromContext(ctx) != nil
}

// readyHeldStreamCommit runs once per stream attempt, on the chunk that commits it. When a
// plugin holds the stream, the pause/resume gate buffers that chunk and the retry loop's
// first-chunk check never sees it, so the transport cannot commit the response or start
// heartbeats; marking the watch ready lets the gate signal the check instead. An ungated stream
// pays only the gated lookup.
func readyHeldStreamCommit(ctx *schemas.BifrostContext) {
	if gated, _ := ctx.Value(schemas.BifrostContextKeyStreamGated).(bool); gated {
		ctx.ReadyStreamCommitWatch()
	}
}

func executeRequestWithRetries[T any](
	ctx *schemas.BifrostContext,
	config *schemas.ProviderConfig,
	requestHandler func(key schemas.Key) (T, *schemas.BifrostError),
	keyProvider func(usedKeyIDs, deadKeyIDs map[string]bool) (schemas.Key, error),
	requestType schemas.RequestType,
	providerKey schemas.ModelProvider,
	model string,
	req *schemas.BifrostRequest,
	logger schemas.Logger,
) (result T, bifrostError *schemas.BifrostError) {
	if refusal := enforceOpenAIQuotaDispatch(ctx, providerKey, requestType); refusal != nil {
		return result, refusal
	}
	var attempts int
	isStreamRequest := IsStreamRequestType(requestType)

	// Emit the terminal routing-engine entry on every return path — including
	// early returns from key-selection failures and tracer-missing — so the
	// audit trail isn't truncated when execution exits before reaching the
	// natural end of the function. Skipped when attempts == 0: the request
	// never crossed core's retry-orchestration boundary, so there's nothing
	// to record.
	// The binding refusal a drop_block retry answered, kept so a retry the host also refuses
	// returns this 400 rather than its own; the flag the retry set is cleared on the way out so
	// a fallback or a reused context starts from the caller's own request.
	var thinkingBindingErr *schemas.BifrostError
	defer func() {
		if thinkingBindingErr != nil {
			ctx.ClearValue(schemas.BifrostContextKeyThinkingDropBlockRetry)
		}
		if attempts <= 0 {
			return
		}
		schemas.AppendToContextList(ctx, schemas.BifrostContextKeyRoutingEnginesUsed, schemas.RoutingEngineCore)
		switch {
		case bifrostError == nil:
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelInfo, fmt.Sprintf("Request to %s/%s succeeded after %d retry attempt(s)", providerKey, model, attempts))
		// Cancellation and timeout are checked before IsBifrostError: a context that
		// ends during the retry backoff (newBifrostCtxDoneError) carries both, and
		// so does a provider header-wait 504; neither is an internal error.
		case bifrostError.Error != nil && bifrostError.Error.Type != nil && *bifrostError.Error.Type == schemas.RequestCancelled:
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelError, fmt.Sprintf("Request to %s/%s cancelled after %d attempt(s)", providerKey, model, attempts))
		case bifrostError.Error != nil && bifrostError.Error.Type != nil && *bifrostError.Error.Type == schemas.RequestTimedOut:
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelError, fmt.Sprintf("Request to %s/%s timed out after %d attempt(s)", providerKey, model, attempts))
		case bifrostError.IsBifrostError:
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelError, fmt.Sprintf("Retries halted for %s/%s after %d attempt(s): internal Bifrost error (%s)", providerKey, model, attempts, routingErrorSummary(bifrostError)))
		default:
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelError, fmt.Sprintf("Retries exhausted for %s/%s after %d attempt(s); last error: %s", providerKey, model, attempts, routingErrorSummary(bifrostError)))
		}
	}()

	var currentKey schemas.Key
	var usedKeyIDs map[string]bool
	var deadKeyIDs map[string]bool
	// The class each dead key died of, so exhaustion can tell an account problem (every
	// credential rejected) from a model or location problem (no key serves it) when
	// choosing what to return, and the last error that was about the model or the
	// request's location rather than the key, which is the one worth returning when both
	// kinds are in the pool.
	var deadKeyClasses map[string]schemas.FailureClass
	var lastModelOrRegionError *schemas.BifrostError
	// Attempts granted for permanent per-key failures, as opposed to the encrypted-
	// reasoning strip: subtracting them from extraAttempts gives the budget the loop
	// would have had without any key walk.
	permanentGrants := 0
	lastWasPerKeyFailure := false
	// True iff the previous attempt failed with a *permanent* per-key error. Used to
	// suppress backoff on the next attempt only when we genuinely rotated to a different
	// credential: a dead key gains nothing from waiting. 429 rotations stay subject to
	// backoff because account-level rate limits share quota across keys.
	lastWasPermanentKeyFailure := false
	// ID of the key used on the previous attempt. Compared against the freshly selected
	// key to confirm an actual credential swap happened before suppressing backoff —
	// after a 429 pool reset, the selector can legitimately re-pick the same key.
	previousKeyID := ""
	// Index in BifrostContextKeyAttemptTrail of an attempt that hit a rate limit and is waiting
	// to learn whether the *next* key selection actually picks a different key. -1 = no pending.
	pendingRotationAttemptIdx := -1
	// Attempts granted outside the configured retry budget. MaxRetries defaults to 0, and
	// two things deserve an attempt regardless of how the budget is tuned: a request that
	// would otherwise die on a rejected encrypted-reasoning replay gets its one stripped
	// attempt, and a permanent per-key failure gets the walk to the next key, since the
	// budget bounds retries against a key that might recover, not the move away from one
	// that never will. The walk is bounded by the pool: the keyProvider reports
	// errAllKeysDead once no key is left.
	extraAttempts := 0
	// True once encrypted_content has been stripped from the request, so the fail-soft
	// fires at most once per request and an upstream that keeps rejecting cannot loop.
	strippedEncryptedContent := false
	// True iff the previous attempt failed on rejected encrypted reasoning and we stripped
	// it. Used to skip backoff: the payload changed, so there is nothing to wait out.
	lastWasEncryptedContentStrip := false
	// True iff the previous attempt was refused as "bound to a different conversation" and the
	// next one goes out with thinking.block_binding "drop_block"; the payload changes, so there
	// is nothing to wait out.
	lastWasThinkingDropBlockRetry := false
	// True once the request was re-sent with the synthetic structured-output tool; granted once.
	forcedStructuredOutputTool := false
	// True iff the previous attempt was a native structured-output request the provider rejected
	// and the next one goes out with the synthetic tool; the payload changes, so there is nothing
	// to wait out.
	lastWasStructuredOutputForceTool := false

	for attempts = 0; attempts <= config.NetworkConfig.MaxRetries+extraAttempts; attempts++ {
		// A client that left while its call was kept running gets no further paid attempt.
		if attempts > 0 && clientDisconnected(ctx) {
			break
		}
		ctx.SetValue(schemas.BifrostContextKeyNumberOfRetries, attempts)

		// Reset the trail on the first attempt so a reused caller context
		// doesn't carry over records from a previous request.
		if keyProvider != nil && attempts == 0 {
			ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, []schemas.KeyAttemptRecord{})
		}

		// Select / rotate key: always on attempt 0, and again when the previous failure was
		// tied to the key itself (rate-limit, auth, billing, or permission error). Transient
		// server errors (5xx, network) keep the same key since they're not per-key problems.
		if keyProvider != nil && (attempts == 0 || lastWasPerKeyFailure) {
			if usedKeyIDs == nil {
				usedKeyIDs = make(map[string]bool)
			}

			// Wrap key selection in a dedicated span so traces show which key was chosen
			// (and when rotation happened). The span is opened before keyProvider is called
			// so selection errors are captured too.
			keyTracer, _ := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer)
			var keySpanCtx context.Context
			var keyHandle schemas.SpanHandle
			if keyTracer != nil {
				keySpanCtx, keyHandle = keyTracer.StartSpan(ctx, "key.selection", schemas.SpanKindInternal)
				keyTracer.SetAttribute(keyHandle, schemas.AttrProviderName, schemas.OTelProviderName(providerKey))
				keyTracer.SetAttribute(keyHandle, schemas.AttrBifrostProviderName, string(providerKey)) // raw Bifrost short name, mirrors canonical gen_ai.provider.name
				keyTracer.SetAttribute(keyHandle, schemas.AttrRequestModel, model)
				if attempts > 0 {
					keyTracer.SetAttribute(keyHandle, schemas.AttrBifrostRetries, attempts)
				}
			}

			selectedKey, err := keyProvider(usedKeyIDs, deadKeyIDs)

			if keyTracer != nil {
				if err != nil {
					keyTracer.SetAttribute(keyHandle, "error", err.Error())
					keyTracer.EndSpan(keyHandle, schemas.SpanStatusError, err.Error())
				} else {
					keyTracer.SetAttribute(keyHandle, "key.id", selectedKey.ID)
					keyTracer.SetAttribute(keyHandle, "key.name", selectedKey.Name)
					keyTracer.EndSpan(keyHandle, schemas.SpanStatusOk, "")
					// Propagate the span context so subsequent spans (llm.call / retry.attempt.N)
					// are correctly linked in the trace hierarchy.
					ctx.SetValue(schemas.BifrostContextKeySpanID, keySpanCtx.Value(schemas.BifrostContextKeySpanID))
				}
			}

			if err != nil {
				var zero T
				// Clear any selected_key_* set by a *previous* attempt: this early return
				// skips the terminal cleanup at the end of the function, and the invariant
				// is that selected_key_id / selected_key_name are populated only on a
				// successful response. Use attempt_trail for failure attribution.
				ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, "")
				ctx.SetValue(schemas.BifrostContextKeySelectedKeyName, "")
				// This attempt never ran: report the retries that did, as the cancellation
				// path does, so number_of_retries counts upstream calls and not the key
				// selection that found nothing left.
				ctx.SetValue(schemas.BifrostContextKeyNumberOfRetries, max(attempts-1, 0))
				// An attempt granted to walk past a dead key exists only to reach another
				// key. When the selection finds none, whether because every key is dead or
				// because the pool filter admits none of the live ones, the last upstream
				// error is the answer, as it was before the walk existed.
				grantedAttempt := attempts > config.NetworkConfig.MaxRetries+extraAttempts-permanentGrants
				// Only collapse into 502 upstream_credentials_exhausted when keyProvider
				// explicitly signals "every key is dead" via the errAllKeysDead sentinel.
				// Any other error (custom selector failure, etc.) propagates unchanged so
				// that a stray selector error doesn't get misreported as exhausted just
				// because *some* keys happened to be dead.
				if errors.Is(err, errAllKeysFiltered) {
					// A model or region error stays what it is, as it does when the pool
					// runs out.
					if lastModelOrRegionError != nil {
						return zero, lastModelOrRegionError
					}
					if grantedAttempt && bifrostError != nil {
						return zero, bifrostError
					}
					statusCode := 503
					errType := "no_eligible_keys"
					return zero, &schemas.BifrostError{
						IsBifrostError: false,
						StatusCode:     &statusCode,
						Type:           &errType,
						Error: &schemas.ErrorField{
							Type:    &errType,
							Message: err.Error(),
						},
					}
				}
				if errors.Is(err, errAllKeysDead) {
					// A key refused for the model (no access, no such deployment, retired)
					// or for the request's location is the fact the caller can act on,
					// whichever key died last: a 404 for a model no key serves must stay a
					// 404, and a region block must come back as the provider sent it.
					// Otherwise every key died of an account-level failure, and within the
					// configured budget that collapses into the synthetic 502, since the
					// raw 401 would falsely blame the caller's own key. A key the caller
					// brought (x-bf-direct-key) is the exception: there the provider's
					// refusal is about the caller's own key, and it stands whatever the budget.
					if lastModelOrRegionError != nil {
						return zero, lastModelOrRegionError
					}
					_, callerKey := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key)
					if (grantedAttempt || callerKey) && bifrostError != nil {
						return zero, bifrostError
					}
					statusCode := 502
					errType := "upstream_credentials_exhausted"
					return zero, &schemas.BifrostError{
						IsBifrostError: false,
						StatusCode:     &statusCode,
						Type:           &errType,
						Error: &schemas.ErrorField{
							Type:    &errType,
							Message: err.Error(),
						},
						ExtraFields: schemas.BifrostErrorExtraFields{
							ErrorType: schemas.ErrorTypeProviderCredentialsExhausted,
						},
					}
				}
				statusCode := 500
				return zero, &schemas.BifrostError{
					IsBifrostError: true,
					StatusCode:     &statusCode,
					Error: &schemas.ErrorField{
						Message: err.Error(),
					},
					ExtraFields: schemas.BifrostErrorExtraFields{
						ErrorType: schemas.ErrorTypeBifrostInternal,
					},
				}
			}
			currentKey = selectedKey
			ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, currentKey.ID)
			ctx.SetValue(schemas.BifrostContextKeySelectedKeyName, currentKey.Name)
			// The key's content-logging decision, for the post-hooks. The stamp merges with any
			// "off" already recorded, so a key this request was already sent on that turned
			// content off is not reopened by a retry onto another key, and it is kept on the
			// failure paths below that clear the selected key.
			if currentKey.DisableContentLogging != nil {
				schemas.StampContentLoggingDecision(ctx, schemas.BifrostContextKeyProviderKeyDisableContentLogging, *currentKey.DisableContentLogging)
			}
		}

		if attempts > 0 {
			// Log retry attempt
			var retryMsg string
			if bifrostError != nil && bifrostError.Error != nil {
				retryMsg = bifrostError.Error.Message
			} else if bifrostError != nil && bifrostError.StatusCode != nil {
				retryMsg = fmt.Sprintf("status=%d", *bifrostError.StatusCode)
				if bifrostError.Type != nil {
					retryMsg += ", type=" + *bifrostError.Type
				}
			}
			// Report the budget including any extra attempt granted by the
			// encrypted-reasoning fail-soft, so the counter never reads "1/0".
			logger.Debug("retrying request (attempt %d/%d) for model %s: %s", attempts, config.NetworkConfig.MaxRetries+extraAttempts, model, retryMsg)

			// Skip backoff only when (a) we genuinely rotated to a different credential AND
			// (b) the previous failure was a *permanent* per-key error (a rejected credential,
			// a model this key cannot reach, an exhausted quota, a region block) where waiting
			// offers nothing against a dead key.
			//
			// Backoff is preserved in every other case:
			//   - 5xx / network retries (same key) — transient upstream issue, classic backoff.
			//   - 429 rotations — account-level rate limits share quota across keys, so the
			//     new key may not have fresh capacity; the backoff lets the quota window slide.
			//   - 429 pool reset that re-picks the same key — no rotation actually happened.
			//   - keyless providers — currentKey.ID stays empty, so keyChanged is false.
			keyChanged := keyProvider != nil && currentKey.ID != previousKeyID

			// Emit a routing-engine log entry for this retry transition so the
			// per-request audit trail records *why* core decided to retry and
			// whether it rotated the credential. routingErrorSummary() omits
			// the upstream message so keys/PII don't leak into the log row.
			// Key.Name is a user-set label (not the secret value) and is safe.
			schemas.AppendToContextList(ctx, schemas.BifrostContextKeyRoutingEnginesUsed, schemas.RoutingEngineCore)
			// Omit the key=... segment for keyless providers, where currentKey is
			// the zero value and the trailing token would render as "same key=".
			keyNote := ""
			if keyProvider != nil {
				rotationNote := "same key"
				if keyChanged {
					rotationNote = "rotated key"
				}
				keyNote = fmt.Sprintf("; %s=%s", rotationNote, currentKey.Name)
			}
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelInfo, fmt.Sprintf("Retry %d/%d for %s/%s (previous attempt failed: %s%s)", attempts, config.NetworkConfig.MaxRetries+extraAttempts, providerKey, model, routingErrorSummary(bifrostError), keyNote))

			// A context that ends before the retry is dispatched ends the loop: the
			// worker is freed and the request ends as a cancellation instead of
			// recording one more attempt on behalf of a caller that has gone (#7035).
			// That holds whether the wait was a backoff or was skipped for a
			// credential swap or a stripped replay.
			ctxEnded := false
			stage := "before retry dispatch"
			if !((lastWasPermanentKeyFailure && keyChanged) || lastWasEncryptedContentStrip || lastWasStructuredOutputForceTool || lastWasThinkingDropBlockRetry) {
				backoff := calculateBackoff(attempts-1, config)
				logger.Debug("sleeping for %s before retry", backoff)
				ctxEnded = waitRetryBackoff(ctx, backoff)
				stage = "during retry backoff"
			} else {
				ctxEnded = ctx.Err() != nil
			}
			if ctxEnded {
				// This retry never ran: report the retries that did.
				ctx.SetValue(schemas.BifrostContextKeyNumberOfRetries, attempts-1)
				bifrostError = newBifrostCtxDoneError(ctx, stage)
				break
			}
			// A kept-alive request can lose its client during backoff without
			// ending its context. Preserve the last failure and its retry count.
			if checkClientDisconnect(ctx) {
				ctx.SetValue(schemas.BifrostContextKeyNumberOfRetries, attempts-1)
				break
			}
		} else if GetIntFromContext(ctx, schemas.BifrostContextKeyFallbackIndex) > 0 && checkClientDisconnect(ctx) {
			// A kept-alive primary can lose its client while the fallback is queued.
			// Completing an in-flight call never authorizes starting another one.
			return result, &schemas.BifrostError{
				IsBifrostError: true, StatusCode: new(499), AllowFallbacks: new(false),
				Error: &schemas.ErrorField{Type: new(schemas.RequestCancelled), Message: "Client disconnected before fallback dispatch", Error: context.Canceled},
			}
		}

		// Append a trail record for every attempt that is actually dispatched (key
		// rotation and same-key retries alike). It sits after the backoff so a request
		// cancelled while waiting to retry does not record an attempt that never ran.
		// Skipped when keyProvider is nil (keyless providers have no key to track).
		// FailReason is populated below once the attempt outcome is known.
		if keyProvider != nil {
			// Resolve any pending rotation marker from the previous failed attempt. Only mark
			// TriggeredRotation=true if the newly selected key differs from the failed one:
			// fixed-key paths return the same key, in which case no rotation actually happened.
			// It is resolved here, after the backoff, so a request cancelled while waiting
			// does not report a rotation whose attempt never ran.
			if pendingRotationAttemptIdx >= 0 {
				if trail, ok := ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord); ok &&
					pendingRotationAttemptIdx < len(trail) &&
					trail[pendingRotationAttemptIdx].KeyID != currentKey.ID {
					trail[pendingRotationAttemptIdx].TriggeredRotation = true
					ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, trail)
				}
				pendingRotationAttemptIdx = -1
			}
			schemas.AppendToContextList(ctx, schemas.BifrostContextKeyAttemptTrail, schemas.KeyAttemptRecord{
				Attempt: attempts,
				KeyID:   currentKey.ID,
				KeyName: currentKey.Name,
			})
		}

		logger.Debug("attempting %s request for provider %s", requestType, providerKey)

		// Start span for LLM call (or retry attempt)
		tracer, ok := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer)
		if !ok || tracer == nil {
			logger.Error("tracer not found in context of executeRequestWithRetries")
			return result, newBifrostErrorFromMsg("tracer not found in context")
		}
		var spanName string
		var spanKind schemas.SpanKind
		otelOp := schemas.OTelOperationName(requestType)
		if attempts > 0 {
			spanName = fmt.Sprintf("retry.attempt.%d", attempts)
			spanKind = schemas.SpanKindRetry
		} else {
			// Span name format per OTel GenAI semconv: "{operation} {model}".
			spanName = fmt.Sprintf("%s %s", otelOp, model)
			spanKind = schemas.SpanKindLLMCall
		}
		spanID, handle := tracer.StartSpanID(ctx, spanName, spanKind)
		// Resolve the span once and write attributes directly. Previously each
		// attribute was a separate tracer.SetAttribute, and every call re-resolved
		// the span (trace lookup + linear span scan over all spans in the trace):
		// ~30 lookups per request. span.SetAttribute is nil-safe, so a nil span
		// (e.g. NoOpTracer) makes the whole block a no-op with no branch here.
		span := tracer.SpanFromHandle(handle)
		span.SetAttribute(schemas.AttrProviderName, schemas.OTelProviderName(providerKey))
		span.SetAttribute(schemas.AttrBifrostProviderName, string(providerKey)) // raw Bifrost short name, mirrors canonical gen_ai.provider.name
		span.SetAttribute(schemas.AttrRequestModel, model)
		span.SetAttribute(schemas.AttrOperationName, otelOp)
		span.SetAttribute(schemas.AttrLegacyRequestType, string(requestType))

		applyContextSpanAttributes(span, ctx)
		span.SetRetries(attempts)

		// Surface caller-supplied extra headers (from x-bf-eh-* and direct-allowlist
		// header forwarding) as span attributes so observability backends see the
		// same set Bifrost forwards to the upstream provider. Credential-bearing values
		// are redacted and the virtual key is dropped; see extraHeaderSpanAttribute.
		exportHeaderAttributes := func(headers map[string][]string) {
			for name, values := range headers {
				if value, export := extraHeaderSpanAttribute(name, values); export {
					// Write via the already-resolved span (C1), not tracer.SetAttribute,
					// which re-resolves the span per call.
					span.SetAttribute(schemas.AttrExtraHeaderPrefix+name, value)
				}
			}
		}
		if extraHeaders, ok := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string); ok {
			exportHeaderAttributes(extraHeaders)
		}
		// The Anthropic OAuth passthrough set no longer reaches ExtraHeaders (only the
		// Anthropic provider forwards it), but the caller metadata it carries — x-app,
		// x-claude-code-session-id, x-stainless-* — is what attribution keys on, and it was
		// traced before the split. Merge it back in so observability is unchanged. Tracing
		// only: this does not put those headers back on any provider request.
		if passthrough, ok := ctx.Value(schemas.BifrostContextKeyPassthroughHeaders).(map[string][]string); ok {
			exportHeaderAttributes(passthrough)
		}

		// Make the LLM call the active span before attribute-population so that phase
		// nests inside it rather than the preceding span (no valueCtx alloc; StartSpanID
		// returned spanID).
		if spanID != "" {
			ctx.SetValue(schemas.BifrostContextKeySpanID, spanID)
		}

		// Populate LLM request attributes (messages, parameters, etc.). Timed as an
		// "attribute-population" span: writing a large prompt's messages onto the span
		// is real, payload-scaled work.
		if req != nil {
			_, attrHandle := tracer.StartSpanID(ctx, "attribute-population", schemas.SpanKindInternal)
			tracer.PopulateLLMRequestAttributes(handle, req)
			tracer.EndSpan(attrHandle, schemas.SpanStatusOk, "")
		}

		// Record stream start time for TTFT calculation (only for streaming requests)
		// This is also used by RunPostLLMHooks to detect streaming mode
		if IsStreamRequestType(requestType) {
			streamStartTime := time.Now()
			ctx.SetValue(schemas.BifrostContextKeyStreamStartTime, streamStartTime)
		}

		// The previous failed stream has drained before reaching this retry; its
		// stream-end markers and accumulated chunks must not leak into this one.
		if isStreamRequest && attempts > 0 {
			providerUtils.ResetStreamAttemptState(ctx)
			if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && traceID != "" {
				tracer.ResetStreamAccumulator(traceID)
			}
		}

		// Register the stream's span before the provider starts: its goroutine counts
		// every chunk against it and completes it, possibly before the first-chunk check
		// below returns (a plugin holding the stream until its last chunk does this).
		if isStreamRequest && handle != nil {
			if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && traceID != "" {
				tracer.StoreDeferredSpan(traceID, handle)
			}
		}

		result, bifrostError = requestHandler(currentKey)

		// Detect errors carried inside HTTP 200 streams before returning success.
		// Checked after requestHandler so the key's resolved alias decides the
		// model family.
		attemptAbort := providerUtils.AttemptAbortFromContext(ctx)
		checkPreamble := isStreamRequest && streamHoldsStartupEvents(ctx, providerKey, model)
		emptyStream := false
		if bifrostError == nil {
			if streamChan, ok := any(result).(chan *schemas.BifrostStreamChunk); ok {
				var (
					checkedStream chan *schemas.BifrostStreamChunk
					drainDone     <-chan struct{}
					firstChunkErr *schemas.BifrostError
				)
				if checkPreamble {
					requestID, _ := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
					checkedStream, drainDone, firstChunkErr = providerUtils.CheckStreamPreambleForError(
						ctx, requestID, streamChan, azure.IsStreamPreamble,
					)
				} else {
					checkedStream, drainDone, firstChunkErr = providerUtils.CheckFirstStreamChunkForError(ctx, streamChan)
				}
				if firstChunkErr != nil {
					<-drainDone
					// The dead stream's teardown (ReleaseStreamingResponse) claimed the
					// connection_closed flag on the shared context. That claim is scoped
					// to the response it released; clear it so the retry or fallback
					// attempt that follows doesn't see its own fresh stream as already
					// closed and fail every read with ErrStreamClosed.
					ctx.ClearValue(schemas.BifrostContextKeyConnectionClosed)
					bifrostError = firstChunkErr
				} else if checkedStream == nil {
					// Empty stream (zero chunks before close — includes the large-payload
					// passthrough placeholder). Substitute a closed, non-nil channel:
					// this result becomes the public *StreamRequest return value, and a
					// nil channel with a nil error makes callers that range/receive on
					// it block forever (a nil-channel receive never returns). A closed
					// channel preserves zero-chunk semantics (range exits immediately,
					// receive yields (nil, false)). The span is still completed
					// synchronously below (emptyStream keeps isStreamChan false): the
					// provider goroutine has already exited, so nothing is left to
					// complete a deferred span.
					emptyStream = true
					closedCh := make(chan *schemas.BifrostStreamChunk)
					close(closedCh)
					result = any(closedCh).(T)
				} else {
					result = any(checkedStream).(T)
				}
			}
		}
		if attemptAbort != nil {
			bifrostError = settleAttemptAbort(ctx, attemptAbort, bifrostError, providerKey, model)
		}

		// A live stream's span is ended by its provider goroutine when the stream
		// completes. Everything else ends it here: non-stream responses, failed stream
		// setup, and empty streams, whose provider goroutine is already gone.
		isStreamChan := false
		if bifrostError == nil && !emptyStream {
			if ch, ok := any(result).(chan *schemas.BifrostStreamChunk); ok && ch != nil {
				isStreamChan = true
			}
		}
		if !isStreamChan {
			// A failed or empty stream has closed by now, and a provider goroutine does no
			// span work after closing. If it already completed the span (a first-chunk
			// error), the outcome is recorded; otherwise it is ours. Drop the registration
			// either way so the next attempt's provider never sees it.
			spanEnded := false
			if isStreamRequest {
				if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && traceID != "" {
					spanEnded = tracer.GetDeferredSpanHandle(traceID) == nil
					tracer.ClearDeferredSpan(traceID)
				}
			}
			// The provider stamped and ended the span itself; a second end would overwrite
			// its end time and status.
			if !spanEnded {
				// Populate LLM response attributes for non-streaming responses
				if resp, ok := any(result).(*schemas.BifrostResponse); ok {
					// Populate ExtraFields with provider/model/requestType before cost
					// calculation, because the per-request worker only calls PopulateExtraFields
					// after executeRequestWithRetries returns (line ~5802).  Without this,
					// resp.GetExtraFields().Provider is empty and CalculateCost always returns 0.
					// This is currently done for showing correct OTEL cost calculations. Will check if there is a better way to get this done
					resolvedModelUsed := model
					if req != nil {
						if _, rm, _ := req.GetRequestFields(); rm != "" {
							resolvedModelUsed = rm
						}
					}
					resp.PopulateExtraFields(requestType, providerKey, model, resolvedModelUsed)
					_, attrHandle := tracer.StartSpanID(ctx, "attribute-population", schemas.SpanKindInternal)
					tracer.PopulateLLMResponseAttributes(ctx, handle, resp, bifrostError)
					tracer.EndSpan(attrHandle, schemas.SpanStatusOk, "")
				} else if bifrostError != nil {
					// Failed stream requests carry a chan result and miss the cast above;
					// stamp error attributes explicitly so spans don't report unknown.
					_, attrHandle := tracer.StartSpanID(ctx, "attribute-population", schemas.SpanKindInternal)
					tracer.PopulateLLMResponseAttributes(ctx, handle, nil, bifrostError)
					tracer.EndSpan(attrHandle, schemas.SpanStatusOk, "")
				}

				// Error attributes are stamped by PopulateLLMResponseAttributes above.
				if bifrostError != nil {
					tracer.EndSpan(handle, schemas.SpanStatusError, "request failed")
				} else {
					tracer.EndSpan(handle, schemas.SpanStatusOk, "")
				}
			}
		}

		logger.Debug("request %s for provider %s completed", requestType, providerKey)

		// Check if successful or if we should retry
		if bifrostError == nil ||
			bifrostError.IsBifrostError ||
			(bifrostError.Error != nil && bifrostError.Error.Type != nil && *bifrostError.Error.Type == schemas.RequestCancelled) {
			// A timeout or a cancellation ends the attempt here, before the classification
			// below would stamp its record, so it is labelled now. Keyless providers keep no
			// trail of their own, and the last record may be another provider's.
			if keyProvider != nil {
				stampEndedAttempt(ctx, bifrostError)
			}
			break
		}
		// An attempt that ran a provider-injected tool is not retried: the retry would
		// restart the loop from the original request, repeat the tool's side effects and
		// re-send the finished turns. The error already bills those turns.
		if executed, _ := ctx.Value(schemas.BifrostContextKeyInjectedToolsExecuted).(bool); executed {
			break
		}

		// Classify the failure to decide whether to retry and whether to rotate the key.
		// A transient failure (network, retryable 5xx) retries on the same key: a different
		// credential gains nothing against a flaky server. A per-key failure rotates: the
		// same key will not help. A permanent per-key failure also excludes the key for the
		// rest of the request, without backoff.
		class := ClassifyFailure(bifrostError)
		isPerKeyFailure := class.IsPerKey()
		// Without a key provider there is nothing to rotate to, so the failure earns only
		// the same-key retry it has always earned.
		shouldRetry := class == schemas.FailureClassTransient || isPerKeyFailure
		if keyProvider == nil {
			shouldRetry = retriesWithoutRotation(bifrostError, class)
		}

		errMessage := bifrostError.GetErrorString()
		if ids := providerUtils.FormatProviderRequestIDs(bifrostError.ExtraFields.ProviderRequestIDs); ids != "" {
			errMessage += " (" + ids + ")"
		}
		if shouldRetry {
			logger.Debug("attempt failed with a %s error, will retry: %s", class, errMessage)
		}

		// Stamp the attempt trail (retryable or terminal). FailReason answers "why was this
		// key skipped?", so for the classes the retry loop acts on the class is the truthful
		// answer, since provider Type labels can be misleading (OpenAI returns
		// Type="invalid_request_error" for a 401 invalid_api_key, which describes the
		// request, not the rotation reason). Other failures carry the provider Type, then
		// "unknown".
		if trail, ok := ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord); ok && len(trail) > 0 {
			last := &trail[len(trail)-1]
			last.FailureClass = class
			if bifrostError.StatusCode != nil {
				status := *bifrostError.StatusCode
				last.StatusCode = &status
			}
			// The hint belongs to the attempt, not the request: by the time the request ends on
			// another key, its final error carries that key's answer, not this one's.
			last.RetryAfter = bifrostError.ExtraFields.RetryAfter
			reason := class.FailReason()
			if reason == "" {
				reason = "unknown"
				if bifrostError.Error != nil && bifrostError.Error.Type != nil && *bifrostError.Error.Type != "" {
					reason = *bifrostError.Error.Type
				}
			}
			last.FailReason = &reason
			ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, trail)
		}

		// Fail soft on a 400 when the request replays encrypted reasoning. The ciphertext
		// is bound to the identity that minted it (item id, organization, serving
		// endpoint, model family), and a gateway routinely changes that between turns:
		// key rotation across a multi-key pool, a fallback or a user switching provider
		// mid-conversation, or a client whose traffic starts or stops being proxied.
		// Retrying the same payload cannot help, so drop the encrypted half and give the
		// request one more attempt on the same key: the turn continues with summaries
		// only instead of failing outright.
		//
		// The gate is a 400 that names a reasoning token by family word, not the
		// provider's verdict sentence (see shouldStripReasoningAfterClientError):
		// providers word the verdict differently and reword it without notice, and a
		// missed phrasing handed a healable 400 to the client. stripUnverifiableReasoning
		// returns false when there is nothing to strip, so the extra attempt is spent
		// only on requests that carry a token. Runs once per request.
		lastWasEncryptedContentStrip = false
		// Once a drop_block retry is in play the history stays as the client sent it: a strip here
		// would mint blocks bound to a history the client does not hold (see thinkingBindingErr).
		if !shouldRetry && !strippedEncryptedContent && thinkingBindingErr == nil && shouldStripReasoningAfterClientError(bifrostError) &&
			stripUnverifiableReasoning(ctx, req) {
			strippedEncryptedContent = true
			lastWasEncryptedContentStrip = true
			extraAttempts++
			shouldRetry = true
			if isEncryptedReasoningRejection(bifrostError) {
				logger.Warn("upstream rejected replayed encrypted reasoning content for %s/%s; retrying once without it: %s", providerKey, model, errMessage)
			} else {
				logger.Warn("upstream returned 400 for a request to %s/%s that replays encrypted reasoning; retrying once without it in case the token is the cause: %s", providerKey, model, errMessage)
			}
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelWarn, fmt.Sprintf("Stripped unverifiable encrypted reasoning content from the request to %s/%s and retrying once", providerKey, model))
		}

		// A thinking block "bound to a different conversation" is resent once with
		// thinking.block_binding "drop_block" (see shouldRetryThinkingWithDropBlock). The flag on
		// the context is what the provider builders read, for this request only.
		lastWasThinkingDropBlockRetry = false
		if !shouldRetry && shouldRetryThinkingWithDropBlock(ctx, req, bifrostError, schemas.ResolveBaseProvider(ctx, providerKey)) {
			thinkingBindingErr = bifrostError
			ctx.SetValue(schemas.BifrostContextKeyThinkingDropBlockRetry, true)
			lastWasThinkingDropBlockRetry = true
			extraAttempts++
			shouldRetry = true
			logger.Warn("%s/%s refused a replayed thinking block as bound to a different conversation; retrying once with thinking.block_binding drop_block: %s", providerKey, model, errMessage)
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelWarn, fmt.Sprintf("Thinking block bound to a different conversation on %s/%s; re-sending once with thinking.block_binding drop_block", providerKey, model))
		}

		// A provider marks a native structured-output request whose schema it rejected; the same
		// request works with the schema as the synthetic tool, so it gets one more attempt on the
		// same key in that form. Once per request: a body that keeps its native schema cannot loop.
		lastWasStructuredOutputForceTool = false
		if !shouldRetry && !forcedStructuredOutputTool && ctx.Value(schemas.BifrostContextKeyStructuredOutputGrammarRetry) == schemas.StructuredOutputGrammarRejected {
			ctx.SetValue(schemas.BifrostContextKeyStructuredOutputGrammarRetry, schemas.StructuredOutputForceTool)
			forcedStructuredOutputTool = true
			lastWasStructuredOutputForceTool = true
			extraAttempts++
			shouldRetry = true
			logger.Warn("%s/%s rejected the native structured-output schema; retrying once with it as a tool: %s", providerKey, model, errMessage)
			ctx.AppendRoutingEngineLog(schemas.RoutingEngineCore, schemas.LogLevelWarn, fmt.Sprintf("Native structured-output schema rejected by %s/%s; re-sending once with the schema as a tool", providerKey, model))
		}

		if !shouldRetry {
			break
		}

		// Track key state so the next keyProvider call excludes this key. A permanent
		// per-key failure goes into deadKeyIDs, which is never reset within this request:
		// the key cannot serve it, whatever the wait. A rate limit goes into usedKeyIDs,
		// which the keyProvider may reset once all keys are exhausted, since a rate-limited
		// key may have free quota by the time we come back to it.
		isPermanentKeyFailure := false
		if isPerKeyFailure && keyProvider != nil {
			isPermanentKeyFailure = class.IsPermanentPerKey()
			if isPermanentKeyFailure {
				if deadKeyIDs == nil {
					deadKeyIDs = make(map[string]bool)
					deadKeyClasses = make(map[string]schemas.FailureClass)
				}
				// The excluded key leaves the pool, so the attempt it consumed is granted
				// back; the walk to the next key is not what max_retries bounds. Granted
				// once per key, so a selector that hands back a key already excluded cannot
				// extend the loop past the pool.
				if !deadKeyIDs[currentKey.ID] {
					deadKeyIDs[currentKey.ID] = true
					deadKeyClasses[currentKey.ID] = class
					extraAttempts++
					permanentGrants++
				}
				if class == schemas.FailureClassModelAccess || class == schemas.FailureClassModelGone || class == schemas.FailureClassRegionBlocked {
					lastModelOrRegionError = bifrostError
				}
			} else {
				if usedKeyIDs == nil {
					usedKeyIDs = make(map[string]bool)
				}
				usedKeyIDs[currentKey.ID] = true
			}
		}
		lastWasPerKeyFailure = isPerKeyFailure
		lastWasPermanentKeyFailure = isPermanentKeyFailure
		// Remember the key used on this attempt so the next iteration's backoff check
		// can detect whether key selection genuinely picked a different credential.
		previousKeyID = currentKey.ID

		// Record the just-failed attempt as a *candidate* for rotation. The next iteration will
		// confirm it (and set TriggeredRotation=true) only if key selection actually picks a
		// different key — this avoids false positives for fixed-key providers whose keyProvider
		// is non-nil but returns the same key. Network-error retries reuse the same key, and
		// terminal attempts won't run another iteration — so the bound has to match the loop's
		// own MaxRetries+extraAttempts. A fail-soft strip or a permanent per-key failure grants
		// an extra attempt, which makes what would otherwise have been the final attempt
		// non-terminal; comparing against MaxRetries alone would drop its rotation candidate
		// and under-report the trail.
		if lastWasPerKeyFailure && keyProvider != nil && attempts < config.NetworkConfig.MaxRetries+extraAttempts {
			if trail, ok := ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord); ok && len(trail) > 0 {
				pendingRotationAttemptIdx = len(trail) - 1
			}
		}
	}

	// Add retry information to error
	if attempts > 0 {
		logger.Debug("request failed after %d %s", attempts, map[bool]string{true: "attempts", false: "attempt"}[attempts > 1])
	}

	// Terminal routing-engine log entry is emitted by the defer at the top of
	// the function so it runs on every return path, including the early
	// returns from key-selection or tracer-missing.

	// A drop_block retry the host refused too returns the binding 400 it answered, which
	// clients that heal act on; a transient failure keeps its own error.
	if bifrostError != nil && thinkingBindingErr != nil && bifrostError.StatusCode != nil && *bifrostError.StatusCode == 400 {
		bifrostError = thinkingBindingErr
	}

	// On final error, clear selected_key so it only reflects a key that actually served a successful response.
	// The attempt trail is the authoritative record of which keys were tried.
	if bifrostError != nil && keyProvider != nil {
		ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, "")
		ctx.SetValue(schemas.BifrostContextKeySelectedKeyName, "")
	}

	return result, bifrostError
}

// clearAnthropicPassthroughForNonNativeProvider disables Anthropic raw-body passthrough when a
// request from the Anthropic-format integration resolves to a provider/model pair that doesn't
// speak the Anthropic Messages API natively (e.g. Bedrock, or a model router that retargets a
// Claude Code request to an OpenAI-family model on Bedrock Mantle), forcing that provider to
// convert the request itself. Gated on the final resolved provider and model so it fires
// regardless of how either was picked (prefix, catalog, key alias, governance, model router)
// and re-runs per attempt for fallbacks. No-op for Anthropic and for non-Anthropic integrations.
//
// Vertex, Azure and Bedrock Mantle are multi-family: they serve Anthropic Messages for Claude and
// OpenAI/Gemini surfaces for everything else, so their exemption reuses the IsAnthropicModelFamily
// predicate their own dispatch uses. Call this only after key-level alias resolution — that
// predicate reads the resolved alias from context.
func clearAnthropicPassthroughForNonNativeProvider(ctx *schemas.BifrostContext, baseProvider schemas.ModelProvider, model string) {
	if integrationType, _ := ctx.Value(schemas.BifrostContextKeyIntegrationType).(string); integrationType != "anthropic" {
		return
	}
	if baseProvider == schemas.Anthropic {
		return
	}
	if baseProvider == schemas.Vertex && schemas.GetVertexEndpoint(ctx) != nil {
		disableAnthropicPassthrough(ctx)
		return
	}
	if (baseProvider == schemas.Vertex ||
		baseProvider == schemas.Azure ||
		baseProvider == schemas.BedrockMantle) &&
		schemas.IsAnthropicModelFamily(ctx, model) {
		return
	}
	disableAnthropicPassthrough(ctx)
}

// disableAnthropicPassthrough switches an attempt from forwarding the caller's raw
// Anthropic body to the typed conversion path.
func disableAnthropicPassthrough(ctx *schemas.BifrostContext) {
	// The native request-body rewriter is valid only while the matching Anthropic
	// body is forwarded; converted fallbacks must not inherit it.
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, false)
	ctx.ClearValue(schemas.BifrostContextKeyRawRequestBodyTextRewriter)
	ctx.SetValue(schemas.BifrostContextKeySendBackRawResponse, false)
	ctx.SetValue(schemas.BifrostContextKeyPassthroughOverridesPresent, false)
	ctx.ClearValue(schemas.BifrostContextKeyURLPath)
}

// clearGenAIPassthroughForNonGoogleProvider disables GenAI raw-body passthrough when a request
// from the GenAI integration is attempted on a provider outside Google's API family. The
// integration forwards the caller's Gemini body verbatim when the request names gemini/ (or
// sends x-model-provider: gemini), and a fallback to, say, OpenAI would otherwise receive that
// body and refuse it ("Missing required parameter: 'model'"); with passthrough off it converts
// the request like any other. Gemini keeps it. Vertex keeps it for the models it serves with a
// Google body (Gemini, Gemma, Imagen, Veo and numeric tuned endpoints), for batch jobs, whose body
// is the job definition and which Vertex runs for Claude and Llama too, and for file and
// cached-content requests, which name no model or a Gemini one, and for Interactions agents, which
// Vertex runs on /interactions with the caller's body (responses tells one the model name does
// not give away); a Claude, Mistral or other Model
// Garden model on Vertex is sent an Anthropic or OpenAI body, so it is converted. Call
// this only after key-level alias resolution: the family predicates read the resolved alias.
// Re-runs per attempt, so a fallback after a Gemini primary is caught. No-op outside the GenAI
// integration.
func clearGenAIPassthroughForNonGoogleProvider(ctx *schemas.BifrostContext, baseProvider schemas.ModelProvider, requestType schemas.RequestType, model string, responses *schemas.BifrostResponsesRequest) {
	if integrationType, _ := ctx.Value(schemas.BifrostContextKeyIntegrationType).(string); integrationType != "genai" {
		return
	}
	if baseProvider == schemas.Gemini {
		restoreGenAIPassthrough(ctx)
		return
	}
	if baseProvider == schemas.Vertex && schemas.GetVertexEndpoint(ctx) != nil {
		suspendGenAIPassthrough(ctx)
		return
	}
	// A Vertex Interactions read, cancel or delete names no model; it is still Google's own call.
	if baseProvider == schemas.Vertex &&
		(isBatchRequestType(requestType) || isFileRequestType(requestType) || isCachedContentRequestType(requestType) ||
			isResponsesLifecycleRequestType(requestType) ||
			gemini.IsGeminiInteractionsAgent(model) || gemini.IsGeminiInteractionsAgentRequest(ctx, responses) ||
			schemas.IsGeminiModelFamily(ctx, model) || schemas.IsGemmaModelFamily(ctx, model) ||
			schemas.IsImagenModelFamily(ctx, model) || schemas.IsVeoModelFamily(ctx, model) ||
			schemas.IsAllDigitsASCII(model)) {
		restoreGenAIPassthrough(ctx)
		return
	}
	suspendGenAIPassthrough(ctx)
}

// genAITranslationRefusal refuses a translated attempt of a GenAI Interactions request that holds something
// only Google serves. The route records why when it converts the request; a routing rule or a fallback may
// pick another provider after that, which would be sent the request without it. A native attempt is never
// refused. Call it after clearGenAIPassthroughForNonGoogleProvider, which decides which this is.
func genAITranslationRefusal(ctx *schemas.BifrostContext) *schemas.BifrostError {
	reason, _ := ctx.Value(schemas.BifrostContextKeyGenAITranslationRefusal).(string)
	if reason == "" {
		return nil
	}
	if native, _ := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); native {
		return nil
	}
	return providerUtils.NewBifrostBadRequestError(reason)
}

// genAIPassthroughSuspended holds what a non-Google attempt switched off (the raw-body flag, the
// guardrail rewriter and the raw-response passthrough override), so a later Google attempt in the
// same fallback chain gets them back.
type genAIPassthroughSuspended struct {
	rewriter       schemas.RawRequestBodyTextRewriter
	sendBackRaw    *bool
	overridePassed bool
}

// genAIPassthroughSuspendedKey stores a genAIPassthroughSuspended on the request context.
const genAIPassthroughSuspendedKey schemas.BifrostContextKey = "bifrost-genai-passthrough-suspended"

// suspendGenAIPassthrough turns the raw body off for a non-Google attempt, remembering what it
// turned off. Only a request that had the raw body on is remembered.
func suspendGenAIPassthrough(ctx *schemas.BifrostContext) {
	if raw, _ := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); raw {
		if _, saved := ctx.Value(genAIPassthroughSuspendedKey).(*genAIPassthroughSuspended); !saved {
			rewriter, _ := ctx.Value(schemas.BifrostContextKeyRawRequestBodyTextRewriter).(schemas.RawRequestBodyTextRewriter)
			suspended := &genAIPassthroughSuspended{rewriter: rewriter}
			if v, ok := ctx.Value(schemas.BifrostContextKeySendBackRawResponse).(bool); ok {
				suspended.sendBackRaw = &v
			}
			suspended.overridePassed, _ = ctx.Value(schemas.BifrostContextKeyPassthroughOverridesPresent).(bool)
			ctx.SetValue(genAIPassthroughSuspendedKey, suspended)
			// A translated attempt sends back no raw response, so the passthrough override that
			// asked for one goes too, as disableAnthropicPassthrough does.
			if suspended.overridePassed {
				ctx.SetValue(schemas.BifrostContextKeySendBackRawResponse, false)
				ctx.SetValue(schemas.BifrostContextKeyPassthroughOverridesPresent, false)
			}
		}
	}
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, false)
	ctx.ClearValue(schemas.BifrostContextKeyRawRequestBodyTextRewriter)
}

// restoreGenAIPassthrough turns the raw body back on for a Google attempt that follows a
// non-Google one. It does nothing for a request whose raw body was never switched off.
func restoreGenAIPassthrough(ctx *schemas.BifrostContext) {
	saved, ok := ctx.Value(genAIPassthroughSuspendedKey).(*genAIPassthroughSuspended)
	if !ok {
		return
	}
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
	if saved.rewriter != nil {
		ctx.SetValue(schemas.BifrostContextKeyRawRequestBodyTextRewriter, saved.rewriter)
	}
	if saved.overridePassed {
		ctx.SetValue(schemas.BifrostContextKeyPassthroughOverridesPresent, true)
		if saved.sendBackRaw != nil {
			ctx.SetValue(schemas.BifrostContextKeySendBackRawResponse, *saved.sendBackRaw)
		}
	}
	ctx.ClearValue(genAIPassthroughSuspendedKey)
}

// clearAnthropicPassthroughForUnsupportedStructuredOutput disables Anthropic raw-body passthrough
// when the resolved provider cannot serve native structured outputs but the request carries a
// schema. The raw body would forward output_config.format verbatim and the provider answers 400
// "output_config.format: Extra inputs are not permitted"; typed conversion instead rewrites the
// schema into the synthetic bf_so_* tool these providers do accept. Gated on the final resolved
// provider so it fires however that was picked (prefix, key alias, governance, model router) and
// re-runs per attempt for fallbacks — the ingress guard in the Anthropic integration only sees a
// provider the caller spelled out in the model string, so an alias or model router hides it.
func clearAnthropicPassthroughForUnsupportedStructuredOutput(ctx *schemas.BifrostContext, baseProvider schemas.ModelProvider, req *schemas.BifrostRequest) {
	if integrationType, _ := ctx.Value(schemas.BifrostContextKeyIntegrationType).(string); integrationType != "anthropic" {
		return
	}
	if useRawBody, _ := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); !useRawBody {
		return
	}
	if !anthropic.ProviderRequiresSyntheticStructuredOutput(baseProvider) {
		return
	}
	// Read the bytes that would go on the wire rather than Params.Text: plugins run before
	// the worker and can drop the typed field (compat's drop-params) while the raw body still
	// carries it. The Anthropic Messages integration always builds a Responses request.
	if req == nil || req.ResponsesRequest == nil {
		return
	}
	rawBody := req.ResponsesRequest.GetRawRequestBody()
	if !providerUtils.JSONFieldExists(rawBody, "output_config.format") && !providerUtils.JSONFieldExists(rawBody, "output_format") {
		return
	}
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, false)
}

// applyRawCaptureSignals writes this attempt's raw-payload capture signals, merging provider
// config with any per-request context overrides. Call it after
// clearAnthropicPassthroughForNonNativeProvider: that helper can drop the passthrough overrides
// this derivation reads, so deriving first would leave a converted response captured and
// unstripped on a request that no longer passes anything through.
func applyRawCaptureSignals(ctx *schemas.BifrostContext, config *schemas.ProviderConfig) {
	// Effective values are computed by merging provider config with any per-request
	// context overrides (BifrostContextKeySendBackRawRequest/Response and
	// BifrostContextKeyStoreRawRequestResponse). A context value set to either true
	// or false fully overrides the provider config for that flag.
	//
	// Each flag is independent:
	//   send_back_raw_request  — include raw request bytes in the client response.
	//   send_back_raw_response — include raw response bytes in the client response.
	//   store_raw_request_response — persist raw bytes in log records (logging plugin only).
	//   raw_request_response_mode — "errors_only" limits all three to failed provider attempts,
	//     except a side a per-request override asks for.
	//
	// Capture is enabled per-side whenever send-back OR store is requested for that side.
	// Strip flags tell the response path to remove that side's bytes before the payload
	// reaches the caller (used when store=true but send-back=false for that side).
	//
	// All internal signals are always written explicitly on every attempt so stale values
	// from a previous provider attempt (e.g. different fallback provider config) cannot
	// leak into the new attempt on a reused context. The user override keys
	// (BifrostContextKeySendBackRaw*, BifrostContextKeyStoreRawRequestResponse) are
	// never overwritten — they are read-only from bifrost.go's perspective.

	// Step 1: compute effective value for each flag (provider config ← per-request override).
	effectiveSendBackReq := config.SendBackRawRequest
	allowRawOverride, _ := ctx.Value(schemas.BifrostContextKeyAllowPerRequestRawOverride).(bool)
	passthroughOverridePresent, _ := ctx.Value(schemas.BifrostContextKeyPassthroughOverridesPresent).(bool)

	if allowRawOverride || passthroughOverridePresent {
		if override, ok := ctx.Value(schemas.BifrostContextKeySendBackRawRequest).(bool); ok {
			effectiveSendBackReq = override
		}
	}
	effectiveSendBackResp := config.SendBackRawResponse
	if allowRawOverride || passthroughOverridePresent {
		if override, ok := ctx.Value(schemas.BifrostContextKeySendBackRawResponse).(bool); ok {
			effectiveSendBackResp = override
		}
	}
	effectiveStore := config.StoreRawRequestResponse
	allowStorageOverride, _ := ctx.Value(schemas.BifrostContextKeyAllowPerRequestStorageOverride).(bool)
	if allowStorageOverride {
		if override, ok := ctx.Value(schemas.BifrostContextKeyStoreRawRequestResponse).(bool); ok {
			effectiveStore = override
		}
	}

	// Step 2: derive per-side capture and strip flags.
	// Capture if we need to send the data back OR store it — independent per side.
	captureReq := effectiveSendBackReq || effectiveStore
	captureResp := effectiveSendBackResp || effectiveStore
	// Strip from client response if we captured for storage but not for send-back.
	dropReq := effectiveStore && !effectiveSendBackReq
	dropResp := effectiveStore && !effectiveSendBackResp

	// Step 3: write all internal signals explicitly (never touch the user override keys).
	ctx.SetValue(schemas.BifrostContextKeyCaptureRawRequest, captureReq)
	ctx.SetValue(schemas.BifrostContextKeyCaptureRawResponse, captureResp)
	// errors_only: the success helpers skip a captured side unless the request asked for it.
	ctx.SetValue(schemas.BifrostContextKeyCaptureRawErrorsOnly, config.RawRequestResponseMode == schemas.RawRequestResponseModeErrorsOnly)
	ctx.SetValue(schemas.BifrostContextKeyDropRawRequestFromClient, dropReq)
	ctx.SetValue(schemas.BifrostContextKeyDropRawResponseFromClient, dropResp)
	// Tells the logging plugin whether to persist raw bytes in log records.
	ctx.SetValue(schemas.BifrostContextKeyShouldStoreRawInLogs, effectiveStore)
}

// applyProviderProxySignal publishes the serving provider's proxy config on ctx so
// fetches made on the provider's behalf from deep inside its converters (image and
// document URLs, via providerUtils.FetchAndEncodeURL) leave through the same proxy
// as its inference traffic. Written on every attempt, nil included: a fallback to a
// provider with a different proxy, or none, must never inherit the previous one.
func applyProviderProxySignal(ctx *schemas.BifrostContext, config *schemas.ProviderConfig) {
	var proxyConfig *schemas.ProxyConfig
	if config != nil {
		proxyConfig = config.ProxyConfig
	}
	ctx.SetValue(schemas.BifrostContextKeyProviderProxyConfig, proxyConfig)
}

// requestWorker handles incoming requests from the queue for a specific provider.
// It manages retries, error handling, and response processing.
func (bifrost *Bifrost) requestWorker(provider schemas.Provider, config *schemas.ProviderConfig, pq *ProviderQueue, waitGroup *sync.WaitGroup) {
	defer waitGroup.Done()

	for {
		var req *ChannelMessage
		select {
		case r := <-pq.queue:
			req = r
			bifrost.endQueueWaitSpan(req)
			schemas.RecordQueueWait(req.Context, time.Since(req.enqueuedAt))
		case <-pq.done:
			// Provider is shutting down. Drain any buffered requests and send
			// back errors so callers are not left blocked on their response channel.
			for {
				select {
				case r := <-pq.queue:
					// Draining a still-open queue-wait span: close it before discarding.
					bifrost.endQueueWaitSpan(r)
					provKey, mod, _ := r.GetRequestFields()
					bifrost.sendWorkerError(r, schemas.BifrostError{
						IsBifrostError: false,
						Error: &schemas.ErrorField{
							Message: "provider is shutting down",
						},
						ExtraFields: schemas.BifrostErrorExtraFields{
							RequestType:            r.RequestType,
							Provider:               provKey,
							OriginalModelRequested: mod,
						},
					})
				default:
					return
				}
			}
		}

		if refusal := bifrost.CheckOpenAIQuotaRoute(req.Context, provider.GetProviderKey(), req.RequestType); refusal != nil {
			_, model, _ := req.GetRequestFields()
			refusal.PopulateExtraFields(req.RequestType, provider.GetProviderKey(), model, model)
			bifrost.sendWorkerError(req, *refusal)
			continue
		}

		// "worker-setup" overhead phase: the dequeue field re-read, per-attempt
		// base-provider resolution, and raw-capture flag computation (~a dozen ctx writes)
		// the worker does between dequeue and key acquisition. No early exits in this
		// block, so a single span pair is safe; closed just before key acquisition below.
		workerSetupSpan := bifrost.startCoreSpan(req.Context, "worker-setup")
		_, model, _ := req.BifrostRequest.GetRequestFields()

		var result *schemas.BifrostResponse
		var stream chan *schemas.BifrostStreamChunk
		var bifrostError *schemas.BifrostError
		var err error

		// Determine the base provider type for key requirement checks
		baseProvider := provider.GetProviderKey()
		if cfg := config.CustomProviderConfig; cfg != nil && cfg.BaseProviderType != "" {
			baseProvider = cfg.BaseProviderType
		}
		req.Context.SetValue(schemas.BifrostContextKeyIsCustomProvider, !IsStandardProvider(baseProvider))
		// Lets downstream converters resolve a custom provider key back to the built-in provider it wraps.
		req.Context.SetValue(schemas.BifrostContextKeyBaseProviderType, baseProvider)
		// Re-stamped per attempt so a fallback cannot inherit the previous provider's opt-in.
		if config.CustomProviderConfig != nil && config.CustomProviderConfig.DoesNotSendDoneMarker {
			req.Context.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)
		} else {
			req.Context.ClearValue(schemas.BifrostContextKeyDoesNotSendDoneMarker)
		}
		// Same set-or-clear discipline: wait_for_usage must never leak onto a fallback provider
		// that did not declare it, or that provider's stream would hold past finish_reason.
		if config.CustomProviderConfig != nil && config.CustomProviderConfig.WaitForUsage {
			req.Context.SetValue(schemas.BifrostContextKeyWaitForUsage, true)
		} else {
			req.Context.ClearValue(schemas.BifrostContextKeyWaitForUsage)
		}

		bifrost.endCoreSpan(workerSetupSpan)

		// Before key acquisition, so a refused route never touches a key or the upstream.
		// Without a policy, a virtual-key caller on a built-in provider reaches only the
		// inference routes of the resolved base type.
		if req.RequestType == schemas.PassthroughRequest || req.RequestType == schemas.PassthroughStreamRequest {
			if refusal := passthroughGateError(req.Context, provider.GetProviderKey(), config, baseProvider, req.RequestType, req.BifrostRequest.PassthroughRequest); refusal != nil {
				bifrost.sendWorkerError(req, *refusal)
				continue
			}
		}

		var keys []schemas.Key
		// keyProvider is passed to executeRequestWithRetries to manage key selection and rotation.
		// It is nil when no key is required (e.g. providerRequiresKey=false) or for multi-key
		// batch/file/container operations that manage their own key lists.
		var keyProvider func(usedKeyIDs, deadKeyIDs map[string]bool) (schemas.Key, error)

		if providerRequiresKey(config.CustomProviderConfig) {
			// ListModels needs all enabled/supported keys so providers can aggregate
			// and report per-key statuses (KeyStatuses).
			if req.RequestType == schemas.ListModelsRequest {
				keys, err = bifrost.getAllSupportedKeys(req.Context, provider.GetProviderKey(), baseProvider)
				if err != nil {
					bifrost.logger.Debug("error getting supported keys for list models: %v", err)
					bifrost.sendWorkerError(req, schemas.BifrostError{
						IsBifrostError: false,
						Error: &schemas.ErrorField{
							Message: err.Error(),
							Error:   err,
						},
						ExtraFields: schemas.BifrostErrorExtraFields{
							Provider:               provider.GetProviderKey(),
							RequestType:            req.RequestType,
							OriginalModelRequested: model,
							ResolvedModelUsed:      model,
						},
					})
					continue
				}
				// Scope to a single key when ListModelsRequest.KeyID is set, so
				// callers (the catalog composer) can cache per-key without an
				// extra round-trip and without the provider aggregating across
				// every configured key.
				if lmr := req.BifrostRequest.ListModelsRequest; lmr != nil && lmr.KeyID != nil {
					target := *lmr.KeyID
					keys = filterKeysByID(keys, target)
					if len(keys) == 0 {
						bifrost.sendWorkerError(req, schemas.BifrostError{
							IsBifrostError: false,
							Error: &schemas.ErrorField{
								Message: fmt.Sprintf("no key found with id %q for provider %s", target, provider.GetProviderKey()),
							},
							ExtraFields: schemas.BifrostErrorExtraFields{
								Provider:               provider.GetProviderKey(),
								RequestType:            req.RequestType,
								OriginalModelRequested: model,
								ResolvedModelUsed:      model,
							},
						})
						continue
					}
				}
			} else {
				// Determine if this is a multi-key batch/file/container operation
				// BatchCreate, FileUpload and ContainerCreate pick one key; other batch/file/container ops, video listing, and calls addressing a stored response, container or video by id, get every key
				isMultiKeyBatchOp := isBatchRequestType(req.RequestType) && req.RequestType != schemas.BatchCreateRequest
				isKeyScopedLookupOp := isKeyScopedLookupRequest(&req.BifrostRequest)
				isMultiKeyVideoListOp := req.RequestType == schemas.VideoListRequest

				if passesKeyListToProvider(req.RequestType) || isKeyScopedLookupOp || isMultiKeyVideoListOp {
					var modelPtr *string
					if model != "" {
						modelPtr = &model
					}
					keys, err = bifrost.getKeysForBatchAndFileOps(req.Context, provider.GetProviderKey(), baseProvider, modelPtr, isMultiKeyBatchOp)
					if err != nil {
						bifrost.logger.Debug("error getting keys for batch/file operation: %v", err)
						bifrost.sendWorkerError(req, schemas.BifrostError{
							IsBifrostError: false,
							Error: &schemas.ErrorField{
								Message: err.Error(),
								Error:   err,
							},
							ExtraFields: schemas.BifrostErrorExtraFields{
								Provider:               provider.GetProviderKey(),
								RequestType:            req.RequestType,
								OriginalModelRequested: model,
								ResolvedModelUsed:      model,
							},
						})
						continue
					}
					keys = narrowVertexInteractionsKeys(req.Context, baseProvider, req.RequestType, model, keys)
				} else {
					// Build the key pool for this request. Selection and rotation are deferred to
					// executeRequestWithRetries via keyProvider so that each retry attempt can use
					// a different key (on rate-limit errors) without re-running the full filtering.
					// "key-pool" overhead phase: building the candidate key pool (filtering,
					// governance/alias resolution) is worker-side work; the per-attempt pick
					// is the separate "key.selection" span.
					keyPoolSpan := bifrost.startCoreSpan(req.Context, "key-pool")
					supportedKeys, canRotate, keyPoolErr := bifrost.selectKeyFromProviderForModelWithPool(req.Context, req.RequestType, provider.GetProviderKey(), model, baseProvider)
					bifrost.endCoreSpan(keyPoolSpan)
					if keyPoolErr != nil {
						bifrost.logger.Debug("error building key pool for model %s: %v", model, keyPoolErr)
						bifrost.sendWorkerError(req, schemas.BifrostError{
							IsBifrostError: false,
							Type:           schemas.Ptr(schemas.NoKeySupportsModel),
							StatusCode:     schemas.Ptr(400),
							Error: &schemas.ErrorField{
								Message: keyPoolErr.Error(),
								Error:   keyPoolErr,
								Type:    schemas.Ptr(schemas.NoKeySupportsModel),
							},
							ExtraFields: schemas.BifrostErrorExtraFields{
								Provider:               provider.GetProviderKey(),
								RequestType:            req.RequestType,
								OriginalModelRequested: model,
								ResolvedModelUsed:      model,
								ErrorType:              schemas.ErrorTypeCallerModelNotAvailable,
							},
						})
						continue
					}

					var placeErr *schemas.BifrostError
					if supportedKeys, placeErr = narrowContinuationKeys(req.Context, provider, &req.BifrostRequest, supportedKeys); placeErr != nil {
						placeErr.ExtraFields.Provider = provider.GetProviderKey()
						placeErr.ExtraFields.RequestType = req.RequestType
						placeErr.ExtraFields.OriginalModelRequested = model
						placeErr.ExtraFields.ResolvedModelUsed = model
						bifrost.sendWorkerError(req, *placeErr)
						continue
					}
					supportedKeys = narrowCallerStorageKeys(req.Context, provider, &req.BifrostRequest, supportedKeys)

					if len(supportedKeys) == 0 {
						// SkipKeySelection path — keyProvider stays nil, zero Key is used.
					} else if !canRotate {
						// Fixed key (explicit ID/name, session stickiness): always
						// return the same key — *unless* it has been marked permanently
						// dead this request. A pin has nothing behind it, so surface
						// errAllKeysDead and the caller emits 502
						// upstream_credentials_exhausted instead of burning the remaining
						// retries on the same bad credential. A session's pool carries the
						// rest of the eligible keys behind its key, so the request moves to
						// the same pick a rotating pool makes among them (pickFromRotatingPool),
						// as one without a session would. The session then binds to the key
						// that served.
						fixedKey := supportedKeys[0]
						rest := supportedKeys[1:]
						provKey := provider.GetProviderKey()
						mdl := model
						keyProvider = func(usedKeyIDs, deadKeyIDs map[string]bool) (schemas.Key, error) {
							if !deadKeyIDs[fixedKey.ID] {
								return fixedKey, nil
							}
							return bifrost.pickFromRotatingPool(req.Context, rest, provKey, mdl, usedKeyIDs, deadKeyIDs)
						}
					} else {
						// Rotating pool: weighted selection with per-cycle exclusion.
						// Captures supportedKeys, bifrost.keySelector, provider/model by value.
						pool := supportedKeys
						provKey := provider.GetProviderKey()
						mdl := model
						keyProvider = func(usedKeyIDs, deadKeyIDs map[string]bool) (schemas.Key, error) {
							return bifrost.pickFromRotatingPool(req.Context, pool, provKey, mdl, usedKeyIDs, deadKeyIDs)
						}
					}
				}
			}
		} else if passesKeyListToProvider(req.RequestType) {
			// A keyless provider builds no pool, but these operations loop over the key list and
			// an empty one makes no call: give them the single zero key inference already runs with.
			keys = []schemas.Key{{}}
		}

		originalModelRequested := model
		// resolvedModel is set inside the handler closures below on every attempt so that each
		// key's own alias mapping is applied. The outer var holds the LAST attempt's value and is
		// read single-threaded by the worker after retries finish (e.g. the error-fallback at
		// line 5653). Streaming postHookRunner must NOT capture this var by reference — it
		// snapshots its own attemptResolvedModel inside the per-attempt closure.
		var resolvedModel string
		// attemptRoutingInfo holds the LAST attempt's RoutingInfo. Same single-writer/
		// single-reader contract as resolvedModel — assigned inside the per-attempt
		// closure, read after retries finish by the post-retry populate below.
		// Streaming postHookRunner must NOT capture by reference — it snapshots its
		// own copy inside the per-attempt closure.
		// Pre-seeded with the provider/model the orchestrator already knows so that
		// retries that fail before the per-attempt closure ever runs (e.g. key
		// selection error) still produce a populated RoutingInfo on the error —
		// otherwise the post-retry populate at line ~6221 would clobber RoutingInfo
		// to a zero value, leaving new consumers without provider/model context.
		// The processing region is fixed by the provider's configuration, so every
		// attempt on this provider carries the same one; a fallback runs on another
		// provider's worker and reads its own.
		processingRegion := schemas.ProviderProcessingRegion(provider)
		attemptRoutingInfo := schemas.RoutingInfo{
			Provider:         provider.GetProviderKey(),
			Model:            originalModelRequested,
			ProcessingRegion: processingRegion,
		}
		// The per-attempt closures overwrite this with BuildRoutingInfo, which already
		// carries the caller's requested route. The pre-seed only survives when every
		// retry fails before a closure runs, so stamp the requested route here too or
		// those errors would be the only responses without it. Not BuildRoutingInfo
		// itself: it also reads BifrostContextKeyResolvedAlias, which at this point on a
		// fallback still holds the previous attempt's alias (clearCtxForFallback keeps
		// it), and would pin the primary's alias onto the fallback's error.
		attemptRoutingInfo.ApplyRequestRouting(req.Context)
		// lastAttemptFinalizer captures the LAST attempt's postHookSpanFinalizer for the
		// worker-level error fallback below. Single-threaded write (assigned by the retry
		// loop's per-attempt closure) and single-threaded read (after retries finish), so
		// no synchronization needed. Earlier attempts' finalizers fire via their provider
		// goroutines' defers — passed via the postHookSpanFinalizer parameter directly to
		// handleProviderStreamRequest, never via the shared req.Context.
		var lastAttemptFinalizer func(context.Context)
		// Set while a failed stream attempt's error is withheld from plugins and no post-hook has ended the request.
		var heldBackError atomic.Bool
		// Set once the current attempt's provider goroutine has ended the stream for plugins.
		var streamEnded atomic.Bool

		// Key rotation can change the billed model. Publish the policy only
		// after resolving this attempt's alias and raw-body passthrough.
		var keepOnDisconnect bool
		setDisconnectPolicy := func() {
			keepOnDisconnect = completeOnClientDisconnect(req.Context, config, baseProvider, resolvedModel, &req.BifrostRequest)
			if keepOnDisconnect {
				req.Context.SetValue(schemas.BifrostContextKeyCompleteOnClientDisconnect, true)
			} else {
				req.Context.ClearValue(schemas.BifrostContextKeyCompleteOnClientDisconnect)
			}
		}

		// Execute request with retries. For streaming, the plugin pipeline,
		// postHookRunner, and finalizer are allocated per-attempt inside the
		// request handler closure. If they were request-scoped, a retry
		// triggered by CheckFirstStreamChunkForError could run against a
		// pipeline the previous attempt's provider goroutine has already
		// returned to the pool via its deferred finalizer.
		if IsStreamRequestType(req.RequestType) {
			stream, bifrostError = executeRequestWithRetries(req.Context, config, func(k schemas.Key) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
				// Arm this attempt's TTFT deadline before the provider dials: it
				// covers the header wait and the first output chunk. The retry loop
				// disarms and clears it once the first-chunk check settles.
				if abort := providerUtils.NewAttemptAbort(req.firstTokenTimeout); abort != nil {
					req.Context.SetValue(schemas.BifrostContextKeyStreamAttemptAbort, abort)
				}
				if aliasConfig := k.Aliases.ResolveConfig(originalModelRequested); aliasConfig != nil {
					resolvedModel = aliasConfig.ModelID
					req.Context.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: originalModelRequested, Config: aliasConfig})
				} else {
					resolvedModel = originalModelRequested
					req.Context.SetValue(schemas.BifrostContextKeyResolvedAlias, nil)
				}
				req.SetModel(resolvedModel)
				// An earlier attempt with injected tools may have switched passthrough off;
				// this attempt decides afresh from the caller's settings.
				restoreAnthropicPassthroughAfterInjectedTools(req.Context)
				// Disable Anthropic raw-body passthrough when this attempt's provider/model isn't Anthropic-native.
				clearAnthropicPassthroughForNonNativeProvider(req.Context, baseProvider, resolvedModel)
				// Disable it too when this attempt's provider has no native structured outputs.
				clearAnthropicPassthroughForUnsupportedStructuredOutput(req.Context, baseProvider, &req.BifrostRequest)
				// Disable GenAI raw-body passthrough when this attempt's provider isn't Google's.
				clearGenAIPassthroughForNonGoogleProvider(req.Context, baseProvider, req.RequestType, resolvedModel, req.ResponsesRequest)
				if refusal := genAITranslationRefusal(req.Context); refusal != nil {
					return nil, refusal
				}
				injectedTools := bifrost.injectedToolsForAttempt(req.Context, config, &req.BifrostRequest, baseProvider, resolvedModel)
				injectedTools = clearAnthropicPassthroughForInjectedTools(req.Context, injectedTools, &req.BifrostRequest)
				setDisconnectPolicy()
				applyRawCaptureSignals(req.Context, config)
				applyProviderProxySignal(req.Context, config)
				// Snapshot per-attempt so postHookRunner doesn't observe a later retry's
				// alias while this attempt's provider goroutine is still emitting chunks.
				attemptResolvedModel := resolvedModel
				attemptRoutingInfo = schemas.BuildRoutingInfo(req.Context, provider.GetProviderKey(), originalModelRequested, k)
				attemptRoutingInfo.ProcessingRegion = processingRegion
				// Layer fallback identity here — the reliable write point. The orchestrator's
				// post-hand-off ctx write (handleStreamRequest) races the streaming response's
				// async per-chunk post-hooks, so set IsFallback/Primary on the per-attempt
				// RoutingInfo instead. This flows into BOTH the header snapshot below and the
				// per-chunk RoutingInfo (perAttemptRoutingInfo), so headers and SSE body agree.
				// fallback index > 0 ⟺ this attempt is a fallback; Primary comes from the
				// previous attempt's snapshot (the primary, or the carried-through primary on a
				// later fallback — clearCtxForFallback keeps BifrostContextKeyRoutingInfo).
				layerFallbackIdentity(req.Context, &attemptRoutingInfo)
				// Stash for the transport: streams carry RoutingInfo only on chunks, but
				// response headers must be written before the first chunk arrives. Each
				// retry overwrites, so the winning attempt's snapshot survives.
				req.Context.SetValue(schemas.BifrostContextKeyRoutingInfo, attemptRoutingInfo)
				// Per-attempt snapshot for the async postHookRunner closure (it must
				// not capture the outer var by reference — a later retry would race).
				perAttemptRoutingInfo := attemptRoutingInfo
				// Snapshot RequestType before the closure. After tryStreamRequest receives
				// the stream channel it releases the *ChannelMessage back to the pool;
				// a concurrent request can then reuse it and overwrite RequestType.
				// Reading req.RequestType inside the closure would observe the new request's type.
				attemptRequestType := req.RequestType
				// The request payloads a cancelled attempt's prompt is estimated from. Only
				// these three pointers are kept: copying the whole BifrostRequest into the
				// closure moved it to the heap on every streamed attempt.
				attemptChat, attemptResponses, attemptText := req.ChatRequest, req.ResponsesRequest, req.TextCompletionRequest
				// The Anthropic stream handlers mark usage provisional per attempt; a mark left
				// by an earlier attempt must not mark this one's usage as provisional.
				req.Context.ClearValue(schemas.BifrostContextKeyStreamUsageProvisional)
				pipeline := bifrost.getPluginPipeline()
				// Mirrors the retry loop's startup check for this attempt.
				var isPreamble func(*schemas.BifrostStreamChunk) bool
				if streamHoldsStartupEvents(req.Context, provider.GetProviderKey(), model) {
					isPreamble = azure.IsStreamPreamble
				}
				startup := providerUtils.NewStreamStartupState(isPreamble, providerUtils.AttemptAbortFromContext(req.Context) != nil)
				streamEnded.Store(false)
				postHookRunner := func(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
					// Populate extra fields before RunPostLLMHooks so plugins (e.g. logging)
					// can read requestType/provider/model from the chunk or error.
					// Uses the per-attempt snapshot — capturing the outer resolvedModel by
					// reference would let a later retry's alias bleed into this attempt's chunks.
					if result != nil {
						result.PopulateExtraFields(attemptRequestType, provider.GetProviderKey(), originalModelRequested, attemptResolvedModel)
						result.PopulateRoutingInfo(perAttemptRoutingInfo)
					}
					if err != nil {
						err.PopulateExtraFields(attemptRequestType, provider.GetProviderKey(), originalModelRequested, attemptResolvedModel)
						err.PopulateRoutingInfo(perAttemptRoutingInfo)
						// Keyless providers keep no trail of their own, as in the retry loop.
						if keyProvider != nil {
							stampEndedStreamAttempt(ctx, err)
						}
					}
					// An error that fails the attempt before the client sees it is the retry
					// loop's; billed usage and cancellations still reach plugins here.
					if result == nil && startup.IsStartupError(err) && err.ExtraFields.BilledUsage == nil && ctx.Err() == nil {
						heldBackError.Store(true)
						return nil, err
					}
					if err != nil {
						input := schemas.BifrostRequest{ChatRequest: attemptChat, ResponsesRequest: attemptResponses, TextCompletionRequest: attemptText}
						if !unbilledStreamCancellation(ctx, config, baseProvider, attemptResolvedModel, &input, err) {
							streamusage.Estimate(ctx, &input, attemptResolvedModel, err)
						}
						// The estimate can create billed usage after PopulateRoutingInfo stamped the
						// region, and a failed request is priced from its usage alone.
						err.ApplyProcessingRegion(perAttemptRoutingInfo.ProcessingRegion)
					}
					resp, bifrostErr := pipeline.RunPostLLMHooks(ctx, result, err, len(*bifrost.llmPlugins.Load()))
					if IsFinalChunk(ctx) {
						drainAndAttachPluginLogs(ctx)
						heldBackError.Store(false)
						streamEnded.Store(true)
					}
					if bifrostErr != nil {
						bifrostErr.PopulateExtraFields(attemptRequestType, provider.GetProviderKey(), originalModelRequested, attemptResolvedModel)
						bifrostErr.PopulateRoutingInfo(perAttemptRoutingInfo)
						resp = nil // Errors take precedence in the emitted chunk.
					} else if resp != nil {
						resp.PopulateExtraFields(attemptRequestType, provider.GetProviderKey(), originalModelRequested, attemptResolvedModel)
						resp.PopulateRoutingInfo(perAttemptRoutingInfo)
					}
					if startup.ObserveResult(ctx, resp, bifrostErr) {
						readyHeldStreamCommit(ctx)
					}
					return resp, bifrostErr
				}
				// Store a finalizer callback to create aggregated post-hook spans at stream end.
				// Wrapped in sync.Once so the normal end-of-stream invocation and a deferred
				// safety-net invocation (e.g. from a provider goroutine's panic path) cannot
				// double-release the pipeline.
				var finalizerOnce sync.Once
				postHookSpanFinalizer := func(ctx context.Context) {
					finalizerOnce.Do(func() {
						pipeline.FinalizeStreamingPostHookSpans(ctx)
						bifrost.releasePluginPipeline(pipeline)
					})
				}
				lastAttemptFinalizer = postHookSpanFinalizer
				var streamCh chan *schemas.BifrostStreamChunk
				var streamErr *schemas.BifrostError
				switch {
				case injectedTools != nil && req.RequestType == schemas.ChatCompletionStreamRequest:
					streamCh, streamErr = bifrost.startInjectedChatStream(req.Context, provider, config, k, req.BifrostRequest.ChatRequest, injectedTools, postHookRunner, postHookSpanFinalizer)
				case injectedTools != nil && req.RequestType == schemas.ResponsesStreamRequest:
					streamCh, streamErr = bifrost.startInjectedResponsesStream(req.Context, provider, config, k, req.BifrostRequest.ResponsesRequest, injectedTools, postHookRunner, postHookSpanFinalizer)
				case isKeyScopedLookupRequest(&req.BifrostRequest):
					streamCh, streamErr = callAcrossKeys(req.Context, k, keys, func(key schemas.Key) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
						return bifrost.handleProviderStreamRequest(provider, config, req, key, postHookRunner, postHookSpanFinalizer)
					})
				default:
					streamCh, streamErr = bifrost.handleProviderStreamRequest(provider, config, req, k, postHookRunner, postHookSpanFinalizer)
				}
				// If stream setup failed before any provider goroutine started,
				// no deferred finalizer will run — release the pipeline directly
				// so a retry doesn't inherit a leaked pool entry.
				if streamErr != nil && streamCh == nil {
					finalizerOnce.Do(func() {
						bifrost.releasePluginPipeline(pipeline)
					})
				}
				return streamCh, streamErr
			}, keyProvider, req.RequestType, provider.GetProviderKey(), model, &req.BifrostRequest, bifrost.logger)
		} else {
			result, bifrostError = executeRequestWithRetries(req.Context, config, func(k schemas.Key) (*schemas.BifrostResponse, *schemas.BifrostError) {
				if aliasConfig := k.Aliases.ResolveConfig(originalModelRequested); aliasConfig != nil {
					resolvedModel = aliasConfig.ModelID
					req.Context.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: originalModelRequested, Config: aliasConfig})
				} else {
					resolvedModel = originalModelRequested
					req.Context.SetValue(schemas.BifrostContextKeyResolvedAlias, nil)
				}
				req.SetModel(resolvedModel)
				// An earlier attempt with injected tools may have switched passthrough off;
				// this attempt decides afresh from the caller's settings.
				restoreAnthropicPassthroughAfterInjectedTools(req.Context)
				req.Context.SetValue(schemas.BifrostContextKeyInjectedToolsExecuted, false)
				// Disable Anthropic raw-body passthrough when this attempt's provider/model isn't Anthropic-native.
				clearAnthropicPassthroughForNonNativeProvider(req.Context, baseProvider, resolvedModel)
				// Disable it too when this attempt's provider has no native structured outputs.
				clearAnthropicPassthroughForUnsupportedStructuredOutput(req.Context, baseProvider, &req.BifrostRequest)
				// Disable GenAI raw-body passthrough when this attempt's provider isn't Google's.
				clearGenAIPassthroughForNonGoogleProvider(req.Context, baseProvider, req.RequestType, resolvedModel, req.ResponsesRequest)
				if refusal := genAITranslationRefusal(req.Context); refusal != nil {
					return nil, refusal
				}
				injectedTools := bifrost.injectedToolsForAttempt(req.Context, config, &req.BifrostRequest, baseProvider, resolvedModel)
				injectedTools = clearAnthropicPassthroughForInjectedTools(req.Context, injectedTools, &req.BifrostRequest)
				setDisconnectPolicy()
				applyRawCaptureSignals(req.Context, config)
				applyProviderProxySignal(req.Context, config)
				attemptRoutingInfo = schemas.BuildRoutingInfo(req.Context, provider.GetProviderKey(), originalModelRequested, k)
				attemptRoutingInfo.ProcessingRegion = processingRegion
				if injectedTools != nil {
					return bifrost.runInjectedTools(provider, config, req, k, injectedTools)
				}
				return bifrost.handleProviderRequest(provider, config, req, k, keys)
			}, keyProvider, req.RequestType, provider.GetProviderKey(), model, &req.BifrostRequest, bifrost.logger)
			if bifrostError != nil && req.RequestType == schemas.ListModelsRequest {
				if fallback := bifrost.lastKnownListModelsResponse(req.Context, provider.GetProviderKey(), req.BifrostRequest.ListModelsRequest, bifrostError); fallback != nil {
					result, bifrostError = fallback, nil
				}
			}
		}

		// Unary calls and failed stream startups can finish before the first
		// socket poll. Record a disconnect before terminal post-hooks log them.
		if keepOnDisconnect && (bifrostError != nil || !IsStreamRequestType(req.RequestType)) {
			checkClientDisconnect(req.Context)
		}

		// For streaming with an error, route release through the LAST attempt's
		// finalizer (wrapped in sync.Once) so we don't double-Put into the pool
		// or race the provider goroutine's deferred FinalizeStreamingPostHookSpans
		// call. lastAttemptFinalizer is set inside the per-attempt closure on every
		// iteration; after retries finish, it holds the LAST attempt's finalizer.
		// Earlier attempts' finalizers have already fired via their provider
		// goroutines' defers (passed via the postHookSpanFinalizer parameter
		// directly to handleProviderStreamRequest). For streaming without error,
		// the finalizer is invoked by completeDeferredSpan / the provider
		// goroutine's defer.
		if IsStreamRequestType(req.RequestType) && bifrostError != nil {
			if lastAttemptFinalizer != nil {
				lastAttemptFinalizer(req.Context)
			}
		}

		// No plugin has seen this stream end: end it here, so it ends even if the caller has left.
		if IsStreamRequestType(req.RequestType) && bifrostError != nil && heldBackError.Load() {
			bifrostError.PopulateExtraFields(req.RequestType, provider.GetProviderKey(), originalModelRequested, resolvedModel)
			bifrostError.PopulateRoutingInfo(attemptRoutingInfo)
			if recovered, recoveredErr := bifrost.runStreamErrorPostHooks(req.Context, bifrostError); recoveredErr != nil {
				bifrostError = recoveredErr
				req.streamPostHooksRan = true
			} else {
				recovered.PopulateExtraFields(req.RequestType, provider.GetProviderKey(), originalModelRequested, resolvedModel)
				stream, bifrostError = newBifrostMessageChan(recovered), nil
			}
		}

		if bifrostError != nil {
			// Time the field population as "miscellaneous", then stamp sentAt just before
			// the send so "worker-handoff" measures only the goroutine hop, not this work.
			miscSpan := bifrost.startCoreSpan(req.Context, "miscellaneous")
			bifrostError.PopulateExtraFields(req.RequestType, provider.GetProviderKey(), originalModelRequested, resolvedModel)
			bifrostError.PopulateRoutingInfo(attemptRoutingInfo)
			bifrost.endCoreSpan(miscSpan)
			req.sentAt = time.Now()

			// The provider goroutine may already have ended this stream for plugins (a billed or
			// cancelled first-chunk error); whichever side handles the error must not end it again.
			// Race-free only because executeRequestWithRetries waits on drainDone before returning it.
			if streamEnded.Load() {
				req.streamPostHooksRan = true
			}
			if !req.claimDelivery() {
				// tryRequest abandoned the handoff on ctx.Done: it will never read
				// req.Err and does not touch the message again, so this side owns both
				// the value and the message. The claim is what makes this deterministic:
				// a buffered send and ctx.Done() are both ready once the caller is gone
				// and select picks uniformly among ready cases (#6972). The provider
				// already produced this error (possibly after processing input tokens).
				bifrost.logger.Debug("Client context cancelled before error handoff")
				bifrost.billAbandonedTerminal(req, nil, bifrostError)
				bifrost.releaseChannelMessage(req)
			} else {
				// Claimed: the caller is committed to receiving and req.Err is a cap-1
				// channel drained on acquire, so this never blocks. No ctx.Done arm:
				// with a done context both arms are ready, select flips a coin, and a
				// discarded value strands the committed caller forever (#7308).
				req.Err <- *bifrostError
			}
		} else {
			// Time the field population as "miscellaneous", then stamp sentAt just before
			// the send so "worker-handoff" measures only the goroutine hop, not this work.
			miscSpan := bifrost.startCoreSpan(req.Context, "miscellaneous")
			if result != nil {
				result.PopulateExtraFields(req.RequestType, provider.GetProviderKey(), originalModelRequested, resolvedModel)
				result.PopulateRoutingInfo(attemptRoutingInfo)
			}
			bifrost.endCoreSpan(miscSpan)
			req.sentAt = time.Now()
			if IsStreamRequestType(req.RequestType) {
				if !req.claimDelivery() {
					// tryStreamRequest abandoned the handoff: nobody will read this stream.
					bifrost.logger.Debug("Client context cancelled before stream handoff")
					bifrost.drainAbandonedStream(req.Context, stream)
					bifrost.releaseChannelMessage(req)
				} else {
					// Claimed: req.ResponseStream is cap-1 and drained on acquire, so this never blocks (#7308).
					req.ResponseStream <- stream
				}
			} else if !req.claimDelivery() {
				// tryRequest abandoned the handoff on ctx.Done: it will never read
				// req.Response (see the error path above for why the claim, not a
				// select, decides this, #6972). The provider already produced this
				// result and consumed tokens; bill it and release the message.
				bifrost.logger.Debug("Client context cancelled before response handoff")
				bifrost.billAbandonedTerminal(req, result, nil)
				bifrost.releaseChannelMessage(req)
			} else {
				// Claimed: the caller is committed to receiving and req.Response is a
				// cap-1 channel drained on acquire, so this never blocks. No ctx.Done
				// arm: with a done context both arms are ready, select flips a coin, and
				// a discarded value strands the committed caller forever (#7308).
				req.Response <- result
			}
		}
	}

	// bifrost.logger.Debug("worker for provider %s exiting...", provider.GetProviderKey())
}

// runStreamErrorPostHooks ends a streamed request for plugins with its final
// error, as tryStreamRequest does on receiving it. A plugin may recover the
// error into a response.
func (bifrost *Bifrost) runStreamErrorPostHooks(ctx *schemas.BifrostContext, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	pipeline := bifrost.getPluginPipeline()
	defer bifrost.releasePluginPipeline(pipeline)
	resp, recoveredErr := pipeline.RunPostLLMHooks(ctx, nil, bifrostErr, len(*bifrost.llmPlugins.Load()))
	pipeline.FinalizeStreamingPostHookSpans(ctx)
	drainAndAttachPluginLogs(ctx)
	if recoveredErr == nil && resp == nil {
		return nil, bifrostErr
	}
	return resp, recoveredErr
}

// rejectUnqueuedRequest fails a request whose pre-hooks ran but which never reached a
// worker (queue full, provider shutting down, ctx done), running the matching post-hooks.
func (bifrost *Bifrost) rejectUnqueuedRequest(ctx *schemas.BifrostContext, pipeline *PluginPipeline, preCount int, msg *ChannelMessage, requestType schemas.RequestType, provider schemas.ModelProvider, model string, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	bifrost.releaseChannelMessage(msg)
	bifrostErr.PopulateExtraFields(requestType, provider, model, model)
	resp, recoveredErr := pipeline.RunPostLLMHooks(ctx, nil, bifrostErr, preCount)
	if recoveredErr != nil {
		recoveredErr.PopulateExtraFields(requestType, provider, model, model)
	} else if resp != nil {
		resp.PopulateExtraFields(requestType, provider, model, model)
	}
	drainAndAttachPluginLogs(ctx)
	if recoveredErr == nil && resp == nil {
		return nil, bifrostErr
	}
	return resp, recoveredErr
}

// rejectUnqueuedStreamRequest is rejectUnqueuedRequest for streams: it marks the stream
// ended so plugins finalize, and wraps a recovered response in a one-chunk stream.
func (bifrost *Bifrost) rejectUnqueuedStreamRequest(ctx *schemas.BifrostContext, pipeline *PluginPipeline, preCount int, msg *ChannelMessage, requestType schemas.RequestType, provider schemas.ModelProvider, model string, bifrostErr *schemas.BifrostError) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	resp, recoveredErr := bifrost.rejectUnqueuedRequest(ctx, pipeline, preCount, msg, requestType, provider, model, bifrostErr)
	pipeline.FinalizeStreamingPostHookSpans(ctx)
	if recoveredErr != nil {
		return nil, recoveredErr
	}
	return newBifrostMessageChan(resp), nil
}

// sendWorkerError hands an error the worker produced without a provider call
// (key discovery failures, the shutdown drain) to the caller under the same
// ownership rules as a terminal value. A caller that already abandoned the
// handoff on ctx.Done will never read req.Err, so send nothing: run its terminal
// post-hooks and return the message to the pool instead, exactly as the
// provider-error path does (#6972).
func (bifrost *Bifrost) sendWorkerError(req *ChannelMessage, bifrostError schemas.BifrostError) {
	if !req.claimDelivery() {
		bifrost.billAbandonedTerminal(req, nil, &bifrostError)
		bifrost.releaseChannelMessage(req)
		return
	}
	// Claimed: the caller is committed to receiving and req.Err is a cap-1 channel
	// drained on acquire, so this never blocks.
	req.Err <- bifrostError
}

// billAbandonedTerminal runs terminal post-LLM hooks for a request whose client
// stopped waiting (tryRequest or tryStreamRequest returned on ctx.Done) after the
// provider had already produced a result or error. Without this, tokens the
// provider consumed are never billed or logged, and state plugins opened in
// PreLLMHook never closes. Safety:
//   - The handoff claim guarantees the caller did NOT also receive this value,
//     so post-hooks never run twice for one call.
//   - The governance tracker additionally dedupes on RequestID+attempt.
//   - A stream's error reaches here only when it never started, so no provider
//     goroutine will end it; streamPostHooksRan skips one the worker already ended.
func (bifrost *Bifrost) billAbandonedTerminal(req *ChannelMessage, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) {
	if req == nil || req.Context == nil {
		return
	}
	streaming := IsStreamRequestType(req.RequestType)
	if streaming {
		if bifrostErr != nil && !req.streamPostHooksRan {
			_, _ = bifrost.runStreamErrorPostHooks(req.Context, bifrostErr)
		}
	} else {
		pipeline := bifrost.getPluginPipeline()
		defer bifrost.releasePluginPipeline(pipeline)
		pluginCount := len(*bifrost.llmPlugins.Load())
		if bifrostErr != nil {
			_, _ = pipeline.RunPostLLMHooks(req.Context, nil, bifrostErr, pluginCount)
		} else if result != nil {
			_, _ = pipeline.RunPostLLMHooks(req.Context, result, nil, pluginCount)
		}
		drainAndAttachPluginLogs(req.Context)
	}
	// Every writer has finished, so complete the trace here: one snapshot, all connectors.
	bifrost.completeAbandonedTrace(req.Context, streaming)
}

// Ends the root span and flushes a trace whose completion the transport skipped,
// mirroring the streaming trace completer.
func (bifrost *Bifrost) completeAbandonedTrace(ctx *schemas.BifrostContext, streaming bool) {
	tracer, traceID, err := GetTracerFromContext(ctx)
	if err != nil || tracer == nil {
		return
	}
	// Completing before the transport attaches its plugin logs would drop them.
	tracer.AwaitTransportHandoff(traceID)
	// The worker owns final timing after delivery has been abandoned.
	ctx.StampUpstreamLatency()
	if streaming {
		ctx.StampStreamOverhead()
	}
	if rootHandle := tracer.GetSpanHandleByID(traceID, nil); rootHandle != nil {
		tracer.EndSpan(rootHandle, schemas.SpanStatusError, "client disconnected before response")
	}
	tracer.ClearTraceCompletionDeferral(traceID)
	tracer.CompleteAndFlushTrace(traceID)
}

// drainAbandonedStream consumes a stream whose caller abandoned the handoff, so
// the provider goroutine feeding it can finish. Left unread, that goroutine can
// block on a channel nobody reads, never reach its deferred
// ReleaseStreamingResponse, and burn one slot of MaxConnsPerHost for good.
//
// Draining asynchronously is deliberate: the worker must not wait out the rest
// of an upstream response before picking up its next request. Post-hooks,
// billing and the deferred span still run, because the provider goroutine
// completes normally once unblocked and the chunks are discarded downstream of
// that work rather than upstream of it. The abandon deferred trace completion,
// so the trace is completed once the stream closes.
func (bifrost *Bifrost) drainAbandonedStream(ctx *schemas.BifrostContext, stream chan *schemas.BifrostStreamChunk) {
	if stream == nil {
		if ctx != nil {
			bifrost.completeAbandonedTrace(ctx, true)
		}
		return
	}
	go func() {
		for range stream { //nolint:revive // draining; the chunks are deliberately discarded
		}
		if ctx != nil {
			bifrost.completeAbandonedTrace(ctx, true)
		}
	}()
}

// promptCacheResponsesRequest returns the Responses request to dispatch, with
// prompt-cache breakpoints synthesized when the provider is configured for it.
//
// The result is a SHALLOW COPY whenever injection is enabled, never the shared
// request. That matters for exactly one reason: req.BifrostRequest survives across
// retries and fallbacks. Writing an injected marker back onto it would let an attempt
// against a provider with injection disabled inherit a breakpoint the caller never
// sent — the same request-isolation leak that sank PR #6181, one level further up.
//
// Injection is per-attempt by design: a fallback re-evaluates against the new
// provider's own config and capabilities rather than carrying the previous one's
// decision.
//
// The capability gate runs against the BASE provider, not the key the provider
// reports. A custom provider surfaces its own key ("my-anthropic"), which no
// capability switch knows, so gating on it unresolved would answer false and quietly
// deny injection to every custom provider wrapping a cache_control backend.
// The same goes for the model: an alias can send an opaque ID (a Bedrock application
// inference profile), so the gate judges the alias's canonical model instead.
func promptCacheResponsesRequest(ctx *schemas.BifrostContext, config *schemas.ProviderConfig, provider schemas.ModelProvider, r *schemas.BifrostResponsesRequest) *schemas.BifrostResponsesRequest {
	if r == nil || config == nil {
		return r
	}
	promptCache := providerUtils.ResolvePromptCacheConfig(ctx, config.PromptCache)
	if !providerUtils.PromptCacheInjectionEnabled(promptCache, schemas.ResolveBaseProvider(ctx, provider), schemas.ResolveCanonicalModel(ctx, r.Model)) {
		return r
	}
	cp := *r
	cp.Input = providerUtils.InjectResponsesCacheBreakpointsSkipping(promptCache, r.Input, injectedMCPInstructionsResponsesIndex(ctx, r.Input))
	return &cp
}

// resolveAdvisorToolAliases applies the attempt key's aliases to advisor tool models, copy-on-write.
func resolveAdvisorToolAliases(ctx *schemas.BifrostContext, key schemas.Key, r *schemas.BifrostResponsesRequest) *schemas.BifrostResponsesRequest {
	if r == nil || len(key.Aliases) == 0 {
		return r
	}
	var tools []schemas.ResponsesTool
	if r.Params != nil {
		for i := range r.Params.Tools {
			advisor := r.Params.Tools[i].ResponsesToolAdvisor
			if advisor == nil {
				continue
			}
			resolved, ok := resolveToolModelAlias(key.Aliases, advisor.Model)
			if !ok {
				continue
			}
			if tools == nil {
				tools = slices.Clone(r.Params.Tools)
			}
			aliased := *advisor
			aliased.Model = resolved
			tools[i].ResponsesToolAdvisor = &aliased
		}
	}
	var raw []byte
	if useRawBody, _ := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); useRawBody && len(r.RawRequestBody) > 0 {
		raw = resolveRawAdvisorToolAliases(key.Aliases, r.RawRequestBody)
	}
	if tools == nil && raw == nil {
		return r
	}
	cp := *r
	if tools != nil {
		params := *r.Params
		params.Tools = tools
		cp.Params = &params
	}
	if raw != nil {
		cp.RawRequestBody = raw
	}
	return &cp
}

// resolveRawAdvisorToolAliases returns body with advisor tool models aliased, or nil when none is.
func resolveRawAdvisorToolAliases(aliases schemas.KeyAliases, body []byte) []byte {
	tools := providerUtils.GetJSONField(body, "tools")
	if !tools.IsArray() {
		return nil
	}
	aliasedModel := func(tool gjson.Result) (string, bool) {
		model := tool.Get("model")
		if model.Type != gjson.String || !strings.HasPrefix(tool.Get("type").String(), "advisor") {
			return "", false
		}
		return resolveToolModelAlias(aliases, model.Str)
	}
	// Find a match before building anything, so a request with no aliased advisor tool allocates
	// nothing proportional to its tools.
	matched := false
	tools.ForEach(func(_, tool gjson.Result) bool {
		_, matched = aliasedModel(tool)
		return !matched
	})
	if !matched {
		return nil
	}
	// Each aliased tool is rewritten in its own bytes and the tools array is set once, so N advisor
	// tools cost one body copy rather than N.
	elems := make([][]byte, 0, len(tools.Array()))
	failed := false
	tools.ForEach(func(_, tool gjson.Result) bool {
		raw := []byte(tool.Raw)
		if resolved, ok := aliasedModel(tool); ok {
			updated, err := providerUtils.SetJSONField(raw, "model", resolved)
			if err != nil {
				failed = true
				return false
			}
			raw = updated
		}
		elems = append(elems, raw)
		return true
	})
	if failed {
		return nil
	}
	out, err := providerUtils.SetRawJSONField(body, "tools", append(append([]byte{'['}, bytes.Join(elems, []byte{','})...), ']'))
	if err != nil {
		return nil
	}
	return out
}

// resolveToolModelAlias returns the alias model id for a tool's model, matched on its bare name.
func resolveToolModelAlias(aliases schemas.KeyAliases, model string) (string, bool) {
	if model == "" {
		return "", false
	}
	if prefixProvider, bare := schemas.ParseModelString(model, ""); prefixProvider != "" {
		model = bare
	}
	aliasConfig := aliases.ResolveConfig(model)
	if aliasConfig == nil || aliasConfig.ModelID == "" {
		return "", false
	}
	return aliasConfig.ModelID, true
}

// prepareResponsesRequest returns the Responses request to dispatch for one attempt:
// billing metadata restored for Anthropic models, prompt-cache breakpoints
// injected, then embedded client tools promoted and namespace
// tools flattened when the target wire does not understand them. All steps are copy-on-write, so the shared
// req.BifrostRequest keeps the caller's namespaces for a later fallback attempt against
// a wire that does.
//
// The provider answers the support question itself when it implements
// schemas.ResponsesNamespaceToolProvider (Bedrock: Mantle yes, Converse no); otherwise
// the per-provider default in providerUtils applies, keyed on the BASE provider so a
// custom provider wrapping OpenAI is treated like OpenAI.
// routeChatReasoningMode sends a chat request that sets reasoning.mode to the
// Responses API on wires that serve it there. Chat Completions has no mode field,
// so staying on chat would serve and bill a pro request as standard. Elsewhere no
// chat converter forwards the field, so the drop is reported via the compat list.
func routeChatReasoningMode(ctx *schemas.BifrostContext, provider schemas.Provider, req *schemas.BifrostChatRequest) *schemas.BifrostError {
	if req == nil || req.Params == nil || req.Params.Reasoning == nil || req.Params.Reasoning.Mode == nil {
		return nil
	}
	// A raw-body request is sent upstream byte for byte: converting it would send the
	// chat body to /responses, and the body still carries mode, so nothing is dropped.
	if useRawBody, _ := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); useRawBody {
		return nil
	}
	if schemas.ChatReasoningModeRequiresResponses(schemas.ResolveBaseProvider(ctx, provider.GetProviderKey())) {
		// The Responses API has no equivalent for these chat parameters, so the conversion
		// would drop them silently and serve a weaker contract than the caller asked for.
		if unsupported := chatParamsWithoutResponsesEquivalent(req.Params); len(unsupported) > 0 {
			sc := fasthttp.StatusBadRequest
			return &schemas.BifrostError{
				IsBifrostError: false,
				StatusCode:     &sc,
				Error: &schemas.ErrorField{
					Type:    new("invalid_request_error"),
					Message: "reasoning.mode is served by the Responses API, which does not support: " + strings.Join(unsupported, ", ") + "; remove them or drop reasoning.mode",
				},
			}
		}
		ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ResponsesRequest)
		return nil
	}
	prior, _ := ctx.Value(schemas.BifrostContextKeyCompatDroppedParams).([]string)
	if !slices.Contains(prior, "reasoning.mode") {
		ctx.SetValue(schemas.BifrostContextKeyCompatDroppedParams, append(slices.Clip(prior), "reasoning.mode"))
	}
	return nil
}

// chatParamsWithoutResponsesEquivalent lists the set chat parameters that
// ToResponsesRequest cannot carry to the Responses API. user is left out: it only
// buckets caching and abuse detection and does not change the output contract.
func chatParamsWithoutResponsesEquivalent(p *schemas.ChatParameters) []string {
	var out []string
	if p.N != nil && *p.N > 1 {
		out = append(out, "n > 1")
	}
	if len(p.Stop) > 0 {
		out = append(out, "stop")
	}
	if p.Seed != nil {
		out = append(out, "seed")
	}
	if p.LogitBias != nil && len(*p.LogitBias) > 0 {
		out = append(out, "logit_bias")
	}
	if p.PresencePenalty != nil {
		out = append(out, "presence_penalty")
	}
	if p.FrequencyPenalty != nil {
		out = append(out, "frequency_penalty")
	}
	if p.Audio != nil || slices.Contains(p.Modalities, "audio") {
		out = append(out, "audio")
	}
	if p.Prediction != nil {
		out = append(out, "prediction")
	}
	if p.WebSearchOptions != nil {
		out = append(out, "web_search_options")
	}
	return out
}

// Resolve the wire lazily, after checking for custom tools and model support.
func customToolEndpointCheck(ctx *schemas.BifrostContext, provider schemas.Provider, key *schemas.Key, model string, requestType schemas.RequestType) func() bool {
	return func() bool {
		// The Responses-to-Chat adapter carries only function tools.
		if requestType == schemas.ResponsesRequest && ctx.Value(schemas.BifrostContextKeyChangeRequestType) == schemas.ChatCompletionRequest {
			return false
		}
		capable, ok := provider.(schemas.CustomToolProvider)
		return !ok || capable.SupportsCustomTools(ctx, *key, model, requestType)
	}
}

func prepareResponsesRequest(ctx *schemas.BifrostContext, config *schemas.ProviderConfig, provider schemas.Provider, key schemas.Key, r *schemas.BifrostResponsesRequest, requestType schemas.RequestType) (*schemas.BifrostResponsesRequest, *schemas.BifrostError) {
	if r != nil && r.GatewaySafeguardReview && !anthropic.SupportsNativeSafeguards(ctx, provider.GetProviderKey(), r.Model) {
		// The gateway reviews this attempt instead of the provider.
		if r.Params != nil {
			copyReq, params := *r, *r.Params
			params.ExtraParams = maps.Clone(params.ExtraParams)
			delete(params.ExtraParams, "safeguards")
			copyReq.Params = &params
			r = &copyReq
		}
	}
	r = restoreResponsesBillingHeader(ctx, provider.GetProviderKey(), r)
	r = promptCacheResponsesRequest(ctx, config, provider.GetProviderKey(), r)
	if r == nil {
		return nil, nil
	}
	var supported bool
	if capable, ok := provider.(schemas.ResponsesNamespaceToolProvider); ok {
		supported = capable.SupportsResponsesNamespaceTools(ctx, key, r.Model)
	} else {
		supported = providerUtils.ResponsesNamespaceToolsSupported(ctx, schemas.ResolveBaseProvider(ctx, provider.GetProviderKey()), r.Model)
	}
	var bifrostErr *schemas.BifrostError
	allowsNative := customToolEndpointCheck(ctx, provider, &key, r.Model, requestType)
	if !supported || providerUtils.ResponsesAdditionalToolsNeedHoist(ctx, provider.GetProviderKey(), r, allowsNative) {
		if r, bifrostErr = hoistResponsesAdditionalTools(r); bifrostErr != nil {
			return nil, bifrostErr
		}
	}
	if !supported {
		if r, bifrostErr = hoistClientToolSearchOutputTools(ctx, r); bifrostErr != nil {
			return nil, bifrostErr
		}
	}
	// Codex's explicit "functions" namespace is the default namespace by definition,
	// so it is unwrapped for every wire before the support check: Bedrock Mantle
	// reserves the name, and flattening wires would otherwise prefix its members.
	if r, bifrostErr = providerUtils.UnwrapDefaultNamespaceTools(r); bifrostErr != nil {
		return nil, bifrostErr
	}
	// Before flattening, so namespace members keep the caller's namespace.
	r = providerUtils.RewriteResponsesCustomTools(ctx, provider.GetProviderKey(), r, allowsNative)
	// When supported, namespaces pass through and the request carries no alias map.
	if !supported {
		if r, bifrostErr = providerUtils.FlattenResponsesNamespaceTools(ctx, r); bifrostErr != nil {
			return nil, bifrostErr
		}
		// Google loads what a client search found from the search's result.
		if declaresClientToolSearch(r) && schemas.IsGeminiModelFamily(ctx, r.Model) && gemini.ShouldUseGeminiInteractions(ctx, r) {
			if r, bifrostErr = providerUtils.FlattenLoadedNamespaceTools(ctx, r); bifrostErr != nil {
				return nil, bifrostErr
			}
			r = declareChosenLoadedTools(r)
		}
	}
	r = resolveAdvisorToolAliases(ctx, key, r)
	// Last, so tools hoisted out of additional_tools items and namespaces are normalized and aliased too.
	return normalizeResponsesToolSchemas(ctx, provider.GetProviderKey(), r), nil
}

// normalizeResponsesToolSchemas applies toolSchemaPolicy to the request's tool
// schemas, with the same copy-on-write guarantee as promptCacheResponsesRequest:
// a request without tools returns before any lookup, and one whose model accepts
// every schema, or whose tools need no change, is returned unchanged and allocates
// nothing.
//
// This sits on the shared dispatch path rather than in any one provider because
// the affected models are reached through several: DeepSeek natively,
// moonshotai.kimi-k3 through Bedrock, and OpenAI-compatible gateways fronting
// either.
func normalizeResponsesToolSchemas(ctx *schemas.BifrostContext, provider schemas.ModelProvider, r *schemas.BifrostResponsesRequest) *schemas.BifrostResponsesRequest {
	if r == nil || r.Params == nil || len(r.Params.Tools) == 0 {
		return r
	}
	policy := toolSchemaPolicy(schemas.ResolveModelCaps(schemas.ResolveBaseProvider(ctx, provider), schemas.ResolveCanonicalModel(ctx, r.Model)))
	if policy.IsZero() {
		return r
	}
	tools, changed := providerUtils.ApplyResponsesToolSchemaPolicy(r.Params.Tools, policy)
	if !changed {
		return r
	}
	params := *r.Params
	params.Tools = tools
	cp := *r
	cp.Params = &params
	return &cp
}

// normalizeChatToolSchemas is the Chat Completions parallel of
// normalizeResponsesToolSchemas, with the same guarantees.
func normalizeChatToolSchemas(ctx *schemas.BifrostContext, provider schemas.ModelProvider, r *schemas.BifrostChatRequest) *schemas.BifrostChatRequest {
	if r == nil || r.Params == nil || len(r.Params.Tools) == 0 {
		return r
	}
	policy := toolSchemaPolicy(schemas.ResolveModelCaps(schemas.ResolveBaseProvider(ctx, provider), schemas.ResolveCanonicalModel(ctx, r.Model)))
	if policy.IsZero() {
		return r
	}
	tools, changed := providerUtils.ApplyChatToolSchemaPolicy(r.Params.Tools, policy)
	if !changed {
		return r
	}
	params := *r.Params
	params.Tools = tools
	cp := *r
	cp.Params = &params
	return &cp
}

// moonshotSchemaFormats is the string `format` allowlist kimi-k3's tool validator
// accepts, verified on Bedrock 2026-10-08; any other value fails the request.
var moonshotSchemaFormats = []string{"date", "date-time", "time", "duration", "email", "hostname", "ipv4", "ipv6", "uri", "uuid"}

// toolSchemaPolicy returns the tool-schema subset the attempt's model accepts. The
// datasheet row decides; without one, only families with a verified rejection are
// restricted, so every other model keeps its exact tool bytes and prompt-cache key.
// Verified live: OpenAI, Anthropic (direct and on Bedrock) and Gemini accept `\0`,
// lookaround and every format; DeepSeek rejects `\0` with a 400; kimi-k3 on Bedrock
// rejects `\0`, lookaround and non-allowlisted nested string formats with HTTP 200
// and an empty stream. The fallback checks the model, never the provider: kimi
// behind an OpenAI-compatible custom provider is still kimi. Dropping every pattern is
// row-only (zai.glm-5.3 on Bedrock rejects a top-level `(?:...)` pattern with no usable
// error), because GLM-5 and 4.7 accept them.
func toolSchemaPolicy(caps schemas.ModelCaps) providerUtils.ToolSchemaPolicy {
	moonshot := schemas.IsMoonshotModel(caps.Model())
	relaxed := moonshot || schemas.IsDeepSeekModel(caps.Model())
	var formats []string
	if moonshot {
		formats = moonshotSchemaFormats
	}
	return providerUtils.ToolSchemaPolicy{
		NormalizeNULEscape: !caps.SupportsRegexNULEscape(!relaxed),
		StripLookaround:    !caps.SupportsRegexLookaround(!relaxed),
		DropPattern:        !caps.SupportsSchemaPattern(true),
		StringFormats:      caps.SupportedSchemaFormats(formats),
	}
}

// keyServiceTier returns the service tier the attempt's resolved alias sets, else the key's, or
// nil. A key with neither a tier nor aliases returns before the context lookup.
func keyServiceTier(ctx *schemas.BifrostContext, key *schemas.Key) *schemas.BifrostServiceTier {
	if len(key.Aliases) > 0 {
		if ra := schemas.GetResolvedAlias(ctx); ra != nil && ra.Config != nil && ra.Config.ServiceTier != nil {
			return ra.Config.ServiceTier
		}
	}
	return key.ServiceTier
}

// applyKeyServiceTierChat sets service_tier to the attempt's alias or key tier, overriding the
// caller's: a tier set on a key or alias is enforced, and the caller's tier passes through only
// when neither sets one. On a raw-body request the Anthropic and Gemini providers write this tier
// into the forwarded body. Copy-on-write: the caller's request is never mutated, and a key
// without a tier, or a request already carrying the same tier, is returned as-is with no allocation.
func applyKeyServiceTierChat(ctx *schemas.BifrostContext, key *schemas.Key, r *schemas.BifrostChatRequest) *schemas.BifrostChatRequest {
	if r == nil {
		return r
	}
	tier := keyServiceTier(ctx, key)
	if tier == nil || (r.Params != nil && r.Params.ServiceTier != nil && *r.Params.ServiceTier == *tier) {
		return r
	}
	var params schemas.ChatParameters
	if r.Params != nil {
		params = *r.Params
	}
	params.ServiceTier = tier
	cp := *r
	cp.Params = &params
	return &cp
}

// applyKeyServiceTierResponses is the Responses API parallel of applyKeyServiceTierChat.
func applyKeyServiceTierResponses(ctx *schemas.BifrostContext, key *schemas.Key, r *schemas.BifrostResponsesRequest) *schemas.BifrostResponsesRequest {
	if r == nil {
		return r
	}
	tier := keyServiceTier(ctx, key)
	if tier == nil || (r.Params != nil && r.Params.ServiceTier != nil && *r.Params.ServiceTier == *tier) {
		return r
	}
	var params schemas.ResponsesParameters
	if r.Params != nil {
		params = *r.Params
	}
	params.ServiceTier = tier
	cp := *r
	cp.Params = &params
	return &cp
}

// prepareChatRequest is the Chat Completions parallel of prepareResponsesRequest.
func prepareChatRequest(ctx *schemas.BifrostContext, config *schemas.ProviderConfig, p schemas.Provider, key *schemas.Key, r *schemas.BifrostChatRequest) *schemas.BifrostChatRequest {
	if r == nil {
		return nil
	}
	provider := p.GetProviderKey()
	allowsNative := customToolEndpointCheck(ctx, p, key, r.Model, schemas.ChatCompletionRequest)
	r = providerUtils.RewriteChatCustomTools(ctx, provider, r, allowsNative)
	r = promptCacheChatRequest(ctx, config, provider, r)
	return normalizeChatToolSchemas(ctx, provider, r)
}

// promptCacheChatRequest is the Chat Completions parallel of
// promptCacheResponsesRequest, with the same copy-on-write guarantee.
// It also strips Bedrock cachePoint markers when the attempt targets a wire or model
// that cannot act on them.
func promptCacheChatRequest(ctx *schemas.BifrostContext, config *schemas.ProviderConfig, provider schemas.ModelProvider, r *schemas.BifrostChatRequest) *schemas.BifrostChatRequest {
	if r == nil {
		return r
	}
	baseProvider := schemas.ResolveBaseProvider(ctx, provider)
	if !providerUtils.ChatCachePointsSupported(baseProvider, schemas.ResolveCanonicalModel(ctx, r.Model)) {
		if input, stripped := providerUtils.StripChatCachePoints(r.Input); stripped {
			cp := *r
			cp.Input = input
			r = &cp
		}
	}
	if config == nil {
		return r
	}
	promptCache := providerUtils.ResolvePromptCacheConfig(ctx, config.PromptCache)
	if !providerUtils.PromptCacheInjectionEnabled(promptCache, baseProvider, schemas.ResolveCanonicalModel(ctx, r.Model)) {
		return r
	}
	cp := *r
	cp.Input = providerUtils.InjectChatCacheBreakpointsSkipping(promptCache, r.Input, injectedMCPInstructionsChatIndex(ctx, r.Input))
	return &cp
}

// injectedMCPInstructionsChatIndex returns the position of the system message the MCP tool
// manager prepended with its server instructions, or -1. Cache points are the caller's
// configuration over the caller's transcript, so they resolve with that message skipped:
// otherwise every index shifts by one and the auto marker lands on the gateway's text.
func injectedMCPInstructionsChatIndex(ctx *schemas.BifrostContext, input []schemas.ChatMessage) int {
	instructions := injectedMCPInstructions(ctx)
	if instructions == nil {
		return -1
	}
	for i := range input {
		msg := &input[i]
		if msg.Role == schemas.ChatMessageRoleSystem && msg.Content != nil && msg.Content.ContentStr != nil &&
			(msg.Content.ContentStr == instructions || *msg.Content.ContentStr == *instructions) {
			return i
		}
	}
	return -1
}

// injectedMCPInstructionsResponsesIndex is the Responses parallel, for a chat turn that is
// dispatched through the Responses API and carries the injected message as an input item.
func injectedMCPInstructionsResponsesIndex(ctx *schemas.BifrostContext, input []schemas.ResponsesMessage) int {
	instructions := injectedMCPInstructions(ctx)
	if instructions == nil {
		return -1
	}
	for i := range input {
		msg := &input[i]
		if msg.Role == nil || *msg.Role != schemas.ResponsesInputMessageRoleSystem || msg.Content == nil {
			continue
		}
		if s := msg.Content.ContentStr; s != nil && *s == *instructions {
			return i
		}
		if blocks := msg.Content.ContentBlocks; len(blocks) == 1 && blocks[0].Text != nil && *blocks[0].Text == *instructions {
			return i
		}
	}
	return -1
}

// injectedMCPInstructions returns the MCP server instructions the tool manager prepended to
// this request as a system message, or nil.
func injectedMCPInstructions(ctx *schemas.BifrostContext) *string {
	if ctx == nil {
		return nil
	}
	instructions, _ := ctx.Value(schemas.BifrostContextKeyMCPInstructionsText).(*string)
	return instructions
}

// dispatchChat sends one chat completion to the provider, converting through the
// Responses API when the request is marked for it or the provider rejects it in
// favour of /v1/responses (see replayChatViaResponses). chatRequest is what goes on
// the wire; original is the caller's request, used only to backfill echoed params, so
// a turn Bifrost rewrote (injected tools, appended tool results) still echoes what the
// caller sent.
func (bifrost *Bifrost) dispatchChat(ctx *schemas.BifrostContext, provider schemas.Provider, config *schemas.ProviderConfig, key schemas.Key, chatRequest, original *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	request := chatRequest
	chatRequest = applyKeyServiceTierChat(ctx, &key, chatRequest)
	if bifrostError := routeChatReasoningMode(ctx, provider, chatRequest); bifrostError != nil {
		return nil, bifrostError
	}
	automatic := bifrost.chatViaResponses(ctx, provider, request, chatRequest)
	if changeType, _ := ctx.Value(schemas.BifrostContextKeyChangeRequestType).(schemas.RequestType); automatic || changeType == schemas.ResponsesRequest {
		responsesRequest := chatRequest.ToResponsesRequest()
		if responsesRequest != nil {
			if automatic {
				applyChatStoreDefault(chatRequest, responsesRequest)
			}
			responsesRequest, bifrostError := prepareResponsesRequest(ctx, config, provider, key, responsesRequest, schemas.ResponsesRequest)
			if bifrostError != nil {
				return nil, bifrostError
			}
			responsesResponse, bifrostError := provider.Responses(ctx, key, responsesRequest)
			if bifrostError != nil {
				return nil, bifrostError
			}
			providerUtils.RestoreResponsesToolCalls(responsesRequest, responsesResponse)
			chatResponse := responsesResponse.ToBifrostChatResponse()
			if chatResponse != nil {
				// RawResponse is still the Responses body; integrations must not echo it as chat.
				chatResponse.ExtraFields.ConvertedRequestType = schemas.ResponsesRequest
				chatResponse.BackfillParams(original)
			}
			return chatResponse, nil
		}
	}
	preparedRequest := prepareChatRequest(ctx, config, provider, &key, chatRequest)
	chatCompletionResponse, bifrostError := provider.ChatCompletion(ctx, key, preparedRequest)
	if bifrostError != nil {
		if bifrost.replayChatViaResponses(ctx, provider, request, chatRequest, bifrostError) {
			return bifrost.dispatchChat(ctx, provider, config, key, request, original)
		}
		return nil, bifrostError
	}
	providerUtils.RestoreChatCustomToolCalls(preparedRequest, chatCompletionResponse)
	chatCompletionResponse.BackfillParams(original)
	return chatCompletionResponse, nil
}

// dispatchResponses is the Responses API parallel of dispatchChat.
func (bifrost *Bifrost) dispatchResponses(ctx *schemas.BifrostContext, provider schemas.Provider, config *schemas.ProviderConfig, key schemas.Key, responsesRequest, original *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	responsesRequest = applyKeyServiceTierResponses(ctx, &key, responsesRequest)
	// Prepared BEFORE the chat-fallback branch: ToChatRequest keeps only function
	// tools, so a namespace that reached it unflattened would be dropped silently.
	preparedRequest, bifrostError := prepareResponsesRequest(ctx, config, provider, key, responsesRequest, schemas.ResponsesRequest)
	if bifrostError != nil {
		return nil, bifrostError
	}
	if changeType, ok := ctx.Value(schemas.BifrostContextKeyChangeRequestType).(schemas.RequestType); ok && changeType == schemas.ChatCompletionRequest {
		chatRequest := preparedRequest.ToChatRequest()
		if chatRequest != nil {
			chatCompletionResponse, bifrostError := provider.ChatCompletion(ctx, key, chatRequest)
			if bifrostError != nil {
				return nil, bifrostError
			}
			responsesResponse := chatCompletionResponse.ToBifrostResponsesResponse()
			responsesResponse.BackfillParams(original)
			// RawResponse is still the chat body; integrations must not echo it as Responses.
			responsesResponse.ExtraFields.ConvertedRequestType = schemas.ChatCompletionRequest
			providerUtils.RestoreResponsesToolCalls(preparedRequest, responsesResponse)
			return responsesResponse, nil
		}
	}
	responsesResponse, bifrostError := provider.Responses(ctx, key, preparedRequest)
	if bifrostError != nil {
		return nil, bifrostError
	}
	responsesResponse.BackfillParams(original)
	providerUtils.RestoreResponsesToolCalls(preparedRequest, responsesResponse)
	return responsesResponse, nil
}

// dispatchChatStream opens one chat completion stream, converting through the
// Responses API when the request is marked for it or the provider rejects it in
// favour of /v1/responses.
func (bifrost *Bifrost) dispatchChatStream(ctx *schemas.BifrostContext, provider schemas.Provider, config *schemas.ProviderConfig, key schemas.Key, chatRequest *schemas.BifrostChatRequest, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context)) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	request := chatRequest
	chatRequest = applyKeyServiceTierChat(ctx, &key, chatRequest)
	if bifrostError := routeChatReasoningMode(ctx, provider, chatRequest); bifrostError != nil {
		return nil, bifrostError
	}
	automatic := bifrost.chatViaResponses(ctx, provider, request, chatRequest)
	if changeType, _ := ctx.Value(schemas.BifrostContextKeyChangeRequestType).(schemas.RequestType); automatic || changeType == schemas.ResponsesRequest {
		responsesRequest := chatRequest.ToResponsesRequest()
		if responsesRequest != nil {
			if automatic {
				applyChatStoreDefault(chatRequest, responsesRequest)
			}
			responsesRequest, bifrostError := prepareResponsesRequest(ctx, config, provider, key, responsesRequest, schemas.ResponsesRequest)
			if bifrostError != nil {
				return nil, bifrostError
			}
			// Custom tool events are restored before the conversion to chat chunks sees them.
			return provider.ResponsesStream(ctx, providerUtils.WrapResponsesToolRestorePostHookRunner(wrapConvertedStreamPostHookRunner(postHookRunner, schemas.ResponsesRequest), responsesRequest), postHookSpanFinalizer, key, responsesRequest)
		}
	}
	preparedRequest := prepareChatRequest(ctx, config, provider, &key, chatRequest)
	stream, bifrostError := provider.ChatCompletionStream(ctx, providerUtils.WrapChatCustomToolRestorePostHookRunner(postHookRunner, preparedRequest), postHookSpanFinalizer, key, preparedRequest)
	if bifrostError != nil && bifrost.replayChatViaResponses(ctx, provider, request, chatRequest, bifrostError) {
		return bifrost.dispatchChatStream(ctx, provider, config, key, request, postHookRunner, postHookSpanFinalizer)
	}
	return stream, bifrostError
}

// dispatchResponsesStream opens one Responses API stream, converting through chat
// completions when the request is marked for it.
func (bifrost *Bifrost) dispatchResponsesStream(ctx *schemas.BifrostContext, provider schemas.Provider, config *schemas.ProviderConfig, key schemas.Key, responsesRequest *schemas.BifrostResponsesRequest, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context)) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	responsesRequest = applyKeyServiceTierResponses(ctx, &key, responsesRequest)
	// Prepared BEFORE the chat-fallback branch: ToChatRequest keeps only function
	// tools, so a namespace that reached it unflattened would be dropped silently.
	preparedRequest, bifrostError := prepareResponsesRequest(ctx, config, provider, key, responsesRequest, schemas.ResponsesRequest)
	if bifrostError != nil {
		return nil, bifrostError
	}
	if changeType, ok := ctx.Value(schemas.BifrostContextKeyChangeRequestType).(schemas.RequestType); ok && changeType == schemas.ChatCompletionRequest {
		chatRequest := preparedRequest.ToChatRequest()
		if chatRequest != nil {
			// The providers' chat streaming handler re-assembles Responses events from the
			// chat chunks when this flag is set, so the caller still gets a Responses stream.
			ctx.SetValue(schemas.BifrostContextKeyIsResponsesToChatCompletionFallback, true)
			return provider.ChatCompletionStream(ctx, providerUtils.WrapResponsesToolRestorePostHookRunner(postHookRunner, preparedRequest), postHookSpanFinalizer, key, chatRequest)
		}
	}
	// The prepared request carries the alias map; the wrapped runner restores the
	// caller's tool names on every chunk before the post hooks see it.
	return provider.ResponsesStream(ctx, providerUtils.WrapResponsesToolRestorePostHookRunner(postHookRunner, preparedRequest), postHookSpanFinalizer, key, preparedRequest)
}

// prepareFileUploadContent reads an upload's FileSource into File for a provider that does not
// stream it (does not implement schemas.FileSourceUploader). FileSource is used instead of File,
// as a streaming provider does, even when File already holds other bytes. Once read, the bytes are
// kept in File and FileSource is cleared, so a retry or a fallback reads the file once and every
// provider sends the same content. A streaming provider gets the request untouched and the file is
// never held in memory.
func prepareFileUploadContent(provider schemas.Provider, request *schemas.BifrostFileUploadRequest) *schemas.BifrostError {
	if request == nil || request.FileSource == nil {
		return nil
	}
	if _, streams := provider.(schemas.FileSourceUploader); streams {
		return nil
	}
	file, err := schemas.ReadBodySource(request.FileSource)
	if err != nil {
		return &schemas.BifrostError{
			IsBifrostError: true,
			Error:          &schemas.ErrorField{Message: "failed to read uploaded file content", Error: err},
		}
	}
	request.File = file
	request.FileSource = nil
	return nil
}

// preparePassthroughBody reads a passthrough request's BodySource into Body for a provider that
// does not stream it (does not implement schemas.PassthroughBodySourceSender). The bytes are kept
// on the request, so a retry or a fallback reads the body once. A streaming provider gets the
// request untouched and the body is never held in memory.
func preparePassthroughBody(provider schemas.Provider, request *schemas.BifrostPassthroughRequest) *schemas.BifrostError {
	if request == nil || request.BodySource == nil || len(request.Body) > 0 {
		return nil
	}
	if _, streams := provider.(schemas.PassthroughBodySourceSender); streams {
		return nil
	}
	body, err := schemas.ReadBodySource(request.BodySource)
	if err != nil {
		return &schemas.BifrostError{
			IsBifrostError: true,
			Error:          &schemas.ErrorField{Message: "failed to read passthrough request body", Error: err},
		}
	}
	request.Body = body
	return nil
}

// handleProviderRequest handles the request to the provider based on the request type
// key is used for single-key operations, keys is used for batch/file operations that need multiple keys
func (bifrost *Bifrost) handleProviderRequest(provider schemas.Provider, config *schemas.ProviderConfig, req *ChannelMessage, key schemas.Key, keys []schemas.Key) (*schemas.BifrostResponse, *schemas.BifrostError) {
	response := &schemas.BifrostResponse{}
	switch req.RequestType {
	case schemas.ListModelsRequest:
		listModelsResponse, bifrostError := provider.ListModels(req.Context, keys, req.BifrostRequest.ListModelsRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ListModelsResponse = listModelsResponse
	case schemas.ModelRetrieveRequest:
		modelRetrieveResponse, bifrostError := provider.ModelRetrieve(req.Context, key, req.BifrostRequest.ModelRetrieveRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ModelRetrieveResponse = modelRetrieveResponse
	case schemas.TextCompletionRequest:
		if changeType, ok := req.Context.Value(schemas.BifrostContextKeyChangeRequestType).(schemas.RequestType); ok && changeType == schemas.ChatCompletionRequest {
			chatRequest := req.BifrostRequest.TextCompletionRequest.ToBifrostChatRequest()
			if chatRequest != nil {
				chatRequest = prepareChatRequest(req.Context, config, provider, &key, chatRequest)
				chatCompletionResponse, bifrostError := provider.ChatCompletion(req.Context, key, chatRequest)
				if bifrostError != nil {
					return nil, bifrostError
				}
				response.TextCompletionResponse = chatCompletionResponse.ToBifrostTextCompletionResponse()
				if response.TextCompletionResponse != nil {
					// RawResponse is still the chat body; integrations must not echo it as text.
					response.TextCompletionResponse.ExtraFields.ConvertedRequestType = schemas.ChatCompletionRequest
				}
				break
			}
		}
		textCompletionResponse, bifrostError := provider.TextCompletion(req.Context, key, req.BifrostRequest.TextCompletionRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.TextCompletionResponse = textCompletionResponse
	case schemas.ChatCompletionRequest:
		chatResponse, bifrostError := bifrost.dispatchChat(req.Context, provider, config, key, req.BifrostRequest.ChatRequest, req.BifrostRequest.ChatRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ChatResponse = chatResponse
	case schemas.ResponsesRequest:
		responsesResponse, bifrostError := bifrost.dispatchResponses(req.Context, provider, config, key, req.BifrostRequest.ResponsesRequest, req.BifrostRequest.ResponsesRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ResponsesResponse = responsesResponse
	case schemas.CountTokensRequest:
		countTokensRequest, bifrostError := prepareResponsesRequest(req.Context, nil, provider, key, req.BifrostRequest.CountTokensRequest, schemas.CountTokensRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		countTokensResponse, bifrostError := provider.CountTokens(req.Context, key, countTokensRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.CountTokensResponse = countTokensResponse
	case schemas.ResponsesRetrieveRequest:
		lifecycle, ok := provider.(schemas.ResponsesLifecycleProvider)
		if !ok {
			return nil, providerUtils.NewUnsupportedOperationError(schemas.ResponsesRetrieveRequest, provider.GetProviderKey())
		}
		retrieveResp, bifrostError := callAcrossKeys(req.Context, key, keys, func(k schemas.Key) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
			return lifecycle.ResponsesRetrieve(req.Context, k, req.BifrostRequest.ResponsesRetrieveRequest)
		})
		if bifrostError != nil {
			return nil, bifrostError
		}
		if retrieveResp != nil {
			providerUtils.RestoreRetrievedCustomToolCalls(retrieveResp)
		}
		response.ResponsesResponse = retrieveResp
	case schemas.ResponsesDeleteRequest:
		lifecycle, ok := provider.(schemas.ResponsesLifecycleProvider)
		if !ok {
			return nil, providerUtils.NewUnsupportedOperationError(schemas.ResponsesDeleteRequest, provider.GetProviderKey())
		}
		deleteResp, bifrostError := callAcrossKeys(req.Context, key, keys, func(k schemas.Key) (*schemas.BifrostResponsesDeleteResponse, *schemas.BifrostError) {
			return lifecycle.ResponsesDelete(req.Context, k, req.BifrostRequest.ResponsesDeleteRequest)
		})
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ResponsesDeleteResponse = deleteResp
	case schemas.ResponsesCancelRequest:
		lifecycle, ok := provider.(schemas.ResponsesLifecycleProvider)
		if !ok {
			return nil, providerUtils.NewUnsupportedOperationError(schemas.ResponsesCancelRequest, provider.GetProviderKey())
		}
		cancelResp, bifrostError := callAcrossKeys(req.Context, key, keys, func(k schemas.Key) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
			return lifecycle.ResponsesCancel(req.Context, k, req.BifrostRequest.ResponsesCancelRequest)
		})
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ResponsesResponse = cancelResp
	case schemas.ResponsesInputItemsRequest:
		lifecycle, ok := provider.(schemas.ResponsesLifecycleProvider)
		if !ok {
			return nil, providerUtils.NewUnsupportedOperationError(schemas.ResponsesInputItemsRequest, provider.GetProviderKey())
		}
		itemsResp, bifrostError := callAcrossKeys(req.Context, key, keys, func(k schemas.Key) (*schemas.BifrostResponsesInputItemsResponse, *schemas.BifrostError) {
			return lifecycle.ResponsesInputItems(req.Context, k, req.BifrostRequest.ResponsesInputItemsRequest)
		})
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ResponsesInputItemsResponse = itemsResp
	case schemas.CompactionRequest:
		compactionRequest, restoreCompaction := providerUtils.RewriteCompactionCustomCalls(req.Context, provider.GetProviderKey(), req.BifrostRequest.CompactionRequest)
		compactionResponse, bifrostError := provider.Compaction(req.Context, key, compactionRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		restoreCompaction(compactionResponse)
		response.CompactionResponse = compactionResponse
	case schemas.EmbeddingRequest:
		embeddingResponse, bifrostError := provider.Embedding(req.Context, key, req.BifrostRequest.EmbeddingRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		embeddingResponse.BackfillParams(req.BifrostRequest.EmbeddingRequest)
		response.EmbeddingResponse = embeddingResponse
	case schemas.RerankRequest:
		rerankResponse, bifrostError := provider.Rerank(req.Context, key, req.BifrostRequest.RerankRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.RerankResponse = rerankResponse
	case schemas.DecisionRequest:
		var decisionResponse *schemas.BifrostDecisionResponse
		var bifrostError *schemas.BifrostError
		if changeType, ok := req.Context.Value(schemas.BifrostContextKeyChangeRequestType).(schemas.RequestType); ok && changeType == schemas.ResponsesRequest {
			// The compat plugin (convert_decision_to_responses) marked this decision for
			// emulation because the model catalog does not list the model as a native
			// decisions model: answer it through the model's Responses API (tool calling /
			// structured output). As with the other compat conversions, the provider's
			// Responses method checks the operation it actually runs.
			decisionResponse, bifrostError = bifrost.emulateDecisionViaResponses(req.Context, provider, key, req.BifrostRequest.DecisionRequest)
		} else {
			decisionResponse, bifrostError = provider.Decision(req.Context, key, req.BifrostRequest.DecisionRequest)
		}
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.DecisionResponse = decisionResponse
	case schemas.OCRRequest:
		var customProviderConfig *schemas.CustomProviderConfig
		if config != nil {
			customProviderConfig = config.CustomProviderConfig
		}
		if bifrostError := providerUtils.CheckOperationAllowed(provider.GetProviderKey(), customProviderConfig, schemas.OCRRequest); bifrostError != nil {
			if req.BifrostRequest.OCRRequest != nil {
				bifrostError.ExtraFields.OriginalModelRequested = req.BifrostRequest.OCRRequest.Model
			}
			return nil, bifrostError
		}
		ocrResponse, bifrostError := provider.OCR(req.Context, key, req.BifrostRequest.OCRRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.OCRResponse = ocrResponse
	case schemas.SpeechRequest:
		speechResponse, bifrostError := provider.Speech(req.Context, key, req.BifrostRequest.SpeechRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		speechResponse.BackfillParams(req.BifrostRequest.SpeechRequest)
		response.SpeechResponse = speechResponse
	case schemas.TranscriptionRequest:
		transcriptionResponse, bifrostError := provider.Transcription(req.Context, key, req.BifrostRequest.TranscriptionRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		transcriptionResponse.BackfillParams(req.BifrostRequest.TranscriptionRequest)
		response.TranscriptionResponse = transcriptionResponse
	case schemas.ImageGenerationRequest:
		imageResponse, bifrostError := provider.ImageGeneration(req.Context, key, req.BifrostRequest.ImageGenerationRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		imageResponse.BackfillParams(&req.BifrostRequest)
		response.ImageGenerationResponse = imageResponse
	case schemas.ImageEditRequest:
		imageEditResponse, bifrostError := provider.ImageEdit(req.Context, key, req.BifrostRequest.ImageEditRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		imageEditResponse.BackfillParams(&req.BifrostRequest)
		response.ImageGenerationResponse = imageEditResponse
	case schemas.ImageVariationRequest:
		imageVariationResponse, bifrostError := provider.ImageVariation(req.Context, key, req.BifrostRequest.ImageVariationRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		imageVariationResponse.BackfillParams(&req.BifrostRequest)
		response.ImageGenerationResponse = imageVariationResponse
	case schemas.VideoGenerationRequest:
		videoGenerationResponse, bifrostError := provider.VideoGeneration(req.Context, key, req.BifrostRequest.VideoGenerationRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		videoGenerationResponse.BackfillParams(&req.BifrostRequest)
		response.VideoGenerationResponse = videoGenerationResponse
	case schemas.VideoEditRequest:
		originalModel := req.BifrostRequest.VideoEditRequest.Model
		videoEditResponse, bifrostError := callAcrossKeys(req.Context, key, keys, func(k schemas.Key) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
			if len(keys) > 0 {
				applyKeyAlias(req, k, originalModel)
			}
			return provider.VideoEdit(req.Context, k, req.BifrostRequest.VideoEditRequest)
		})
		if bifrostError != nil {
			return nil, bifrostError
		}
		videoEditResponse.BackfillParams(&req.BifrostRequest)
		response.VideoGenerationResponse = videoEditResponse
	case schemas.VideoRetrieveRequest:
		videoRetrieveResponse, bifrostError := callAcrossKeys(req.Context, key, keys, func(k schemas.Key) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
			return provider.VideoRetrieve(req.Context, k, req.BifrostRequest.VideoRetrieveRequest)
		})
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.VideoGenerationResponse = videoRetrieveResponse
	case schemas.VideoDownloadRequest:
		videoDownloadResponse, bifrostError := callAcrossKeys(req.Context, key, keys, func(k schemas.Key) (*schemas.BifrostVideoDownloadResponse, *schemas.BifrostError) {
			return provider.VideoDownload(req.Context, k, req.BifrostRequest.VideoDownloadRequest)
		})
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.VideoDownloadResponse = videoDownloadResponse
	case schemas.VideoListRequest:
		videoListResponse, bifrostError := listVideosAcrossKeys(req.Context, provider, key, keys, req.BifrostRequest.VideoListRequest, bifrost.logger)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.VideoListResponse = videoListResponse
	case schemas.VideoDeleteRequest:
		videoDeleteResponse, bifrostError := callAcrossKeys(req.Context, key, keys, func(k schemas.Key) (*schemas.BifrostVideoDeleteResponse, *schemas.BifrostError) {
			return provider.VideoDelete(req.Context, k, req.BifrostRequest.VideoDeleteRequest)
		})
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.VideoDeleteResponse = videoDeleteResponse
	case schemas.VideoRemixRequest:
		videoRemixResponse, bifrostError := callAcrossKeys(req.Context, key, keys, func(k schemas.Key) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
			return provider.VideoRemix(req.Context, k, req.BifrostRequest.VideoRemixRequest)
		})
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.VideoGenerationResponse = videoRemixResponse
	case schemas.FileUploadRequest:
		if bifrostError := prepareFileUploadContent(provider, req.BifrostRequest.FileUploadRequest); bifrostError != nil {
			return nil, bifrostError
		}
		fileUploadResponse, bifrostError := provider.FileUpload(req.Context, key, req.BifrostRequest.FileUploadRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.FileUploadResponse = fileUploadResponse
	case schemas.FileListRequest:
		fileListResponse, bifrostError := provider.FileList(req.Context, keys, req.BifrostRequest.FileListRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.FileListResponse = fileListResponse
	case schemas.FileRetrieveRequest:
		fileRetrieveResponse, bifrostError := provider.FileRetrieve(req.Context, keys, req.BifrostRequest.FileRetrieveRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.FileRetrieveResponse = fileRetrieveResponse
	case schemas.FileDeleteRequest:
		fileDeleteResponse, bifrostError := provider.FileDelete(req.Context, keys, req.BifrostRequest.FileDeleteRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.FileDeleteResponse = fileDeleteResponse
	case schemas.FileContentRequest:
		fileContentResponse, bifrostError := provider.FileContent(req.Context, keys, req.BifrostRequest.FileContentRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		if fileContentResponse == nil {
			// Every caller reads the content of a successful response.
			return nil, providerUtils.NewBifrostOperationError("provider returned no file content", nil)
		}
		response.FileContentResponse = fileContentResponse
	case schemas.LiveContentRequest:
		live, ok := provider.(schemas.LiveProvider)
		if !ok {
			return nil, providerUtils.NewUnsupportedOperationError(schemas.LiveContentRequest, provider.GetProviderKey())
		}
		liveContentResponse, bifrostError := live.LiveSessionContent(req.Context, key, req.BifrostRequest.LiveContentRequest.SessionID)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.LiveContentResponse = liveContentResponse
	case schemas.CachedContentCreateRequest:
		cachedContentCreateResponse, bifrostError := provider.CachedContentCreate(req.Context, key, req.BifrostRequest.CachedContentCreateRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.CachedContentCreateResponse = cachedContentCreateResponse
	case schemas.CachedContentListRequest:
		cachedContentListResponse, bifrostError := provider.CachedContentList(req.Context, keys, req.BifrostRequest.CachedContentListRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.CachedContentListResponse = cachedContentListResponse
	case schemas.CachedContentRetrieveRequest:
		cachedContentRetrieveResponse, bifrostError := provider.CachedContentRetrieve(req.Context, keys, req.BifrostRequest.CachedContentRetrieveRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.CachedContentRetrieveResponse = cachedContentRetrieveResponse
	case schemas.CachedContentUpdateRequest:
		cachedContentUpdateResponse, bifrostError := provider.CachedContentUpdate(req.Context, keys, req.BifrostRequest.CachedContentUpdateRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.CachedContentUpdateResponse = cachedContentUpdateResponse
	case schemas.CachedContentDeleteRequest:
		cachedContentDeleteResponse, bifrostError := provider.CachedContentDelete(req.Context, keys, req.BifrostRequest.CachedContentDeleteRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.CachedContentDeleteResponse = cachedContentDeleteResponse
	case schemas.BatchCreateRequest:
		batchCreateResponse, bifrostError := provider.BatchCreate(req.Context, key, req.BifrostRequest.BatchCreateRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.BatchCreateResponse = batchCreateResponse
	case schemas.BatchListRequest:
		batchListResponse, bifrostError := provider.BatchList(req.Context, keys, req.BifrostRequest.BatchListRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.BatchListResponse = batchListResponse
	case schemas.BatchRetrieveRequest:
		batchRetrieveResponse, bifrostError := provider.BatchRetrieve(req.Context, keys, req.BifrostRequest.BatchRetrieveRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.BatchRetrieveResponse = batchRetrieveResponse
	case schemas.BatchCancelRequest:
		batchCancelResponse, bifrostError := provider.BatchCancel(req.Context, keys, req.BifrostRequest.BatchCancelRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.BatchCancelResponse = batchCancelResponse
	case schemas.BatchDeleteRequest:
		batchDeleteResponse, bifrostError := provider.BatchDelete(req.Context, keys, req.BifrostRequest.BatchDeleteRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.BatchDeleteResponse = batchDeleteResponse
	case schemas.BatchResultsRequest:
		batchResultsResponse, bifrostError := provider.BatchResults(req.Context, keys, req.BifrostRequest.BatchResultsRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.BatchResultsResponse = batchResultsResponse
	case schemas.ContainerCreateRequest:
		containerCreateResponse, bifrostError := provider.ContainerCreate(req.Context, key, req.BifrostRequest.ContainerCreateRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ContainerCreateResponse = containerCreateResponse
	case schemas.ContainerListRequest:
		containerListResponse, bifrostError := provider.ContainerList(req.Context, keys, req.BifrostRequest.ContainerListRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ContainerListResponse = containerListResponse
	case schemas.ContainerRetrieveRequest:
		containerRetrieveResponse, bifrostError := provider.ContainerRetrieve(req.Context, keys, req.BifrostRequest.ContainerRetrieveRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ContainerRetrieveResponse = containerRetrieveResponse
	case schemas.ContainerDeleteRequest:
		containerDeleteResponse, bifrostError := provider.ContainerDelete(req.Context, keys, req.BifrostRequest.ContainerDeleteRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ContainerDeleteResponse = containerDeleteResponse
	case schemas.ContainerFileCreateRequest:
		containerFileCreateResponse, bifrostError := callAcrossKeys(req.Context, key, keys, func(k schemas.Key) (*schemas.BifrostContainerFileCreateResponse, *schemas.BifrostError) {
			return provider.ContainerFileCreate(req.Context, k, req.BifrostRequest.ContainerFileCreateRequest)
		})
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ContainerFileCreateResponse = containerFileCreateResponse
	case schemas.ContainerFileListRequest:
		containerFileListResponse, bifrostError := provider.ContainerFileList(req.Context, keys, req.BifrostRequest.ContainerFileListRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ContainerFileListResponse = containerFileListResponse
	case schemas.ContainerFileRetrieveRequest:
		containerFileRetrieveResponse, bifrostError := provider.ContainerFileRetrieve(req.Context, keys, req.BifrostRequest.ContainerFileRetrieveRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ContainerFileRetrieveResponse = containerFileRetrieveResponse
	case schemas.ContainerFileContentRequest:
		containerFileContentResponse, bifrostError := provider.ContainerFileContent(req.Context, keys, req.BifrostRequest.ContainerFileContentRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ContainerFileContentResponse = containerFileContentResponse
	case schemas.ContainerFileDeleteRequest:
		containerFileDeleteResponse, bifrostError := provider.ContainerFileDelete(req.Context, keys, req.BifrostRequest.ContainerFileDeleteRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		response.ContainerFileDeleteResponse = containerFileDeleteResponse
	case schemas.PassthroughRequest:
		if bifrostError := preparePassthroughBody(provider, req.BifrostRequest.PassthroughRequest); bifrostError != nil {
			return nil, bifrostError
		}
		passthroughResponse, bifrostError := provider.Passthrough(req.Context, key, req.BifrostRequest.PassthroughRequest)
		if bifrostError != nil {
			return nil, bifrostError
		}
		if passthroughResponse != nil {
			passthroughResponse.Path = req.BifrostRequest.PassthroughRequest.Path
		}
		response.PassthroughResponse = passthroughResponse
	default:
		_, model, _ := req.BifrostRequest.GetRequestFields()
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: fmt.Sprintf("unsupported request type: %s", req.RequestType),
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            req.RequestType,
				Provider:               provider.GetProviderKey(),
				OriginalModelRequested: model,
				ResolvedModelUsed:      model,
			},
		}
	}
	return response, nil
}

// handleProviderStreamRequest handles the stream request to the provider based on the request type
func (bifrost *Bifrost) handleProviderStreamRequest(provider schemas.Provider, config *schemas.ProviderConfig, req *ChannelMessage, key schemas.Key, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context)) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	switch req.RequestType {
	case schemas.TextCompletionStreamRequest:
		if changeType, ok := req.Context.Value(schemas.BifrostContextKeyChangeRequestType).(schemas.RequestType); ok && changeType == schemas.ChatCompletionRequest {
			chatRequest := req.BifrostRequest.TextCompletionRequest.ToBifrostChatRequest()
			if chatRequest != nil {
				return provider.ChatCompletionStream(req.Context, wrapConvertedStreamPostHookRunner(postHookRunner, schemas.ChatCompletionRequest), postHookSpanFinalizer, key, prepareChatRequest(req.Context, config, provider, &key, chatRequest))
			}
		}
		return provider.TextCompletionStream(req.Context, postHookRunner, postHookSpanFinalizer, key, req.BifrostRequest.TextCompletionRequest)
	case schemas.ChatCompletionStreamRequest:
		return bifrost.dispatchChatStream(req.Context, provider, config, key, req.BifrostRequest.ChatRequest, postHookRunner, postHookSpanFinalizer)
	case schemas.ResponsesStreamRequest:
		return bifrost.dispatchResponsesStream(req.Context, provider, config, key, req.BifrostRequest.ResponsesRequest, postHookRunner, postHookSpanFinalizer)
	case schemas.ResponsesRetrieveStreamRequest:
		lifecycle, ok := provider.(schemas.ResponsesLifecycleProvider)
		if !ok {
			return nil, providerUtils.NewUnsupportedOperationError(schemas.ResponsesRetrieveStreamRequest, provider.GetProviderKey())
		}
		return lifecycle.ResponsesRetrieveStream(req.Context, providerUtils.WrapRetrievedCustomToolRestorePostHookRunner(postHookRunner), postHookSpanFinalizer, key, req.BifrostRequest.ResponsesRetrieveRequest)
	case schemas.SpeechStreamRequest:
		return provider.SpeechStream(req.Context, postHookRunner, postHookSpanFinalizer, key, req.BifrostRequest.SpeechRequest)
	case schemas.TranscriptionStreamRequest:
		return provider.TranscriptionStream(req.Context, postHookRunner, postHookSpanFinalizer, key, req.BifrostRequest.TranscriptionRequest)
	case schemas.ImageGenerationStreamRequest:
		return provider.ImageGenerationStream(req.Context, postHookRunner, postHookSpanFinalizer, key, req.BifrostRequest.ImageGenerationRequest)
	case schemas.ImageEditStreamRequest:
		return provider.ImageEditStream(req.Context, postHookRunner, postHookSpanFinalizer, key, req.BifrostRequest.ImageEditRequest)
	case schemas.PassthroughStreamRequest:
		if bifrostError := preparePassthroughBody(provider, req.BifrostRequest.PassthroughRequest); bifrostError != nil {
			return nil, bifrostError
		}
		return provider.PassthroughStream(req.Context, postHookRunner, postHookSpanFinalizer, key, req.BifrostRequest.PassthroughRequest)
	default:
		_, model, _ := req.BifrostRequest.GetRequestFields()
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: fmt.Sprintf("unsupported request type: %s", req.RequestType),
			},
			ExtraFields: schemas.BifrostErrorExtraFields{
				RequestType:            req.RequestType,
				Provider:               provider.GetProviderKey(),
				OriginalModelRequested: model,
				ResolvedModelUsed:      model,
			},
		}
	}
}

// PLUGIN MANAGEMENT

// RunLLMPreHooks executes PreHooks in order, tracks how many ran, and returns the final request, any short-circuit decision, and the count.
func (p *PluginPipeline) RunLLMPreHooks(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, int) {
	// If the skip plugin pipeline flag is set, skip the plugin pipeline
	if skipPluginPipeline, ok := ctx.Value(schemas.BifrostContextKeySkipPluginPipeline).(bool); ok && skipPluginPipeline {
		return req, nil, 0
	}
	var shortCircuit *schemas.LLMPluginShortCircuit
	var err error
	ctx.BlockRestrictedWrites()
	defer ctx.UnblockRestrictedWrites()
	for i, plugin := range p.llmPlugins {
		pluginName := plugin.GetName()
		p.logger.Debug("running pre-hook for plugin %s", pluginName)
		// Start span for this plugin's PreLLMHook. Capture the parent first so we can
		// restore it after this plugin ends: without the restore each plugin would set
		// itself active and never revert, so the next plugin would nest under this one
		// (a chain) instead of being a sibling. The overhead breakdown subtracts only
		// DIRECT children, so a chained plugin's time would be counted in both its own
		// bucket and the enclosing phase span's self-time (e.g. pipeline-pre).
		prevSpanID := ctx.Value(schemas.BifrostContextKeySpanID)
		spanID, handle := p.tracer.StartSpanID(ctx, pluginSpanNamesFor(pluginName).prehook, schemas.SpanKindPlugin)
		// Mirror the new span ID into ctx for nested operations (no valueCtx alloc).
		if spanID != "" {
			ctx.SetValue(schemas.BifrostContextKeySpanID, spanID)
		}

		pluginCtx := ctx.WithPluginScope(&pluginName)
		req, shortCircuit, err = plugin.PreLLMHook(pluginCtx, req)
		pluginCtx.ReleasePluginScope()

		// End span with appropriate status
		if err != nil {
			p.tracer.SetAttribute(handle, "error", err.Error())
			p.tracer.EndSpan(handle, schemas.SpanStatusError, err.Error())
			p.preHookErrors = append(p.preHookErrors, err)
			p.logger.Warn("error in PreLLMHook for plugin %s: %s", pluginName, err.Error())
		} else if shortCircuit != nil {
			p.tracer.SetAttribute(handle, "short_circuit", true)
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "short-circuit")
		} else {
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "")
		}
		// Restore the parent so the next plugin is a sibling, not chained under this one.
		ctx.SetValue(schemas.BifrostContextKeySpanID, prevSpanID)

		p.executedPreHooks = i + 1
		if shortCircuit != nil {
			return req, shortCircuit, p.executedPreHooks // short-circuit: only plugins up to and including i ran
		}
	}
	return req, nil, p.executedPreHooks
}

// RunPreRequestHooks executes PreRequestHook on each LLM plugin in registration order, once per
// top-level request. Plugins mutate req.Provider, req.Model, req.Fallbacks (and any other field
// they choose); mutations are committed to the shared *BifrostRequest and observed by every
// subsequent plugin, the provider call, and every fallback attempt. There is no short-circuit
// and errors are non-blocking — same semantics as RunLLMPreHooks: errors are logged as warnings
// and accumulated in p.preHookErrors, then the pipeline continues to the next plugin. The empty-
// provider validation in handleRequest/handleStreamRequest catches the case where no plugin
// successfully resolved a provider.
//
// Per-request semantics: unlike PreLLMHook (which runs again on every fallback), PreRequestHook
// runs exactly once at the top of handleRequest/handleStreamRequest, before any fan-out. When a
// transport already ran the phase on the same context through Bifrost.RunPreRequestHooks (e.g.
// the WebSocket Responses handler before its HTTP bridge), the next pass consumes that mark and is
// skipped: the routing decision the transport committed stands, and a rule chain such as
// A -> B, B -> C cannot advance a second hop.
func (p *PluginPipeline) RunPreRequestHooks(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) {
	// If the skip plugin pipeline flag is set, skip the plugin pipeline
	if skipPluginPipeline, ok := ctx.Value(schemas.BifrostContextKeySkipPluginPipeline).(bool); ok && skipPluginPipeline {
		return
	}
	if ctx.TakePreRequestHooksDone() {
		return
	}
	ctx.BlockRestrictedWrites()
	for _, plugin := range p.llmPlugins {
		pluginName := plugin.GetName()
		p.logger.Debug("running pre-request hook for plugin %s", pluginName)
		// Capture the parent so it can be restored after this plugin ends, keeping the
		// next plugin a sibling rather than chained under this one (see RunLLMPreHooks).
		prevSpanID := ctx.Value(schemas.BifrostContextKeySpanID)
		spanID, handle := p.tracer.StartSpanID(ctx, pluginSpanNamesFor(pluginName).prerequesthook, schemas.SpanKindPlugin)
		if spanID != "" {
			ctx.SetValue(schemas.BifrostContextKeySpanID, spanID)
		}

		pluginCtx := ctx.WithPluginScope(&pluginName)
		err := plugin.PreRequestHook(pluginCtx, req)
		pluginCtx.ReleasePluginScope()

		if err != nil {
			p.tracer.SetAttribute(handle, "error", err.Error())
			p.tracer.EndSpan(handle, schemas.SpanStatusError, err.Error())
			p.preHookErrors = append(p.preHookErrors, err)
			p.logger.Warn("error in PreRequestHook for plugin %s: %s", pluginName, err.Error())
		} else {
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "")
		}
		// Restore the parent so the next plugin is a sibling, not chained under this one.
		ctx.SetValue(schemas.BifrostContextKeySpanID, prevSpanID)
	}
	ctx.UnblockRestrictedWrites()

	// Commit the routing key pin. A model router target that names a key writes the pinned key ID to the
	// non-reserved BifrostContextKeyRoutingPinnedAPIKeyID during the blocked phase above — a
	// direct write to the reserved BifrostContextKeyAPIKeyID would have been silently dropped.
	// Core is the sole writer of the reserved key, so normalize the routing pin into it here,
	// after unblocking, so key selection reads a single canonical pin. A non-empty routing pin
	// overrides a caller-supplied pin: the router is authoritative server-side policy and
	// has typically already rewritten provider/model for this request.
	if pin, ok := ctx.Value(schemas.BifrostContextKeyRoutingPinnedAPIKeyID).(string); ok {
		if pin = strings.TrimSpace(pin); pin != "" {
			ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, pin)
		}
	}
}

// RunPostLLMHooks executes PostHooks in reverse order for the plugins whose PreLLMHook ran.
// Accepts the response and error, and allows plugins to transform either (e.g., recover from error, or invalidate a response).
// Returns the final response and error after all hooks. If both are set, error takes precedence unless error is nil.
// runFrom is the count of plugins whose PreHooks ran; PostHooks will run in reverse from index (runFrom - 1) down to 0
// For streaming requests, it accumulates timing per plugin instead of creating individual spans per chunk.
// callPostLLMHook runs one plugin's PostLLMHook and turns a panic into a plugin error,
// which RunPostLLMHooks logs and records like any other: the response and error the hook
// was handed pass on unchanged, so the rest of the chain and the caller never see it.
// For streams the hooks run per chunk on the provider goroutine, which has nothing else
// to catch a panic before it ends the process.
func (p *PluginPipeline) callPostLLMHook(plugin schemas.LLMPlugin, pluginName string, ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (outResp *schemas.BifrostResponse, outErr *schemas.BifrostError, err error) {
	defer func() {
		if r := recover(); r != nil {
			summary := providerUtils.PanicSummary(r)
			p.logger.Error("recovered from panic in PostLLMHook for plugin %s: %s\n%s", pluginName, summary, debug.Stack())
			outResp, outErr = resp, bifrostErr
			err = fmt.Errorf("panic in PostLLMHook for plugin %s: %s", pluginName, summary)
		}
	}()
	return plugin.PostLLMHook(ctx, resp, bifrostErr)
}

func (p *PluginPipeline) RunPostLLMHooks(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError, runFrom int) (*schemas.BifrostResponse, *schemas.BifrostError) {
	// If the skip plugin pipeline flag is set, skip the plugin pipeline
	if skipPluginPipeline, ok := ctx.Value(schemas.BifrostContextKeySkipPluginPipeline).(bool); ok && skipPluginPipeline {
		return resp, bifrostErr
	}
	// Defensive: ensure count is within valid bounds
	if runFrom < 0 {
		runFrom = 0
	}
	if runFrom > len(p.llmPlugins) {
		runFrom = len(p.llmPlugins)
	}
	requestType, _, _, _ := GetResponseFields(resp, bifrostErr)
	// Realtime turns carry StreamStartTime for plugin latency/final-chunk context,
	// but they are finalized as one completed turn, not chunk-by-chunk stream output.
	isStreaming := ctx.Value(schemas.BifrostContextKeyStreamStartTime) != nil && requestType != schemas.RealtimeRequest
	isFinalChunk := isStreaming && IsFinalChunk(ctx)
	ctx.BlockRestrictedWrites()
	defer ctx.UnblockRestrictedWrites()
	var err error
	for i := runFrom - 1; i >= 0; i-- {
		plugin := p.llmPlugins[i]
		pluginName := plugin.GetName()
		p.logger.Debug("running post-hook for plugin %s", pluginName)
		if isStreaming {
			// For streaming: one span per plugin for the whole stream, timed by accumulation.
			pluginCtx, ok := p.streamScopedCtxs[pluginName]
			if !ok {
				pluginCtx = p.openStreamPostHook(ctx, pluginName)
			}
			start := time.Now()
			resp, bifrostErr, err = p.callPostLLMHook(plugin, pluginName, pluginCtx, resp, bifrostErr)
			duration := time.Since(start)

			p.accumulatePluginTiming(pluginName, duration, err != nil)
			if isFinalChunk {
				p.endStreamPostHook(pluginName)
			}
			if err != nil {
				p.postHookErrors = append(p.postHookErrors, err)
				p.logger.Warn("error in PostLLMHook for plugin %s: %v", pluginName, err)
			}
		} else {
			// For non-streaming: create span per plugin (existing behavior). Capture the
			// parent first and restore it below so the next plugin is a sibling rather than
			// chained under this one (see RunLLMPreHooks) — otherwise later post-hooks would
			// be double-counted in both their bucket and the enclosing pipeline-post span.
			prevSpanID := ctx.Value(schemas.BifrostContextKeySpanID)
			spanID, handle := p.tracer.StartSpanID(ctx, pluginSpanNamesFor(pluginName).posthook, schemas.SpanKindPlugin)
			// Mirror the new span ID into ctx for nested operations (no valueCtx alloc).
			if spanID != "" {
				ctx.SetValue(schemas.BifrostContextKeySpanID, spanID)
			}
			pluginCtx := ctx.WithPluginScope(&pluginName)
			resp, bifrostErr, err = p.callPostLLMHook(plugin, pluginName, pluginCtx, resp, bifrostErr)
			pluginCtx.ReleasePluginScope()
			// End span with appropriate status
			if err != nil {
				p.tracer.SetAttribute(handle, "error", err.Error())
				p.tracer.EndSpan(handle, schemas.SpanStatusError, err.Error())
				p.postHookErrors = append(p.postHookErrors, err)
				p.logger.Warn("error in PostLLMHook for plugin %s: %v", pluginName, err)
			} else {
				p.tracer.EndSpan(handle, schemas.SpanStatusOk, "")
			}
			// Restore the parent so the next plugin is a sibling, not chained under this one.
			ctx.SetValue(schemas.BifrostContextKeySpanID, prevSpanID)
		}
		// If a plugin recovers from an error (sets bifrostErr to nil and sets resp), allow that
		// If a plugin invalidates a response (sets resp to nil and sets bifrostErr), allow that
	}
	// Increment chunk count for streaming
	if isStreaming {
		p.streamingMu.Lock()
		p.chunkCount++
		p.streamingMu.Unlock()
	}
	// Final logic: if both are set, error takes precedence, unless error is nil
	if bifrostErr != nil {
		if resp != nil && bifrostErr.StatusCode == nil && bifrostErr.Error != nil && bifrostErr.Error.Type == nil &&
			bifrostErr.Error.Message == "" && bifrostErr.Error.Error == nil {
			// Defensive: treat as recovery if error is empty
			return resp, nil
		}
		return resp, bifrostErr
	}
	return resp, nil
}

// RunMCPPreHooks executes MCP PreHooks in order for all registered MCP plugins.
// Handles the envelope-based MCP pipeline (Ping / ListTools / ExecuteTool variants).
// Connect requests do NOT flow through here — they use RunMCPPreConnectionHooks
// with typed signatures.
func (p *PluginPipeline) RunMCPPreHooks(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPRequest, *schemas.MCPPluginShortCircuit, int) {
	// If the skip plugin pipeline flag is set, skip the plugin pipeline
	if skipPluginPipeline, ok := ctx.Value(schemas.BifrostContextKeySkipPluginPipeline).(bool); ok && skipPluginPipeline {
		return req, nil, 0
	}
	var shortCircuit *schemas.MCPPluginShortCircuit
	var err error
	ctx.BlockRestrictedWrites()
	defer ctx.UnblockRestrictedWrites()
	for i, plugin := range p.mcpPlugins {
		pluginName := plugin.GetName()
		p.logger.Debug("running MCP pre-hook for plugin %s", pluginName)
		// Start span for this plugin's PreMCPHook
		spanID, handle := p.tracer.StartSpanID(ctx, pluginSpanNamesFor(pluginName).mcpPrehook, schemas.SpanKindPlugin)
		// Mirror the new span ID into ctx for nested operations (no valueCtx alloc).
		if spanID != "" {
			ctx.SetValue(schemas.BifrostContextKeySpanID, spanID)
		}

		pluginCtx := ctx.WithPluginScope(&pluginName)
		req, shortCircuit, err = plugin.PreMCPHook(pluginCtx, req)
		pluginCtx.ReleasePluginScope()

		// End span with appropriate status
		if err != nil {
			p.tracer.SetAttribute(handle, "error", err.Error())
			p.tracer.EndSpan(handle, schemas.SpanStatusError, err.Error())
			p.preHookErrors = append(p.preHookErrors, err)
			p.logger.Warn("error in PreMCPHook for plugin %s: %s", pluginName, err.Error())
		} else if shortCircuit != nil {
			p.tracer.SetAttribute(handle, "short_circuit", true)
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "short-circuit")
		} else {
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "")
		}

		p.executedPreHooks = i + 1
		if shortCircuit != nil {
			return req, shortCircuit, p.executedPreHooks // short-circuit: only plugins up to and including i ran
		}
	}
	return req, nil, p.executedPreHooks
}

// RunMCPPostHooks executes MCP PostHooks in reverse order for the envelope-based
// pipeline (Ping / ListTools / ExecuteTool variants). Connect responses do NOT
// flow through here — they use RunMCPPostConnectionHooks.
func (p *PluginPipeline) RunMCPPostHooks(ctx *schemas.BifrostContext, mcpResp *schemas.BifrostMCPResponse, bifrostErr *schemas.BifrostError, runFrom int) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	// If the skip plugin pipeline flag is set, skip the plugin pipeline
	if skipPluginPipeline, ok := ctx.Value(schemas.BifrostContextKeySkipPluginPipeline).(bool); ok && skipPluginPipeline {
		return mcpResp, bifrostErr
	}
	// Defensive: ensure count is within valid bounds
	if runFrom < 0 {
		runFrom = 0
	}
	if runFrom > len(p.mcpPlugins) {
		runFrom = len(p.mcpPlugins)
	}
	ctx.BlockRestrictedWrites()
	defer ctx.UnblockRestrictedWrites()
	var err error
	for i := runFrom - 1; i >= 0; i-- {
		plugin := p.mcpPlugins[i]
		pluginName := plugin.GetName()
		p.logger.Debug("running MCP post-hook for plugin %s", pluginName)
		// Create span per plugin
		spanID, handle := p.tracer.StartSpanID(ctx, pluginSpanNamesFor(pluginName).mcpPosthook, schemas.SpanKindPlugin)
		// Mirror the new span ID into ctx for nested operations (no valueCtx alloc).
		if spanID != "" {
			ctx.SetValue(schemas.BifrostContextKeySpanID, spanID)
		}

		pluginCtx := ctx.WithPluginScope(&pluginName)
		mcpResp, bifrostErr, err = plugin.PostMCPHook(pluginCtx, mcpResp, bifrostErr)
		pluginCtx.ReleasePluginScope()

		// End span with appropriate status
		if err != nil {
			p.tracer.SetAttribute(handle, "error", err.Error())
			p.tracer.EndSpan(handle, schemas.SpanStatusError, err.Error())
			p.postHookErrors = append(p.postHookErrors, err)
			p.logger.Warn("error in PostMCPHook for plugin %s: %v", pluginName, err)
		} else {
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "")
		}
		// If a plugin recovers from an error (sets bifrostErr to nil and sets mcpResp), allow that
		// If a plugin invalidates a response (sets mcpResp to nil and sets bifrostErr), allow that
	}
	// Final logic: if both are set, error takes precedence, unless error is nil
	if bifrostErr != nil {
		if mcpResp != nil && bifrostErr.StatusCode == nil && bifrostErr.Error != nil && bifrostErr.Error.Type == nil &&
			bifrostErr.Error.Message == "" && bifrostErr.Error.Error == nil {
			// Defensive: treat as recovery if error is empty
			return mcpResp, nil
		}
		return mcpResp, bifrostErr
	}
	return mcpResp, nil
}

// RunA2APreHooks executes A2A PreHooks in order for all registered A2A plugins.
// It is the Agent Gateway counterpart of RunMCPPreHooks and follows the identical
// contract: plugins may mutate the envelope, a returned Go error is non-blocking
// (logged, appended, execution continues), and only a non-nil short-circuit aborts.
// The returned count is how many pre-hooks ran, so the short-circuiting plugin
// still receives its post-hook.
func (p *PluginPipeline) RunA2APreHooks(ctx *schemas.BifrostContext, req *schemas.BifrostA2ARequest, entered func(int)) (*schemas.BifrostA2ARequest, *schemas.A2APluginShortCircuit, int) {
	// If the skip plugin pipeline flag is set, skip the plugin pipeline
	if skipPluginPipeline, ok := ctx.Value(schemas.BifrostContextKeySkipPluginPipeline).(bool); ok && skipPluginPipeline {
		return req, nil, 0
	}
	var shortCircuit *schemas.A2APluginShortCircuit
	var err error
	ctx.BlockRestrictedWrites()
	defer ctx.UnblockRestrictedWrites()
	for i, plugin := range p.a2aPlugins {
		pluginName := plugin.GetName()
		p.logger.Debug("running A2A pre-hook for plugin %s", pluginName)
		// Start span for this plugin's PreA2AHook
		spanCtx, handle := p.tracer.StartSpan(ctx, fmt.Sprintf("plugin.%s.a2a_prehook", sanitizeSpanName(pluginName)), schemas.SpanKindPlugin)
		// Update pluginCtx with span context for nested operations
		if spanCtx != nil {
			if spanID, ok := spanCtx.Value(schemas.BifrostContextKeySpanID).(string); ok {
				ctx.SetValue(schemas.BifrostContextKeySpanID, spanID)
			}
		}

		pluginCtx := ctx.WithPluginScope(&pluginName)
		if entered != nil {
			entered(i + 1)
		}
		func() {
			defer pluginCtx.ReleasePluginScope()
			req, shortCircuit, err = plugin.PreA2AHook(pluginCtx, req)
		}()

		// End span with appropriate status
		if err != nil {
			p.tracer.SetAttribute(handle, "error", err.Error())
			p.tracer.EndSpan(handle, schemas.SpanStatusError, err.Error())
			p.preHookErrors = append(p.preHookErrors, err)
			p.logger.Warn("error in PreA2AHook for plugin %s: %s", pluginName, err.Error())
		} else if shortCircuit != nil {
			p.tracer.SetAttribute(handle, "short_circuit", true)
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "short-circuit")
		} else {
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "")
		}

		p.executedPreHooks = i + 1
		if shortCircuit != nil {
			return req, shortCircuit, p.executedPreHooks // short-circuit: only plugins up to and including i ran
		}
	}
	return req, nil, p.executedPreHooks
}

// RunA2APostHooks executes A2A PostHooks in reverse order for the plugins whose
// PreA2AHook ran, mirroring RunMCPPostHooks. A plugin may recover an error by
// nilling it and supplying a response, or invalidate a response by nilling it and
// setting an error; an entirely empty error is treated as a recovery.
func (p *PluginPipeline) RunA2APostHooks(ctx *schemas.BifrostContext, a2aResp *schemas.BifrostA2AResponse, bifrostErr *schemas.BifrostError, runFrom int) (*schemas.BifrostA2AResponse, *schemas.BifrostError) {
	// If the skip plugin pipeline flag is set, skip the plugin pipeline
	if skipPluginPipeline, ok := ctx.Value(schemas.BifrostContextKeySkipPluginPipeline).(bool); ok && skipPluginPipeline {
		return a2aResp, bifrostErr
	}
	// Defensive: ensure count is within valid bounds
	if runFrom < 0 {
		runFrom = 0
	}
	if runFrom > len(p.a2aPlugins) {
		runFrom = len(p.a2aPlugins)
	}
	ctx.BlockRestrictedWrites()
	defer ctx.UnblockRestrictedWrites()
	var err error
	for i := runFrom - 1; i >= 0; i-- {
		plugin := p.a2aPlugins[i]
		pluginName := plugin.GetName()
		p.logger.Debug("running A2A post-hook for plugin %s", pluginName)
		// Create span per plugin
		spanCtx, handle := p.tracer.StartSpan(ctx, fmt.Sprintf("plugin.%s.a2a_posthook", sanitizeSpanName(pluginName)), schemas.SpanKindPlugin)
		// Update pluginCtx with span context for nested operations
		if spanCtx != nil {
			if spanID, ok := spanCtx.Value(schemas.BifrostContextKeySpanID).(string); ok {
				ctx.SetValue(schemas.BifrostContextKeySpanID, spanID)
			}
		}

		pluginCtx := ctx.WithPluginScope(&pluginName)
		panicked := false
		func() {
			defer pluginCtx.ReleasePluginScope()
			defer func() {
				if recovered := recover(); recovered != nil {
					panicked = true
					panicErr := fmt.Errorf("panic in A2A post-hook for plugin %s: %v", pluginName, recovered)
					p.tracer.SetAttribute(handle, "error", panicErr.Error())
					p.tracer.EndSpan(handle, schemas.SpanStatusError, panicErr.Error())
					p.postHookErrors = append(p.postHookErrors, panicErr)
					p.logger.Warn("%v", panicErr)
					bifrostErr = &schemas.BifrostError{
						IsBifrostError: true,
						StatusCode:     schemas.Ptr(500),
						Error:          &schemas.ErrorField{Message: panicErr.Error(), Error: panicErr},
					}
				}
			}()
			a2aResp, bifrostErr, err = plugin.PostA2AHook(pluginCtx, a2aResp, bifrostErr)
		}()

		// End span with appropriate status
		if panicked {
			continue
		}
		if err != nil {
			p.tracer.SetAttribute(handle, "error", err.Error())
			p.tracer.EndSpan(handle, schemas.SpanStatusError, err.Error())
			p.postHookErrors = append(p.postHookErrors, err)
			p.logger.Warn("error in PostA2AHook for plugin %s: %v", pluginName, err)
		} else {
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "")
		}
	}
	// Final logic: if both are set, error takes precedence, unless error is nil
	if bifrostErr != nil {
		if a2aResp != nil && bifrostErr.StatusCode == nil && bifrostErr.Error != nil && bifrostErr.Error.Type == nil &&
			bifrostErr.Error.Message == "" && bifrostErr.Error.Error == nil {
			// Defensive: treat as recovery if error is empty
			return a2aResp, nil
		}
		return a2aResp, bifrostErr
	}
	return a2aResp, nil
}

// RunRelayPreHooks executes relay PreHooks in order for all registered endpoint
// plugins, with the same contract as RunA2APreHooks: plugins may mutate the envelope, a returned Go
// error is non-blocking, and only a non-nil short-circuit aborts. The returned count is how many
// pre-hooks ran, so the short-circuiting plugin still receives its post-hook.
func (p *PluginPipeline) RunRelayPreHooks(ctx *schemas.BifrostContext, req *schemas.BifrostRelayRequest, entered func(int)) (*schemas.BifrostRelayRequest, *schemas.RelayPluginShortCircuit, int) {
	// If the skip plugin pipeline flag is set, skip the plugin pipeline
	if skipPluginPipeline, ok := ctx.Value(schemas.BifrostContextKeySkipPluginPipeline).(bool); ok && skipPluginPipeline {
		return req, nil, 0
	}
	var shortCircuit *schemas.RelayPluginShortCircuit
	var err error
	ctx.BlockRestrictedWrites()
	defer ctx.UnblockRestrictedWrites()
	for i, plugin := range p.relayPlugins {
		pluginName := plugin.GetName()
		p.logger.Debug("running endpoint pre-hook for plugin %s", pluginName)
		// Start span for this plugin's PreRelayHook. The parent is restored after the hook, as for
		// LLM hooks, so each plugin's span is a sibling of the next rather than its parent.
		prevSpanID := ctx.Value(schemas.BifrostContextKeySpanID)
		spanCtx, handle := p.tracer.StartSpan(ctx, fmt.Sprintf("plugin.%s.relays_prehook", sanitizeSpanName(pluginName)), schemas.SpanKindPlugin)
		// Update pluginCtx with span context for nested operations
		if spanCtx != nil {
			if spanID, ok := spanCtx.Value(schemas.BifrostContextKeySpanID).(string); ok {
				ctx.SetValue(schemas.BifrostContextKeySpanID, spanID)
			}
		}

		pluginCtx := ctx.WithPluginScope(&pluginName)
		if entered != nil {
			entered(i + 1)
		}
		func() {
			defer pluginCtx.ReleasePluginScope()
			req, shortCircuit, err = plugin.PreRelayHook(pluginCtx, req)
		}()
		ctx.SetValue(schemas.BifrostContextKeySpanID, prevSpanID)

		// End span with appropriate status
		if err != nil {
			p.tracer.SetAttribute(handle, "error", err.Error())
			p.tracer.EndSpan(handle, schemas.SpanStatusError, err.Error())
			p.preHookErrors = append(p.preHookErrors, err)
			p.logger.Warn("error in PreRelayHook for plugin %s: %s", pluginName, err.Error())
		} else if shortCircuit != nil {
			p.tracer.SetAttribute(handle, "short_circuit", true)
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "short-circuit")
		} else {
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "")
		}

		p.executedPreHooks = i + 1
		if shortCircuit != nil {
			return req, shortCircuit, p.executedPreHooks // short-circuit: only plugins up to and including i ran
		}
	}
	return req, nil, p.executedPreHooks
}

// RunRelayPostHooks executes relay PostHooks in reverse order for the plugins whose
// PreRelayHook ran, mirroring RunA2APostHooks.
func (p *PluginPipeline) RunRelayPostHooks(ctx *schemas.BifrostContext, endpointResp *schemas.BifrostRelayResponse, bifrostErr *schemas.BifrostError, runFrom int) (*schemas.BifrostRelayResponse, *schemas.BifrostError) {
	// If the skip plugin pipeline flag is set, skip the plugin pipeline
	if skipPluginPipeline, ok := ctx.Value(schemas.BifrostContextKeySkipPluginPipeline).(bool); ok && skipPluginPipeline {
		return endpointResp, bifrostErr
	}
	// Defensive: ensure count is within valid bounds
	if runFrom < 0 {
		runFrom = 0
	}
	if runFrom > len(p.relayPlugins) {
		runFrom = len(p.relayPlugins)
	}
	ctx.BlockRestrictedWrites()
	defer ctx.UnblockRestrictedWrites()
	var err error
	for i := runFrom - 1; i >= 0; i-- {
		plugin := p.relayPlugins[i]
		pluginName := plugin.GetName()
		p.logger.Debug("running endpoint post-hook for plugin %s", pluginName)
		// Create span per plugin, restoring the parent afterwards as the pre-hooks do.
		prevSpanID := ctx.Value(schemas.BifrostContextKeySpanID)
		spanCtx, handle := p.tracer.StartSpan(ctx, fmt.Sprintf("plugin.%s.relays_posthook", sanitizeSpanName(pluginName)), schemas.SpanKindPlugin)
		// Update pluginCtx with span context for nested operations
		if spanCtx != nil {
			if spanID, ok := spanCtx.Value(schemas.BifrostContextKeySpanID).(string); ok {
				ctx.SetValue(schemas.BifrostContextKeySpanID, spanID)
			}
		}

		pluginCtx := ctx.WithPluginScope(&pluginName)
		panicked := false
		func() {
			defer pluginCtx.ReleasePluginScope()
			defer func() {
				if recovered := recover(); recovered != nil {
					panicked = true
					panicErr := fmt.Errorf("panic in endpoint post-hook for plugin %s: %v", pluginName, recovered)
					p.tracer.SetAttribute(handle, "error", panicErr.Error())
					p.tracer.EndSpan(handle, schemas.SpanStatusError, panicErr.Error())
					p.postHookErrors = append(p.postHookErrors, panicErr)
					p.logger.Warn("%v", panicErr)
					bifrostErr = &schemas.BifrostError{
						IsBifrostError: true,
						StatusCode:     schemas.Ptr(500),
						Error:          &schemas.ErrorField{Message: panicErr.Error(), Error: panicErr},
					}
				}
			}()
			endpointResp, bifrostErr, err = plugin.PostRelayHook(pluginCtx, endpointResp, bifrostErr)
		}()
		ctx.SetValue(schemas.BifrostContextKeySpanID, prevSpanID)

		// End span with appropriate status
		if panicked {
			continue
		}
		if err != nil {
			p.tracer.SetAttribute(handle, "error", err.Error())
			p.tracer.EndSpan(handle, schemas.SpanStatusError, err.Error())
			p.postHookErrors = append(p.postHookErrors, err)
			p.logger.Warn("error in PostRelayHook for plugin %s: %v", pluginName, err)
		} else {
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "")
		}
	}
	// Final logic: if both are set, error takes precedence, unless error is nil
	if bifrostErr != nil {
		if endpointResp != nil && bifrostErr.StatusCode == nil && bifrostErr.Error != nil && bifrostErr.Error.Type == nil &&
			bifrostErr.Error.Message == "" && bifrostErr.Error.Error == nil {
			// Defensive: treat as recovery if error is empty
			return endpointResp, nil
		}
		return endpointResp, bifrostErr
	}
	return endpointResp, nil
}

// ObserveA2AEvent dispatches an immutable event observation only to optional
// observers in the already-entered operation pipeline generation. This is not a
// hook phase: it cannot mutate, govern, short-circuit, or affect forwarding.
func (p *PluginPipeline) ObserveA2AEvent(ctx *schemas.BifrostContext, event *schemas.BifrostA2AEvent, runThrough int) {
	if ctx == nil || event == nil {
		return
	}
	if runThrough > len(p.a2aPlugins) {
		runThrough = len(p.a2aPlugins)
	}
	for i := 0; i < runThrough; i++ {
		observer, ok := p.a2aPlugins[i].(schemas.A2AEventObserver)
		if !ok {
			continue
		}
		pluginName := p.a2aPlugins[i].GetName()
		pluginCtx := ctx.WithPluginScope(&pluginName)
		func() {
			defer pluginCtx.ReleasePluginScope()
			defer func() {
				if recovered := recover(); recovered != nil {
					p.logger.Warn("panic in A2A event observer for plugin %s: %v", pluginName, recovered)
				}
			}()
			observer.ObserveA2AEvent(pluginCtx, event)
		}()
	}
}

// RunMCPPreConnectionHooks executes typed Connect PreHooks in order for plugins
// implementing MCPConnectionPlugin. Plugins that only implement MCPPlugin (no typed
// Connect methods) are silently skipped — they cannot observe or intercept the
// connection lifecycle.
//
// Returns the (possibly mutated) typed sub-request, any short-circuit decision, and
// the count of hooks that executed (for matching PostHook dispatch).
func (p *PluginPipeline) RunMCPPreConnectionHooks(ctx *schemas.BifrostContext, req *schemas.BifrostMCPConnectRequest) (*schemas.BifrostMCPConnectRequest, *schemas.MCPConnectionShortCircuit, int) {
	if skipPluginPipeline, ok := ctx.Value(schemas.BifrostContextKeySkipPluginPipeline).(bool); ok && skipPluginPipeline {
		return req, nil, 0
	}
	var shortCircuit *schemas.MCPConnectionShortCircuit
	var err error
	ctx.BlockRestrictedWrites()
	defer ctx.UnblockRestrictedWrites()
	for i, plugin := range p.mcpPlugins {
		pluginName := plugin.GetName()
		p.logger.Debug("running MCP connect pre-hook for plugin %s", pluginName)
		spanID, handle := p.tracer.StartSpanID(ctx, pluginSpanNamesFor(pluginName).mcpConnectPrehook, schemas.SpanKindPlugin)
		if spanID != "" {
			ctx.SetValue(schemas.BifrostContextKeySpanID, spanID)
		}

		pluginCtx := ctx.WithPluginScope(&pluginName)
		shortCircuit = nil
		err = nil

		if cp, ok := plugin.(schemas.MCPConnectionPlugin); ok {
			req, shortCircuit, err = cp.PreMCPConnectionHook(pluginCtx, req)
		} else {
			// Plugin only implements MCPPlugin — Connect is invisible to it.
			pluginCtx.ReleasePluginScope()
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "skipped (not MCPConnectionPlugin)")
			p.executedPreHooks = i + 1
			continue
		}

		pluginCtx.ReleasePluginScope()

		if err != nil {
			p.tracer.SetAttribute(handle, "error", err.Error())
			p.tracer.EndSpan(handle, schemas.SpanStatusError, err.Error())
			p.preHookErrors = append(p.preHookErrors, err)
			p.logger.Warn("error in PreMCPConnectionHook for plugin %s: %s", pluginName, err.Error())
		} else if shortCircuit != nil {
			p.tracer.SetAttribute(handle, "short_circuit", true)
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "short-circuit")
		} else {
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "")
		}

		p.executedPreHooks = i + 1
		if shortCircuit != nil {
			return req, shortCircuit, p.executedPreHooks
		}
	}
	return req, nil, p.executedPreHooks
}

// RunMCPPostConnectionHooks executes typed Connect PostHooks in reverse order for
// the plugins whose PreMCPConnectionHook ran. Plugins that only implement MCPPlugin
// are skipped (they didn't run in PreHook, they don't run in PostHook).
func (p *PluginPipeline) RunMCPPostConnectionHooks(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPConnectResponse, bifrostErr *schemas.BifrostError, runFrom int) (*schemas.BifrostMCPConnectResponse, *schemas.BifrostError) {
	if skipPluginPipeline, ok := ctx.Value(schemas.BifrostContextKeySkipPluginPipeline).(bool); ok && skipPluginPipeline {
		return resp, bifrostErr
	}
	if runFrom < 0 {
		runFrom = 0
	}
	if runFrom > len(p.mcpPlugins) {
		runFrom = len(p.mcpPlugins)
	}
	ctx.BlockRestrictedWrites()
	defer ctx.UnblockRestrictedWrites()
	var err error
	for i := runFrom - 1; i >= 0; i-- {
		plugin := p.mcpPlugins[i]
		pluginName := plugin.GetName()
		p.logger.Debug("running MCP connect post-hook for plugin %s", pluginName)
		spanID, handle := p.tracer.StartSpanID(ctx, pluginSpanNamesFor(pluginName).mcpConnectPosthook, schemas.SpanKindPlugin)
		if spanID != "" {
			ctx.SetValue(schemas.BifrostContextKeySpanID, spanID)
		}

		pluginCtx := ctx.WithPluginScope(&pluginName)
		err = nil

		cp, ok := plugin.(schemas.MCPConnectionPlugin)
		if !ok {
			pluginCtx.ReleasePluginScope()
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "skipped (not MCPConnectionPlugin)")
			continue
		}
		resp, bifrostErr, err = cp.PostMCPConnectionHook(pluginCtx, resp, bifrostErr)
		pluginCtx.ReleasePluginScope()

		if err != nil {
			p.tracer.SetAttribute(handle, "error", err.Error())
			p.tracer.EndSpan(handle, schemas.SpanStatusError, err.Error())
			p.postHookErrors = append(p.postHookErrors, err)
			p.logger.Warn("error in PostMCPConnectionHook for plugin %s: %v", pluginName, err)
		} else {
			p.tracer.EndSpan(handle, schemas.SpanStatusOk, "")
		}
	}
	if bifrostErr != nil {
		if resp != nil && bifrostErr.StatusCode == nil && bifrostErr.Error != nil && bifrostErr.Error.Type == nil &&
			bifrostErr.Error.Message == "" && bifrostErr.Error.Error == nil {
			return resp, nil
		}
		return resp, bifrostErr
	}
	return resp, nil
}

// resetPluginPipeline resets a PluginPipeline instance for reuse.
// IMPORTANT: drainAndAttachPluginLogs must be called on the root BifrostContext
// BEFORE this method, because it calls ReleasePluginScope on cached scoped contexts
// which nils out their pluginLogs pointer. The drain reads from the shared store
// on the root context, so it must happen while the store is still referenced.
func (p *PluginPipeline) resetPluginPipeline() {
	// Drop cross-request references while the object sits in the pool.
	// getPluginPipeline rebinds all four on acquisition, so nil'ing here
	// only affects GC hygiene — important when plugins are hot-swapped.
	p.llmPlugins = nil
	p.mcpPlugins = nil
	p.a2aPlugins = nil
	p.relayPlugins = nil
	p.executedPreHooks = 0
	clear(p.preHookErrors)
	p.preHookErrors = p.preHookErrors[:0]
	clear(p.postHookErrors)
	p.postHookErrors = p.postHookErrors[:0]
	// Reset streaming timing accumulation under lock — the provider goroutine's
	// deferred finalizer may still be iterating these fields when the pipeline
	// is returned to the pool. logger/tracer are nilled here too so the write
	// is synchronized with the finalizer's read under the same mutex.
	p.streamingMu.Lock()
	// A stream released without reaching its finalizer still ends the spans it opened.
	if p.tracer != nil {
		for _, timing := range p.postHookTimings {
			if timing.span != nil {
				p.tracer.EndSpan(timing.span, schemas.SpanStatusError, "stream released before finalizing")
			}
		}
	}
	p.logger = nil
	p.tracer = nil
	p.chunkCount = 0
	if p.postHookTimings != nil {
		// clear() drops *pluginTimingAccumulator values (freeing them for GC)
		// while retaining the map's backing hash table for reuse.
		clear(p.postHookTimings)
	}
	// clear() zeros elements in [0, len) — scrub before [:0] so the backing
	// array doesn't retain live string references once the slice is truncated.
	clear(p.postHookPluginOrder)
	p.postHookPluginOrder = p.postHookPluginOrder[:0]
	// Release cached scoped contexts for streaming
	for _, scopedCtx := range p.streamScopedCtxs {
		scopedCtx.ReleasePluginScope()
	}
	p.streamScopedCtxs = nil
	p.streamSpanParent = nil
	p.streamingMu.Unlock()
}

// flushPluginLogs drains accumulated plugin logs from the BifrostContext and
// attaches them to the active trace when one exists. Unlike drainAndAttachPluginLogs,
// it always drains the buffer first, so logs emitted before any trace is established
// (e.g. by PreRequestHook) are not carried over to a later request on a reused context.
func flushPluginLogs(ctx *schemas.BifrostContext) {
	logs := ctx.DrainPluginLogs()
	if len(logs) == 0 {
		return
	}
	tracer, traceID, err := GetTracerFromContext(ctx)
	if err != nil || tracer == nil || traceID == "" {
		return
	}
	tracer.AttachPluginLogs(traceID, logs)
}

// drainAndAttachPluginLogs drains accumulated plugin logs from the BifrostContext
// and attaches them to the trace for later retrieval by observability plugins.
func drainAndAttachPluginLogs(ctx *schemas.BifrostContext) {
	if !ctx.HasPluginLogs() {
		return
	}
	tracer, traceID, err := GetTracerFromContext(ctx)
	if err != nil || tracer == nil || traceID == "" {
		return
	}
	logs := ctx.DrainPluginLogs()
	if len(logs) == 0 {
		return
	}
	tracer.AttachPluginLogs(traceID, logs)
}

// accumulatePluginTiming accumulates timing for a plugin during streaming
func (p *PluginPipeline) accumulatePluginTiming(pluginName string, duration time.Duration, hasError bool) {
	p.streamingMu.Lock()
	defer p.streamingMu.Unlock()
	if p.postHookTimings == nil {
		p.postHookTimings = make(map[string]*pluginTimingAccumulator)
	}
	timing, ok := p.postHookTimings[pluginName]
	if !ok {
		timing = &pluginTimingAccumulator{}
		p.postHookTimings[pluginName] = timing
		// Track order on first occurrence (first chunk)
		p.postHookPluginOrder = append(p.postHookPluginOrder, pluginName)
	}
	timing.totalDuration += duration
	timing.invocations++
	if hasError {
		timing.errors++
	}
}

// openStreamPostHook opens pluginName's post-hook span on its first chunk and returns
// the scoped context its hooks run with for the rest of the stream. Spans the plugin
// starts nest under that span, as on the non-streaming path, without moving the root
// context's active span, which other goroutines read while the stream runs.
func (p *PluginPipeline) openStreamPostHook(ctx *schemas.BifrostContext, pluginName string) *schemas.BifrostContext {
	if p.streamScopedCtxs == nil {
		p.streamScopedCtxs = make(map[string]*schemas.BifrostContext, len(p.llmPlugins))
	}
	if p.streamSpanParent == nil {
		// The stream's LLM span when one is registered, else the active span.
		p.streamSpanParent = ctx
		if traceID, ok := ctx.Value(schemas.BifrostContextKeyTraceID).(string); ok && traceID != "" {
			if id := p.tracer.GetDeferredSpanID(traceID); id != "" {
				p.streamSpanParent = context.WithValue(ctx, schemas.BifrostContextKeySpanID, id)
			}
		}
	}
	spanID, handle := p.tracer.StartSpanID(p.streamSpanParent, pluginSpanNamesFor(pluginName).posthook, schemas.SpanKindPlugin)
	name := pluginName
	pluginCtx := ctx.WithPluginScopeSpan(&name, spanID)
	p.streamScopedCtxs[pluginName] = pluginCtx

	p.streamingMu.Lock()
	if p.postHookTimings == nil {
		p.postHookTimings = make(map[string]*pluginTimingAccumulator)
	}
	if _, ok := p.postHookTimings[pluginName]; !ok {
		p.postHookTimings[pluginName] = &pluginTimingAccumulator{span: handle}
		p.postHookPluginOrder = append(p.postHookPluginOrder, pluginName)
	}
	p.streamingMu.Unlock()
	return pluginCtx
}

// streamPostHookSpan is a plugin's streaming post-hook span taken for ending, with the
// stream's totals for that plugin.
type streamPostHookSpan struct {
	span          schemas.SpanHandle
	totalDuration time.Duration
	invocations   int
	errors        int
}

// take removes and returns t's open span; the caller holds streamingMu.
func (t *pluginTimingAccumulator) take() (streamPostHookSpan, bool) {
	if t == nil || t.span == nil {
		return streamPostHookSpan{}, false
	}
	s := streamPostHookSpan{span: t.span, totalDuration: t.totalDuration, invocations: t.invocations, errors: t.errors}
	t.span = nil
	return s, true
}

// end records the totals and ends the span at end, starting it the summed hook time before.
func (s streamPostHookSpan) end(tracer schemas.Tracer, end time.Time) {
	tracer.SetAttribute(s.span, schemas.AttrPluginInvocations, s.invocations)
	if s.invocations > 0 {
		tracer.SetAttribute(s.span, schemas.AttrPluginAvgDurationMs, float64(s.totalDuration.Milliseconds())/float64(s.invocations))
	}
	tracer.SetAttribute(s.span, schemas.AttrPluginTotalDurationMs, s.totalDuration.Milliseconds())
	tracer.SetSpanStartTime(s.span, end.Add(-s.totalDuration))
	if s.errors > 0 {
		tracer.SetAttribute(s.span, schemas.AttrPluginErrorCount, s.errors)
		tracer.EndSpan(s.span, schemas.SpanStatusError, "some invocations failed")
	} else {
		tracer.EndSpan(s.span, schemas.SpanStatusOk, "")
	}
}

// endStreamPostHook ends pluginName's post-hook span as its final-chunk hook returns, so
// the span closes before the client send and holds the spans that hook opened.
func (p *PluginPipeline) endStreamPostHook(pluginName string) {
	p.streamingMu.Lock()
	tracer := p.tracer
	s, ok := p.postHookTimings[pluginName].take()
	p.streamingMu.Unlock()
	if ok && tracer != nil {
		s.end(tracer, time.Now())
	}
}

// FinalizeStreamingPostHookSpans ends the streaming post-hook spans still open once the
// stream completes: those of a stream that never ran its hooks on a final chunk. Spans
// are siblings under the LLM span.
func (p *PluginPipeline) FinalizeStreamingPostHookSpans(_ context.Context) {
	// Take the handles under lock so per-chunk writers can't race the finalizer and a
	// second call ends nothing. Tracer calls run unlocked.
	p.streamingMu.Lock()
	tracer := p.tracer
	if tracer == nil || len(p.postHookPluginOrder) == 0 {
		p.streamingMu.Unlock()
		return
	}
	open := make([]streamPostHookSpan, 0, len(p.postHookPluginOrder))
	for _, pluginName := range p.postHookPluginOrder {
		if s, ok := p.postHookTimings[pluginName].take(); ok {
			open = append(open, s)
		}
	}
	p.streamingMu.Unlock()

	now := time.Now()
	for _, s := range open {
		s.end(tracer, now)
	}
}

// GetChunkCount returns the number of chunks processed during streaming
func (p *PluginPipeline) GetChunkCount() int {
	p.streamingMu.Lock()
	defer p.streamingMu.Unlock()
	return p.chunkCount
}

// getPluginPipeline gets a PluginPipeline from the pool and configures it
func (bifrost *Bifrost) getPluginPipeline() *PluginPipeline {
	pipeline := bifrost.pluginPipelinePool.Get().(*PluginPipeline)
	pipeline.llmPlugins = *bifrost.llmPlugins.Load()
	pipeline.mcpPlugins = *bifrost.mcpPlugins.Load()
	pipeline.a2aPlugins = *bifrost.a2aPlugins.Load()
	pipeline.relayPlugins = *bifrost.relayPlugins.Load()
	pipeline.logger = bifrost.logger
	pipeline.tracer = bifrost.getTracer()
	return pipeline
}

// releasePluginPipeline returns a PluginPipeline to the pool.
// Caller must ensure drainAndAttachPluginLogs has already been called on the
// associated BifrostContext before calling this method.
func (bifrost *Bifrost) releasePluginPipeline(pipeline *PluginPipeline) {
	pipeline.resetPluginPipeline()
	bifrost.pluginPipelinePool.Put(pipeline)
}

// AcquirePluginPipeline hands out a configured PluginPipeline from the pool for
// callers outside this package that run a typed hook phase themselves — today the
// Agent Gateway's A2A gate. Every acquired pipeline must be handed back through
// ReleasePluginPipeline. It is the exported analogue of the provider closures the
// MCP manager receives through MCPConfig.
func (bifrost *Bifrost) AcquirePluginPipeline() *PluginPipeline {
	return bifrost.getPluginPipeline()
}

// ReleasePluginPipeline returns a pipeline acquired through AcquirePluginPipeline
// to the pool, resetting it first. It is nil-safe so callers can defer it
// unconditionally.
func (bifrost *Bifrost) ReleasePluginPipeline(pipeline *PluginPipeline) {
	if pipeline == nil {
		return
	}
	bifrost.releasePluginPipeline(pipeline)
}

// RELAYS

// errRelaysNotConfigured is returned by the relay methods of a client built without
// BifrostConfig.RelayConfig.
var errRelaysNotConfigured = errors.New("relays are not configured in this bifrost instance")

// newRelayManager builds the relay runtime over the account's relays, wired to the plugin pipeline
// (so the Relays hooks see every call), the inherited global proxy and the job lookup, and loads
// every relay the account serves. A relay that does not compile is logged and left out; the rest
// are served.
func (bifrost *Bifrost) newRelayManager(config *schemas.RelaysConfig) *relay.Manager {
	manager := relay.NewManager(bifrost.account, bifrost.logger)
	manager.SetPluginPipeline(
		func() relay.PluginPipeline { return bifrost.getPluginPipeline() },
		func(pipeline relay.PluginPipeline) {
			if p, ok := pipeline.(*PluginPipeline); ok {
				bifrost.releasePluginPipeline(p)
			}
		},
	)
	manager.SetGlobalProxy(config.GlobalProxy)
	if config.JobLookup != nil {
		manager.SetJobLookup(relay.JobLookup(config.JobLookup))
	}
	if err := manager.Reload(); err != nil {
		bifrost.logger.Warn("failed to load relays: %v", err)
	}
	if names := manager.Names(); len(names) > 0 {
		bifrost.logger.Info("relays initialized: %d endpoint(s)", len(names))
	}
	return manager
}

// ValidateRelay compiles cfg as ReloadRelay would build it, with the proxy it would dial through,
// without serving it, so a caller can refuse a relay that would not serve before storing it. It also
// refuses a route that repeats an earlier one. A failure wraps relay.ErrInvalidConfig.
func (bifrost *Bifrost) ValidateRelay(cfg *schemas.RelayConfig) error {
	if bifrost.relayManager == nil {
		return errRelaysNotConfigured
	}
	return bifrost.relayManager.Validate(cfg)
}

// ReloadRelay rebuilds the relay named from the account once its configuration there changed: the
// account's relay is served, and with none it is no longer served. A relay that does not compile
// wraps relay.ErrInvalidConfig and the relay built before stays served.
func (bifrost *Bifrost) ReloadRelay(name string) error {
	if bifrost.relayManager == nil {
		return errRelaysNotConfigured
	}
	return bifrost.relayManager.ReloadRelay(name)
}

// RemoveRelay stops serving the relay named once the account no longer serves it. The runtime
// follows the account, so a relay of the same name the account serves again (created since) is
// built instead, and an error is that relay's failure to compile, which its own ReloadRelay reports.
func (bifrost *Bifrost) RemoveRelay(name string) error {
	if bifrost.relayManager == nil {
		return errRelaysNotConfigured
	}
	return bifrost.relayManager.ReloadRelay(name)
}

// ReloadRelays rebuilds every relay from the account, replacing the whole set; a relay without a
// proxy of its own resolves the inherited global proxy again, so it runs after that proxy changes. A
// relay that does not compile is reported and keeps the endpoint built before, if any; the rest are
// served.
func (bifrost *Bifrost) ReloadRelays() error {
	if bifrost.relayManager == nil {
		return errRelaysNotConfigured
	}
	return bifrost.relayManager.Reload()
}

// RelayNames lists the relays served, sorted; none without relays configured.
func (bifrost *Bifrost) RelayNames() []string {
	if bifrost.relayManager == nil {
		return nil
	}
	return bifrost.relayManager.Names()
}

// ServeRelay relays one caller request to the relay in.Endpoint names: it matches the route, runs
// the Relays pre-hooks (which may refuse the call), sends the request, prices the reply and runs the
// post-hooks. A refusal before the hooks (unknown relay, no route, unmeasurable body) is returned
// with its status and reaches no hook.
func (bifrost *Bifrost) ServeRelay(ctx *schemas.BifrostContext, in relay.Request) (*relay.Result, *schemas.BifrostError) {
	if bifrost.relayManager == nil {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: errRelaysNotConfigured.Error(), Error: errRelaysNotConfigured}}
	}
	return bifrost.relayManager.Serve(ctx, in)
}

// PollRelayJob sends a job poll with the credential of the relay named, for the job sweeper and for
// confirming a caller's finished status check. It skips the hooks and the route check: the poll is
// the operator's own configured request, not a caller's, and is not billed by itself.
func (bifrost *Bifrost) PollRelayJob(ctx *schemas.BifrostContext, relayName string, poll relay.JobPollRequest) (*relay.JobPollResponse, *schemas.BifrostError) {
	if bifrost.relayManager == nil {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: errRelaysNotConfigured.Error(), Error: errRelaysNotConfigured}}
	}
	return bifrost.relayManager.PollJob(ctx, relayName, poll)
}

// AGENTS

// errAgentsNotConfigured is returned by the agent methods of a client built without
// BifrostConfig.AgentConfig.
var errAgentsNotConfigured = errors.New("agents are not configured in this bifrost instance")

// newAgentManager builds the agent runtime over the account's agent registrations, wired to the
// plugin pipeline (so the A2A hooks see every operation) and to the client's tracer, and builds a
// runtime for every enabled registration the account serves. It fails when the account cannot list
// them, rather than serving none. With a push store its push relay starts at once.
func (bifrost *Bifrost) newAgentManager(config *schemas.AgentsConfig) (*agent.Manager, error) {
	manager, err := agent.NewManager(bifrost.account, bifrost.logger, "", nil, agent.ManagerConfig{
		TracerProvider: bifrost.getTracer,
		AuthPolicy:     config.AuthPolicy,
		PluginPipelineAcquire: func() agent.PluginPipeline {
			return bifrost.getPluginPipeline()
		},
		PluginPipelineRelease: func(pipeline agent.PluginPipeline) {
			if p, ok := pipeline.(*PluginPipeline); ok {
				bifrost.releasePluginPipeline(p)
			}
		},
		GRPCBaseDomain:            config.GRPCBaseDomain,
		GRPCPort:                  config.GRPCPort,
		AllowPrivatePushCallbacks: config.AllowPrivatePushCallbacks,
		ExternalURLProvider:       config.ExternalURL,
		RawCaptureProvider:        config.RawCapture,
		PrivateAllowlistProvider:  config.PrivateAllowlist,
		PushStore:                 config.PushStore,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to initialize agent gateway: %w", err)
	}
	agentCount := 0
	if names, err := bifrost.account.GetConfiguredAgents(); err == nil {
		agentCount = len(names)
	}
	pushStatus := "disabled (external client URL not configured)"
	if config.ExternalURL != nil && config.ExternalURL() != "" {
		pushStatus = "enabled"
	}
	bifrost.logger.Info("agent gateway initialized: %d registered agent(s), push notifications %s", agentCount, pushStatus)
	return manager, nil
}

// ValidateAgent checks reg, a registration a write is about to store, with the one registration
// validator (agent.ValidateRegistration) the runtime runs again when it builds the agent; an enabled
// one also proves its upstream card reachable and usable. A refused registration wraps
// agent.ErrInvalidRegistration. The runtime is built once the written registration is in the
// account (ReloadAgentRegistration).
func (bifrost *Bifrost) ValidateAgent(ctx context.Context, reg *schemas.AgentRegistration) error {
	if bifrost.agentManager == nil {
		return errAgentsNotConfigured
	}
	return bifrost.agentManager.Validate(ctx, reg)
}

// InspectAgent fetches and validates the agent card at agentCardURL without registering it, with
// discoveryAuth as given: a caller refetching a saved agent's card puts the agent's stored
// credentials back in place of masked placeholders first (UpstreamAuth.MergeRedacted).
func (bifrost *Bifrost) InspectAgent(ctx context.Context, agentCardURL string, discoveryAuth *schemas.UpstreamAuth) (agent.InspectResponse, error) {
	if bifrost.agentManager == nil {
		return agent.InspectResponse{}, errAgentsNotConfigured
	}
	return bifrost.agentManager.Inspect(ctx, agentCardURL, discoveryAuth)
}

// ReloadAgentRegistration rebuilds the runtime of the agent named from the registration the
// account serves, once its configuration there changed; a disabled registration, or none, is no
// longer served. A registration that fails agent.ValidateRegistration leaves the previous runtime
// serving and its error is returned. In-flight requests drain on the previous runtime.
func (bifrost *Bifrost) ReloadAgentRegistration(name string) error {
	if bifrost.agentManager == nil {
		return errAgentsNotConfigured
	}
	return bifrost.agentManager.ReloadRegistration(name)
}

// RemoveAgentRegistration stops serving the agent named once the account no longer serves it. The
// runtime follows the account, so an agent of the same name the account serves again (registered
// since) is built instead, and an error is that agent's failed validation, which its own
// ReloadAgentRegistration reports.
func (bifrost *Bifrost) RemoveAgentRegistration(name string) error {
	if bifrost.agentManager == nil {
		return errAgentsNotConfigured
	}
	return bifrost.agentManager.ReloadRegistration(name)
}

// AgentCardHandler serves the gateway-facing Agent Card of the agent named, through the A2A hooks;
// requestOrigin sets the advertised gateway URL, the configured external URL when empty. It reports
// false for an agent not served, or without agents configured.
func (bifrost *Bifrost) AgentCardHandler(name, requestOrigin string) (http.Handler, bool) {
	if bifrost.agentManager == nil {
		return nil, false
	}
	return bifrost.agentManager.CardHandler(name, requestOrigin)
}

// AgentRESTHandler returns the HTTP+JSON binding of the agent named, whose routes are relative to
// the agent's REST mount point; false for an agent not served, or without agents configured.
func (bifrost *Bifrost) AgentRESTHandler(name string) (http.Handler, bool) {
	if bifrost.agentManager == nil {
		return nil, false
	}
	return bifrost.agentManager.RESTHandler(name)
}

// AgentProtocolHandler returns the JSON-RPC binding of the agent named; false for an agent not
// served, or without agents configured.
func (bifrost *Bifrost) AgentProtocolHandler(name string) (http.Handler, bool) {
	if bifrost.agentManager == nil {
		return nil, false
	}
	return bifrost.agentManager.ProtocolHandler(name)
}

// AgentRequestHandler returns the request handler the agent's bindings share, for a binding the
// caller serves itself (gRPC); false for an agent not served, or without agents configured.
func (bifrost *Bifrost) AgentRequestHandler(name string) (a2asrv.RequestHandler, bool) {
	if bifrost.agentManager == nil {
		return nil, false
	}
	return bifrost.agentManager.A2ARequestHandler(name)
}

// AcceptAgentPushCallback authenticates one upstream push to the agent named with its
// gateway-minted token and queues it for delivery, returning the HTTP status to answer (202 once
// queued).
func (bifrost *Bifrost) AcceptAgentPushCallback(ctx context.Context, agentName, token string, body []byte) (int, error) {
	if bifrost.agentManager == nil {
		return http.StatusNotFound, errAgentsNotConfigured
	}
	return bifrost.agentManager.AcceptPushCallback(ctx, agentName, token, body)
}

// ListAgentPushConfigs pages through the stored push configurations, redacted, with their total;
// none without a push store.
func (bifrost *Bifrost) ListAgentPushConfigs(ctx context.Context, query schemas.AgentPushConfigQuery) ([]schemas.AgentPushConfigView, int64, error) {
	if bifrost.agentManager == nil {
		return nil, 0, errAgentsNotConfigured
	}
	return bifrost.agentManager.ListStoredPushConfigs(ctx, query)
}

// ListAgentPushConfigAgentNames lists the agents that hold a stored push configuration; none
// without a push store.
func (bifrost *Bifrost) ListAgentPushConfigAgentNames(ctx context.Context) ([]string, error) {
	if bifrost.agentManager == nil {
		return nil, errAgentsNotConfigured
	}
	return bifrost.agentManager.ListStoredPushConfigAgentNames(ctx)
}

// DeleteAgentPushConfig deletes one stored push configuration and reports whether it existed.
func (bifrost *Bifrost) DeleteAgentPushConfig(ctx context.Context, agentName, taskID, configID string) (bool, error) {
	if bifrost.agentManager == nil {
		return false, errAgentsNotConfigured
	}
	return bifrost.agentManager.DeleteStoredPushConfig(ctx, agentName, taskID, configID)
}

// POOL & RESOURCE MANAGEMENT

// coreSpan is the token returned by startCoreSpan and consumed by endCoreSpan. It
// carries the span handle plus the context and the span ID that was active when the
// phase opened, so endCoreSpan can restore the prior parent. The zero value is a valid
// no-op (no trace active), so callers need no nil guard beyond checking cs.h when they
// want a defer only on the active path.
type coreSpan struct {
	h    schemas.SpanHandle
	ctx  *schemas.BifrostContext
	prev any
}

// startCoreSpan opens an internal overhead phase span for a core-pipeline segment
// (setup, key-pool build, pre/post processing) that sits on no other span. It
// installs the new span as the
// ACTIVE parent on ctx so any spans opened during the phase (plugin hooks, provider
// phases) nest as its children — computeOverheadBreakdown subtracts direct children, so
// without this the nested work would be counted in both this phase's self-time and its
// own bucket. endCoreSpan restores the prior parent. Returns a zero coreSpan (no-op)
// when no trace is active. name becomes the breakdown bucket.
func (bifrost *Bifrost) startCoreSpan(ctx *schemas.BifrostContext, name string) coreSpan {
	t := bifrost.getTracer()
	if t == nil {
		return coreSpan{}
	}
	prev := ctx.Value(schemas.BifrostContextKeySpanID)
	id, h := t.StartSpanID(ctx, name, schemas.SpanKindInternal)
	if h == nil {
		return coreSpan{}
	}
	ctx.SetValue(schemas.BifrostContextKeySpanID, id)
	return coreSpan{h: h, ctx: ctx, prev: prev}
}

// endCoreSpan restores the parent that was active before the phase and closes the span.
// Nil/zero-safe.
func (bifrost *Bifrost) endCoreSpan(cs coreSpan) {
	if cs.h == nil {
		return
	}
	cs.ctx.SetValue(schemas.BifrostContextKeySpanID, cs.prev)
	bifrost.getTracer().EndSpan(cs.h, schemas.SpanStatusOk, "")
}

// startQueueWaitSpan opens a nil-safe "queue-wait" internal span measuring how long
// the message sits in the provider queue before a worker dequeues it. The handle is
// stored on the message; endQueueWaitSpan closes it on dequeue, and
// releaseChannelMessage closes it if the send never reached a worker. When no trace
// is active StartSpanID returns a nil handle, so the phase simply folds into the residual.
func startQueueWaitSpan(ctx *schemas.BifrostContext, tracer schemas.Tracer, msg *ChannelMessage) {
	if tracer == nil {
		return
	}
	_, msg.queueSpan = tracer.StartSpanID(ctx, "queue-wait", schemas.SpanKindInternal)
}

// endQueueWaitSpan closes the queue-wait span once (nil-safe, idempotent): it clears
// the handle so a later releaseChannelMessage does not double-close it.
func (bifrost *Bifrost) endQueueWaitSpan(msg *ChannelMessage) {
	if msg == nil || msg.queueSpan == nil {
		return
	}
	bifrost.getTracer().EndSpan(msg.queueSpan, schemas.SpanStatusOk, "")
	msg.queueSpan = nil
}

// getChannelMessage gets a ChannelMessage from the pool and configures it with the request.
// It also gets response and error channels from their respective pools.
func (bifrost *Bifrost) getChannelMessage(req schemas.BifrostRequest) *ChannelMessage {
	// Get channels from pool
	responseChan := bifrost.responseChannelPool.Get().(chan *schemas.BifrostResponse)
	errorChan := bifrost.errorChannelPool.Get().(chan schemas.BifrostError)

	// Clear any previous values to avoid leaking between requests
	select {
	case <-responseChan:
	default:
	}
	select {
	case <-errorChan:
	default:
	}

	// Get message from pool and configure it
	msg := bifrost.channelMessagePool.Get().(*ChannelMessage)
	msg.BifrostRequest = req
	msg.Response = responseChan
	msg.Err = errorChan
	msg.handoff.Store(handoffOpen)
	// Clear the previous user's send timestamp so a reused message can't report a
	// stale worker-handoff duration on a path that never re-stamps it (e.g. the
	// shutdown-drain error sends). The worker sets sentAt fresh before each normal send.
	msg.sentAt = time.Time{}
	// Both callers enqueue right after this; the clock covers a blocking send on a full queue.
	msg.enqueuedAt = time.Now()

	// Conditionally allocate ResponseStream for streaming requests only
	if IsStreamRequestType(req.RequestType) {
		responseStreamChan := bifrost.responseStreamPool.Get().(chan chan *schemas.BifrostStreamChunk)
		// Clear any previous values to avoid leaking between requests
		select {
		case <-responseStreamChan:
		default:
		}
		msg.ResponseStream = responseStreamChan
	}

	return msg
}

// drainQueueWithErrors drains all buffered messages from pq and sends each a
// "provider is shutting down" error. It must be called after all workers for
// the queue have exited (i.e. after wg.Wait()) to cover the TOCTOU window:
// a producer that passed isClosing() just before signalClosing fired can still
// win the `case pq.queue <- msg` branch in tryRequest, landing a message in
// the queue after the last worker's drain loop already exited via `default:`.
// Without this sweep, those callers block forever on <-msg.Response / <-msg.Err.
//
// Residual TOCTOU window (known limitation): this sweep runs exactly once via
// a non-blocking `select { default: }`. A producer that deposits a message
// after the sweep's `default:` branch exits has no worker and no sweep to drain
// it — the caller will block until its own context is cancelled. Fully closing
// this window requires a sender-side reference count (so the last producer can
// signal "queue is fully idle"), which is intentionally not implemented because
// it would add per-send atomic overhead on the hot path.
func (bifrost *Bifrost) drainQueueWithErrors(pq *ProviderQueue) {
	for {
		select {
		case r := <-pq.queue:
			// Draining a still-open queue-wait span: close it before discarding.
			bifrost.endQueueWaitSpan(r)
			provKey, mod, _ := r.GetRequestFields()
			// r.Err is a buffered channel of size 1 drained on acquire, so the send
			// completes immediately; sendWorkerError handles a caller that has already
			// abandoned the handoff (bills and releases instead of sending).
			bifrost.sendWorkerError(r, schemas.BifrostError{
				IsBifrostError: false,
				Error:          &schemas.ErrorField{Message: "provider is shutting down"},
				ExtraFields: schemas.BifrostErrorExtraFields{
					RequestType:            r.RequestType,
					Provider:               provKey,
					OriginalModelRequested: mod,
				},
			})
		default:
			return
		}
	}
}

// releaseChannelMessage returns a ChannelMessage and its channels to their respective pools.
func (bifrost *Bifrost) releaseChannelMessage(msg *ChannelMessage) {
	// Close the queue-wait span if the message never reached a worker (send failed
	// on a shutdown/drop path). No-op when the worker already closed it.
	bifrost.endQueueWaitSpan(msg)
	msg.enqueuedAt = time.Time{}

	// Drain any undelivered values before pooling so an idle pooled channel
	// doesn't pin a full response/error until its next reuse. getChannelMessage
	// drains again on acquire as defense in depth.
	select {
	case <-msg.Response:
	default:
	}
	select {
	case <-msg.Err:
	default:
	}

	// Put channels back in pools
	bifrost.responseChannelPool.Put(msg.Response)
	bifrost.errorChannelPool.Put(msg.Err)

	// Return ResponseStream to pool if it was used
	if msg.ResponseStream != nil {
		// Drain any remaining channels to prevent memory leaks
		select {
		case <-msg.ResponseStream:
		default:
		}
		bifrost.responseStreamPool.Put(msg.ResponseStream)
	}

	// Release of the pooled *BifrostRequest object is handled in handle methods
	// as it is required for fallbacks; msg.BifrostRequest is a value copy, so
	// zeroing it here only drops this message's references.

	// Clear all references before returning to the pool. The embedded
	// BifrostRequest holds pointers to the fully parsed request body and
	// Context holds per-request user values; leaving them set pins those
	// allocations for as long as the message sits idle in the pool.
	// getChannelMessage overwrites both on acquire.
	msg.BifrostRequest = schemas.BifrostRequest{}
	msg.Context = nil
	msg.Response = nil
	msg.ResponseStream = nil
	msg.Err = nil
	msg.queueSpan = nil
	msg.firstTokenTimeout = 0
	msg.streamPostHooksRan = false
	bifrost.channelMessagePool.Put(msg)
}

// resetBifrostRequest resets a BifrostRequest instance for reuse
func resetBifrostRequest(req *schemas.BifrostRequest) {
	req.RequestType = ""
	req.ListModelsRequest = nil
	req.ModelRetrieveRequest = nil
	req.TextCompletionRequest = nil
	req.ChatRequest = nil
	req.ResponsesRequest = nil
	req.ResponsesRetrieveRequest = nil
	req.ResponsesDeleteRequest = nil
	req.ResponsesCancelRequest = nil
	req.ResponsesInputItemsRequest = nil
	req.CountTokensRequest = nil
	req.CompactionRequest = nil
	req.EmbeddingRequest = nil
	req.RerankRequest = nil
	req.DecisionRequest = nil
	req.OCRRequest = nil
	req.SpeechRequest = nil
	req.TranscriptionRequest = nil
	req.ImageGenerationRequest = nil
	req.ImageEditRequest = nil
	req.ImageVariationRequest = nil
	req.VideoGenerationRequest = nil
	req.VideoEditRequest = nil
	req.VideoRetrieveRequest = nil
	req.VideoDownloadRequest = nil
	req.VideoListRequest = nil
	req.VideoRemixRequest = nil
	req.VideoDeleteRequest = nil
	req.FileUploadRequest = nil
	req.FileListRequest = nil
	req.FileRetrieveRequest = nil
	req.FileDeleteRequest = nil
	req.FileContentRequest = nil
	req.LiveContentRequest = nil
	req.CachedContentCreateRequest = nil
	req.CachedContentListRequest = nil
	req.CachedContentRetrieveRequest = nil
	req.CachedContentUpdateRequest = nil
	req.CachedContentDeleteRequest = nil
	req.BatchCreateRequest = nil
	req.BatchListRequest = nil
	req.BatchRetrieveRequest = nil
	req.BatchCancelRequest = nil
	req.BatchDeleteRequest = nil
	req.BatchResultsRequest = nil
	req.ContainerCreateRequest = nil
	req.ContainerListRequest = nil
	req.ContainerRetrieveRequest = nil
	req.ContainerDeleteRequest = nil
	req.ContainerFileCreateRequest = nil
	req.ContainerFileListRequest = nil
	req.ContainerFileRetrieveRequest = nil
	req.ContainerFileContentRequest = nil
	req.ContainerFileDeleteRequest = nil
	req.PassthroughRequest = nil
}

// getBifrostRequest gets a BifrostRequest from the pool
func (bifrost *Bifrost) getBifrostRequest() *schemas.BifrostRequest {
	req := bifrost.bifrostRequestPool.Get().(*schemas.BifrostRequest)
	return req
}

// releaseBifrostRequest returns a BifrostRequest to the pool
func (bifrost *Bifrost) releaseBifrostRequest(req *schemas.BifrostRequest) {
	resetBifrostRequest(req)
	bifrost.bifrostRequestPool.Put(req)
}

// filterKeysByID returns the subset of keys whose ID equals target. Used to
// scope a ListModels request to a single key when ListModelsRequest.KeyID is
// set. Returns an empty slice when no key matches; the input slice is not
// mutated.
func filterKeysByID(keys []schemas.Key, target string) []schemas.Key {
	out := make([]schemas.Key, 0, len(keys))
	for _, k := range keys {
		if k.ID == target {
			out = append(out, k)
		}
	}
	return out
}

// getAllSupportedKeys retrieves all valid keys for a ListModels request.
// allowing the provider to aggregate results from multiple keys.
func (bifrost *Bifrost) getAllSupportedKeys(ctx *schemas.BifrostContext, providerKey schemas.ModelProvider, baseProviderType schemas.ModelProvider) ([]schemas.Key, error) {
	if ctx != nil {
		if key, ok := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key); ok {
			return []schemas.Key{key}, nil
		}
	}

	keys, err := bifrost.account.GetKeysForProvider(ctx, providerKey)
	if err != nil {
		return nil, err
	}

	if len(keys) == 0 {
		return nil, fmt.Errorf("no keys found for provider: %v", providerKey)
	}

	// Filter keys for ListModels - only check if key has a value
	var supportedKeys []schemas.Key
	for _, key := range keys {
		// Skip disabled keys (default enabled when nil)
		if key.Enabled != nil && !*key.Enabled {
			continue
		}
		if err := validateKey(baseProviderType, &key); err != nil {
			bifrost.logger.Warn("error validating key %s (%s) for provider %s: %s, skipping key", key.Name, key.ID, providerKey, err.Error())
			continue
		}
		if strings.TrimSpace(key.Value.GetValue()) != "" || keyValueMayBeEmpty(baseProviderType, &key) {
			supportedKeys = append(supportedKeys, key)
		}
	}

	bifrost.logger.Debug("[Bifrost] Provider %s: %d valid keys found", providerKey, len(supportedKeys))

	if len(supportedKeys) == 0 {
		return nil, fmt.Errorf("no valid keys found for provider: %v", providerKey)
	}

	return supportedKeys, nil
}

// getKeysForBatchAndFileOps retrieves keys for batch and file operations with model filtering.
// For batch operations, only keys with UseForBatchAPI enabled are included.
// Model filtering: if model is specified and key has model restrictions, only include if model is in list.
func (bifrost *Bifrost) getKeysForBatchAndFileOps(ctx *schemas.BifrostContext, providerKey schemas.ModelProvider, baseProviderType schemas.ModelProvider, model *string, isBatchOp bool) ([]schemas.Key, error) {
	if ctx != nil {
		if key, ok := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key); ok {
			return []schemas.Key{key}, nil
		}
	}

	keys, err := bifrost.account.GetKeysForProvider(ctx, providerKey)
	if err != nil {
		return nil, err
	}

	if len(keys) == 0 {
		return nil, fmt.Errorf("no keys found for provider: %v", providerKey)
	}

	var filteredKeys []schemas.Key
	for _, k := range keys {
		// Skip disabled keys
		if k.Enabled != nil && !*k.Enabled {
			continue
		}

		// For batch operations, only include keys with UseForBatchAPI enabled
		if isBatchOp && (k.UseForBatchAPI == nil || !*k.UseForBatchAPI) {
			continue
		}

		if err := validateKey(baseProviderType, &k); err != nil {
			bifrost.logger.Warn("error validating key %s (%s) for provider %s: %s, skipping key", k.Name, k.ID, providerKey, err.Error())
			continue
		}

		// Model filtering logic:
		// - If model is nil or empty → include all keys (no model filter)
		// - If model is specified:
		//   - If model is in key.BlacklistedModels → exclude (wins over Models allow list)
		//   - If key.Models is ["*"] → include key (supports all non-blacklisted models)
		//   - If key.Models is empty → exclude key (deny-by-default)
		//   - If key.Models is non-empty → only include if model is in list
		// Blacklist wins over allowlist
		if model != nil && *model != "" {
			if k.BlacklistedModels.IsBlocked(*model) || !k.Models.IsAllowed(*model) {
				continue
			}
		}

		// Check key value (or if provider allows empty keys or has Azure Entra ID credentials)
		if strings.TrimSpace(k.Value.GetValue()) != "" || keyValueMayBeEmpty(baseProviderType, &k) {
			filteredKeys = append(filteredKeys, k)
		}
	}

	if len(filteredKeys) == 0 {
		modelStr := ""
		if model != nil {
			modelStr = *model
		}
		if isBatchOp {
			return nil, fmt.Errorf("no batch-enabled keys found for provider: %v and model: %s", providerKey, modelStr)
		}
		return nil, fmt.Errorf("no keys found for provider: %v and model: %s", providerKey, modelStr)
	}

	// Sort keys by ID for deterministic pagination order across requests
	sort.Slice(filteredKeys, func(i, j int) bool {
		return filteredKeys[i].ID < filteredKeys[j].ID
	})

	return pinKeys(ctx, filteredKeys, providerKey)
}

// pinKeys narrows a multi-key operation to the key the caller pinned (id over name), as single-key selection does.
func pinKeys(ctx *schemas.BifrostContext, keys []schemas.Key, providerKey schemas.ModelProvider) ([]schemas.Key, error) {
	if ctx == nil {
		return keys, nil
	}
	if keyID, ok := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string); ok {
		if keyID = strings.TrimSpace(keyID); keyID != "" {
			for _, key := range keys {
				if key.ID == keyID {
					return []schemas.Key{key}, nil
				}
			}
			return nil, fmt.Errorf("no supported key found with id %q for provider: %v", keyID, providerKey)
		}
	}
	if keyName, ok := ctx.Value(schemas.BifrostContextKeyAPIKeyName).(string); ok {
		if keyName = strings.TrimSpace(keyName); keyName != "" {
			for _, key := range keys {
				if key.Name == keyName {
					return []schemas.Key{key}, nil
				}
			}
			return nil, fmt.Errorf("no supported key found with name %q for provider: %v", keyName, providerKey)
		}
	}
	return keys, nil
}

// applyKeyAlias points the request's model at this key's alias, as the per-attempt closure does for a selected key.
func applyKeyAlias(req *ChannelMessage, key schemas.Key, originalModel string) {
	if aliasConfig := key.Aliases.ResolveConfig(originalModel); aliasConfig != nil {
		req.SetModel(aliasConfig.ModelID)
		req.Context.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: originalModel, Config: aliasConfig})
		return
	}
	req.SetModel(originalModel)
	req.Context.SetValue(schemas.BifrostContextKeyResolvedAlias, nil)
}

// listVideosAcrossKeys pages a video listing one key at a time, as file listing does, carrying the key's position in the cursor.
// A provider-native cursor (an SDK passing the last video id) names no key, so the listing resumes on whichever key knows it.
func listVideosAcrossKeys(ctx *schemas.BifrostContext, provider schemas.Provider, key schemas.Key, keys []schemas.Key, req *schemas.BifrostVideoListRequest, logger schemas.Logger) (*schemas.BifrostVideoListResponse, *schemas.BifrostError) {
	if len(keys) == 0 {
		return provider.VideoList(ctx, key, req)
	}
	listPage := func(k schemas.Key, nativeCursor string) (*schemas.BifrostVideoListResponse, *schemas.BifrostError) {
		page := *req
		page.After = nil
		if nativeCursor != "" {
			page.After = &nativeCursor
		}
		return provider.VideoList(ctx, k, &page)
	}

	var resp *schemas.BifrostVideoListResponse
	var index int
	var bifrostErr *schemas.BifrostError
	helper, cursorErr := providerUtils.NewSerialListHelper(keys, req.After, logger, true)
	if cursorErr != nil {
		helper = &providerUtils.SerialListHelper{Keys: keys, Logger: logger}
		resp, index, bifrostErr = providerUtils.LookupAcrossKeys(ctx, keys, func(k schemas.Key) (*schemas.BifrostVideoListResponse, *schemas.BifrostError) {
			return listPage(k, *req.After)
		})
	} else {
		current, nativeCursor, ok := helper.GetCurrentKey()
		if !ok {
			return &schemas.BifrostVideoListResponse{Object: "list", Data: []schemas.VideoObject{}, HasMore: schemas.Ptr(false)}, nil
		}
		index = helper.GetCurrentKeyIndex()
		resp, bifrostErr = listPage(current, nativeCursor)
	}
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	nativeNext := ""
	if resp.LastID != nil {
		nativeNext = *resp.LastID
	} else if n := len(resp.Data); n > 0 {
		nativeNext = resp.Data[n-1].ID
	}
	helper.Cursor = schemas.NewSerialCursor(index, "")
	next, more := helper.BuildNextCursor(resp.HasMore != nil && *resp.HasMore, nativeNext)
	resp.HasMore = &more
	resp.After = nil
	if next != "" {
		resp.After = &next
	}
	return resp, nil
}

// callAcrossKeys runs a call addressing one stored object with each key until one has it, recording the key that served.
// With no key list (a keyless provider) it is the plain call on the given key.
func callAcrossKeys[T any](ctx *schemas.BifrostContext, key schemas.Key, keys []schemas.Key, fn func(schemas.Key) (T, *schemas.BifrostError)) (T, *schemas.BifrostError) {
	if len(keys) == 0 {
		return fn(key)
	}
	result, index, err := providerUtils.LookupAcrossKeys(ctx, keys, fn)
	if err == nil && index >= 0 {
		ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, keys[index].ID)
		ctx.SetValue(schemas.BifrostContextKeySelectedKeyName, keys[index].Name)
	}
	return result, err
}

// selectKeyFromProviderForModelWithPool returns the filtered pool of eligible keys for the given
// provider/model, along with a canRotate flag indicating whether key rotation across retries is
// permitted. Key selection (choosing which key to use) is deferred to executeRequestWithRetries
// via the keyProvider closure built by the caller.
//
// canRotate=false is returned for cases where the caller must always use the same key:
//   - SkipKeySelection (Claude Code OAuth passthrough to Anthropic; empty slice returned)
//   - Explicit BifrostContextKeyAPIKeyID / APIKeyName (user pinned a specific key)
//   - Session affinity (the registered policy named a key for the request's session). The
//     pool is that key followed by the rest of the eligible keys, which the request moves to
//     only once the session's key is dead.
//   - Single-key pool (only one eligible key — rotation is a no-op, KV write skipped)
//
// canRotate=true is returned when there are two or more eligible keys and no pinning
// or stickiness constraint is in effect.
// additionalModels narrows the pool to keys that also serve those models before a key is pinned
// or a session's affinity is honored, so both choose among keys that serve every model.
func (bifrost *Bifrost) selectKeyFromProviderForModelWithPool(ctx *schemas.BifrostContext, requestType schemas.RequestType, providerKey schemas.ModelProvider, model string, baseProviderType schemas.ModelProvider, additionalModels ...string) ([]schemas.Key, bool, error) {
	// Direct key bypass: caller supplied a raw API key via x-bf-direct-key header.
	if ctx != nil {
		if key, ok := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key); ok {
			return []schemas.Key{key}, false, nil
		}
	}

	// SkipKeySelection: the caller's OAuth token is the credential — return empty pool, no rotation.
	if skipKeySelection, ok := ctx.Value(schemas.BifrostContextKeySkipKeySelection).(bool); ok && skipKeySelection && IsKeySkippingAllowed(baseProviderType, requestType) {
		return []schemas.Key{}, false, nil
	}

	// Get keys for provider
	keys, err := bifrost.account.GetKeysForProvider(ctx, providerKey)
	if err != nil {
		return nil, false, err
	}
	if len(keys) == 0 {
		return nil, false, fmt.Errorf("no keys found for provider: %v and model: %s", providerKey, model)
	}

	// For batch API operations, filter keys to only include those with UseForBatchAPI enabled
	if isBatchRequestType(requestType) || isFileRequestType(requestType) {
		var batchEnabledKeys []schemas.Key
		for _, k := range keys {
			if k.UseForBatchAPI != nil && *k.UseForBatchAPI {
				batchEnabledKeys = append(batchEnabledKeys, k)
			}
		}
		if len(batchEnabledKeys) == 0 {
			return nil, false, fmt.Errorf("no config found for batch apis; enable 'Use for Batch APIs' on at least one key for provider: %v", providerKey)
		}
		keys = batchEnabledKeys
	}

	// Filter out keys that don't support the model: blacklisted_models wins over the models allow
	// list, which allows only what it names (["*"] every model, an empty list none).
	var supportedKeys []schemas.Key

	// Skip model check conditions
	// We can improve these conditions in the future
	skipModelCheck := (model == "" && (isFileRequestType(requestType) || isBatchRequestType(requestType) || isContainerRequestType(requestType) || isCachedContentRequestType(requestType) || isModellessVideoRequestType(requestType) || isPassthroughRequestType(requestType) || requestType == schemas.LiveRequest || requestType == schemas.LiveContentRequest)) || requestType == schemas.ListModelsRequest || isResponsesLifecycleRequestType(requestType)
	if skipModelCheck {
		// When skipping model check: just verify keys are enabled and have values
		for _, key := range keys {
			// Skip disabled keys
			if key.Enabled != nil && !*key.Enabled {
				continue
			}
			if err := validateKey(baseProviderType, &key); err != nil {
				bifrost.logger.Warn("error validating key %s (%s) for provider %s: %s, skipping key", key.Name, key.ID, providerKey, err.Error())
				continue
			}
			if strings.TrimSpace(key.Value.GetValue()) != "" || keyValueMayBeEmpty(baseProviderType, &key) {
				supportedKeys = append(supportedKeys, key)
			}
		}
	} else {
		// When NOT skipping model check: do full model filtering
		for _, key := range keys {
			// Skip disabled keys
			if key.Enabled != nil && !*key.Enabled {
				continue
			}
			if err := validateKey(baseProviderType, &key); err != nil {
				bifrost.logger.Warn("error validating key %s (%s) for provider %s: %s, skipping key", key.Name, key.ID, providerKey, err.Error())
				continue
			}
			hasValue := strings.TrimSpace(key.Value.GetValue()) != "" || keyValueMayBeEmpty(baseProviderType, &key)
			// ["*"] = allow all models; [] = deny all; specific list = allow only listed
			// NOTE: Model filtering uses the original requested model (which may be an alias).
			// key.Models and key.BlacklistedModels must therefore be expressed in alias keys.
			// The provider-specific identifier is resolved later in the handler closure via key.Aliases.Resolve(model).
			// keySupportsModel also resolves a per-key copy for vLLM because ModelName contains the identifier served by that key.
			if hasValue && keySupportsModel(baseProviderType, &key, model) {
				supportedKeys = append(supportedKeys, key)
			}
		}
	}
	if len(supportedKeys) == 0 {
		return nil, false, fmt.Errorf("no keys found that support model: %s", model)
	}
	for _, additionalModel := range additionalModels {
		if additionalModel == "" {
			continue
		}
		supportedKeys = slices.DeleteFunc(supportedKeys, func(key schemas.Key) bool {
			return !keySupportsModel(baseProviderType, &key, additionalModel)
		})
		if len(supportedKeys) == 0 {
			return nil, false, fmt.Errorf("no keys found for provider %s that support both model %s and model %s", providerKey, model, additionalModel)
		}
	}

	// Explicit key ID takes priority over key name — pin to that key, no rotation.
	if ctx != nil {
		if keyID, ok := ctx.Value(schemas.BifrostContextKeyAPIKeyID).(string); ok {
			if keyID = strings.TrimSpace(keyID); keyID != "" {
				for _, key := range supportedKeys {
					if key.ID == keyID {
						return []schemas.Key{key}, false, nil
					}
				}
				return nil, false, fmt.Errorf("no supported key found with id %q for provider: %v and model: %s", keyID, providerKey, model)
			}
		}
		if keyName, ok := ctx.Value(schemas.BifrostContextKeyAPIKeyName).(string); ok {
			if keyName = strings.TrimSpace(keyName); keyName != "" {
				for _, key := range supportedKeys {
					if key.Name == keyName {
						return []schemas.Key{key}, false, nil
					}
				}
				return nil, false, fmt.Errorf("no supported key found with name %q for provider: %v and model: %s", keyName, providerKey, model)
			}
		}
	}

	// A create on a Vertex path naming a location prefers a key for it. A pinned key was already
	// returned above.
	supportedKeys = narrowVertexInteractionsKeys(ctx, baseProviderType, requestType, model, supportedKeys)

	// Single key: no rotation possible, so the session cannot choose. It is still asked, so it can
	// drop a binding to a key that left the pool, except by a realtime pick, which never writes
	// the session's bindings, and by a pool a second model or the batch and file APIs narrowed,
	// which says nothing about the keys the session's own requests can use.
	if len(supportedKeys) == 1 {
		if len(additionalModels) == 0 &&
			requestType != schemas.RealtimeRequest &&
			requestType != schemas.WebSocketResponsesRequest &&
			!isBatchRequestType(requestType) &&
			!isFileRequestType(requestType) &&
			bifrost.sessionAffinity != nil &&
			schemas.IsSessionAffinityActive(ctx) {
			bifrost.sessionAffinity.ResolveKey(ctx, providerKey, model, supportedKeys)
		}
		return []schemas.Key{supportedKeys[0]}, false, nil
	}

	// Session affinity: a request that takes part and already has a key here stays on it. The
	// policy decides what that means; core honors the key it names, for every attempt until the
	// provider rejects it outright, as long as that key is one of the eligible ones. A policy
	// naming anything else is ignored, so a disabled or model-incompatible key can never reach a
	// request through it.
	if bifrost.sessionAffinity != nil && schemas.IsSessionAffinityActive(ctx) {
		if key, ok := bifrost.sessionAffinity.ResolveKey(ctx, providerKey, model, supportedKeys); ok {
			for _, eligible := range supportedKeys {
				if eligible.ID == key.ID {
					// The rest of the pool rides behind the session's key, for a request whose
					// key turns out to be dead.
					pool := []schemas.Key{eligible}
					for _, other := range supportedKeys {
						if other.ID != eligible.ID {
							pool = append(pool, other)
						}
					}
					return pool, false, nil
				}
			}
			bifrost.logger.Warn("session affinity named key %s for provider %s, which is not in the eligible pool; selecting a key normally", key.ID, providerKey)
		}
	}

	// Normal case: return the full filtered pool with rotation enabled.
	return supportedKeys, true, nil
}

// narrowVertexInteractionsKeys leaves out the Vertex keys that cannot reach a stored interaction: a call on
// one names no model to choose a key by, only some locations serve Interactions, and Google's 400 for any
// other would end the search across keys. A create is narrowed only when its path names a location. Every
// other request gets keys back as they are.
func narrowVertexInteractionsKeys(ctx *schemas.BifrostContext, baseProvider schemas.ModelProvider, requestType schemas.RequestType, model string, keys []schemas.Key) []schemas.Key {
	if baseProvider != schemas.Vertex || ctx == nil || len(keys) < 2 {
		return keys
	}
	location, _ := ctx.Value(schemas.BifrostContextKeyInteractionsLocation).(string)
	if location == "" && !isResponsesLifecycleRequestType(requestType) {
		return keys
	}
	project, _ := ctx.Value(schemas.BifrostContextKeyInteractionsProject).(string)
	return vertex.InteractionsKeys(keys, model, project, location)
}

// narrowContinuationKeys keeps the keys that reach the stored turn a Responses request continues, for a
// provider that keeps one in the place that made it. Every other request gets keys back as they are.
func narrowContinuationKeys(ctx *schemas.BifrostContext, provider schemas.Provider, req *schemas.BifrostRequest, keys []schemas.Key) ([]schemas.Key, *schemas.BifrostError) {
	if len(keys) < 2 || req.ResponsesRequest == nil {
		return keys, nil
	}
	params := req.ResponsesRequest.Params
	if params == nil || params.PreviousResponseID == nil || *params.PreviousResponseID == "" {
		return keys, nil
	}
	placer, ok := provider.(interface {
		ContinuationKeys(ctx *schemas.BifrostContext, request *schemas.BifrostResponsesRequest, keys []schemas.Key) ([]schemas.Key, *schemas.BifrostError)
	})
	if !ok {
		return keys, nil
	}
	return placer.ContinuationKeys(ctx, req.ResponsesRequest, keys)
}

// narrowCallerStorageKeys keeps the keys that allow every storage location a restricted caller
// names, so the answer does not depend on the pick. A pin, or a pool no key of which allows it, is
// left for the provider to refuse; a dropped session key rebinds the session. Cost: one ctx read.
func narrowCallerStorageKeys(ctx *schemas.BifrostContext, provider schemas.Provider, req *schemas.BifrostRequest, keys []schemas.Key) []schemas.Key {
	if len(keys) < 2 || !schemas.RestrictsCallerStorageLocations(ctx) {
		return keys
	}
	checker, ok := provider.(interface {
		CallerStorageKeys(ctx *schemas.BifrostContext, request *schemas.BifrostRequest, keys []schemas.Key) []schemas.Key
	})
	if !ok {
		return keys
	}
	if allowed := checker.CallerStorageKeys(ctx, req, keys); len(allowed) > 0 {
		return allowed
	}
	return keys
}

// keySupportsModel reports whether a key's allow list, deny list and vLLM served model admit model.
func keySupportsModel(baseProviderType schemas.ModelProvider, key *schemas.Key, model string) bool {
	if !key.Models.IsAllowed(model) || key.BlacklistedModels.IsBlocked(model) {
		return false
	}
	return baseProviderType != schemas.VLLM || key.SupportsVLLMModel(model)
}

// Shutdown gracefully stops all workers when triggered.
// It closes all request channels and waits for workers to exit.
func (bifrost *Bifrost) Shutdown() {
	bifrost.providerLifecycleMu.Lock()
	defer bifrost.providerLifecycleMu.Unlock()

	// The agent runtime closes first, draining its in-flight requests and push deliveries while the
	// plugins and the tracer they use are still running.
	if bifrost.agentManager != nil {
		bifrost.agentManager.Close()
	}

	bifrost.logger.Info("closing all request channels...")
	// Cancel the context if not already done
	if bifrost.ctx.Err() == nil && bifrost.cancel != nil {
		bifrost.cancel()
	}
	// Signal all provider queues to close. Workers exit via pq.done;
	// we never close pq.queue to avoid "send on closed channel" panics in
	// producers that are concurrently in tryRequest.
	bifrost.requestQueues.Range(func(key, value interface{}) bool {
		pq := value.(*ProviderQueue)
		pq.signalClosing()
		return true
	})

	// Wait for all workers to exit
	bifrost.waitGroups.Range(func(key, value interface{}) bool {
		waitGroup := value.(*sync.WaitGroup)
		waitGroup.Wait()
		return true
	})

	// Wait for async cleanup of old workers from provider updates. Those old
	// wait groups are no longer in bifrost.waitGroups after the new queue is
	// published, but Shutdown must still wait for their in-flight requests.
	bifrost.oldWorkerCleanups.Wait()

	// Final drain sweep — same reasoning as RemoveProvider's Step 3b.
	bifrost.requestQueues.Range(func(key, value interface{}) bool {
		bifrost.drainQueueWithErrors(value.(*ProviderQueue))
		return true
	})

	// Cleanup MCP manager
	if bifrost.mcpManager != nil {
		err := bifrost.mcpManager.Cleanup()
		if err != nil {
			bifrost.logger.Warn("Error cleaning up MCP manager: %s", err.Error())
		}
	}

	// Stop the tracerWrapper to clean up background goroutines
	if tracerWrapper := bifrost.tracer.Load().(*tracerWrapper); tracerWrapper != nil && tracerWrapper.tracer != nil {
		tracerWrapper.tracer.Stop()
	}

	// Cleanup plugins
	if llmPlugins := bifrost.llmPlugins.Load(); llmPlugins != nil {
		for _, plugin := range *llmPlugins {
			err := plugin.Cleanup()
			if err != nil {
				bifrost.logger.Warn(fmt.Sprintf("Error cleaning up LLM plugin: %s", err.Error()))
			}
		}
	}
	if mcpPlugins := bifrost.mcpPlugins.Load(); mcpPlugins != nil {
		for _, plugin := range *mcpPlugins {
			err := plugin.Cleanup()
			if err != nil {
				bifrost.logger.Warn(fmt.Sprintf("Error cleaning up MCP plugin: %s", err.Error()))
			}
		}
	}
	bifrost.logger.Info("all request channels closed")
}
