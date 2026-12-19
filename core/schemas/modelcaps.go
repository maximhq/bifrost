package schemas

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// capabilityResolver answers capability lookups. The catalog that owns the
// datasheet lives above core and installs it at startup, so core holds a
// function pointer rather than a cache: everything about how records are keyed,
// loaded, cached and invalidated belongs next to the data.
var capabilityResolver atomic.Pointer[func(ModelProvider, string) *ModelCapabilities]

// capabilityResolverGen counts resolver installs: a resolution started before a
// swap is not stored, and the swap drops the resolution memo.
var capabilityResolverGen atomic.Uint64

// capabilityRowsResolver reports whether a provider can hold a capability row of
// its own, which a custom provider with none uses to skip its own lookup. It is
// installed by the same catalog as capabilityResolver and is always cleared with
// it: a presence hook left behind by a discarded catalog would outlive the rows
// it describes.
var capabilityRowsResolver atomic.Pointer[func(ModelProvider) bool]

// SetCapabilityResolver installs the lookup backing CapabilitiesFor. Passing nil
// clears it, after which every capability check falls back to the hardcoded
// per-provider helpers. A new resolver invalidates the resolution memo, and a
// resolution started before the swap is not stored.
//
// The rows hook is cleared with this one, in both directions, since both describe
// the same catalog: a presence hook left behind would let core skip a lookup the
// new resolver does answer.
func SetCapabilityResolver(fn func(provider ModelProvider, model string) *ModelCapabilities) {
	if fn == nil {
		capabilityResolver.Store(nil)
	} else {
		capabilityResolver.Store(&fn)
	}
	capabilityRowsResolver.Store(nil)
	capabilityResolverGen.Add(1)
	layeredRequestMu.Lock()
	clear(layeredRequestMemos)
	layeredRequestMu.Unlock()
}

// SetCapabilityRowsResolver installs the presence hook that lets a custom provider
// skip its own capability lookup when the catalog holds no row it could answer
// from. Both capability hooks come from the same catalog, so this one is installed
// right after SetCapabilityResolver, and SetCapabilityResolver clears it again.
func SetCapabilityRowsResolver(fn func(provider ModelProvider) bool) {
	if fn == nil {
		capabilityRowsResolver.Store(nil)
	} else {
		capabilityRowsResolver.Store(&fn)
	}
}

// CapabilityRowsResolverInstalled reports whether a presence hook is installed. It
// exists so a test can see that a teardown dropped the hook; both setters above
// clear it as a side effect, so asking through them cannot tell a cleared hook from
// a retained one. Production code never needs it.
func CapabilityRowsResolverInstalled() bool {
	return capabilityRowsResolver.Load() != nil
}

// CapabilitiesFor returns the capability record for a (provider, model) pair, or
// nil when no resolver is installed or the catalog has no record. Callers treat
// nil — and any nil field on a record — as "not specified" and fall back to
// their own detection, so a catalog-less deployment keeps working.
func CapabilitiesFor(provider ModelProvider, model string) *ModelCapabilities {
	if model == "" || capabilityResolver.Load() == nil {
		return nil
	}
	return capabilitiesForRaw(provider, normalizeCapabilityModel(provider, model))
}

// capabilitiesForRaw consults the resolver without stripping a provider prefix:
// ResolveModelCapsForRequest looks up the name as sent so a custom provider
// named like a model namespace keeps its namespaced own row reachable.
func capabilitiesForRaw(provider ModelProvider, model string) *ModelCapabilities {
	if model == "" {
		return nil
	}
	resolve := capabilityResolver.Load()
	if resolve == nil {
		return nil
	}
	return (*resolve)(provider, model)
}

// normalizeCapabilityModel drops a provider prefix that just repeats the
// provider being resolved for — callers reach here with the wire model, which
// may still carry it ("xai/grok-4-0709" on provider "xai"). Left in, the pair
// keys a second cache entry for the same model and hands the name-based
// fallbacks a string they cannot match on.
//
// Only a prefix equal to this provider is stripped, so model namespaces like
// "meta-llama/Llama-3.1-8B" and cross-provider forms like "openai/gpt-5.1" on
// provider "openrouter" survive untouched.
func normalizeCapabilityModel(provider ModelProvider, model string) string {
	if p, bare := ParseModelString(model, ""); p == provider && bare != "" {
		return bare
	}
	return model
}

// ModelCaps answers capability questions for one (provider, model) pair,
// resolving the datasheet record once instead of once per question. Callers
// that would otherwise pass (provider, model) into several helpers should
// resolve this beside their canonical model and call methods on it.
//
// Cheap to construct, so a caller gating on a model other than the request's
// (a server-side fallback entry, say) resolves its own rather than reusing one.
// The zero value is valid: no record, empty name, every capability false.
type ModelCaps struct {
	provider ModelProvider
	model    string
	record   *ModelCapabilities
}

// ResolveModelCaps looks up the capability record for the pair. Pass the
// canonical model (post-ResolveCanonicalModel), since the name-based fallbacks
// match on the bare model.
func ResolveModelCaps(provider ModelProvider, model string) ModelCaps {
	model = normalizeCapabilityModel(provider, model)
	return ModelCaps{
		provider: provider,
		model:    model,
		record:   CapabilitiesFor(provider, model),
	}
}

// stripRoutingPrefix drops one leading prefix that names either the base family
// or the wire provider, the two spellings a routing prefix takes. A prefix that
// names neither is a model namespace ("meta-llama/Llama-3.1-8B") and survives.
func stripRoutingPrefix(base, wire ModelProvider, name string) string {
	if p, bare := ParseModelString(name, ""); bare != "" && (p == base || p == wire) {
		return bare
	}
	return name
}

// resolveBaseRecordAsSent reads the base family's row under the model name as the
// caller sent it, then under each spelling left by stripping one routing prefix.
// Resolving by normalizing first loses a row the base sheet keys by the fully
// prefixed name. usedFallback reports that a stripped spelling answered.
func resolveBaseRecordAsSent(base, wire ModelProvider, model string) (ModelCaps, bool) {
	if record := capabilitiesForRaw(base, model); record != nil {
		return ModelCaps{provider: base, model: normalizeCapabilityModel(base, model), record: record}, false
	}
	// The prefix named a provider rather than a model namespace, so the base row
	// is keyed by a stripped name. Repeated routing prefixes are stripped one at
	// a time, and the first spelling that answers wins.
	for name := model; ; {
		stripped := stripRoutingPrefix(base, wire, name)
		if stripped == name {
			return ModelCaps{provider: base, model: normalizeCapabilityModel(base, model)}, false
		}
		name = stripped
		if record := capabilitiesForRaw(base, name); record != nil {
			return ModelCaps{provider: base, model: normalizeCapabilityModel(base, model), record: record}, true
		}
	}
}

