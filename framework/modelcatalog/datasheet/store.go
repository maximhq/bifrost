package datasheet

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"golang.org/x/sync/semaphore"
)

// Defaults for sync configuration and timeouts. Exposed so the composer can
// fall back to these when the framework Config leaves fields nil.
const (
	DefaultURL                    = "https://getbifrost.ai/datasheet"
	DefaultModelParametersURL     = "https://getbifrost.ai/datasheet/model-parameters"
	DefaultSyncInterval           = 24 * time.Hour
	DefaultPricingTimeout         = 60 * time.Second
	DefaultModelParametersTimeout = 45 * time.Second
)

// Config groups the values the composer hands to New / UpdateSyncConfig.
// Empty URLs use their defaults. The composer supplies DefaultSyncInterval
// for an omitted interval and zero for manual sync only.
type Config struct {
	URL                string
	ModelParametersURL string
	SyncInterval       time.Duration
	// URLPublicOnly and ModelParametersURLPublicOnly are set for a URL that was
	// saved through the API. Such a URL was accepted under the public-address
	// rule, so every sync fetches it under that rule too. False is the
	// config.json rule: private-network hosts and file:// are allowed.
	URLPublicOnly                bool
	ModelParametersURLPublicOnly bool
}

func (c Config) resolved() Config {
	if c.URL == "" {
		c.URL = DefaultURL
	}
	if c.ModelParametersURL == "" {
		c.ModelParametersURL = DefaultModelParametersURL
	}
	if c.SyncInterval < 0 {
		c.SyncInterval = DefaultSyncInterval
	}
	return c
}

// Store owns the pricing catalog (canonical rows, base-model index, derived
// datasheet view, supported request types/parameters) and pricing overrides.
//
// All I/O is driven by the composer — Store does not own a ticker or the
// distributed lock; it exposes SyncFromURL / LoadFromDB / UpdateSyncConfig as
// the surface the composer calls.
type Store struct {
	configStore configstore.ConfigStore
	logger      schemas.Logger

	// Canonical pricing state, protected by mu. Read paths take RLock and
	// return defensive copies of any slice/map they expose.
	mu                     sync.RWMutex
	pricingData            *livestore.Table[string, configstoreTables.TableModelPricing] // model|provider|mode → row
	baseModelIndex         *livestore.Table[string, string]                              // model → canonical base name
	modelKeys              *livestore.Table[string, []string]                            // model|provider| → its pricing keys, sorted
	familyKeys             *livestore.Table[string, string]                              // EncodeKey(base model, provider) → key a family lookup picks
	supportedResponseTypes *livestore.Table[string, responseTypes]                       // model → declared types and optional completion pricing key
	supportedParams        *livestore.Table[string, []string]                            // model → [temperature, top_p, …]
	parameterRows          slot[map[string]parameterRow]                                 // usable rows, including empty allowlists
	qualifiedParameterKeys slot[map[string][]string]                                     // final path component → sorted qualified keys
	modelParamsSyncMu      sync.Mutex                                                    // serialize DB snapshot, write, and publication
	pricingLoad            *semaphore.Weighted                                           // one pricing snapshot through publication

	// onModelParametersApplied fires after a model-parameters reload lands, so
	// caches built from the previous sheet can be dropped.
	onModelParametersApplied func()
	datasheetByProvider      *livestore.Table[schemas.ModelProvider, []string] // rebuilt every reload
	deprecatedByProvider     *livestore.Table[schemas.ModelProvider, []string] // rebuilt every reload

	// writeGen counts membership rebuilds; the composer's model→provider memo
	// stamps it to detect staleness. Atomic so readers skip mu.
	writeGen atomic.Uint64

	// Overrides under their own mutex: writes here don't block pricing reads
	// (the hot CalculateCost path takes mu.RLock and overridesMu.RLock
	// independently and the orderings never invert).
	overridesMu   sync.RWMutex
	rawOverrides  slot[[]Override]
	customPricing slot[*customPricingData]

	// Datasheet entry overrides (entryoverrides.go): user edits merged over
	// pricingData and the model-parameters rows on every load. Lock order is
	// mu → entryOverridesMu.
	entryOverridesMu      sync.RWMutex
	entryOverridesWriteMu sync.Mutex // serializes read-modify-install of the set; taken before mu
	entryOverrides        slot[[]EntryOverride]
	paramsPatches         slot[map[string]paramsPatch]     // provider|model → params patches in apply order
	paramsUpstream        slot[map[string]json.RawMessage] // provider|model → upstream blob a patch replaced

	// Undo log for entry overrides, under mu.
	pricingUpstream    *livestore.Table[string, configstoreTables.TableModelPricing] // upstream rows an override replaced
	customPricingKeys  *livestore.Table[string, struct{}]                            // rows synthesized for custom entries
	pricingRows        slot[[]configstoreTables.TableModelPricing]                   // upstream rows of the last load, every spelling
	paramsSheet        slot[map[string]json.RawMessage]                              // upstream params sheet, kept only without a config store
	paramsOverrideOnly *livestore.Table[string, struct{}]                            // models in the params indexes only because a params override adds them

	// Providers whose self-reported usage.cost is ignored in favour of catalog pricing.
	ignoreProviderCostMu sync.RWMutex
	ignoreProviderCost   *livestore.Table[schemas.ModelProvider, struct{}]

	// Sync configuration owned here so UpdateSyncConfig is atomic w.r.t. the
	// URL accessors in sync.go and the composer's scheduling check.
	syncCfgMu          sync.RWMutex
	url                string
	modelParametersURL string
	syncInterval       time.Duration
	syncGeneration     uint64
	lastPricingAttempt time.Time
	lastParamsAttempt  time.Time
	lastSyncedAt       time.Time
	// Whether url / modelParametersURL was saved through the API (see Config).
	urlPublicOnly       bool
	paramsURLPublicOnly bool

	// ownedStore is the live store a test store made for itself; Close closes it.
	ownedStore *livestore.Store
}

