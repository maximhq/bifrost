package complexity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/vectorstore"
)

var errSemanticVectorStoreUnavailable = errors.New("semantic vector store unavailable")

// SemanticVectorStoreNamespace is the prefix for immutable, fingerprinted
// complexity-routing generations. It isolates routing exemplars from every
// other VectorStore consumer, including the semantic cache plugin.
const SemanticVectorStoreNamespace = "BifrostComplexityRouter"

const (
	semanticMetadataTier        = "tier"
	semanticMetadataKind        = "kind"
	semanticMetadataFingerprint = "fingerprint"
	semanticMetadataKindExample = "example"
	semanticMetadataKindMarker  = "marker"
	semanticWarmupBatchSize     = 32
)

// SemanticStatus describes whether the semantic classifier can serve routing
// requests for the current complexity configuration.
type SemanticStatus string

const (
	// SemanticStatusDisabled means semantic routing is not configured.
	SemanticStatusDisabled SemanticStatus = "disabled"
	// SemanticStatusWarming means exemplar embeddings are being prepared.
	SemanticStatusWarming SemanticStatus = "warming"
	// SemanticStatusReady means semantic requests can query the current exemplars.
	SemanticStatusReady SemanticStatus = "ready"
	// SemanticStatusFailed means the desired generation failed to warm. The
	// previous generation may still be serving when ServingPrevious is true.
	SemanticStatusFailed SemanticStatus = "failed"
)

// SemanticFailureReason is the safe, operator-actionable category for a failed
// warmup. Provider and backend error bodies stay in server logs; status clients
// only receive this bounded vocabulary and the corresponding safe message.
type SemanticFailureReason string

const (
	SemanticFailureAuthentication         SemanticFailureReason = "authentication"
	SemanticFailureModelUnavailable       SemanticFailureReason = "model_unavailable"
	SemanticFailureRateLimited            SemanticFailureReason = "rate_limited"
	SemanticFailureTimeout                SemanticFailureReason = "timeout"
	SemanticFailureProviderUnavailable    SemanticFailureReason = "provider_unavailable"
	SemanticFailureVectorStoreUnavailable SemanticFailureReason = "vector_store_unavailable"
	SemanticFailureInvalidResponse        SemanticFailureReason = "invalid_response"
	SemanticFailureUnknown                SemanticFailureReason = "unknown"
)

// semanticWarmupFailure is implemented by embedding adapters that can safely
// classify an operational failure without exposing the provider's raw error.
type semanticWarmupFailure interface {
	SemanticFailureReason() SemanticFailureReason
}

// SemanticStatusInfo is the safe runtime state exposed to Governance handlers
// and UI clients; it never contains prompts, embeddings, or provider secrets.
type SemanticStatusInfo struct {
	State           SemanticStatus        `json:"state"`
	Loaded          int                   `json:"loaded"`
	Total           int                   `json:"total"`
	ServingPrevious bool                  `json:"serving_previous,omitempty"`
	FailureReason   SemanticFailureReason `json:"failure_reason,omitempty"`
	Error           string                `json:"error,omitempty"`
	// CachedPhrases is how many phrase vectors are currently held in process for
	// the configured provider/model. Reuse cannot be inferred from the persisted
	// config alone: the cache lives only in memory (vectors cannot be read back
	// out of a VectorStore), so a restart empties it while the saved phrases look
	// unchanged. Configuration clients estimating what a save will re-embed need
	// this to tell a warm cache from a cold one; zero means the next save embeds
	// every phrase regardless of what changed.
	CachedPhrases int `json:"cached_phrases"`
	// StorageMode is where exemplar vectors are actually being kept, which is not
	// always what the configuration asked for: "vector_store" degrades to
	// "embedded" whenever no top-level vector store is configured, so a
	// deployment that believes it has shared storage and one running a private
	// in-memory store per node are otherwise indistinguishable from outside.
	// Empty until the classifier has resolved a store.
	StorageMode string `json:"storage_mode,omitempty"`
	// Namespace is the fingerprinted namespace the serving generation queries.
	// It is the only handle an operator has on the records this classifier owns
	// in a shared vector store — the backend holds no phrase text — so cleaning
	// up or inspecting them is guesswork without it. Empty while nothing is
	// serving.
	Namespace string `json:"namespace,omitempty"`
	// CaptureAvailable reports a vector store to keep captured request vectors
	// in; CaptureUnavailableReason says why not when there is none.
	CaptureAvailable         bool   `json:"capture_available"`
	CaptureUnavailableReason string `json:"capture_unavailable_reason,omitempty"`
}

// SemanticResult is the tier selected by the nearest labelled exemplar.
// Score is the VectorStore backend's similarity value, not a lexical score.
type SemanticResult struct {
	Tier  string
	Score float64
	// MinSimilarity is the configured floor Score was tested against, echoed so
	// callers can log a near miss without re-reading classifier state.
	MinSimilarity float64
	// Accepted reports whether Score cleared MinSimilarity. A rejected result
	// still carries its tier and score for logging, but callers must not route
	// on it — they publish no tier and record the request as "skipped".
	Accepted bool
	// MatchedExemplar is the tier phrase this request landed on. Tier and Score
	// report what the classifier decided and how confidently; without the phrase
	// itself a routing log cannot distinguish a sound match from an accidental
	// one, which is the question anyone reading that log is actually asking.
	// Empty when the serving generation carries no exemplar index or the backend
	// returns a record ID it was not warmed with.
	MatchedExemplar string
}

// EmbeddingFunc creates one embedding for semantic complexity classification.
// The Governance package supplies the adapter so this package has no provider client.
type EmbeddingFunc func(context.Context, *SemanticConfig, string) ([]float32, error)

// BatchEmbeddingFunc creates one ordered embedding per input. Warmup uses it in
// bounded batches when available and retains EmbeddingFunc as the compatibility
// fallback for providers or models without true multi-input support.
type BatchEmbeddingFunc func(context.Context, *SemanticConfig, []string) ([][]float32, error)

// semanticGeneration is the immutable serving snapshot selected only after its
// namespace has a completion marker. Its semantic config and measured vector
// width must stay paired with the vectors produced by its provider and model.
type semanticGeneration struct {
	store     vectorstore.VectorStore
	namespace string
	semantic  *SemanticConfig
	dimension int
	embed     EmbeddingFunc
	// exemplars maps this generation's record IDs back to the phrases they were
	// built from. Keeping the index in process rather than as a fourth stored
	// property preserves semanticVectorStoreProperties' rule that no phrase text
	// reaches the backend, and costs no re-warm: the IDs derive from the same
	// fingerprint the namespace does, so an already-warmed store stays valid.
	// Published once with the generation and never mutated, so Classify may read
	// it after releasing the mutex.
	exemplars map[string]string
	// captureNamespace is where request capture writes for this generation's
	// embedding space; see CaptureNamespace.
	captureNamespace string
}