// ownCapabilityRecord resolves the provider's own row under the name as sent
// first, then under its provider-stripped forms. A leading prefix naming the
// base family is a routing prefix too, so the own row is reachable when the
// model carries it. It returns the name that answered and whether that name is
// the one the request carried.
func ownCapabilityRecord(provider, base ModelProvider, model string) (record *ModelCapabilities, lookup string, sent bool) {
	lookup = model
	for {
		if record := capabilitiesForRaw(provider, lookup); record != nil {
			return record, lookup, lookup == model
		}
		stripped := normalizeCapabilityModel(provider, lookup)
		if stripped == lookup {
			stripped = stripRoutingPrefix(base, provider, lookup)
		}
		if stripped == lookup {
			return nil, lookup, false
		}
		lookup = stripped
	}
}

// ResolveModelCapsForRequest resolves the capability record for a request.
// A standard provider resolves exactly as ResolveModelCaps. A custom provider
// layers the row keyed by its own name over the base provider's row: its own
// row wins on every field it sets (effort renames, levels, defaults), and every
// field it leaves out answers from the base family. Its own row is often
// sparse — a params override is built from the patch alone — so returning it
// whole would drop the base family's limits, field restrictions and support
// flags. The layered record is cached per pair of source records, so the
// per-request cost is a map read.
//
// A prefix naming the wire provider is a routing prefix for the own row, but
// the same word can be a model namespace the base family's sheet keys a row by
// ("meta-llama/Llama-3.1-8B"), so the base row is read under the name as sent
// first, then under each spelling left by stripping one routing prefix at a
// time, and the first one that answers wins.
//
// The resolution is memoized per (provider, base, model) once BOTH source rows
// resolve under the preferred spelling: a steady-state custom-provider request
// pays ONE catalog lookup to validate the memo instead of the two a cold
// resolution needs. The memo is validated against the own record, which the
// catalog replaces wholesale on every apply — a sheet sync or a datasheet
// override change — so a hit can never outlive the rows it was built from. A
// resolution that finds either row missing is not memoized and keeps both
// lookups, because a nil is ambiguous: the row may not exist, or its load may
// have failed and be retried on the next request. A row found only through a
// stripped fallback, on either side, is not memoized either: that hit may hide
// a failed load of the preferred spelling, so both lookups are kept.
//
// The returned caps carry the BASE provider identity, so provider-family gates
// (service tier) see the base family rather than the custom name.
func ResolveModelCapsForRequest(ctx *BifrostContext, provider ModelProvider, model string) ModelCaps {
	base := ResolveBaseProvider(ctx, provider)
	if base == "" || base == provider {
		return ResolveModelCaps(provider, model)
	}
	// A custom provider the catalog holds no row for has nothing to layer and
	// nothing memoized (a nil own record is never stored): answer from the base.
	rows := capabilityRowsResolver.Load()
	if rows != nil && !(*rows)(provider) {
		baseCaps, _ := resolveBaseRecordAsSent(base, provider, model)
		return baseCaps
	}
	gen := capabilityResolverGen.Load()
	// Keyed as the caller sent it: two spellings that resolve differently on
	// the base side must not share one entry.
	key := layeredRequestKey{provider: provider, base: base, model: model}
	if caps, ok := key.hit(); ok {
		return caps
	}

	// A missing hook and a provider it reports present both look up the own row.
	ownRecord, _, ownSent := ownCapabilityRecord(provider, base, model)
	caps := ModelCaps{provider: provider, model: normalizeCapabilityModel(provider, model), record: ownRecord}
	baseCaps, usedFallback := resolveBaseRecordAsSent(base, provider, model)
	// The answer always carries the base identity.
	layered := baseCaps
	switch {
	case caps.record == nil:
		layered.record = baseCaps.record
	case baseCaps.record == nil:
		layered.record = caps.record
	default:
		layered.record = layeredCapabilities(caps.record, baseCaps.record)
	}
	// A fallback-hit row on either side may hide a transient load failure of the
	// preferred spelling, so such an answer stays uncached and the next request
	// retries the preferred names.
	if !usedFallback && ownSent {
		key.store(layered, caps.record, baseCaps.record, gen)
	}
	return layered
}

// layeredRequestKey identifies one custom-provider resolution: the wire
// provider, its base family and the model as the caller sent it.
type layeredRequestKey struct {
	provider ModelProvider
	base     ModelProvider
	model    string
}

// layeredRequestEntry is one memoized resolution. The own record it was built
// from is kept as the validation pointer, so a hit can tell whether the answer
// still describes what the catalog serves. Only entries whose own row resolved
// under the name the request carried are stored, which makes the key's own model
// the validation lookup. Every apply re-mints every record, so matching the own
// pointer also proves the base record is unchanged.
type layeredRequestEntry struct {
	caps ModelCaps
	own  *ModelCapabilities
}

// maxLayeredRequestCaps bounds the resolution memo: a deployment's custom
// provider × model working set is small, and each apply mints new source
// pointers, so the map is cleared when it fills rather than growing forever.
const maxLayeredRequestCaps = 1024

var (
	layeredRequestMu    sync.RWMutex
	layeredRequestMemos = make(map[layeredRequestKey]layeredRequestEntry)
)

// hit returns the memoized resolution for the key when the catalog still serves
// the own record it was built from, paying one capability lookup instead of the
// two a cold resolution needs. Every apply re-mints every record, so a matching
// own pointer means the base record is unchanged too; a mismatch (or a removed
// row) falls through to the full path.
func (k layeredRequestKey) hit() (ModelCaps, bool) {
	layeredRequestMu.RLock()
	entry, ok := layeredRequestMemos[k]
	layeredRequestMu.RUnlock()
	if !ok {
		return ModelCaps{}, false
	}
	if capabilitiesForRaw(k.provider, k.model) == entry.own {
		return entry.caps, true
	}
	return ModelCaps{}, false
}

// store memoizes a resolution against the source rows it was built from.
func (k layeredRequestKey) store(caps ModelCaps, own, base *ModelCapabilities, gen uint64) {
	// A missing row on either side is never memoized: nil cannot be told apart
	// from a failed load, which the catalog retries on the next request, and a
	// row appearing while the other stays absent would otherwise match the memo
	// and serve an answer that predates it.
	if own == nil || base == nil {
		return
	}
	layeredRequestMu.Lock()
	defer layeredRequestMu.Unlock()
	// Checked under the lock: SetCapabilityResolver bumps the generation before
	// taking it, so a store that wins the lock after the bump sees it here.
	if capabilityResolverGen.Load() != gen {
		return
	}
	if len(layeredRequestMemos) >= maxLayeredRequestCaps {
		clear(layeredRequestMemos)
	}
	layeredRequestMemos[k] = layeredRequestEntry{caps: caps, own: own}
}

// layeredCapsKey identifies a layered record by its two source records. The
// catalog replaces records wholesale on every apply, so a pointer pair never
// describes stale data.
type layeredCapsKey struct{ own, base *ModelCapabilities }

// maxLayeredCaps bounds the layered-record cache: a deployment's custom
// provider × model working set is small, and each sheet apply mints new source
// pointers, so the map is cleared when it fills rather than growing forever.
const maxLayeredCaps = 1024

var (
	layeredCapsMu sync.RWMutex
	layeredCaps   = make(map[layeredCapsKey]*ModelCapabilities)
)