// New constructs a Store with the given config, keeping its pricing state in live, which is
// required. The store is empty; callers (composer) drive bootstrap via LoadFromDB or
// LoadFromURLIntoMemory.
func New(configStore configstore.ConfigStore, live *livestore.Store, logger schemas.Logger, cfg Config) (*Store, error) {
	if live == nil {
		return nil, fmt.Errorf("datasheet: %w", livestore.ErrNoLiveStore)
	}
	cfg = cfg.resolved()
	s := &Store{
		configStore:         configStore,
		logger:              logger,
		pricingLoad:         semaphore.NewWeighted(1),
		url:                 cfg.URL,
		modelParametersURL:  cfg.ModelParametersURL,
		syncInterval:        cfg.SyncInterval,
		urlPublicOnly:       cfg.URLPublicOnly,
		paramsURLPublicOnly: cfg.ModelParametersURLPublicOnly,
	}
	if err := s.createTables(live); err != nil {
		return nil, err
	}
	return s, nil
}

// UpdateSyncConfig replaces URL / params URL / interval atomically. The
// composer is responsible for triggering a fresh sync after this returns.
func (s *Store) UpdateSyncConfig(cfg Config) {
	cfg = cfg.resolved()
	s.syncCfgMu.Lock()
	s.url = cfg.URL
	s.modelParametersURL = cfg.ModelParametersURL
	s.syncInterval = cfg.SyncInterval
	s.syncGeneration++
	// Each source must complete an attempt under the new settings before
	// its interval can delay the next scheduled fetch.
	s.lastPricingAttempt = time.Time{}
	s.lastParamsAttempt = time.Time{}
	s.urlPublicOnly = cfg.URLPublicOnly
	s.paramsURLPublicOnly = cfg.ModelParametersURLPublicOnly
	s.syncCfgMu.Unlock()
}

// URL returns a snapshot of the pricing URL.
func (s *Store) URL() string {
	s.syncCfgMu.RLock()
	defer s.syncCfgMu.RUnlock()
	return s.url
}