// SemanticClassifier embeds the shared tier phrase lists and classifies a
// request against their exact nearest neighbour in an isolated VectorStore namespace.
type SemanticClassifier struct {
	ctx    context.Context
	logger schemas.Logger

	mu              sync.Mutex
	configuredStore vectorstore.VectorStore
	ownedStore      vectorstore.VectorStore
	embed           EmbeddingFunc
	embedBatch      BatchEmbeddingFunc
	config          *AnalyzerConfig
	store           vectorstore.VectorStore
	active          *semanticGeneration
	status          SemanticStatusInfo
	revision        uint64
	warmCancel      context.CancelFunc
	warming         bool
	closed          bool
	localInFlight   map[*semanticGeneration]int
	embeddingCache  *semanticEmbeddingCache
	wg              sync.WaitGroup
	// resolvedStorage is the storage mode actually in force, which differs from
	// the configured one whenever "vector_store" degrades to the embedded store.
	// Held separately from status because it survives every state transition:
	// warming, ready and failed all need to report the same answer.
	resolvedStorage string
	// warnedDowngrade suppresses a repeat of the degrade warning while the
	// condition persists, so a classifier that re-resolves on each dependency
	// change reports the problem once rather than on every reload.
	warnedDowngrade bool
	// coordinator lets peers sharing a vector store elect one warmer between
	// them. Optional: nil means every node warms independently, which is
	// correct but pays the embedding cost once per node.
	coordinator WarmCoordinator
	// dimensions remembers measured embedding widths across restarts. Optional:
	// nil means every boot re-measures before it can tell whether the generation
	// it wants is already stored.
	dimensions EmbeddingDimensionStore
	// deleting counts the removals in flight for each namespace. A delete has to
	// release c.mu before it can reach the store, so without this a warm that
	// finished during that window could activate a generation whose records are
	// being erased underneath it.
	deleting map[string]int
	// claimer announces the namespace a warm is building, so a peer reclaiming
	// unused generations does not collect one still under construction.
	claimer GenerationClaimer
	// capture samples classified requests for phrase suggestions. Optional.
	capture         *RequestCapture
	captureRouterID string // see SetCaptureRouter; empty captures nothing
	// lastCaptureNamespace is the capture namespace of the latest serving generation; see captureTarget.
	lastCaptureNamespace string
	// deletionDone wakes a warm that finished into a namespace still being
	// deleted. Retrying before the store has finished would rebuild records the
	// delete is about to remove, and could repeat for as long as the delete
	// takes; waiting makes the retry rebuild exactly once, afterwards.
	deletionDone *sync.Cond
}

// NewSemanticClassifier creates a disabled classifier. Callers configure it
// and supply an embedding function independently because the Bifrost client is
// wired after Governance construction.
func NewSemanticClassifier(ctx context.Context, logger schemas.Logger) *SemanticClassifier {
	if ctx == nil {
		ctx = context.Background()
	}
	classifier := &SemanticClassifier{
		ctx:            ctx,
		logger:         logger,
		status:         SemanticStatusInfo{State: SemanticStatusDisabled},
		embeddingCache: newSemanticEmbeddingCache(),
	}
	classifier.deletionDone = sync.NewCond(&classifier.mu)
	return classifier
}

// Configure snapshots the current analyzer configuration and starts a fresh
// warmup when an embedding function and usable store are available.
func (c *SemanticClassifier) Configure(config *AnalyzerConfig) {
	c.mu.Lock()
	c.config = cloneAnalyzerConfig(config)
	c.restartPreparationLocked()
	c.mu.Unlock()
}

// restartPreparationLocked abandons any warmup in flight and starts preparing
// the current state from scratch. Every mutator ends this way; sharing it keeps
// the revision bump — which is what tells an in-flight worker its generation
// has been superseded — from being forgotten by a future one. The caller must
// hold c.mu and must have applied its state change already.
func (c *SemanticClassifier) restartPreparationLocked() {
	c.revision++
	c.resetForCurrentConfigLocked()
	c.requestWarmupLocked()
}

// SetConfiguredStore supplies Bifrost's top-level configured VectorStore.
// "embedded" mode ignores it; "vector_store" mode uses it when present and
// falls back to the embedded store when it is nil.
//
// Callers that also have the embedding adapters to hand should prefer
// SetWarmupDependencies, which applies both without an intermediate state.
func (c *SemanticClassifier) SetConfiguredStore(store vectorstore.VectorStore) {
	c.mu.Lock()
	c.configuredStore = store
	c.restartPreparationLocked()
	c.mu.Unlock()
}

// SetWarmCoordinator supplies the optional cross-node warm coordinator. It does
// not restart preparation: coordination only changes who pays for a warm, never
// what the warm produces, so an in-flight one is left alone.
func (c *SemanticClassifier) SetWarmCoordinator(coordinator WarmCoordinator) {
	c.mu.Lock()
	c.coordinator = coordinator
	c.mu.Unlock()
}

// SetRequestCapture supplies the optional sampler that keeps classified
// requests' vectors for phrase suggestions. Nil, or a capture that is not
// enabled, leaves Classify exactly as it was.
func (c *SemanticClassifier) SetRequestCapture(capture *RequestCapture) {
	c.mu.Lock()
	c.capture = capture
	c.mu.Unlock()
}

// SetCaptureRouter names the model router this classifier serves, which its
// capture namespaces are keyed by; with none (the Complexity Router page's
// classifier) nothing is captured. Set before the first Configure: a
// generation takes its namespace when it starts serving.
func (c *SemanticClassifier) SetCaptureRouter(routerID string) {
	c.mu.Lock()
	c.captureRouterID = routerID
	c.mu.Unlock()
}

// captureTarget returns where captured vectors are cleaned up: Bifrost's
// configured store and the capture namespace of the latest serving
// generation, or a nil store when no vector store is configured.
//
// The target outlives its generation. Captured vectors stay as long as their
// logs whether or not semantic routing is still on, so with semantic routing
// off, warming or failed, deletes of deleted logs and their retries still
// reach the store. Forget, RetryDeletes and Sweep cover every capture
// namespace in it, so the namespace is only a hint for one not listed yet; it
// is empty before any generation has served since start.
//
// Captures go to Bifrost's configured vector store whatever the phrase bank
// uses. A captured vector lives as long as its log, and the embedded store is
// in memory: the phrase bank is re-embedded from its saved phrases after a
// restart, but captured requests could not be, so they are never kept there.
func (c *SemanticClassifier) captureTarget() (*RequestCapture, vectorstore.VectorStore, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	store := c.captureStoreLocked()
	if store == nil {
		return c.capture, nil, ""
	}
	return c.capture, store, c.lastCaptureNamespace
}

// captureStoreLocked is where captured requests are kept: Bifrost's configured
// vector store, unless that is Chromem. Chromem lives in each gateway's
// memory, so a cluster's captures would be split across nodes and a run would
// see one node's share, and a week of sampled vectors would sit in RAM.
// Capture is off on it, as it is without a configured store. c.mu is held.
func (c *SemanticClassifier) captureStoreLocked() vectorstore.VectorStore {
	if c.configuredStore == nil || isLocalChromemStore(c.configuredStore) {
		return nil
	}
	return c.configuredStore
}

// CaptureUnavailableReason says why requests are not captured: no configured
// vector store, or one (Chromem) capture does not use. Empty when they are.
func (c *SemanticClassifier) captureUnavailableReasonLocked() string {
	switch {
	case c.configuredStore == nil:
		return CaptureUnavailableNoStore
	case isLocalChromemStore(c.configuredStore):
		return CaptureUnavailableEmbeddedStore
	}
	return ""
}