// layeredCapabilities returns own laid over base, built once per pair of
// source records. Neither source record is modified.
func layeredCapabilities(own, base *ModelCapabilities) *ModelCapabilities {
	key := layeredCapsKey{own: own, base: base}
	layeredCapsMu.RLock()
	merged, ok := layeredCaps[key]
	layeredCapsMu.RUnlock()
	if ok {
		return merged
	}
	merged = overlayCapabilities(own, base)
	layeredCapsMu.Lock()
	if existing, ok := layeredCaps[key]; ok {
		merged = existing
	} else {
		if len(layeredCaps) >= maxLayeredCaps {
			clear(layeredCaps)
		}
		layeredCaps[key] = merged
	}
	layeredCapsMu.Unlock()
	return merged
}

// overlayCapabilities copies base and replaces every field own sets. The two
// field-restriction maps merge by key, so a row that restricts one field keeps
// the base family's other restrictions; every other map and slice is taken
// whole, so a row's ladder or rename table is never a blend of two sources.
func overlayCapabilities(own, base *ModelCapabilities) *ModelCapabilities {
	merged := *base
	src := reflect.ValueOf(own).Elem()
	dst := reflect.ValueOf(&merged).Elem()
	for i := 0; i < src.NumField(); i++ {
		switch src.Type().Field(i).Name {
		case "UnsupportedFields", "ConditionallyUnsupportedFields":
			continue // merged by key below
		}
		if f := src.Field(i); !f.IsZero() && dst.Field(i).CanSet() {
			dst.Field(i).Set(f)
		}
	}
	merged.UnsupportedFields = overlayFieldMap(base.UnsupportedFields, own.UnsupportedFields)
	merged.ConditionallyUnsupportedFields = overlayFieldMap(base.ConditionallyUnsupportedFields, own.ConditionallyUnsupportedFields)
	// A row that publishes a ladder asserts the effort surface, so the base family's
	// rejection of reasoning_effort must not outlive it: the rejection predicate
	// reads unsupported_fields first, so keeping the inherited entry would strip the
	// very levels the custom row publishes. Only the entries own does not state
	// itself are dropped; own's own rejection, explicit true or false, still wins.
	// The delete runs on a copy: overlayFieldMap hands back the base map itself when
	// own contributes nothing, and that map belongs to the source record.
	if len(own.ReasoningEffortLevels) > 0 {
		if _, stated := own.UnsupportedFields[FieldReasoningEffort]; !stated {
			if _, inherited := merged.UnsupportedFields[FieldReasoningEffort]; inherited {
				merged.UnsupportedFields = withoutField(merged.UnsupportedFields, FieldReasoningEffort)
			}
		}
		if _, stated := own.ConditionallyUnsupportedFields[FieldReasoningEffort]; !stated {
			if _, inherited := merged.ConditionallyUnsupportedFields[FieldReasoningEffort]; inherited {
				merged.ConditionallyUnsupportedFields = withoutField(merged.ConditionallyUnsupportedFields, FieldReasoningEffort)
			}
		}
	}
	// The row's renames layer over the base row's, own winning a shared key, the same
	// way every other map field does. Replacing the table instead would strip the base
	// row's meaning from everything the row inherits from it: a default written as
	// "deep" beside high -> deep would name nothing, and an omitted effort would read
	// as non-reasoning.
	if len(own.ReasoningEffortRenames) > 0 && len(base.ReasoningEffortRenames) > 0 {
		merged.ReasoningEffortRenames = overlayFieldMap(base.ReasoningEffortRenames, own.ReasoningEffortRenames)
	}
	// A rename the row's own ladder does not list would send an effort it never
	// publishes, so inherited renames are pruned against that ladder; the row's
	// own renames win and the disabled spelling stays, it is not a reasoning rung.
	if len(own.ReasoningEffortLevels) > 0 && len(merged.ReasoningEffortRenames) > 0 {
		kept := make(map[string]string, len(merged.ReasoningEffortRenames))
		for from, to := range merged.ReasoningEffortRenames {
			if _, ownEntry := own.ReasoningEffortRenames[from]; ownEntry ||
				from == ReasoningEffortNone || slices.Contains(own.ReasoningEffortLevels, to) {
				kept[from] = to
			}
		}
		if len(kept) == 0 {
			// Non-nil empty: NormalizeReasoningEffort must not fall through to the
			// name-based fallback renames.
			merged.ReasoningEffortRenames = map[string]string{}
		} else {
			merged.ReasoningEffortRenames = kept
		}
	}
	// A row that publishes a ladder asserts the effort surface, so an inherited
	// explicit false must not contradict it; a flag the row sets itself still wins.
	if len(own.ReasoningEffortLevels) > 0 && own.SupportsReasoningEffort == nil {
		merged.SupportsReasoningEffort = Ptr(true)
	}
	// A row that publishes a default effort asserts the reasoning surface the same
	// way: an omitted effort applies that default, so an inherited "does not reason"
	// would hide it. A flag or default the row sets itself still wins.
	if own.DefaultReasoningEffort != nil && *own.DefaultReasoningEffort != "" && own.SupportsReasoning == nil {
		merged.SupportsReasoning = Ptr(true)
	}
	return &merged
}

// overlayFieldMap lays own's entries over base's by key. The result is a copy,
// so the shared base map is never modified, and an entry own sets — including
// an explicit false — wins.
func overlayFieldMap[V any](base, own map[string]V) map[string]V {
	if len(own) == 0 {
		return base
	}
	merged := make(map[string]V, len(base)+len(own))
	maps.Copy(merged, base)
	maps.Copy(merged, own)
	return merged
}

// withoutField returns m without key, in a copy when key is present. The source
// map is never modified: an overlay result may be the source record's own map.
func withoutField[V any](m map[string]V, key string) map[string]V {
	if _, ok := m[key]; !ok {
		return m
	}
	out := make(map[string]V, len(m))
	for k, v := range m {
		if k != key {
			out[k] = v
		}
	}
	return out
}

// Provider returns the provider the capabilities were resolved for.
func (c ModelCaps) Provider() ModelProvider { return c.provider }

// Model returns the model name the capabilities were resolved for.
func (c ModelCaps) Model() string { return c.model }

// Record returns the underlying datasheet record, or nil when none was found.
func (c ModelCaps) Record() *ModelCapabilities { return c.record }

// SupportsFastMode returns true if the model supports speed:"fast". On the
// Claude API that is Opus 4.6, 4.7, 4.8 and 5 (beta header fast-mode-2026-02-01);
// on Vertex it is Claude Fable 5.2 with no beta header. Requests carrying
// speed:"fast" to any other model are rejected with 400.
//
// Sources:
//   - https://platform.claude.com/docs/en/build-with-claude/fast-mode
//   - https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/partner-models/claude/fast-mode
//
// Prefers the datasheet's supports_speed boolean when set, falling back to
// name detection when no record is registered.
func (c ModelCaps) SupportsFastMode(fallback bool) bool {
	if c.record != nil && c.record.SupportsFastMode != nil {
		return *c.record.SupportsFastMode
	}
	return fallback
}