// ModelParametersURL returns a snapshot of the model-parameters URL.
func (s *Store) ModelParametersURL() string {
	s.syncCfgMu.RLock()
	defer s.syncCfgMu.RUnlock()
	return s.modelParametersURL
}

// URLPublicOnly reports whether the pricing URL was saved through the API and
// is therefore fetched under the public-address rule.
func (s *Store) URLPublicOnly() bool {
	s.syncCfgMu.RLock()
	defer s.syncCfgMu.RUnlock()
	return s.urlPublicOnly
}

// ModelParametersURLPublicOnly is URLPublicOnly for the model-parameters URL.
func (s *Store) ModelParametersURLPublicOnly() bool {
	s.syncCfgMu.RLock()
	defer s.syncCfgMu.RUnlock()
	return s.paramsURLPublicOnly
}

// SyncInterval returns the minimum elapsed time between background syncs, or zero when disabled.
func (s *Store) SyncInterval() time.Duration {
	s.syncCfgMu.RLock()
	defer s.syncCfgMu.RUnlock()
	return s.syncInterval
}

// SyncDue reports whether either feed needs an automatic refresh.
func (s *Store) SyncDue(now time.Time) bool {
	pricing, params := s.DueFeeds(now)
	return pricing || params
}

// DueFeeds returns the feeds eligible for the next automatic refresh.
func (s *Store) DueFeeds(now time.Time) (pricing, params bool) {
	s.syncCfgMu.RLock()
	defer s.syncCfgMu.RUnlock()
	if s.syncInterval <= 0 {
		return false, false
	}
	return now.Sub(s.lastPricingAttempt) >= s.syncInterval, now.Sub(s.lastParamsAttempt) >= s.syncInterval
}

// SyncAttempt ties writes and scheduling to the settings a sync started with.
// A late result can still notify peers about committed rows, but it cannot
// postpone a retry under replacement settings.
type SyncAttempt struct {
	store      *Store
	generation uint64
}

// BeginSync captures the current settings before either feed starts.
func (s *Store) BeginSync() SyncAttempt {
	s.syncCfgMu.RLock()
	defer s.syncCfgMu.RUnlock()
	return SyncAttempt{store: s, generation: s.syncGeneration}
}

// commit excludes settings changes from the generation check through the
// batch write or in-memory publication. Fetches and callbacks run outside it.
func (a SyncAttempt) commit(write func() error) error {
	s := a.store
	s.syncCfgMu.RLock()
	defer s.syncCfgMu.RUnlock()
	if s.syncGeneration != a.generation {
		return fmt.Errorf("datasheet sync settings changed during download")
	}
	return write()
}

// MarkAttempted starts an interval for each feed that wrote or kept its
// stored rows. A feed that failed before its write remains due.
func (a SyncAttempt) MarkAttempted(t time.Time, pricing, params bool) {
	s := a.store
	s.syncCfgMu.Lock()
	defer s.syncCfgMu.Unlock()
	if s.syncGeneration != a.generation {
		return
	}
	if pricing {
		s.lastPricingAttempt = t
	}
	if params {
		s.lastParamsAttempt = t
	}
}

// LastSyncedAt returns the last time both feeds synced successfully.
func (s *Store) LastSyncedAt() time.Time {
	s.syncCfgMu.RLock()
	defer s.syncCfgMu.RUnlock()
	return s.lastSyncedAt
}

// MarkSynced records a successful sync for the current settings.
func (s *Store) MarkSynced(t time.Time) {
	s.BeginSync().MarkSynced(t)
}

// MarkSynced starts a new interval after a full automatic or manual sync.
func (a SyncAttempt) MarkSynced(t time.Time) {
	s := a.store
	s.syncCfgMu.Lock()
	defer s.syncCfgMu.Unlock()
	if s.syncGeneration != a.generation {
		return
	}
	s.lastPricingAttempt = t
	s.lastParamsAttempt = t
	s.lastSyncedAt = t
}

// --- Reads ---