// Reasons capture is unavailable, as SemanticStatusInfo reports them.
const (
	CaptureUnavailableNoStore       = "no_vector_store"
	CaptureUnavailableEmbeddedStore = "embedded_vector_store"
)

// ErrNoCaptureStore is a suggestion run or estimate on a gateway that keeps no
// captured requests.
var ErrNoCaptureStore = errors.New("phrase suggestions need a shared vector store (Weaviate, Qdrant, Redis, Pinecone or pgvector) to keep captured requests in; Chromem is not used for them because it keeps them in each gateway's memory")

// ForgetCapturedRequests deletes the captured vectors of deleted logs from
// every capture namespace of the configured store; deletes it cannot do are
// recorded for RetryCapturedDeletes.
func (c *SemanticClassifier) ForgetCapturedRequests(ctx context.Context, ids []string) {
	capture, store, namespace := c.captureTarget()
	capture.Forget(ctx, store, namespace, ids)
}

// RetryCapturedDeletes retries captured-vector deletes that failed earlier.
func (c *SemanticClassifier) RetryCapturedDeletes(ctx context.Context) (int, error) {
	capture, store, namespace := c.captureTarget()
	return capture.RetryDeletes(ctx, store, namespace)
}

// SweepCapturedRequests deletes captured vectors older than cutoff, in every
// capture namespace of the configured store.
func (c *SemanticClassifier) SweepCapturedRequests(ctx context.Context, cutoff time.Time) (int, error) {
	capture, store, namespace := c.captureTarget()
	return capture.Sweep(ctx, store, namespace, cutoff)
}

// ServingVersion names the phrase bank the classifier serves: its
// generation's fingerprint, short form. It stands in for a router version
// until routers carry their own, so a suggestion made against an earlier bank
// can be told apart. Empty while nothing is serving.
func (c *SemanticClassifier) ServingVersion() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		return ""
	}
	return servingVersion(c.active.namespace)
}

// ServingMessageHistoryCount is how many user turns the serving generation
// embeds a request with, and false while nothing serves. A config change
// takes effect only once its generation warms, so text rebuilt to match what
// the serving bank classifies must use this, not the config's count.
func (c *SemanticClassifier) ServingMessageHistoryCount() (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil || c.active.semantic == nil {
		return 0, false
	}
	return c.active.semantic.MessageHistoryCount, true
}

// servingVersion shortens a generation namespace to its fingerprint prefix.
func servingVersion(namespace string) string {
	v := strings.TrimPrefix(namespace, SemanticVectorStoreNamespace+"_")
	return v[:min(len(v), 16)]
}

// SetGenerationClaimer supplies the optional registry that records which
// namespace this node is using. Like the coordinator it changes only what peers
// can see, never what a warm produces, so it does not restart one in flight.
func (c *SemanticClassifier) SetGenerationClaimer(claimer GenerationClaimer) {
	c.mu.Lock()
	c.claimer = claimer
	c.mu.Unlock()
}

// SetEmbeddingDimensionStore supplies the optional durable memory of measured
// embedding widths. Like the coordinator it changes only what a warm costs, so
// it does not restart one already in flight.
func (c *SemanticClassifier) SetEmbeddingDimensionStore(dimensions EmbeddingDimensionStore) {
	c.mu.Lock()
	c.dimensions = dimensions
	c.mu.Unlock()
}

// SetWarmupDependencies supplies the configured store and the embedding
// adapters in one state transition.
//
// Warmup needs both, and supplying them separately makes the classifier
// observable in a state its caller never intended: with the adapters in place
// but no store yet, a configuration asking for "vector_store" resolves to the
// embedded store, warms an entire generation into it, and reports a storage
// downgrade — all of which the next call undoes. Ordering the two setters
// avoids that, but only by a convention every call site has to remember; taking
// both together removes the intermediate state instead of documenting it.
func (c *SemanticClassifier) SetWarmupDependencies(store vectorstore.VectorStore, embed EmbeddingFunc, embedBatch BatchEmbeddingFunc) {
	c.mu.Lock()
	c.configuredStore = store
	c.embed = embed
	c.embedBatch = embedBatch
	c.restartPreparationLocked()
	c.mu.Unlock()
}

// SetEmbeddingFunc supplies or clears the post-construction embedding adapter.
// Changing it restarts preparation for the current configuration.
func (c *SemanticClassifier) SetEmbeddingFunc(embed EmbeddingFunc) {
	c.SetEmbeddingFunctions(embed, nil)
}

// SetEmbeddingFunctions supplies the request-time single-input adapter and the
// optional warmup batch adapter in one state transition.
func (c *SemanticClassifier) SetEmbeddingFunctions(embed EmbeddingFunc, embedBatch BatchEmbeddingFunc) {
	c.mu.Lock()
	c.embed = embed
	c.embedBatch = embedBatch
	c.restartPreparationLocked()
	c.mu.Unlock()
}

// RearmForProvider restarts preparation after the embedding provider's own
// configuration changed — a key re-enabled, added, or its model allow-list
// widened. Warmup is otherwise only ever started by a write to the complexity
// configuration, so a classifier that failed because its provider could not
// serve stayed failed even once the operator fixed the provider, with no way
// back short of re-saving a configuration that had not changed.
//
// Two guards keep this from becoming an expensive reflex. Warmup re-embeds
// every reference phrase, which costs real tokens:
//
//   - only the provider this classifier actually embeds through counts; edits
//     to any other provider are irrelevant to it.
//   - only a failed classifier re-arms. A ready one is serving correctly and
//     has nothing to gain, and a warming one is already doing this work.
func (c *SemanticClassifier) RearmForProvider(provider schemas.ModelProvider) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.config == nil || c.config.Semantic == nil {
		return
	}
	if !strings.EqualFold(string(c.config.Semantic.Provider), string(provider)) {
		return
	}
	if c.status.State != SemanticStatusFailed {
		return
	}
	c.revision++
	c.resetForCurrentConfigLocked()
	c.requestWarmupLocked()
}

// RetryWarmup restarts a failed semantic warmup using the saved configuration.
// It returns false unless the classifier is currently failed, which prevents an
// operator retry from duplicating a healthy or in-flight embedding job.
func (c *SemanticClassifier) RetryWarmup() (SemanticStatusInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.config == nil || c.config.Semantic == nil || c.status.State != SemanticStatusFailed {
		return c.status, false
	}
	c.restartPreparationLocked()
	return c.status, true
}

// ValidateConfig is the seam for checks that depend on live process state
// rather than the payload alone, run before a handler persists a configuration.
// No semantic setting needs one today: neither vector_store mode can fail, since
// "vector_store" degrades to the embedded store when none is configured. Kept so
// a future runtime-dependent setting has somewhere to go.
func (c *SemanticClassifier) ValidateConfig(config *AnalyzerConfig) error {
	_, err := ValidateAndNormalize(config)
	return err
}

// Status returns a stable snapshot of the current semantic readiness state.
func (c *SemanticClassifier) Status() SemanticStatusInfo {
	c.mu.Lock()
	status := c.status
	cache := c.embeddingCache
	status.StorageMode = c.resolvedStorage
	status.CaptureUnavailableReason = c.captureUnavailableReasonLocked()
	status.CaptureAvailable = status.CaptureUnavailableReason == ""
	// Taken from the serving generation rather than the current configuration:
	// while a new generation warms, the namespace being queried is still the
	// previous one, and naming the one that is not yet in use would point an
	// operator at the wrong records.
	if c.active != nil {
		status.Namespace = c.active.namespace
	}
	c.mu.Unlock()
	// Read the cache outside c.mu: it carries its own lock, and warmup holds that
	// one while embedding.
	status.CachedPhrases = cache.size()
	return status
}