// SupportsSafeguards returns true if the model supports the Claude Code
// auto-mode server-side classifier (`safeguards` request field /
// `safeguard_results` response field) on surfaces where the feature is
// model-gated. Auto mode on Amazon Bedrock, Google Cloud's Agent Platform,
// Microsoft Foundry, and Claude apps gateway sessions is supported only on
// Sonnet 5, Opus 4.7 or later, Haiku 5.5, and the Fable models. Anthropic direct uses the
// same model gate. Payloads are forwarded opaquely after capability filtering.
//
// Sources:
//   - https://code.claude.com/docs/en/auto-mode-classifier-billing
//   - https://code.claude.com/docs/en/permission-modes#enable-auto-mode-on-bedrock-agent-platform-or-foundry
//
// Prefers the datasheet's supports_safeguards boolean when set, falling back to
// name detection when no record is registered.
func (c ModelCaps) SupportsSafeguards(fallback bool) bool {
	if c.record != nil && c.record.SupportsSafeguards != nil {
		return *c.record.SupportsSafeguards
	}
	return fallback
}

// Wire field names used as UnsupportedFields and ConditionallyUnsupportedFields
// keys. Call sites pass these rather than string literals so a typo fails to
// compile instead of silently reading as "supported".
const (
	FieldTopP                 = "top_p"
	FieldTemperature          = "temperature"
	FieldTopLogprobs          = "top_logprobs"
	FieldLogprobs             = "logprobs"
	FieldPresencePenalty      = "presence_penalty"
	FieldFrequencyPenalty     = "frequency_penalty"
	FieldStop                 = "stop"
	FieldReasoningEffort      = "reasoning_effort"
	FieldPrediction           = "prediction"
	FieldPromptCacheKey       = "prompt_cache_key"
	FieldPromptCacheRetention = "prompt_cache_retention"
	FieldPromptCacheOptions   = "prompt_cache_options"
	FieldBackgroundOptions    = "background_options"
	FieldVerbosity            = "verbosity"
	FieldStore                = "store"
	FieldWebSearchOptions     = "web_search_options"
	FieldSearchContentTypes   = "search_content_types"
)

// Logical field names used as FieldNames keys, where the value is the wire name
// the model expects. Same reasoning as the constants above.
const (
	// LogicalFieldInputImage is the image an image or video request is derived
	// from. Providers name it very differently per model — Runware nests it as
	// seedImage, referenceImages or frameImages; Replicate takes image_prompt,
	// input_image or image.
	LogicalFieldInputImage = "input_image"
	// LogicalFieldPrompt is the text prompt.
	LogicalFieldPrompt = "prompt"
)

// ConditionWhenEffortNone marks a field the model accepts only while reasoning
// is off — i.e. reasoning.effort is "none" or omitted.
const ConditionWhenEffortNone = "when_effort_none"

// FieldUnsupported reports whether the provider rejects a wire field outright.
// fallback is returned when the datasheet says nothing about the field, so each
// call site keeps its own name-based default until the feed carries the row.
func (c ModelCaps) FieldUnsupported(field string, fallback bool) bool {
	if c.record != nil {
		if unsupported, ok := c.record.UnsupportedFields[field]; ok {
			return unsupported
		}
	}
	return fallback
}

// FieldName resolves the wire name a model expects for a logical field, from the
// datasheet's field_names map. Providers that shape a request per model — which
// key an input image goes under, what a parameter is called — read it here so
// the mapping can move to the datasheet without a release. As with
// FieldUnsupported, fallback is the call site's own answer and is returned
// whenever the datasheet says nothing.
func (c ModelCaps) FieldName(logical string, fallback string) string {
	if c.record != nil {
		if name, ok := c.record.FieldNames[logical]; ok && name != "" {
			return name
		}
	}
	return fallback
}

// PublishesParameter reports whether the datasheet row lists a request parameter
// under model_parameters, matched on the descriptor's id ("reasoning_effort",
// "top_p", ...).
//
// Positive signal only: the list is the datasheet's prompt-playground surface and
// rows populate it to varying depth, so a hit means the model takes the parameter
// while a miss only means the row does not say. Callers pass it as the fallback to
// a supports_* check rather than treating it as an allowlist.
func (c ModelCaps) PublishesParameter(id string) bool {
	if c.record == nil || id == "" {
		return false
	}
	for _, param := range c.record.ModelParameters {
		if param.ID == id {
			return true
		}
	}
	return false
}

// SupportsSamplingParams reports whether the model accepts the sampling knobs —
// temperature, top_p, top_k. False on the adaptive-only thinking models (Claude
// Opus 4.7+, Sonnet 5+, the Fable/Mythos family), which reject them with a 400.
func (c ModelCaps) SupportsSamplingParams(fallback bool) bool {
	if c.record != nil && c.record.SupportsSamplingParams != nil {
		return *c.record.SupportsSamplingParams
	}
	return fallback
}

// SupportsToolChoice reports whether the model accepts a tool_choice pin.
func (c ModelCaps) SupportsToolChoice(fallback bool) bool {
	if c.record != nil && c.record.SupportsToolChoice != nil {
		return *c.record.SupportsToolChoice
	}
	return fallback
}

// SupportsParallelFunctionCalling reports whether the model accepts
// parallel_tool_calls.
func (c ModelCaps) SupportsParallelFunctionCalling(fallback bool) bool {
	if c.record != nil && c.record.SupportsParallelFunctionCalling != nil {
		return *c.record.SupportsParallelFunctionCalling
	}
	return fallback
}

// SupportsResponseSchema reports whether the model accepts a structured-output
// schema — response_format on the chat surface, text.format on Responses.
// Distinct from SupportsResponseSchemaWithTools, which gates the combination
// with function tools.
func (c ModelCaps) SupportsResponseSchema(fallback bool) bool {
	if c.record != nil && c.record.SupportsResponseSchema != nil {
		return *c.record.SupportsResponseSchema
	}
	return fallback
}

// SupportsSystemMessages reports whether the (provider, model) pair accepts a
// system message. Providers differ in how they carry one — Replicate exposes a
// system_prompt input field per model — so callers that must reroute the text
// pass their own name-based default as fallback.
func (c ModelCaps) SupportsSystemMessages(fallback bool) bool {
	if c.record != nil && c.record.SupportsSystemMessages != nil {
		return *c.record.SupportsSystemMessages
	}
	return fallback
}

// SupportsDeveloperRole reports whether the model accepts role "developer".
// Models that do not are sent developer messages as system instead.
func (c ModelCaps) SupportsDeveloperRole(fallback bool) bool {
	if c.record != nil && c.record.SupportsDeveloperRole != nil {
		return *c.record.SupportsDeveloperRole
	}
	return fallback
}

// SupportsAssistantPrefill reports whether a trailing assistant message may be
// sent for the model to continue. Models without it need it trimmed.
func (c ModelCaps) SupportsAssistantPrefill(fallback bool) bool {
	if c.record != nil && c.record.SupportsAssistantPrefill != nil {
		return *c.record.SupportsAssistantPrefill
	}
	return fallback
}