// Get returns the raw pricing row for (model, provider, requestType) or nil.
// Useful for callers that need exact pricing without override resolution.
func (s *Store) Get(model string, provider schemas.ModelProvider, requestType schemas.RequestType) *configstoreTables.TableModelPricing {
	key := makeKeyNormalized(model, normalizeProvider(string(provider)), normalizeRequestType(requestType))
	s.mu.RLock()
	defer s.mu.RUnlock()
	row, ok := s.pricingData.Get(key)
	if !ok {
		return nil
	}
	return &row
}

// GetPricingEntryForModel returns the first pricing entry found across known
// modes. Preserved for callers (inference handler) that want any pricing row
// for the model without specifying a request type.
func (s *Store) GetPricingEntryForModel(model string, provider schemas.ModelProvider) *Entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	catalogProvider := normalizeProvider(string(provider))
	for _, mode := range []schemas.RequestType{
		schemas.TextCompletionRequest,
		schemas.ChatCompletionRequest,
		schemas.ResponsesRequest,
		schemas.EmbeddingRequest,
		schemas.RerankRequest,
		schemas.DecisionRequest,
		schemas.SpeechRequest,
		schemas.TranscriptionRequest,
		schemas.ImageGenerationRequest,
		schemas.ImageEditRequest,
		schemas.ImageVariationRequest,
		schemas.VideoGenerationRequest,
		schemas.OCRRequest,
	} {
		key := makeKeyNormalized(model, catalogProvider, normalizeRequestType(mode))
		if pricing, ok := s.pricingData.Get(key); ok {
			return convertTablePricingToEntry(&pricing)
		}
	}
	return nil
}

// GetCapabilityEntry returns capability metadata (context length, supported
// modes, etc.) for a (model, provider) pair. Prefers chat → responses →
// text-completion entries; falls back to the lexicographically first mode if
// none of the preferred modes match. Tries the exact model first, then the
// canonical base model.
func (s *Store) GetCapabilityEntry(model string, provider schemas.ModelProvider) *Entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	provider = schemas.ModelProvider(normalizeProvider(string(provider)))

	if entry := s.capabilityEntryForExactUnsafe(model, provider); entry != nil {
		return entry
	}

	baseModel := s.baseModelNameUnsafe(model)
	if baseModel != model {
		if entry := s.capabilityEntryForExactUnsafe(baseModel, provider); entry != nil {
			return entry
		}
	}

	if entry := s.capabilityEntryForFamilyUnsafe(baseModel, provider); entry != nil {
		return entry
	}
	return nil
}

// BaseModelName returns the canonical base model name. Uses the pre-computed
// base_model from the pricing catalog when present, falling back to
// algorithmic date/version stripping for unknown models.
//
//	"gpt-4o"               → "gpt-4o"
//	"openai/gpt-4o"        → "gpt-4o"
//	"gpt-4o-2024-08-06"    → "gpt-4o"  (algorithmic fallback)
func (s *Store) BaseModelName(model string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.baseModelNameUnsafe(model)
}

// baseModelNameUnsafe — caller MUST hold s.mu. Used by GetCapabilityEntry
// and other hot paths that already hold the lock.
func (s *Store) baseModelNameUnsafe(model string) string {
	if base, ok := s.baseModelIndex.Get(model); ok {
		return base
	}
	_, baseName := schemas.ParseModelString(model, "")
	if baseName != model {
		if base, ok := s.baseModelIndex.Get(baseName); ok {
			return base
		}
	}
	return schemas.BaseModelName(baseName)
}

// IsSameModel reports whether two model strings refer to the same underlying
// model after normalization.
func (s *Store) IsSameModel(model1, model2 string) bool {
	if model1 == model2 {
		return true
	}
	return s.BaseModelName(model1) == s.BaseModelName(model2)
}

// DistinctBaseModelNames returns every unique base name from the catalog.
// Used by governance for cross-provider model selection.
func (s *Store) DistinctBaseModelNames() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	seen := make(map[string]struct{})
	for _, baseName := range tableEntries(s.baseModelIndex) {
		seen[baseName] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	return out
}