// Serving reports whether a warmed phrase bank is answering requests, which
// is what a suggestion run needs. A previous generation still serving while a
// newer one warms, or after the newer one failed, counts.
func (c *SemanticClassifier) Serving() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && c.active != nil && c.active.embed != nil && c.active.semantic != nil
}

// Timeout returns the per-request embedding budget currently in force,
// resolving an unset value the same way the embedding path does. Callers need
// it to say what a classification ran out of: "timed out" without the budget
// leaves an operator unable to tell a too-tight setting from a stalled provider.
func (c *SemanticClassifier) Timeout() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.config == nil || c.config.Semantic == nil || c.config.Semantic.Timeout <= 0 {
		return configstore.DefaultComplexitySemanticTimeout
	}
	return c.config.Semantic.Timeout
}

// IsConfigured reports whether semantic classification is enabled in the
// current complexity configuration, independently from warmup readiness.
func (c *SemanticClassifier) IsConfigured() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.config != nil && c.config.Semantic != nil
}

// SemanticInputText joins the most recent messageHistoryCount user turns into
// the single text that gets embedded, oldest first so the latest message reads
// last. Blank turns are skipped, and a request with fewer turns than requested
// contributes what it has. Only user text is included: system prompts steer
// every request in a deployment alike and would pull all of them toward the
// same exemplar.
func SemanticInputText(input ComplexityInput, messageHistoryCount int) string {
	if messageHistoryCount < 1 {
		messageHistoryCount = 1
	}
	texts := make([]string, 0, messageHistoryCount)
	if priorCount := messageHistoryCount - 1; priorCount > 0 && len(input.PriorUserTexts) > 0 {
		// Walk backwards so blank turns are skipped before the window is counted:
		// slicing first would let blanks eat into the requested history count.
		prior := make([]string, 0, priorCount)
		for i := len(input.PriorUserTexts) - 1; i >= 0 && len(prior) < priorCount; i-- {
			if strings.TrimSpace(input.PriorUserTexts[i]) != "" {
				prior = append(prior, input.PriorUserTexts[i])
			}
		}
		for i := len(prior) - 1; i >= 0; i-- {
			texts = append(texts, prior[i])
		}
	}
	if strings.TrimSpace(input.LastUserText) != "" {
		texts = append(texts, input.LastUserText)
	}
	return strings.Join(texts, "\n")
}

// Classify embeds the configured slice of the request once and returns the tier
// from the global nearest exemplar in the last completely warmed generation. A
// newer desired generation can warm or fail without disrupting this serving
// snapshot.
func (c *SemanticClassifier) Classify(ctx context.Context, input ComplexityInput) (*SemanticResult, error) {
	c.mu.Lock()
	if c.config == nil || c.config.Semantic == nil || c.active == nil || c.active.embed == nil {
		c.mu.Unlock()
		return nil, nil
	}
	semantic := cloneSemanticConfig(c.active.semantic)
	generation := c.active
	dimension := generation.dimension
	store := generation.store
	namespace := generation.namespace
	embed := generation.embed
	exemplars := generation.exemplars
	capture := c.capture
	captureStore := c.captureStoreLocked() // never the embedded store or Chromem; see captureTarget
	captureNamespace := generation.captureNamespace
	localGeneration := isLocalChromemStore(store)
	if localGeneration {
		if c.localInFlight == nil {
			c.localInFlight = make(map[*semanticGeneration]int)
		}
		c.localInFlight[generation]++
	}
	c.mu.Unlock()
	if localGeneration {
		defer c.releaseGeneration(generation)
	}

	text := SemanticInputText(input, semantic.MessageHistoryCount)
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	embedding, err := embed(ctx, semantic, text)
	if err != nil {
		return nil, fmt.Errorf("embed complexity input: %w", err)
	}
	if len(embedding) != dimension {
		return nil, fmt.Errorf("embedding dimension %d does not match the active semantic generation dimension %d", len(embedding), dimension)
	}

	// MinSimilarity is deliberately not pushed into the query. Backends that
	// filter server-side (Weaviate's certainty, Qdrant's score threshold) would
	// drop the rejected candidate instead of returning it, and its score is
	// exactly what makes a near miss diagnosable in the request log. Asking for
	// a single result means the backend does the same work either way.
	//
	// The floor passed down is 0 rather than "no floor": a nearest exemplar with
	// negative similarity points away from every tier, so it is never a
	// defensible classification, and 0 is valid on every backend (Weaviate
	// rejects a negative certainty).
	results, err := store.GetNearest(ctx, namespace, embedding,
		[]vectorstore.Query{{Field: semanticMetadataKind, Operator: vectorstore.QueryOperatorEqual, Value: semanticMetadataKindExample}},
		[]string{semanticMetadataTier}, 0, 1)
	if err != nil {
		return nil, fmt.Errorf("query complexity exemplars: %w", err)
	}
	if len(results) == 0 || results[0].Score == nil {
		return nil, nil
	}
	tier, ok := results[0].Properties[semanticMetadataTier].(string)
	if !ok || !isComplexityTier(tier) {
		return nil, fmt.Errorf("nearest complexity exemplar has invalid tier metadata")
	}
	score := *results[0].Score
	accepted := semantic.MinSimilarity <= 0 || score >= semantic.MinSimilarity
	// The embedding is this request's own allocation and is not read again
	// below, so capture takes it without a copy.
	capture.offer(ctx, captureStore, captureNamespace, dimension, embedding)
	return &SemanticResult{
		Tier:            tier,
		Score:           score,
		MinSimilarity:   semantic.MinSimilarity,
		Accepted:        accepted,
		MatchedExemplar: exemplars[results[0].ID],
	}, nil
}

// Close cancels active warmup and waits for the classifier's single worker to
// exit. It only closes the embedded store owned by this classifier.
func (c *SemanticClassifier) Close() error {
	c.mu.Lock()
	c.closed = true
	if c.warmCancel != nil {
		c.warmCancel()
	}
	// A warm parked waiting on a deletion must not hold Close open.
	c.deletionDone.Broadcast()
	ownedStore := c.ownedStore
	c.mu.Unlock()
	c.wg.Wait()
	if ownedStore == nil {
		return nil
	}
	return ownedStore.Close(context.Background(), SemanticVectorStoreNamespace)
}