// SupportsCachePoint reports whether the provider accepts explicit cache-point
// markers in the request (Bedrock Converse cachePoint blocks).
func (c ModelCaps) SupportsCachePoint(fallback bool) bool {
	if c.record != nil && c.record.SupportsCachePoint != nil {
		return *c.record.SupportsCachePoint
	}
	return fallback
}

// SupportsPromptCacheBreakpoint reports whether the model accepts OpenAI's
// per-block prompt_cache_breakpoint and request-level prompt_cache_options.
func (c ModelCaps) SupportsPromptCacheBreakpoint(fallback bool) bool {
	if c.record != nil && c.record.SupportsPromptCacheBreakpoint != nil {
		return *c.record.SupportsPromptCacheBreakpoint
	}
	return fallback
}

// SupportsAsyncTools reports whether the model accepts OpenAI's async flag on tool
// definitions and on replayed function/custom call items.
func (c ModelCaps) SupportsAsyncTools(fallback bool) bool {
	if c.record != nil && c.record.SupportsAsyncTools != nil {
		return *c.record.SupportsAsyncTools
	}
	return fallback
}

// SupportsCustomTools reports whether the model accepts OpenAI custom (freeform)
// tools. Models that do not are sent each custom tool as a function tool instead.
func (c ModelCaps) SupportsCustomTools(fallback bool) bool {
	if c.record != nil && c.record.SupportsCustomTools != nil {
		return *c.record.SupportsCustomTools
	}
	return fallback
}

// SupportsRootSchemaComposition reports whether the model accepts a root-level
// oneOf/anyOf/allOf in function parameters in every tool-choice mode. Models that do
// not get it flattened.
func (c ModelCaps) SupportsRootSchemaComposition(fallback bool) bool {
	if c.record != nil && c.record.SupportsRootSchemaComposition != nil {
		return *c.record.SupportsRootSchemaComposition
	}
	return fallback
}

// SupportsPromptCaching reports whether the model supports explicit prompt caching
// at all. It is the base feature that SupportsPromptCachingScope and
// SupportsExtendedCacheTTL refine, and it is what gates breakpoint injection: a
// model that answers false must never be sent a marker it did not ask for.
//
// The datasheet field existed before this accessor did, so callers must pass a
// meaningful fallback (see ModelSupportsPromptCaching) rather than relying on
// datasheet coverage.
func (c ModelCaps) SupportsPromptCaching(fallback bool) bool {
	if c.record != nil && c.record.SupportsPromptCaching != nil {
		return *c.record.SupportsPromptCaching
	}
	return fallback
}

// SupportsPromptCachingScope reports whether the model accepts
// cache_control.scope (Anthropic's prompt-caching-scope beta). Distinct from
// SupportsExtendedCacheTTL, which gates the cache TTL rather than its scope.
func (c ModelCaps) SupportsPromptCachingScope(fallback bool) bool {
	if c.record != nil && c.record.SupportsPromptCachingScope != nil {
		return *c.record.SupportsPromptCachingScope
	}
	return fallback
}

// SupportsExtendedCacheTTL reports whether the model accepts a 1h cache-write
// TTL (Bedrock cachePoint.ttl, Anthropic's extended-cache-ttl beta). Models
// without it need the marker downgraded to the default TTL.
func (c ModelCaps) SupportsExtendedCacheTTL(fallback bool) bool {
	if c.record != nil && c.record.SupportsExtendedCacheTTL != nil {
		return *c.record.SupportsExtendedCacheTTL
	}
	return fallback
}

// ToolChoiceStructSupported reports whether the model accepts the struct form of
// tool_choice that pins a named tool. Models without it need the pin dropped.
func (c ModelCaps) ToolChoiceStructSupported(fallback bool) bool {
	if c.record != nil && c.record.ToolChoiceStructSupported != nil {
		return *c.record.ToolChoiceStructSupported
	}
	return fallback
}

// ToolChoiceAnySupported reports whether the endpoint accepts the forced tool
// choice "any" on the wire. Providers without it need it spelled "required".
func (c ModelCaps) ToolChoiceAnySupported(fallback bool) bool {
	if c.record != nil && c.record.ToolChoiceAnySupported != nil {
		return *c.record.ToolChoiceAnySupported
	}
	return fallback
}

// SupportsForcedToolChoice reports whether the model accepts a forced tool
// choice at all — Anthropic "any"/"tool", OpenAI "required"/named function.
// Models without it need the choice dropped so they answer under "auto".
func (c ModelCaps) SupportsForcedToolChoice(fallback bool) bool {
	if c.record != nil && c.record.SupportsForcedToolChoice != nil {
		return *c.record.SupportsForcedToolChoice
	}
	return fallback
}

// SupportsDecisions reports whether the model is served on its provider's
// native decisions endpoint, such as OpenAI's POST /v1/decisions. A model
// without it answers decision requests through emulation on its chat API. A
// datasheet row decides in either direction, so a new decisions model needs
// only a row; with no row the caller's fallback (DefaultSupportsDecisions)
// applies.
func (c ModelCaps) SupportsDecisions(fallback bool) bool {
	if c.record != nil && c.record.SupportsDecisions != nil {
		return *c.record.SupportsDecisions
	}
	return fallback
}

// SupportsPromptCacheBreakpoints reports whether the Responses wire accepts
// prompt_cache_breakpoint on input_text blocks in place of cache_control.
func (c ModelCaps) SupportsPromptCacheBreakpoints(fallback bool) bool {
	if c.record != nil && c.record.SupportsPromptCacheBreakpoints != nil {
		return *c.record.SupportsPromptCacheBreakpoints
	}
	return fallback
}

// SyntheticSOToolChoiceOmitted reports whether the synthetic structured-output
// tool must be left unpinned, letting the model reach it under "auto" instead.
func (c ModelCaps) SyntheticSOToolChoiceOmitted(fallback bool) bool {
	if c.record != nil && c.record.SyntheticSOToolChoiceOmitted != nil {
		return *c.record.SyntheticSOToolChoiceOmitted
	}
	return fallback
}

// ServiceTierSupported reports whether the model accepts a service tier.
// fallback is returned when the datasheet publishes no tier list, so each call
// site keeps its own name-based default until the feed carries the row.
func (c ModelCaps) ServiceTierSupported(tier BifrostServiceTier, fallback bool) bool {
	if c.record != nil && len(c.record.ServiceTiers) > 0 {
		return slices.Contains(c.record.ServiceTiers, string(tier))
	}
	return fallback
}

// ServerTool returns the versioned identifier the provider expects for a logical
// server tool ("web_search", "computer_use", …), and false when the datasheet
// publishes none — callers then fall back to their own version selection.
func (c ModelCaps) ServerTool(name string) (string, bool) {
	if c.record == nil {
		return "", false
	}
	version, ok := c.record.ServerTools[name]
	return version, ok
}

// FieldCondition returns the condition label gating a field, or "" when the
// field is not conditionally supported.
func (c ModelCaps) FieldCondition(field string) string {
	if c.record == nil {
		return ""
	}
	return c.record.ConditionallyUnsupportedFields[field]
}