// DatasheetModelsForProvider returns the per-provider model slice derived
// from pricing data on the last load/sync. Composer unions this with
// live.ModelsForProvider on read.
func (s *Store) DatasheetModelsForProvider(provider schemas.ModelProvider) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	models, ok := s.datasheetByProvider.Get(provider)
	if !ok {
		return nil
	}
	out := make([]string, len(models))
	copy(out, models)
	return out
}

// DeprecatedDatasheetModelsForProvider returns deprecated models from the
// datasheet view for provider. Deprecated models may disappear from provider
// list-models APIs but must remain visible in Bifrost catalog listings.
func (s *Store) DeprecatedDatasheetModelsForProvider(provider schemas.ModelProvider) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	models, ok := s.deprecatedByProvider.Get(provider)
	if !ok {
		return nil
	}
	out := make([]string, len(models))
	copy(out, models)
	return out
}

// DatasheetProviders returns every provider that has at least one pricing
// row in the datasheet view. Composer unions this with live + keyconfig to
// enumerate "all known providers" for GetProvidersForModel.
func (s *Store) DatasheetProviders() []schemas.ModelProvider {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]schemas.ModelProvider, 0, s.datasheetByProvider.Len())
	for p := range tableEntries(s.datasheetByProvider) {
		out = append(out, p)
	}
	return out
}

// IsRequestTypeSupported checks declared endpoints and modes. A matching
// pricing row also establishes text completion support for the model.
func (s *Store) IsRequestTypeSupported(model string, requestType schemas.RequestType) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	outputs, ok := s.supportedResponseTypes.Get(model)
	if !ok {
		return false
	}
	if requestType == schemas.TextCompletionRequest && outputs.completionPricingKey != "" {
		return has(s.pricingData, outputs.completionPricingKey)
	}
	return slices.Contains(outputs.declared, string(requestType))
}

// GetSupportedParameters returns the list of OpenAI-compatible parameter
// names a model accepts (e.g. temperature, top_p, tools). nil for unknown.
func (s *Store) GetSupportedParameters(model string) []string {
	s.mu.RLock()
	params, ok := s.supportedParams.Get(model)
	s.mu.RUnlock()
	if !ok {
		return nil
	}
	out := make([]string, len(params))
	copy(out, params)
	return out
}

// IsTextCompletionSupported checks whether a model has a text_completion
// pricing entry — used by litellmcompat to decide whether to convert text
// completion requests into chat completion requests.
func (s *Store) IsTextCompletionSupported(model string, provider schemas.ModelProvider) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	key := makeKeyNormalized(model, normalizeProvider(string(provider)), normalizeRequestType(schemas.TextCompletionRequest))
	_, ok := s.pricingData.Get(key)
	return ok
}

// --- Private capability helpers (caller holds mu) ---

// capabilityModes are the modes a capability lookup prefers, in order. Every other mode ranks
// after them.
var capabilityModes = [...]string{
	normalizeRequestType(schemas.ChatCompletionRequest),
	normalizeRequestType(schemas.ResponsesRequest),
	normalizeRequestType(schemas.TextCompletionRequest),
}

func (s *Store) capabilityEntryForExactUnsafe(model string, provider schemas.ModelProvider) *Entry {
	for _, mode := range capabilityModes {
		if pricing, ok := s.pricingData.Get(makeKeyNormalized(model, string(provider), mode)); ok {
			return convertTablePricingToEntry(&pricing)
		}
	}
	keys, _ := s.modelKeys.Get(makeKeyNormalized(model, string(provider), ""))
	var key string
	for _, candidate := range keys {
		if key == "" || capabilityKeyBefore(candidate, key) {
			key = candidate
		}
	}
	if key == "" {
		return nil
	}
	return s.capabilityEntryForKeyUnsafe(key)
}

func (s *Store) capabilityEntryForFamilyUnsafe(baseModel string, provider schemas.ModelProvider) *Entry {
	if baseModel == "" {
		return nil
	}
	key, ok := s.familyKeys.Get(livestore.EncodeKey(baseModel, string(provider)))
	if !ok {
		return nil
	}
	return s.capabilityEntryForKeyUnsafe(key)
}