// resetForCurrentConfigLocked recalculates readiness after a dependency or
// configuration change. The caller must hold c.mu.
func (c *SemanticClassifier) resetForCurrentConfigLocked() {
	// A closed classifier must stay inert: recalculating readiness here would
	// hand resolveStoreLocked the already-closed owned store.
	if c.closed {
		return
	}
	if c.warmCancel != nil {
		c.warmCancel()
		c.warmCancel = nil
	}
	c.store = nil
	if c.config == nil || c.config.Semantic == nil {
		previous := c.active
		c.active = nil
		// A disabled classifier stores nothing, so it reports no storage mode
		// rather than whichever one it last resolved.
		c.resolvedStorage = ""
		c.warnedDowngrade = false
		c.status = SemanticStatusInfo{State: SemanticStatusDisabled}
		if previous != nil {
			c.cleanupLocalGenerationLocked(previous)
		}
		return
	}

	semantic := c.config.Semantic
	c.status = SemanticStatusInfo{
		State:           SemanticStatusWarming,
		Total:           len(semanticExemplars(c.config)),
		ServingPrevious: c.active != nil,
	}
	// Governance dependencies are injected after plugin construction. Waiting
	// for the embedding adapter prevents "vector_store" mode from creating an
	// embedded store that is immediately superseded by the configured shared
	// store once that arrives.
	if c.embed == nil {
		return
	}
	store, err := c.resolveStoreLocked(semantic)
	if err != nil {
		c.status.State = SemanticStatusFailed
		c.status.FailureReason = SemanticFailureVectorStoreUnavailable
		c.status.Error = semanticWarmupFailureMessage(c.status.FailureReason)
		c.logWarmupError(err)
		return
	}
	c.store = store
}

// requestWarmupLocked starts the single serial warmup worker when the current
// config can be embedded. The caller must hold c.mu.
func (c *SemanticClassifier) requestWarmupLocked() {
	if c.closed {
		return
	}
	if c.config == nil || c.config.Semantic == nil || c.store == nil || c.embed == nil {
		return
	}
	if c.warming {
		return
	}
	c.warming = true
	c.wg.Add(1)
	go c.runWarmupWorker()
}

// runWarmupWorker serializes namespace mutation so cancelled generations cannot
// write vectors into the namespace selected by a newer configuration. Cleanup
// on revision mismatch relies on this remaining a single worker: parallel
// warmers could otherwise mistake a namespace another worker is building for
// an abandoned generation.
func (c *SemanticClassifier) runWarmupWorker() {
	defer c.wg.Done()
	for {
		c.mu.Lock()
		if c.closed || c.config == nil || c.config.Semantic == nil || c.store == nil || c.embed == nil {
			c.warming = false
			c.mu.Unlock()
			return
		}
		revision := c.revision
		config := cloneAnalyzerConfig(c.config)
		store := c.store
		embed := c.embed
		embedBatch := c.embedBatch
		coordinator := warmCoordinatorForStore(c.coordinator, store)
		dimensions := c.dimensions
		claimer := c.claimer
		warmCtx, cancel := context.WithCancel(c.ctx)
		c.warmCancel = cancel
		c.status = SemanticStatusInfo{
			State:           SemanticStatusWarming,
			Total:           len(semanticExemplars(config)),
			ServingPrevious: c.active != nil,
		}
		c.mu.Unlock()

		loaded, namespace, dimension, err := coordinatedWarmSemanticExemplars(warmCtx, coordinator, dimensions, claimer, store, config, embed, embedBatch, c.embeddingCache)
		cancel()

		c.mu.Lock()
		if c.revision != revision {
			c.cleanupLocalNamespaceLocked(store, namespace)
			c.mu.Unlock()
			if claimer != nil && namespace != "" {
				claimer.ReleaseGeneration(namespace)
			}
			continue
		}
		c.warmCancel = nil
		c.warming = false
		continueWarming := false
		if err != nil {
			failureReason := semanticWarmupFailureReason(err)
			c.status = SemanticStatusInfo{
				State:           SemanticStatusFailed,
				Loaded:          loaded,
				Total:           len(semanticExemplars(config)),
				ServingPrevious: c.active != nil,
				FailureReason:   failureReason,
				Error:           semanticWarmupFailureMessage(failureReason),
			}
			c.logWarmupError(err)
			c.cleanupLocalNamespaceLocked(store, namespace)
		} else if c.deleting[namespace] > 0 {
			// A delete reached the store while this warm was running. Activating
			// now would serve records that are being erased, so wait for the
			// delete to finish and warm again. Waiting rather than retrying
			// straight away matters: an immediate retry would rebuild the
			// records the delete is still removing, and could do so repeatedly
			// for as long as the store takes to answer.
			//
			// This worker will warm again once the delete finishes, so it has to
			// keep counting as warming across the wait: c.warming was cleared
			// above on the assumption the loop was ending, and Wait releases c.mu,
			// so leaving it clear would let requestWarmupLocked start a second
			// worker alongside this one in the meantime.
			c.warming = true
			for c.deleting[namespace] > 0 && !c.closed {
				c.deletionDone.Wait()
			}
			if c.closed {
				c.warming = false
				c.mu.Unlock()
				if claimer != nil && namespace != "" {
					claimer.ReleaseGeneration(namespace)
				}
				return
			}
			continueWarming = true
		} else {
			previous := c.active
			c.active = &semanticGeneration{
				store:     store,
				namespace: namespace,
				semantic:  cloneSemanticConfig(config.Semantic),
				dimension: dimension,
				embed:     embed,
				exemplars: semanticExemplarIndex(config, dimension),

				captureNamespace: CaptureNamespace(c.captureRouterID, config.Semantic.Provider, config.Semantic.EmbeddingModel, dimension, config.Semantic.MessageHistoryCount),
			}
			c.lastCaptureNamespace = c.active.captureNamespace
			c.status = SemanticStatusInfo{State: SemanticStatusReady, Loaded: loaded, Total: len(semanticExemplars(config))}
			if previous != nil {
				c.cleanupLocalGenerationLocked(previous)
			}
		}
		c.mu.Unlock()
		// Release only after activation is visible. Until then, the target claim
		// is the peer-visible protection for this newly warmed namespace.
		if claimer != nil && namespace != "" {
			claimer.ReleaseGeneration(namespace)
		}
		if continueWarming {
			continue
		}
		return
	}
}

// warmCoordinatorForStore keeps node-local Chromem warmups independent because
// a peer's published namespace cannot be adopted from another process.
func warmCoordinatorForStore(coordinator WarmCoordinator, store vectorstore.VectorStore) WarmCoordinator {
	if isLocalChromemStore(store) {
		return nil
	}
	return coordinator
}

func semanticWarmupFailureReason(err error) SemanticFailureReason {
	var failure semanticWarmupFailure
	if errors.As(err, &failure) {
		return failure.SemanticFailureReason()
	}
	if errors.Is(err, errSemanticVectorStoreUnavailable) {
		return SemanticFailureVectorStoreUnavailable
	}
	return SemanticFailureUnknown
}

func semanticWarmupFailureMessage(reason SemanticFailureReason) string {
	switch reason {
	case SemanticFailureAuthentication:
		return "Authentication failed for the selected embedding provider. Update its API key to restart warmup."
	case SemanticFailureModelUnavailable:
		return "The selected embedding model could not be used. Choose a supported embedding model and save the configuration again."
	case SemanticFailureRateLimited:
		return "The embedding provider's rate limit prevented warmup. Wait for capacity, then save the configuration again."
	case SemanticFailureTimeout:
		return "The embedding provider did not respond during warmup. Check provider availability, then save the configuration again."
	case SemanticFailureProviderUnavailable:
		return "The embedding provider is unavailable. Updating its configuration or API key restarts warmup."
	case SemanticFailureVectorStoreUnavailable:
		return "The vector store could not prepare the classifier index. Check its connectivity and configuration, then save again."
	case SemanticFailureInvalidResponse:
		return "The selected model returned an invalid embedding response. Choose a model that supports embeddings and save again."
	default:
		return "The classifier could not prepare the reference phrases. Review the embedding provider, model, and vector store settings, then save again."
	}
}