// SupportsMultimodalToolOutput reports whether a function response may carry
// sibling media parts (inlineData/fileData) beside its text output. Models
// without it take text alone — media is dropped rather than rejected.
//
// Prefers the datasheet's supports_multimodal_tool_output boolean, falling back
// to name detection (Gemini 3+).
func (c ModelCaps) SupportsMultimodalToolOutput(fallback bool) bool {
	if c.record != nil && c.record.SupportsMultimodalToolOutput != nil {
		return *c.record.SupportsMultimodalToolOutput
	}
	return fallback
}

// SupportsNativeStructuredOutput reports whether the model takes a JSON schema
// natively (Bedrock Converse outputConfig.textFormat) rather than through the
// synthetic bf_so_* tool.
func (c ModelCaps) SupportsNativeStructuredOutput(fallback bool) bool {
	if c.record != nil && c.record.SupportsNativeStructuredOutput != nil {
		return *c.record.SupportsNativeStructuredOutput
	}
	return fallback
}

// SupportsVision reports whether the model accepts image inputs in user
// content. Prefers the datasheet's supports_vision boolean, falling back to the
// caller's default when no record is registered.
func (c ModelCaps) SupportsVision(fallback bool) bool {
	if c.record != nil && c.record.SupportsVision != nil {
		return *c.record.SupportsVision
	}
	return fallback
}

// SupportsResponseSchemaWithTools reports whether the model accepts a JSON
// response format alongside function declarations. Models without it reject the
// pairing, so the response-format hint is dropped to keep tool calling working.
//
// Prefers the datasheet's supports_response_schema_with_tools boolean, falling
// back to name detection (Gemini 3+).
func (c ModelCaps) SupportsResponseSchemaWithTools(fallback bool) bool {
	if c.record != nil && c.record.SupportsResponseSchemaWithTools != nil {
		return *c.record.SupportsResponseSchemaWithTools
	}
	return fallback
}

// ---- Anthropic server-tool and beta-gated feature surface ----
//
// Each of these gates a tool or request field that only some (provider, model)
// pairs accept. The fallback every call site passes is the provider-level
// answer from the Anthropic package's ProviderFeatures matrix, so a row that
// says nothing keeps today's behaviour and a row that speaks overrides it for
// that model alone. A datasheet row is provider-scoped, so its answer is
// already a claim about that provider.

// SupportsNativeEffort reports whether the model takes Anthropic's
// output_config.effort knob.
func (c ModelCaps) SupportsNativeEffort(fallback bool) bool {
	if c.record != nil && c.record.SupportsNativeEffort != nil {
		return *c.record.SupportsNativeEffort
	}
	return fallback
}

// SupportsMidConversationSystem reports whether the model accepts a
// role:"system" message mid-conversation rather than only as a leading block.
func (c ModelCaps) SupportsMidConversationSystem(fallback bool) bool {
	if c.record != nil && c.record.SupportsMidConversationSystem != nil {
		return *c.record.SupportsMidConversationSystem
	}
	return fallback
}

// SupportsNativeMidConversationSystem is the datasheet's supports_native_mid_conversation_system,
// the gate the Anthropic converter reads in place of SupportsMidConversationSystem.
func (c ModelCaps) SupportsNativeMidConversationSystem(fallback bool) bool {
	if c.record != nil && c.record.SupportsNativeMidConversationSystem != nil {
		return *c.record.SupportsNativeMidConversationSystem
	}
	return fallback
}

// SupportsMidConvOutputConfig reports whether the pair accepts output_config.effort
// on a role:"system" message inside messages (per-message effort). The record is keyed per
// (provider, model), so it decides for both the provider and the model when set.
func (c ModelCaps) SupportsMidConvOutputConfig(fallback bool) bool {
	if c.record != nil && c.record.SupportsMidConvOutputConfig != nil {
		return *c.record.SupportsMidConvOutputConfig
	}
	return fallback
}

// SupportsMCP reports whether the model accepts MCP connector servers.
func (c ModelCaps) SupportsMCP(fallback bool) bool {
	if c.record != nil && c.record.SupportsMCP != nil {
		return *c.record.SupportsMCP
	}
	return fallback
}

// SupportsWebSearch reports whether the model accepts the web_search server tool.
func (c ModelCaps) SupportsWebSearch(fallback bool) bool {
	if c.record != nil && c.record.SupportsWebSearch != nil {
		return *c.record.SupportsWebSearch
	}
	return fallback
}

// SupportsWebSearchDynamic reports whether the model accepts the dynamic
// filtering web_search generation rather than the original one.
func (c ModelCaps) SupportsWebSearchDynamic(fallback bool) bool {
	if c.record != nil && c.record.SupportsWebSearchDynamic != nil {
		return *c.record.SupportsWebSearchDynamic
	}
	return fallback
}

// SupportsWebFetch reports whether the model accepts the web_fetch server tool.
func (c ModelCaps) SupportsWebFetch(fallback bool) bool {
	if c.record != nil && c.record.SupportsWebFetch != nil {
		return *c.record.SupportsWebFetch
	}
	return fallback
}

// SupportsCodeExecution reports whether the model accepts the code_execution
// server tool.
func (c ModelCaps) SupportsCodeExecution(fallback bool) bool {
	if c.record != nil && c.record.SupportsCodeExecution != nil {
		return *c.record.SupportsCodeExecution
	}
	return fallback
}

// SupportsBashTool reports whether the model accepts the bash client tool.
func (c ModelCaps) SupportsBashTool(fallback bool) bool {
	if c.record != nil && c.record.SupportsBashTool != nil {
		return *c.record.SupportsBashTool
	}
	return fallback
}

// SupportsMemoryTool reports whether the model accepts the memory client tool.
func (c ModelCaps) SupportsMemoryTool(fallback bool) bool {
	if c.record != nil && c.record.SupportsMemoryTool != nil {
		return *c.record.SupportsMemoryTool
	}
	return fallback
}

// SupportsComputerUse reports whether the model accepts OpenAI's hosted computer
// (or computer_use_preview) tool.
func (c ModelCaps) SupportsComputerUse(fallback bool) bool {
	if c.record != nil && c.record.SupportsComputerUse != nil {
		return *c.record.SupportsComputerUse
	}
	return fallback
}

// SupportsFileSearch reports whether the model accepts OpenAI's hosted file_search tool.
func (c ModelCaps) SupportsFileSearch(fallback bool) bool {
	if c.record != nil && c.record.SupportsFileSearch != nil {
		return *c.record.SupportsFileSearch
	}
	return fallback
}

// SupportsImageGenTool reports whether the model accepts OpenAI's hosted image_generation tool.
func (c ModelCaps) SupportsImageGenTool(fallback bool) bool {
	if c.record != nil && c.record.SupportsImageGenTool != nil {
		return *c.record.SupportsImageGenTool
	}
	return fallback
}

// SupportsApplyPatch reports whether the model accepts OpenAI's apply_patch tool.
func (c ModelCaps) SupportsApplyPatch(fallback bool) bool {
	if c.record != nil && c.record.SupportsApplyPatch != nil {
		return *c.record.SupportsApplyPatch
	}
	return fallback
}