// capabilityEntryForKeyUnsafe returns the entry of the pricing row under key, nil when there is
// none.
func (s *Store) capabilityEntryForKeyUnsafe(key string) *Entry {
	pricing, ok := s.pricingData.Get(key)
	if !ok {
		return nil
	}
	return convertTablePricingToEntry(&pricing)
}

// capabilityKeyRank ranks a pricing key by its mode: the mode's index in capabilityModes, or
// len(capabilityModes) for any other mode.
func capabilityKeyRank(key string) int {
	_, rest, _ := strings.Cut(key, "|")
	_, mode, ok := strings.Cut(rest, "|")
	if !ok {
		return len(capabilityModes)
	}
	if i := slices.Index(capabilityModes[:], mode); i >= 0 {
		return i
	}
	return len(capabilityModes)
}

// capabilityKeyBefore reports whether a capability lookup picks key over current: the key whose
// mode ranks first, then the alphabetically first key.
func capabilityKeyBefore(key, current string) bool {
	rankKey, rankCurrent := capabilityKeyRank(key), capabilityKeyRank(current)
	return rankKey < rankCurrent || (rankKey == rankCurrent && key < current)
}

// rebuildKeyIndexesUnsafe refills modelKeys and familyKeys from pricingData, so a lookup by model
// and provider, or by base model and provider, reads one entry instead of walking every row.
// modelKeys holds, for each model and provider, its pricing keys in sort order; familyKeys holds, for
// each base model and provider, the key of the family's rows that capabilityKeyBefore puts first.
// baseModelIndex must already hold this rebuild's base models. Caller MUST hold s.mu write-lock.
func (s *Store) rebuildKeyIndexesUnsafe() {
	byModel := make(map[string][]string)
	byFamily := make(map[string]string)
	for key, pricing := range tableEntries(s.pricingData) {
		if i := strings.LastIndexByte(key, '|'); i >= 0 {
			byModel[key[:i+1]] = append(byModel[key[:i+1]], key)
		}
		family := livestore.EncodeKey(s.baseModelNameUnsafe(pricing.Model), normalizeProvider(pricing.Provider))
		if current, ok := byFamily[family]; !ok || capabilityKeyBefore(key, current) {
			byFamily[family] = key
		}
	}
	for _, keys := range byModel {
		slices.Sort(keys)
	}
	fillTable(s.modelKeys, byModel)
	fillTable(s.familyKeys, byFamily)
}

// NewTestStore constructs a minimal Store for unit tests without I/O, over a live store of its
// own. Optionally seed baseModelIndex so BaseModelName lookups resolve. A no-op logger is wired so
// cost / pricing paths (which assume Store.logger is non-nil) don't panic from external test code.
func NewTestStore(baseModelIndex map[string]string) (*Store, error) {
	live, err := livestore.New()
	if err != nil {
		return nil, err
	}
	s, err := New(nil, live, bifrost.NewNoOpLogger(), Config{})
	if err != nil {
		live.Close()
		return nil, err
	}
	s.ownedStore = live
	for model, base := range baseModelIndex {
		s.baseModelIndex.Put(model, base)
	}
	return s, nil
}

// Close releases a test store's own live store. A store from New uses the caller's live store and
// owns nothing to close.
func (s *Store) Close() {
	if s.ownedStore != nil {
		s.ownedStore.Close()
	}
}

// SetSupportedParamsForTest replaces the supported-parameter index. Test-only
// seam for packages outside datasheet (e.g. the compat plugin) that need a
// catalog answering GetSupportedParameters without running a sync.
func (s *Store) SetSupportedParamsForTest(params map[string][]string) {
	if params == nil {
		params = make(map[string][]string)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fillTable(s.supportedParams, params)
}

// SetPricingRowsForTest replaces pricingData with rows and rebuilds the derived
// indexes. Test-only seam for packages outside datasheet (e.g. the compat
// plugin) that need capability lookups such as max_output_tokens without
// running a sync.
func (s *Store) SetPricingRowsForTest(rows []configstoreTables.TableModelPricing) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setPricingRowsUnsafe(rows)
}