// releaseGeneration drops the request's hold on a node-local Chromem
// generation. A retired namespace is removed as soon as its final
// classification finishes.
func (c *SemanticClassifier) releaseGeneration(generation *semanticGeneration) {
	if generation == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !isLocalChromemStore(generation.store) {
		return
	}
	if count := c.localInFlight[generation]; count > 1 {
		c.localInFlight[generation] = count - 1
		return
	}
	delete(c.localInFlight, generation)
	c.cleanupLocalGenerationLocked(generation)
}

// cleanupLocalGenerationLocked retires one serving snapshot. Tracking request
// holds by generation identity keeps two stores with the same fingerprinted
// namespace independent during a storage-mode switch.
func (c *SemanticClassifier) cleanupLocalGenerationLocked(generation *semanticGeneration) {
	if generation == nil || c.localInFlight[generation] > 0 {
		return
	}
	c.cleanupLocalNamespaceLocked(generation.store, generation.namespace)
}

// cleanupLocalNamespaceLocked removes a node-local Chromem namespace only
// when no active or in-flight generation can still query that exact store and
// namespace pair. Shared external stores are intentionally retained because
// another Bifrost replica may still serve the previous generation.
func (c *SemanticClassifier) cleanupLocalNamespaceLocked(store vectorstore.VectorStore, namespace string) {
	if namespace == "" || !isLocalChromemStore(store) {
		return
	}
	if c.active != nil && c.active.store == store && c.active.namespace == namespace {
		return
	}
	for generation, count := range c.localInFlight {
		if count > 0 && generation.store == store && generation.namespace == namespace {
			return
		}
	}
	if err := store.DeleteNamespace(context.Background(), namespace); err != nil && c.logger != nil {
		c.logger.Warn("[Governance] Failed to clean retired semantic complexity namespace %s: %v", namespace, err)
	}
}

// isLocalChromemStore follows Chromem's supported deployment contract: the
// embedded backend belongs to one Bifrost node, whether the classifier created
// it or it came from the top-level vector_store configuration. A persistent
// Chromem path must not be shared as one writable database across replicas.
func isLocalChromemStore(store vectorstore.VectorStore) bool {
	_, ok := store.(*vectorstore.ChromemStore)
	return ok
}

// logWarmupError records provider and backend details without exposing them
// through the public semantic classifier status endpoint.
func (c *SemanticClassifier) logWarmupError(err error) {
	if c.logger != nil {
		c.logger.Error("[Governance] Semantic complexity warmup failed: %v", err)
	}
}

// resolveStoreLocked selects the backing store without ever taking ownership of
// Bifrost's top-level configured store. The caller must hold c.mu.
func (c *SemanticClassifier) resolveStoreLocked(semantic *SemanticConfig) (vectorstore.VectorStore, error) {
	switch semantic.VectorStore {
	case configstore.ComplexitySemanticVectorStoreEmbedded:
		store, err := c.embeddedStoreLocked()
		if err == nil {
			c.resolvedStorage = configstore.ComplexitySemanticVectorStoreEmbedded
			c.warnedDowngrade = false
		}
		return store, err
	case configstore.ComplexitySemanticVectorStoreConfigured:
		if c.configuredStore != nil {
			c.resolvedStorage = configstore.ComplexitySemanticVectorStoreConfigured
			c.warnedDowngrade = false
			return c.configuredStore, nil
		}
		// A missing vector store degrades to the embedded store rather than
		// failing: storage choice should never be able to take semantic
		// classification offline. It must not degrade silently, though — the
		// symptoms of "shared storage I never configured" are indistinguishable
		// from working, right up until an operator wonders why each node
		// re-embeds every phrase on restart.
		store, err := c.embeddedStoreLocked()
		if err != nil {
			return store, err
		}
		c.resolvedStorage = configstore.ComplexitySemanticVectorStoreEmbedded
		if !c.warnedDowngrade && c.logger != nil {
			c.logger.Warn("[Governance] Semantic complexity routing is set to store exemplar vectors in the configured vector store, but none is configured; falling back to the embedded in-memory store. Vectors are not shared between nodes and are re-embedded on every restart. Configure a top-level vector_store, or set the analyzer's storage to \"embedded\" to make this explicit.")
			c.warnedDowngrade = true
		}
		return store, nil
	default:
		return nil, fmt.Errorf("unsupported semantic vector_store %q", semantic.VectorStore)
	}
}

// embeddedStoreLocked creates the private in-process Chromem store once. The
// caller must hold c.mu.
func (c *SemanticClassifier) embeddedStoreLocked() (vectorstore.VectorStore, error) {
	if c.ownedStore != nil {
		return c.ownedStore, nil
	}
	store, err := vectorstore.NewVectorStore(c.ctx, &vectorstore.Config{
		Enabled: true,
		Type:    vectorstore.VectorStoreTypeChromem,
		Config:  vectorstore.ChromemConfig{},
	}, c.logger)
	if err != nil {
		return nil, fmt.Errorf("create embedded semantic VectorStore: %w", err)
	}
	c.ownedStore = store
	return store, nil
}