// SupportsResponsesAudioInput reports whether the model accepts the flat Responses
// input_audio block (audio_url data URL or file_id, OpenAI gpt-6.3-astra and later).
func (c ModelCaps) SupportsResponsesAudioInput(fallback bool) bool {
	if c.record != nil && c.record.SupportsResponsesAudioInput != nil {
		return *c.record.SupportsResponsesAudioInput
	}
	return fallback
}

// SupportsVideoRead reports whether the model accepts OpenAI's video_read tool and the
// input_video_reference content block (gpt-6.3-astra and later).
func (c ModelCaps) SupportsVideoRead(fallback bool) bool {
	if c.record != nil && c.record.SupportsVideoRead != nil {
		return *c.record.SupportsVideoRead
	}
	return fallback
}

// SupportsPersistentReasoning reports whether the model accepts OpenAI's persistent reasoning
// (reasoning.experimental.persistent) and the clock tool it runs with (gpt-6.3-astra and later).
func (c ModelCaps) SupportsPersistentReasoning(fallback bool) bool {
	if c.record != nil && c.record.SupportsPersistentReasoning != nil {
		return *c.record.SupportsPersistentReasoning
	}
	return fallback
}

// SupportsProgrammaticToolCalling reports whether the model accepts OpenAI's
// programmatic_tool_calling tool.
func (c ModelCaps) SupportsProgrammaticToolCalling(fallback bool) bool {
	if c.record != nil && c.record.SupportsProgrammaticToolCalling != nil {
		return *c.record.SupportsProgrammaticToolCalling
	}
	return fallback
}

// SupportsToolSearch reports whether the model accepts the tool_search server
// tool and tool.defer_loading.
func (c ModelCaps) SupportsToolSearch(fallback bool) bool {
	if c.record != nil && c.record.SupportsToolSearch != nil {
		return *c.record.SupportsToolSearch
	}
	return fallback
}

// SupportsNamespaceTools reports whether the model accepts the OpenAI Responses
// `namespace` tool container on the wire. A row decides in either direction;
// with no row the caller's per-provider default is returned, which is what
// decides whether core flattens namespaces before dispatch (#7048).
func (c ModelCaps) SupportsNamespaceTools(fallback bool) bool {
	if c.record != nil && c.record.SupportsNamespaceTools != nil {
		return *c.record.SupportsNamespaceTools
	}
	return fallback
}

// ToolNameMaxLength returns the longest tool name the wire accepts. A row with a
// positive tool_name_max_length wins; absent or non-positive returns fallback, the
// caller's per-provider default.
func (c ModelCaps) ToolNameMaxLength(fallback int) int {
	if c.record != nil && c.record.ToolNameMaxLength != nil && *c.record.ToolNameMaxLength > 0 {
		return *c.record.ToolNameMaxLength
	}
	return fallback
}

// ReservedToolNamespaces returns the namespace-tool names the provider reserves for
// its own server tools. A non-empty row replaces fallback outright, so a row can
// both add names and clear a hardcoded one; absent or empty returns fallback.
func (c ModelCaps) ReservedToolNamespaces(fallback []string) []string {
	if c.record != nil && len(c.record.ReservedToolNamespaces) > 0 {
		return c.record.ReservedToolNamespaces

	}
	return fallback
}

// SupportsRegexLookaround reports whether the model accepts lookaround assertions in
// tool-schema patterns. A row decides in either direction; absent returns fallback.
func (c ModelCaps) SupportsRegexLookaround(fallback bool) bool {
	if c.record != nil && c.record.SupportsRegexLookaround != nil {
		return *c.record.SupportsRegexLookaround
	}
	return fallback
}

// SupportsRegexNULEscape reports whether the model accepts the `\0` escape in
// tool-schema patterns. A row decides in either direction; absent returns fallback.
func (c ModelCaps) SupportsRegexNULEscape(fallback bool) bool {
	if c.record != nil && c.record.SupportsRegexNULEscape != nil {
		return *c.record.SupportsRegexNULEscape
	}
	return fallback
}

// SupportsSchemaPattern reports whether the model accepts the `pattern` keyword in
// tool schemas at all. A row decides in either direction; absent returns fallback.
func (c ModelCaps) SupportsSchemaPattern(fallback bool) bool {
	if c.record != nil && c.record.SupportsSchemaPattern != nil {
		return *c.record.SupportsSchemaPattern
	}
	return fallback
}

// SupportedSchemaFormats returns the string `format` values the model accepts in tool
// schemas. A non-empty row replaces fallback; absent or empty returns it. A nil result
// means every format is accepted.
func (c ModelCaps) SupportedSchemaFormats(fallback []string) []string {
	if c.record != nil && len(c.record.SupportedSchemaFormats) > 0 {
		return c.record.SupportedSchemaFormats
	}
	return fallback
}

// SupportsAdvisorTool reports whether the model accepts advisor_tool_result blocks.
func (c ModelCaps) SupportsAdvisorTool(fallback bool) bool {
	if c.record != nil && c.record.SupportsAdvisorTool != nil {
		return *c.record.SupportsAdvisorTool
	}
	return fallback
}

// SupportsSkills reports whether the model accepts the container.skills object.
func (c ModelCaps) SupportsSkills(fallback bool) bool {
	if c.record != nil && c.record.SupportsSkills != nil {
		return *c.record.SupportsSkills
	}
	return fallback
}

// SupportsTaskBudgets reports whether the model accepts output_config.task_budget.
func (c ModelCaps) SupportsTaskBudgets(fallback bool) bool {
	if c.record != nil && c.record.SupportsTaskBudgets != nil {
		return *c.record.SupportsTaskBudgets
	}
	return fallback
}

// SupportsInferenceGeo reports whether the model accepts the inference_geo field.
func (c ModelCaps) SupportsInferenceGeo(fallback bool) bool {
	if c.record != nil && c.record.SupportsInferenceGeo != nil {
		return *c.record.SupportsInferenceGeo
	}
	return fallback
}

// SupportsCompaction reports whether the model accepts context_management
// compaction edits.
func (c ModelCaps) SupportsCompaction(fallback bool) bool {
	if c.record != nil && c.record.SupportsCompaction != nil {
		return *c.record.SupportsCompaction
	}
	return fallback
}

// SupportsContextEditing reports whether the model accepts context_management
// clear_tool_uses / clear_thinking edits.
func (c ModelCaps) SupportsContextEditing(fallback bool) bool {
	if c.record != nil && c.record.SupportsContextEditing != nil {
		return *c.record.SupportsContextEditing
	}
	return fallback
}

// SupportsAdvancedToolUse reports whether the model accepts tool.allowed_callers.
func (c ModelCaps) SupportsAdvancedToolUse(fallback bool) bool {
	if c.record != nil && c.record.SupportsAdvancedToolUse != nil {
		return *c.record.SupportsAdvancedToolUse
	}
	return fallback
}