// setPricingRowsUnsafe replaces pricingData with rows and rebuilds the derived
// view. Rows that differ only by casing share a key, so one survives: the one
// already spelled in lowercase, then the byte-wise smallest, which keeps every
// reload on the same row whatever order rows arrive in. The view is
// built from all rows, so listings and base-model lookups still see every
// spelling. Entry overrides are merged in before the view is built, and rows
// is kept so an override change can rebuild the view without a reload.
// Caller MUST hold s.mu write-lock.
func (s *Store) setPricingRowsUnsafe(rows []configstoreTables.TableModelPricing) {
	s.pricingData.Flush()
	for _, row := range rows {
		key := makeKeyNormalized(row.Model, row.Provider, row.Mode)
		if cur, taken := s.pricingData.Get(key); taken && !pricingRowBeats(row, cur) {
			continue
		}
		s.pricingData.Put(key, row)
	}
	s.pricingRows.store(rows)
	s.applyPricingEntryOverridesUnsafe()
	s.rebuildDatasheetViewUnsafe(s.datasheetViewRowsUnsafe())
}

// pricingRowBeats reports whether row should replace current as the row for
// their shared lowercase key. It compares the full spelling, since the database
// can hold rows that differ only by provider or mode casing.
func pricingRowBeats(row, current configstoreTables.TableModelPricing) bool {
	spelling := makeKey(row.Model, row.Provider, row.Mode)
	currentSpelling := makeKey(current.Model, current.Provider, current.Mode)
	rowIsLower, currentIsLower := spelling == strings.ToLower(spelling), currentSpelling == strings.ToLower(currentSpelling)
	if rowIsLower != currentIsLower {
		return rowIsLower
	}
	return spelling < currentSpelling
}

// --- Internal: rebuild the datasheet view from current pricingData ---

// rebuildDatasheetViewUnsafe regenerates baseModelIndex, datasheetByProvider,
// and deprecatedByProvider from rows, then the key indexes from pricingData.
// Every write to pricingData ends here, so the indexes never lag it. Caller
// MUST hold s.mu write-lock.
func (s *Store) rebuildDatasheetViewUnsafe(rows []configstoreTables.TableModelPricing) {
	s.baseModelIndex.Flush()
	providerModels := make(map[schemas.ModelProvider]map[string]struct{})
	deprecatedModels := make(map[schemas.ModelProvider]map[string]struct{})

	for _, pricing := range rows {
		normalized := schemas.ModelProvider(normalizeProvider(pricing.Provider))
		if normalized == "together_ai" {
			normalized = "together"
		}
		if providerModels[normalized] == nil {
			providerModels[normalized] = make(map[string]struct{})
		}
		providerModels[normalized][pricing.Model] = struct{}{}
		if pricing.IsDeprecated {
			if deprecatedModels[normalized] == nil {
				deprecatedModels[normalized] = make(map[string]struct{})
			}
			deprecatedModels[normalized][pricing.Model] = struct{}{}
		}

		if pricing.BaseModel != "" {
			s.baseModelIndex.Put(pricing.Model, pricing.BaseModel)
		}
	}

	s.datasheetByProvider.Flush()
	for provider, modelSet := range providerModels {
		models := make([]string, 0, len(modelSet))
		for m := range modelSet {
			models = append(models, m)
		}
		slices.Sort(models)
		s.datasheetByProvider.Put(provider, models)
	}

	s.deprecatedByProvider.Flush()
	for provider, modelSet := range deprecatedModels {
		models := make([]string, 0, len(modelSet))
		for m := range modelSet {
			models = append(models, m)
		}
		slices.Sort(models)
		s.deprecatedByProvider.Put(provider, models)
	}

	s.rebuildKeyIndexesUnsafe()
	s.writeGen.Add(1)
}

// WriteGen returns the monotonic count of membership rebuilds.
func (s *Store) WriteGen() uint64 {
	return s.writeGen.Load()
}