// warmSemanticExemplars ensures one complete labelled vector generation is
// present before it writes the marker that permits a persistent store reuse.
func warmSemanticExemplars(
	ctx context.Context,
	claimer GenerationClaimer,
	store vectorstore.VectorStore,
	config *AnalyzerConfig,
	embed EmbeddingFunc,
	embedBatch BatchEmbeddingFunc,
	cache *semanticEmbeddingCache,
) (int, string, int, error) {
	if config == nil || config.Semantic == nil {
		return 0, "", 0, nil
	}
	exemplars := semanticExemplars(config)
	if len(exemplars) == 0 {
		return 0, "", 0, fmt.Errorf("semantic complexity classifier has no exemplars")
	}

	// Vectors are reused only for the same provider/model. Their common width is
	// the runtime dimension for this generation, so no operator-entered width is
	// needed in config.json or the management API.
	cache.useIdentity(semanticEmbeddingIdentity(config.Semantic))
	vectors := make([][]float32, len(exemplars))
	pending := make([]int, 0, len(exemplars))
	dimension := 0
	for index, exemplar := range exemplars {
		if vector, ok := cache.get(exemplar.Phrase); ok {
			vectors[index] = vector
			dimension = len(vector)
			continue
		}
		pending = append(pending, index)
	}
	if dimension == 0 {
		// Namespace creation needs a width. Prefer the first warmup batch so
		// providers that support batching do not pay an extra single-input call.
		if embedBatch != nil && len(pending) > 1 {
			batchEnd := min(len(pending), semanticWarmupBatchSize)
			batch := pending[:batchEnd]
			phrases := make([]string, len(batch))
			for index, exemplarIndex := range batch {
				phrases[index] = exemplars[exemplarIndex].Phrase
			}
			embeddings, err := embedBatch(ctx, config.Semantic, phrases)
			if err == nil && len(embeddings) != len(batch) {
				err = fmt.Errorf("%w: expected %d vectors, got %d", ErrBatchEmbeddingsUnsupported, len(batch), len(embeddings))
			}
			if err != nil && !errors.Is(err, ErrBatchEmbeddingsUnsupported) {
				return 0, "", 0, fmt.Errorf("detect semantic embedding dimension: %w", err)
			}
			if errors.Is(err, ErrBatchEmbeddingsUnsupported) {
				embedBatch = nil
			} else {
				dimension = len(embeddings[0])
				// A zero width would make the per-vector check below accept every
				// empty vector, and with the whole list in one batch it would also
				// leave pending empty for the scalar probe's pending[0] read.
				if dimension == 0 {
					return 0, "", 0, fmt.Errorf("detect semantic embedding dimension: %s exemplar %d returned an empty embedding", strings.ToLower(exemplars[batch[0]].Tier), batch[0]+1)
				}
				for index, exemplarIndex := range batch {
					if len(embeddings[index]) != dimension {
						return 0, "", dimension, fmt.Errorf("%s exemplar %d returned dimension %d, expected %d", strings.ToLower(exemplars[exemplarIndex].Tier), exemplarIndex+1, len(embeddings[index]), dimension)
					}
					vectors[exemplarIndex] = embeddings[index]
					cache.put(exemplars[exemplarIndex].Phrase, embeddings[index])
				}
				pending = pending[batchEnd:]
			}
		}
		if dimension == 0 {
			// The scalar result is retained as useful warmup work rather than a
			// throwaway probe request.
			first := pending[0]
			embedding, err := embed(ctx, config.Semantic, exemplars[first].Phrase)
			if err != nil {
				return 0, "", 0, fmt.Errorf("detect semantic embedding dimension: %w", err)
			}
			dimension = len(embedding)
			vectors[first] = embedding
			cache.put(exemplars[first].Phrase, embedding)
			pending = pending[1:]
		}
	}
	if dimension < 2 {
		return 0, "", dimension, fmt.Errorf("semantic embedding dimension must be at least 2, got %d", dimension)
	}

	fingerprint := semanticFingerprint(config, exemplars, dimension)
	markerID := semanticMarkerID(fingerprint)
	// adoptSemanticGeneration creates the namespace before reading it, which is
	// what makes a brand-new generation work on Qdrant and Weaviate: their reads
	// answer a missing namespace with backend-specific errors rather than an
	// empty result, and creation is idempotent on every backend.
	namespace, adopted, err := adoptSemanticGeneration(ctx, store, config, exemplars, dimension)
	if err != nil {
		return 0, namespace, dimension, err
	}
	// The namespace is known now, and everything below it is provider work that
	// can take minutes. Announce it before that starts so a peer sweeping for
	// unused generations does not collect one being built.
	if claimer != nil {
		claimer.ClaimGeneration(ctx, namespace)
	}
	if adopted {
		// This generation is already stored, so nothing below runs — but the
		// cache can still be holding another generation's phrases (reverting to
		// a previously warmed config lands here with the newer config's vectors
		// resident). Prune here too, or those entries survive until the next
		// warmup that actually embeds something.
		cache.retain(exemplars)
		return len(exemplars), namespace, dimension, nil
	}

	for batchStart := 0; batchStart < len(pending); batchStart += semanticWarmupBatchSize {
		batchEnd := batchStart + semanticWarmupBatchSize
		if batchEnd > len(pending) {
			batchEnd = len(pending)
		}
		if err := ctx.Err(); err != nil {
			return 0, namespace, dimension, err
		}

		batch := pending[batchStart:batchEnd]
		var embeddings [][]float32
		if embedBatch != nil && len(batch) > 1 {
			phrases := make([]string, len(batch))
			for index, exemplarIndex := range batch {
				phrases[index] = exemplars[exemplarIndex].Phrase
			}
			var err error
			embeddings, err = embedBatch(ctx, config.Semantic, phrases)
			if err == nil && len(embeddings) != len(batch) {
				err = fmt.Errorf("%w: expected %d vectors, got %d", ErrBatchEmbeddingsUnsupported, len(batch), len(embeddings))
			}
			if err != nil && !errors.Is(err, ErrBatchEmbeddingsUnsupported) {
				return 0, namespace, dimension, fmt.Errorf("embed exemplar batch %d-%d: %w", batchStart+1, batchEnd, err)
			}
			if errors.Is(err, ErrBatchEmbeddingsUnsupported) {
				// Do not retry later batches through a provider/model that has
				// already demonstrated single-input-only behavior.
				embedBatch = nil
				embeddings = nil
			}
		}

		if embedBatch == nil || len(batch) == 1 {
			embeddings = make([][]float32, len(batch))
			for index, exemplarIndex := range batch {
				exemplar := exemplars[exemplarIndex]
				embedding, err := embed(ctx, config.Semantic, exemplar.Phrase)
				if err != nil {
					return 0, namespace, dimension, fmt.Errorf("embed %s exemplar %d: %w", strings.ToLower(exemplar.Tier), exemplarIndex+1, err)
				}
				embeddings[index] = embedding
			}
		}

		for index, exemplarIndex := range batch {
			exemplar := exemplars[exemplarIndex]
			embedding := embeddings[index]
			if len(embedding) != dimension {
				return 0, namespace, dimension, fmt.Errorf("%s exemplar %d returned dimension %d, expected %d", strings.ToLower(exemplar.Tier), exemplarIndex+1, len(embedding), dimension)
			}
			vectors[exemplarIndex] = embedding
			// Cached only after the width check, so a provider that answered for
			// the wrong model cannot poison later warmups.
			cache.put(exemplar.Phrase, embedding)
		}
	}

	var markerEmbedding []float32
	for index, exemplar := range exemplars {
		if err := ctx.Err(); err != nil {
			return index, namespace, dimension, err
		}
		embedding := vectors[index]
		if len(embedding) != dimension {
			return index, namespace, dimension, fmt.Errorf("%s exemplar %d returned dimension %d, expected %d", strings.ToLower(exemplar.Tier), index+1, len(embedding), dimension)
		}
		if err := store.Add(ctx, namespace, semanticExemplarID(fingerprint, exemplar), embedding, map[string]interface{}{
			semanticMetadataTier:        exemplar.Tier,
			semanticMetadataKind:        semanticMetadataKindExample,
			semanticMetadataFingerprint: fingerprint,
		}); err != nil {
			return index, namespace, dimension, fmt.Errorf("%w: store %s exemplar %d: %v", errSemanticVectorStoreUnavailable, strings.ToLower(exemplar.Tier), index+1, err)
		}
		markerEmbedding = embedding
	}
	if err := store.Add(ctx, namespace, markerID, markerEmbedding, map[string]interface{}{
		semanticMetadataKind:        semanticMetadataKindMarker,
		semanticMetadataFingerprint: fingerprint,
	}); err != nil {
		return len(exemplars), namespace, dimension, fmt.Errorf("%w: store complexity warmup marker: %v", errSemanticVectorStoreUnavailable, err)
	}
	cache.retain(exemplars)
	return len(exemplars), namespace, dimension, nil
}