// SupportsInputExamples reports whether the model accepts tool.input_examples.
func (c ModelCaps) SupportsInputExamples(fallback bool) bool {
	if c.record != nil && c.record.SupportsInputExamples != nil {
		return *c.record.SupportsInputExamples
	}
	return fallback
}

// SupportsEagerInputStreaming reports whether the model accepts
// tool.eager_input_streaming (fine-grained tool streaming).
func (c ModelCaps) SupportsEagerInputStreaming(fallback bool) bool {
	if c.record != nil && c.record.SupportsEagerInputStreaming != nil {
		return *c.record.SupportsEagerInputStreaming
	}
	return fallback
}

// SupportsStreamFunctionCallArguments reports whether the model streams function call
// arguments when asked (Vertex Gemini toolConfig.functionCallingConfig.streamFunctionCallArguments).
func (c ModelCaps) SupportsStreamFunctionCallArguments(fallback bool) bool {
	if c.record != nil && c.record.SupportsStreamFunctionCallArgs != nil {
		return *c.record.SupportsStreamFunctionCallArgs
	}
	return fallback
}

// SupportsInterleavedThinking reports whether the model accepts interleaved
// thinking between tool calls.
func (c ModelCaps) SupportsInterleavedThinking(fallback bool) bool {
	if c.record != nil && c.record.SupportsInterleavedThinking != nil {
		return *c.record.SupportsInterleavedThinking
	}
	return fallback
}

// SupportsFilesAPI reports whether the model accepts file_id content sources.
func (c ModelCaps) SupportsFilesAPI(fallback bool) bool {
	if c.record != nil && c.record.SupportsFilesAPI != nil {
		return *c.record.SupportsFilesAPI
	}
	return fallback
}

// SupportsComputerToolset reports whether the model accepts the
// computer_toolset_20260801 client toolset. Distinct from the dated computer_*
// tools: most models that take the toolset still accept the dated form too, and
// Opus 5.5 on the Claude API and Google Cloud takes only the toolset.
func (c ModelCaps) SupportsComputerToolset(fallback bool) bool {
	if c.record != nil && c.record.SupportsComputerToolset != nil {
		return *c.record.SupportsComputerToolset
	}
	return fallback
}

// SupportsTextEditorTool reports whether the model accepts the text_editor client tool.
func (c ModelCaps) SupportsTextEditorTool(fallback bool) bool {
	if c.record != nil && c.record.SupportsTextEditorTool != nil {
		return *c.record.SupportsTextEditorTool
	}
	return fallback
}

// ---- Bedrock surface selection ----

// BedrockAPIs returns the wire APIs the datasheet says this (provider, model)
// pair accepts, in the row's preference order, dropping any value this binary
// does not recognise. Returns nil when the row says nothing, publishes an empty
// list, or lists only unrecognised values — callers then fall back to their own
// detection.
//
// The endpoint is the one the resolved row is scoped to, so a caller spanning
// both Bedrock surfaces resolves ModelCaps once per provider and reads each.
func (c ModelCaps) BedrockAPIs() []BedrockAPI {
	if c.record == nil || len(c.record.BedrockAPIs) == 0 {
		return nil
	}
	apis := make([]BedrockAPI, 0, len(c.record.BedrockAPIs))
	for _, api := range c.record.BedrockAPIs {
		if api.IsValid() && !slices.Contains(apis, api) {
			apis = append(apis, api)
		}
	}
	if len(apis) == 0 {
		return nil
	}
	return apis
}

// MinOutputTokens returns the floor the model enforces on max_output_tokens.
// Prefers the datasheet's min_output_tokens, falling back to the caller's
// name-based answer. Zero means no floor, so callers clamp only above zero.
func (c ModelCaps) MinOutputTokens(fallback int) int {
	if c.record != nil && c.record.MinOutputTokens != nil {
		return *c.record.MinOutputTokens
	}
	return fallback
}

// MaxOutputTokens returns the ceiling the model enforces on max_output_tokens.
// A row with a positive max_output_tokens wins; absent or non-positive returns
// fallback. Zero means no ceiling, so callers clamp only above zero.
func (c ModelCaps) MaxOutputTokens(fallback int) int {
	if c.record != nil && c.record.MaxOutputTokens != nil && *c.record.MaxOutputTokens > 0 {
		return *c.record.MaxOutputTokens
	}
	return fallback
}

// BedrockReasoningShape returns the reasoning wire shape the datasheet says this
// (provider, model) pair uses on Converse, falling back to the caller's
// name-based answer when the row says nothing or publishes a value this binary
// does not recognise.
func (c ModelCaps) BedrockReasoningShape(fallback BedrockReasoningShape) BedrockReasoningShape {
	if c.record != nil && c.record.BedrockReasoningShape.IsValid() {
		return c.record.BedrockReasoningShape
	}
	return fallback
}

// BedrockMantleBasePath reports the URL base path Bedrock Mantle serves this
// model's OpenAI-compatible APIs on. Falls back to the caller's name-based answer
// when the row says nothing or publishes a value this binary does not recognise.
func (c ModelCaps) BedrockMantleBasePath(fallback BedrockMantleBasePath) BedrockMantleBasePath {
	if c.record != nil && c.record.BedrockMantleBasePath.IsValid() {
		return c.record.BedrockMantleBasePath
	}
	return fallback
}

// BedrockRequiresSignedReasoning reports whether the (provider, model) pair
// verifies reasoning signatures on Converse, so an unsigned reasoningText block
// cannot be replayed to it. Falls back to the caller's name-based answer when
// the row says nothing.
func (c ModelCaps) BedrockRequiresSignedReasoning(fallback bool) bool {
	if c.record != nil && c.record.BedrockRequiresSignedReasoning != nil {
		return *c.record.BedrockRequiresSignedReasoning
	}
	return fallback
}

// SupportsConverseToolResultImages reports whether Converse accepts image blocks
// inside a toolResult for this model. Falls back to the caller's name-based answer
// when the row says nothing.
func (c ModelCaps) SupportsConverseToolResultImages(fallback bool) bool {
	if c.record != nil && c.record.SupportsConverseToolResultImages != nil {
		return *c.record.SupportsConverseToolResultImages
	}
	return fallback
}

// StripsUserTurnTrailingWhitespace reports whether the model drops trailing whitespace from the
// text that ends a user turn while keeping it mid-turn, which decides whether a block an inlined
// reminder joins is trimmed. Falls back to the caller's name-based answer when the row says nothing.
func (c ModelCaps) StripsUserTurnTrailingWhitespace(fallback bool) bool {
	if c.record != nil && c.record.StripsUserTurnTrailingWhitespace != nil {
		return *c.record.StripsUserTurnTrailingWhitespace
	}
	return fallback
}

// SupportsResponsesEndpoint reports whether the datasheet's supported_endpoints list
// includes the Responses API.
func (c ModelCaps) SupportsResponsesEndpoint(fallback bool) bool {
	if c.record == nil || len(c.record.SupportedEndpoints) == 0 {
		return fallback
	}
	for _, endpoint := range c.record.SupportedEndpoints {
		if strings.Contains(endpoint, "/v1/responses") {
			return true
		}
	}
	return false
}