// semanticEmbeddingCache remembers the vector each exemplar phrase embedded to,
// so editing the tier lists re-embeds only what actually changed.
//
// Generations stay immutable and content-addressed: adding one phrase still
// mints a new fingerprint, a new namespace, and a new record id for every
// exemplar. What changes is where those vectors come from. A stored vector
// cannot be read back — vectorstore.SearchResult carries only an id, score, and
// properties — so reuse has to be held in process.
//
// Entries are only valid for the provider and model that produced them;
// switching either invalidates all of them at once. Warmup prunes the map to
// the phrases it just embedded,
// so a long-lived process editing its tier lists repeatedly does not accumulate
// vectors for phrases nobody references any more.
type semanticEmbeddingCache struct {
	mu       sync.Mutex
	identity string
	vectors  map[string][]float32
}

func newSemanticEmbeddingCache() *semanticEmbeddingCache {
	return &semanticEmbeddingCache{vectors: map[string][]float32{}}
}

// semanticEmbeddingIdentity names everything about a config that changes what a
// phrase embeds to. Two configs sharing it can share vectors.
func semanticEmbeddingIdentity(semantic *SemanticConfig) string {
	if semantic == nil {
		return ""
	}
	return fmt.Sprintf("%s\x00%s", semantic.Provider, semantic.EmbeddingModel)
}

// useIdentity drops every cached vector when the embedding identity changes,
// because a vector from another provider or model is not merely stale but
// wrong: it would be stored as though it described this phrase under the new
// model, and nothing downstream could tell.
func (c *semanticEmbeddingCache) useIdentity(identity string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.identity != identity {
		c.identity = identity
		c.vectors = map[string][]float32{}
	}
}

// size reports how many phrase vectors are currently held, which is what a
// configuration client needs to tell a warm cache from one emptied by a restart
// or an identity change.
func (c *semanticEmbeddingCache) size() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.vectors)
}

func (c *semanticEmbeddingCache) get(phrase string) ([]float32, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	vector, ok := c.vectors[phrase]
	return vector, ok
}

func (c *semanticEmbeddingCache) put(phrase string, vector []float32) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.vectors[phrase] = vector
}

// retain prunes the cache to the phrases a completed warmup actually used.
func (c *semanticEmbeddingCache) retain(exemplars []semanticExemplar) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	keep := make(map[string][]float32, len(exemplars))
	for _, exemplar := range exemplars {
		if vector, ok := c.vectors[exemplar.Phrase]; ok {
			keep[exemplar.Phrase] = vector
		}
	}
	c.vectors = keep
}

// semanticExemplar binds one normalized shared tier phrase to its routing tier.
type semanticExemplar struct {
	Tier   string
	Phrase string
}

// semanticExemplars converts the shared tier lists into labelled semantic examples.
func semanticExemplars(config *AnalyzerConfig) []semanticExemplar {
	if config == nil {
		return nil
	}
	exemplars := make([]semanticExemplar, 0, len(config.Keywords.SimpleKeywords)+len(config.Keywords.MediumKeywords)+len(config.Keywords.ComplexKeywords))
	appendTier := func(tier string, phrases []string) {
		for _, phrase := range phrases {
			exemplars = append(exemplars, semanticExemplar{Tier: tier, Phrase: phrase})
		}
	}
	appendTier(TierSimple, config.Keywords.SimpleKeywords)
	appendTier(TierMedium, config.Keywords.MediumKeywords)
	appendTier(TierComplex, config.Keywords.ComplexKeywords)
	return exemplars
}

// semanticFingerprint identifies the embeddings implied by one configuration.
// Phrase order does not affect nearest-neighbour classification, so hash a
// sorted copy to avoid creating a new generation when an admin only reorders
// otherwise identical tier phrases.
func semanticFingerprint(config *AnalyzerConfig, exemplars []semanticExemplar, dimension int) string {
	canonical := append([]semanticExemplar(nil), exemplars...)
	sort.Slice(canonical, func(i, j int) bool {
		if canonical[i].Tier != canonical[j].Tier {
			return canonical[i].Tier < canonical[j].Tier
		}
		return canonical[i].Phrase < canonical[j].Phrase
	})

	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "semantic-router-v1\x00%s\x00%s\x00%d\x00", config.Semantic.Provider, config.Semantic.EmbeddingModel, dimension)
	for _, exemplar := range canonical {
		_, _ = fmt.Fprintf(hash, "%s\x00%s\x00", exemplar.Tier, exemplar.Phrase)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// semanticGenerationNamespace maps one embedding fingerprint to an immutable
// namespace. The underscore + hexadecimal suffix is accepted by every current
// backend, including Weaviate's class-name validation.
func semanticGenerationNamespace(fingerprint string) string {
	return SemanticVectorStoreNamespace + "_" + fingerprint
}

// semanticExemplarID deterministically identifies one labelled exemplar inside
// the fingerprinted routing namespace with a UUID accepted by every backend.
func semanticExemplarID(fingerprint string, exemplar semanticExemplar) string {
	return semanticRecordID("example", fingerprint, exemplar.Tier, exemplar.Phrase)
}

// semanticExemplarIndex maps the record IDs one configuration implies back to
// the phrases they were derived from. It repeats warmSemanticExemplars' own
// exemplar and fingerprint derivation over the same config snapshot, so the two
// agree by construction on every ID that warmup wrote.
func semanticExemplarIndex(config *AnalyzerConfig, dimension int) map[string]string {
	exemplars := semanticExemplars(config)
	if len(exemplars) == 0 {
		return nil
	}
	fingerprint := semanticFingerprint(config, exemplars, dimension)
	index := make(map[string]string, len(exemplars))
	for _, exemplar := range exemplars {
		index[semanticExemplarID(fingerprint, exemplar)] = exemplar.Phrase
	}
	return index
}

// semanticMarkerID deterministically identifies one configuration generation
// marker with a backend-compatible UUID.
func semanticMarkerID(fingerprint string) string {
	return semanticRecordID("marker", fingerprint)
}

// semanticRecordID derives a stable UUIDv5 from one namespaced routing record.
func semanticRecordID(parts ...string) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(strings.Join(parts, "\x00"))).String()
}

// isComplexityTier reports whether tier is one of the supported routing values.
func isComplexityTier(tier string) bool {
	return tier == TierSimple || tier == TierMedium || tier == TierComplex
}

// cloneAnalyzerConfig copies the mutable slices and semantic settings used by
// an asynchronous warmup so later handler writes cannot mutate its snapshot.
func cloneAnalyzerConfig(config *AnalyzerConfig) *AnalyzerConfig {
	if config == nil {
		return nil
	}
	cloned := config.Normalized()
	return &cloned
}

// cloneSemanticConfig copies the semantic settings used by one embedding call.
func cloneSemanticConfig(config *SemanticConfig) *SemanticConfig {
	if config == nil {
		return nil
	}
	cloned := *config
	return &cloned
}

// semanticVectorStoreProperties declares the minimal metadata schema needed by
// semantic routing. It intentionally excludes prompts and embedding contents.
var semanticVectorStoreProperties = map[string]vectorstore.VectorStoreProperties{
	semanticMetadataTier: {
		DataType:    vectorstore.VectorStorePropertyTypeString,
		Description: "Complexity tier represented by this exemplar",
	},
	semanticMetadataKind: {
		DataType:    vectorstore.VectorStorePropertyTypeString,
		Description: "Semantic routing record kind: example or marker",
	},
	semanticMetadataFingerprint: {
		DataType:    vectorstore.VectorStorePropertyTypeString,
		Description: "Fingerprint of the semantic routing configuration",
	},
}
