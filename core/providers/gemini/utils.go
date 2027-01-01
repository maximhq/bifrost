package gemini

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unsafe"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"github.com/valyala/fasthttp"
)

var defaultGeminiImageURLSchemes = []string{"http", "https"}

var errUnresolvedAudioURL = errors.New("audio URL must be resolved before conversion")

// isGemini3Plus returns true if the model is Gemini 3.0 or higher.
// Uses simple string operations for hot path performance.
func isGemini3Plus(model string) bool {
	return schemas.IsGemini3PlusModel(model)
}

// isGemini4Plus reports whether model is Gemini 4.0 or newer.
func isGemini4Plus(model string) bool {
	model = strings.ToLower(model)
	idx := strings.Index(model, "gemini-")
	if idx == -1 {
		return false
	}
	afterPrefix := model[idx+7:] // len("gemini-") = 7
	end := 0
	for end < len(afterPrefix) && afterPrefix[end] >= '0' && afterPrefix[end] <= '9' {
		end++
	}
	if end == 0 {
		return false
	}
	major, err := strconv.Atoi(afterPrefix[:end])
	return err == nil && major >= 4
}

// ---- Name-based capability defaults ----
//
// Used when the datasheet publishes no row for a (provider, model) pair. Every
// caps gate in this package passes one of these as its fallback, so the whole
// compatibility layer lives here and is deletable once the feed carries data.

// defaultSupportsReasoning matches Gemini models with a thinking surface:
// explicitly-named thinking models, the 2.5 series, and 3.0+.
func defaultSupportsReasoning(model string) bool {
	modelLower := strings.ToLower(model)
	if strings.Contains(modelLower, "thinking") || strings.Contains(modelLower, "gemini-2.5") {
		return true
	}
	return isGemini3Plus(model)
}

// defaultCanDisableReasoning: Gemini 2.5 Pro rejects a zero thinking budget, so
// the config has to be omitted rather than explicitly disabled.
func defaultCanDisableReasoning(model string) bool {
	return !strings.Contains(strings.ToLower(model), "gemini-2.5-pro")
}

// defaultSupportsReasoningBudget: Gemini 4 removed thinkingBudget and answers it
// with a 400, so only thinkingLevel reaches those models.
// Source: https://ai.google.dev/gemini-api/docs/thinking
func defaultSupportsReasoningBudget(model string) bool {
	return !isGemini4Plus(model)
}

// defaultEffortControl is the thinkingLevel surface for Gemini 3+, taken from
// the per-model rung table below. nil for models that take a budget instead,
// which is what tells callers to convert an effort into thinkingBudget.
func defaultEffortControl(model string) *schemas.EffortControl {
	if !isGemini3Plus(model) {
		return nil
	}
	// No Renames: the rung set is authoritative and NormalizeReasoningEffort
	// clamps onto it, so "medium" on a low/high model lands on "high" without a
	// second mechanism saying the same thing.
	return &schemas.EffortControl{Levels: supportedThinkingLevels(model)}
}

// setRawServiceTier writes the attempt's service tier into a raw generateContent body, so a key
// or alias tier also reaches client bytes sent as-is. flex and priority set service_tier; default
// removes it, since Google documents an omitted tier as Standard. A camelCase serviceTier is
// replaced so the body carries one value. The typed path, a request with no tier, and a body
// already in that state are returned unchanged.
func setRawServiceTier(ctx *schemas.BifrostContext, body []byte, tier *schemas.BifrostServiceTier) []byte {
	if tier == nil || len(body) == 0 {
		return body
	}
	if raw, ok := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); !ok || !raw {
		return body
	}
	out := body
	if providerUtils.JSONFieldExists(out, "serviceTier") {
		if updated, err := providerUtils.DeleteJSONField(out, "serviceTier"); err == nil {
			out = updated
		}
	}
	want := mapBifrostServiceTierToGemini(*tier)
	if want != ServiceTierFlex && want != ServiceTierPriority {
		if providerUtils.JSONFieldExists(out, "service_tier") {
			if updated, err := providerUtils.DeleteJSONField(out, "service_tier"); err == nil {
				out = updated
			}
		}
		return out
	}
	if providerUtils.GetJSONField(out, "service_tier").String() == string(want) {
		return out
	}
	if updated, err := providerUtils.SetJSONField(out, "service_tier", string(want)); err == nil {
		out = updated
	}
	return out
}

// NormalizeRawGenerateContentRequestForCompatibility applies the same
// provider-compatibility cleanup expected by the typed conversion path, while
// preserving JSON key order with gjson/sjson-style byte edits. model is the target
// model, used to translate a thinking budget the model would reject; "" skips that.
func NormalizeRawGenerateContentRequestForCompatibility(ctx *schemas.BifrostContext, jsonBody []byte, providerName schemas.ModelProvider, model string) []byte {
	if len(jsonBody) == 0 {
		return jsonBody
	}

	// responseLogprobs/logprobs are forwarded as sent, as the typed path does: Google
	// validates the range and returns logprobsResult. The penalties are still stripped:
	// the typed path lets compat's drop-params remove them per model from the catalog,
	// and this raw path has no such check. "fallbacks" is Bifrost's own key.
	out := jsonBody
	for _, path := range []string{
		"generationConfig.presencePenalty",
		"generationConfig.frequencyPenalty",
		"fallbacks",
	} {
		if providerUtils.JSONFieldExists(out, path) {
			if updated, err := providerUtils.DeleteJSONField(out, path); err == nil {
				out = updated
			}
		}
	}
	out = rewriteRawThinkingBudgetToLevel(ctx, out, providerName, model)

	contents := gjson.GetBytes(out, "contents")
	if !contents.IsArray() {
		return out
	}

	var rebuiltContents bytes.Buffer
	rebuiltContents.WriteByte('[')
	keptContents := 0
	removedAny := false
	for _, content := range contents.Array() {
		contentRaw := content.Raw
		parts := content.Get("parts")
		if !parts.IsArray() {
			if keptContents > 0 {
				rebuiltContents.WriteByte(',')
			}
			rebuiltContents.WriteString(contentRaw)
			keptContents++
			continue
		}
		var rebuiltParts bytes.Buffer
		rebuiltParts.WriteByte('[')
		keptParts := 0
		contentRemovedAny := false
		parts.ForEach(func(_, part gjson.Result) bool {
			inlineData := part.Get("inlineData")
			removePart := false
			if inlineData.Exists() {
				mimeType := strings.ToLower(inlineData.Get("mimeType").String())
				data := inlineData.Get("data").String()
				if strings.HasPrefix(mimeType, "audio/") && !isValidAudioBase64Payload(data) {
					removePart = true
					removedAny = true
					contentRemovedAny = true
				}
			}
			if !removePart {
				if keptParts > 0 {
					rebuiltParts.WriteByte(',')
				}
				rebuiltParts.WriteString(part.Raw)
				keptParts++
			}
			return true
		})
		rebuiltParts.WriteByte(']')
		if keptParts == 0 {
			if contentRemovedAny {
				continue
			}
		} else if contentRemovedAny {
			if updated, err := sjson.SetRawBytes([]byte(contentRaw), "parts", rebuiltParts.Bytes()); err == nil {
				contentRaw = string(updated)
			}
		}
		if keptContents > 0 {
			rebuiltContents.WriteByte(',')
		}
		rebuiltContents.WriteString(contentRaw)
		keptContents++
	}
	rebuiltContents.WriteByte(']')
	if removedAny {
		if updated, err := sjson.SetRawBytes(out, "contents", rebuiltContents.Bytes()); err == nil {
			out = updated
		}
	}

	return out
}

// rawThinkingBudgetKeys pairs each budget key spelling with the level key of the same
// spelling, so a rewrite keeps the caller's casing. The native decoder accepts either
// spelling of each field independently, so every pair is checked under both config keys.
var rawThinkingBudgetKeys = [...]struct{ budget, level string }{
	{"thinkingBudget", "thinkingLevel"},
	{"thinking_budget", "thinking_level"},
}

// rawThinkingTarget resolves the target model's capabilities at most once per body, and
// only after a budget is found, so bodies without one never pay for the lookup. The
// lookup uses the canonical model so an alias with an opaque wire id still resolves.
type rawThinkingTarget struct {
	ctx      *schemas.BifrostContext
	provider schemas.ModelProvider
	model    string
	caps     schemas.ModelCaps
	resolved bool
}

func (t *rawThinkingTarget) resolve() schemas.ModelCaps {
	if !t.resolved {
		t.caps = schemas.ResolveModelCaps(t.provider, schemas.ResolveCanonicalModel(t.ctx, t.model))
		t.resolved = true
	}
	return t.caps
}

// rewriteRawThinkingBudgetToLevel is the raw-body twin of applyThinkingBudget. Raw
// passthrough forwards the client's thinkingConfig as sent, so a budget aimed at a
// model that rejects budgets (Gemini 4) is swapped here for the nearest level. Inline
// batch items carry their own generationConfig and are rewritten the same way.
func rewriteRawThinkingBudgetToLevel(ctx *schemas.BifrostContext, body []byte, providerName schemas.ModelProvider, model string) []byte {
	if model == "" {
		return body
	}
	view := rawJSONView(body)
	for _, genKey := range [...]string{"generationConfig", "generation_config"} {
		genConfig := gjson.Get(view, genKey)
		if !genConfig.IsObject() {
			continue
		}
		target := rawThinkingTarget{ctx: ctx, provider: providerName, model: model}
		if updated, changed := rewriteGenerationConfigThinkingBudget(genConfig.Raw, &target); changed {
			if rewritten, err := providerUtils.SetRawJSONField(body, genKey, updated); err == nil {
				body = rewritten
			}
		}
		return body
	}
	return rewriteRawBatchThinkingBudgets(ctx, body, view, providerName, model)
}

// rawJSONView reads body as a string without copying it, so probing a body that has no
// thinking budget allocates nothing (gjson.GetBytes copies every match). Results taken
// from the view alias body: callers only read them before any edit, and every edit
// goes through sjson, which writes a new buffer.
func rawJSONView(body []byte) string {
	return unsafe.String(unsafe.SliceData(body), len(body))
}

// rewriteRawBatchThinkingBudgets applies the rewrite to every inline request of a
// batchGenerateContent body. Nothing is copied until the first item that needs a
// rewrite: the untouched items before it are copied as one slice of the body, each
// later item is edited on its own bytes, and the array is set once. An unchanged batch
// allocates nothing.
func rewriteRawBatchThinkingBudgets(ctx *schemas.BifrostContext, body []byte, view string, providerName schemas.ModelProvider, model string) []byte {
	const itemsPath = "batch.inputConfig.requests.requests"
	items := gjson.Get(view, itemsPath)
	if !items.IsArray() || items.Index <= 0 || view[items.Index] != '[' {
		return body
	}
	target := rawThinkingTarget{ctx: ctx, provider: providerName, model: model}
	var rebuilt *bytes.Buffer
	items.ForEach(func(_, item gjson.Result) bool {
		var updatedItem []byte
		for _, genKey := range [...]string{"request.generationConfig", "request.generation_config"} {
			genConfig := item.Get(genKey)
			if !genConfig.IsObject() {
				continue
			}
			if updated, changed := rewriteGenerationConfigThinkingBudget(genConfig.Raw, &target); changed {
				if rewritten, err := providerUtils.SetRawJSONField([]byte(item.Raw), genKey, updated); err == nil {
					updatedItem = rewritten
				}
			}
			break
		}
		if rebuilt == nil {
			if updatedItem == nil {
				return true
			}
			// First rewritten item: carry over everything before it verbatim, commas included.
			rebuilt = bytes.NewBuffer(make([]byte, 0, len(items.Raw)+64))
			rebuilt.WriteString(view[items.Index:item.Index])
		} else {
			rebuilt.WriteByte(',')
		}
		if updatedItem != nil {
			rebuilt.Write(updatedItem)
		} else {
			rebuilt.WriteString(item.Raw)
		}
		return true
	})
	if rebuilt == nil {
		return body
	}
	rebuilt.WriteByte(']')
	if rewritten, err := providerUtils.SetRawJSONField(body, itemsPath, rebuilt.Bytes()); err == nil {
		return rewritten
	}
	return body
}

// rawThinkingBudgetValue reads a budget the way Google's JSON parser does: an int32 as a
// JSON number or as a quoted string. null means unset, and anything else (booleans,
// objects, fractions, non-numeric strings) is invalid, so neither is rewritten into a
// level that would silently change the request.
func rawThinkingBudgetValue(budget gjson.Result) (int, bool) {
	var text string
	switch budget.Type {
	case gjson.Number:
		text = budget.Raw
	case gjson.String:
		text = budget.Str
	default:
		return 0, false
	}
	value, err := strconv.ParseInt(text, 10, 32)
	if err != nil {
		return 0, false
	}
	return int(value), true
}

// rewriteGenerationConfigThinkingBudget swaps a thinking budget inside one
// generationConfig object for the nearest level when the target model rejects budgets.
// An explicit level in either spelling wins, since Google rejects a budget and a level
// together. 0 lands on the model's floor and -1 leaves the level to the model default.
// Any other negative budget is invalid, so it is left for Google to reject rather than
// turned into a valid level. genConfig is probed as a string and only copied once a
// budget is found, so a config without one costs no allocation.
func rewriteGenerationConfigThinkingBudget(genConfig string, target *rawThinkingTarget) ([]byte, bool) {
	for _, configKey := range [...]string{"thinkingConfig", "thinking_config"} {
		thinking := gjson.Get(genConfig, configKey)
		if !thinking.IsObject() {
			continue
		}
		for _, keys := range rawThinkingBudgetKeys {
			budget := thinking.Get(keys.budget)
			if !budget.Exists() {
				continue
			}
			value, ok := rawThinkingBudgetValue(budget)
			if !ok || value < DynamicReasoningBudget {
				return nil, false
			}
			caps := target.resolve()
			if caps.SupportsReasoningBudget(defaultSupportsReasoningBudget(caps.Model())) {
				return nil, false
			}
			updated, err := providerUtils.DeleteJSONField([]byte(genConfig), configKey+"."+keys.budget)
			if err != nil {
				return nil, false
			}
			hasLevel := thinking.Get("thinkingLevel").Exists() || thinking.Get("thinking_level").Exists()
			if !hasLevel && value != DynamicReasoningBudget {
				level := lowestThinkingLevel(caps.Model())
				if value != 0 {
					level = effortToThinkingLevel(caps, thinkingLevelFromBudget(value))
				}
				if updated, err = providerUtils.SetJSONField(updated, configKey+"."+keys.level, level); err != nil {
					return nil, false
				}
			}
			return updated, true
		}
	}
	return nil, false
}

func isValidAudioBase64Payload(data string) bool {
	decoded, err := decodeBase64StringToBytes(data)
	return err == nil && len(decoded) > 0
}

// geminiThinkingLevels is the thinkingLevel ladder ordered from least to most
// thinking. Source: https://ai.google.dev/api/generate-content#ThinkingLevel
var geminiThinkingLevels = []string{"minimal", "low", "medium", "high"}

// geminiThinkingLevelSupport records which rungs of that ladder each model actually
// implements. The sets are not uniform across the Gemini 3 family - gemini-3.7-flash
// has no "minimal", gemini-3-pro-preview has neither "minimal" nor "medium" - and the
// API rejects a level the model does not implement, so an effort has to be clamped per
// model rather than per family.
// Source: https://ai.google.dev/gemini-api/docs/thinking#thinking-levels
// Matching is first-prefix-wins, so longer prefixes are listed before the shorter
// prefixes they would otherwise be shadowed by.
var geminiThinkingLevelSupport = []struct {
	prefix string
	levels []string
}{
	{"gemini-4-argon", []string{"low", "medium", "high"}},
	{"gemini-3.1-flash-lite-image", []string{"minimal", "high"}},
	{"gemini-3.1-flash-lite", []string{"minimal", "low", "medium", "high"}},
	{"gemini-3.7-flash", []string{"low", "medium", "high"}},
	{"gemini-3.6-flash", []string{"minimal", "low", "medium", "high"}},
	{"gemini-3.5-flash-lite", []string{"minimal", "low", "medium", "high"}},
	{"gemini-3.5-flash", []string{"minimal", "low", "medium", "high"}},
	{"gemini-3.1-pro", []string{"low", "medium", "high"}},
	{"gemini-3-flash", []string{"minimal", "low", "medium", "high"}},
	{"gemini-3-pro", []string{"low", "high"}},
}

// defaultGemini3ThinkingLevels is the fallback for a Gemini 3 model not yet in the table.
//
// It omits "minimal" because that is the rung the text models most often lack: of the
// documented Gemini 3 text models, gemini-3.7-flash, gemini-3.1-pro-preview and
// gemini-3-pro-preview all reject it, so defaulting to it would send an unreleased model
// a level it is more likely than not to refuse.
//
// This is a heuristic, not a guarantee -- there is no rung every documented Gemini 3 model
// accepts. gemini-3.1-flash-lite-image implements only "minimal" and "high", so even "low"
// is not universal, which is why that model has its own entry above rather than relying on
// this fallback. Any model whose set genuinely differs needs an explicit entry too.
// TestNotEveryDocumentedGemini3ModelAcceptsLow pins that counterexample.
// Source: https://ai.google.dev/gemini-api/docs/thinking#thinking-levels
var defaultGemini3ThinkingLevels = []string{"low", "medium", "high"}

// supportedThinkingLevels returns the thinkingLevel values model accepts.
func supportedThinkingLevels(model string) []string {
	modelLower := strings.ToLower(model)
	for _, entry := range geminiThinkingLevelSupport {
		if strings.Contains(modelLower, entry.prefix) {
			return entry.levels
		}
	}
	return defaultGemini3ThinkingLevels
}

// lowestThinkingLevel returns the least amount of thinking model can be asked for.
// Gemini 3 has no "off" switch, so this is the floor a "none" effort lands on.
func lowestThinkingLevel(model string) string {
	levels := supportedThinkingLevels(model)
	if len(levels) == 0 {
		return "low"
	}
	return levels[0]
}

// clampThinkingLevel snaps a requested level onto the nearest rung model implements.
// Ties break upward so a clamp never silently spends less reasoning than asked for.
func clampThinkingLevel(level string, model string) string {
	supported := supportedThinkingLevels(model)
	if slices.Contains(supported, level) {
		return level
	}
	want := slices.Index(geminiThinkingLevels, level)
	if want < 0 {
		return level
	}
	best := ""
	bestDistance := 0
	for _, candidate := range supported {
		idx := slices.Index(geminiThinkingLevels, candidate)
		if idx < 0 {
			continue
		}
		distance := idx - want
		if distance < 0 {
			distance = -distance
		}
		if best == "" || distance < bestDistance || (distance == bestDistance && idx > want) {
			best = candidate
			bestDistance = distance
		}
	}
	if best == "" {
		return level
	}
	return best
}

func setThinkingBudgetZeroIfSupported(config *GenerationConfig, caps schemas.ModelCaps) {
	model := caps.Model()
	// Gemini 3 cannot turn thinking off. Depth is controlled by thinkingLevel and the
	// floor is the model's lowest supported rung, so a "none" effort clamps to that rung
	// instead of zeroing the budget. Sending thinkingBudget:0 here used the pre-3.0
	// control surface and suppressed the internal reasoning Gemini 3 leans on to pick
	// functions, which surfaced as tools being advertised but never called.
	// Docs: https://ai.google.dev/gemini-api/docs/thinking#thinking-levels
	//       https://ai.google.dev/gemini-api/docs/function-calling#thinking
	if caps.SupportsReasoningEffort(isGemini3Plus(model)) {
		if config.ThinkingConfig == nil {
			config.ThinkingConfig = &GenerationConfigThinkingConfig{}
		}
		config.ThinkingConfig.IncludeThoughts = schemas.Ptr(false)
		config.ThinkingConfig.ThinkingBudget = nil
		config.ThinkingConfig.ThinkingLevel = schemas.Ptr(lowestThinkingLevel(model))
		return
	}
	if !caps.CanDisableReasoning(defaultCanDisableReasoning(model)) {
		config.ThinkingConfig = nil
		return
	}
	if config.ThinkingConfig == nil {
		config.ThinkingConfig = &GenerationConfigThinkingConfig{}
	}
	config.ThinkingConfig.IncludeThoughts = schemas.Ptr(false)
	config.ThinkingConfig.ThinkingBudget = schemas.Ptr(int32(0))
}

// effortToThinkingLevel converts reasoning effort to a Gemini ThinkingLevel,
// clamped to the rungs the target model implements. Returns "" for "none", which
// callers handle through setThinkingBudgetZeroIfSupported instead.
//
// The rung set comes from the datasheet when it publishes one, otherwise from
// geminiThinkingLevelSupport below; NormalizeReasoningEffort does the clamping,
// snapping to the nearest supported rung and breaking ties upward.
func effortToThinkingLevel(caps schemas.ModelCaps, effort string) string {
	if effort == schemas.ReasoningEffortNone {
		return "" // Empty string for no thinking
	}
	return caps.NormalizeReasoningEffort(effort, defaultEffortControl(caps.Model()))
}

// thinkingLevelFromBudget picks the thinkingLevel a token budget stands for on a
// model that only takes a level. The cut-offs are fixed rather than scaled to a
// budget range because these models publish no range to scale against.
func thinkingLevelFromBudget(budget int) string {
	switch {
	case budget <= 1024:
		return schemas.ReasoningEffortLow
	case budget <= 8192:
		return schemas.ReasoningEffortMedium
	default:
		return schemas.ReasoningEffortHigh
	}
}

// applyThinkingBudget writes an explicit thinking budget onto config. A model that
// rejects budgets gets the nearest thinkingLevel instead: 0 lands on its floor
// (thinking cannot be turned off there) and -1 leaves the level to the model default.
func applyThinkingBudget(config *GenerationConfig, caps schemas.ModelCaps, budget int) error {
	if budget == 0 {
		setThinkingBudgetZeroIfSupported(config, caps)
		return nil
	}
	if budget < DynamicReasoningBudget {
		return validateThinkingBudget(caps, budget)
	}
	if !caps.SupportsReasoningBudget(defaultSupportsReasoningBudget(caps.Model())) {
		if budget != DynamicReasoningBudget {
			if level := effortToThinkingLevel(caps, thinkingLevelFromBudget(budget)); level != "" {
				config.ThinkingConfig.ThinkingLevel = schemas.Ptr(level)
			}
		}
		return nil
	}
	if budget == DynamicReasoningBudget {
		config.ThinkingConfig.ThinkingBudget = schemas.Ptr(int32(DynamicReasoningBudget))
		return nil
	}
	if err := validateThinkingBudget(caps, budget); err != nil {
		return err
	}
	config.ThinkingConfig.ThinkingBudget = schemas.Ptr(int32(budget))
	return nil
}

func getThinkingBudgetRange(caps schemas.ModelCaps, defaultMaxTokens int) thinkingBudgetRange {
	min, max, _ := caps.ReasoningBudgetRange(defaultMaxTokens, providerUtils.KnownGeminiReasoningBudget(caps.Model()))
	return thinkingBudgetRange{Min: min, Max: max}
}

// validateThinkingBudget returns an error if the explicit thinking budget is outside the
// model's allowed range. Budget 0 (disable) is always valid; -1 (dynamic) is valid unless
// a datasheet row says otherwise. Models with no known range are skipped — limits are only
// enforced when the datasheet or the static fallback publishes one.
func validateThinkingBudget(caps schemas.ModelCaps, budget int) error {
	if budget == 0 {
		return nil // disable thinking
	}
	if budget == DynamicReasoningBudget {
		if caps.SupportsDynamicReasoningBudget(true) {
			return nil
		}
		return fmt.Errorf("thinking budget -1 (dynamic) is not supported for model %s", caps.Model())
	}
	if budget < 0 {
		return fmt.Errorf("thinking budget %d is invalid; only 0 and -1 are supported special values", budget)
	}
	min, max, ok := caps.ReasoningBudgetRange(0, providerUtils.KnownGeminiReasoningBudget(caps.Model()))
	if !ok {
		return nil // skip validation
	}
	if budget < min {
		return fmt.Errorf("thinking budget %d is below the minimum of %d for model %s", budget, min, caps.Model())
	}
	if budget > max {
		return fmt.Errorf("thinking budget %d exceeds the maximum of %d for model %s", budget, max, caps.Model())
	}
	return nil
}

// capModel is the provider-stripped model used for catalog and capability
// lookups; r.Model keeps the wire form, which still carries the prefix some
// checks below rely on.
func (r *GeminiGenerationRequest) convertGenerationConfigToResponsesParameters(provider schemas.ModelProvider, capModel string) *schemas.ResponsesParameters {
	params := &schemas.ResponsesParameters{
		ExtraParams: make(map[string]interface{}),
	}

	config := r.GenerationConfig

	if config.Temperature != nil {
		params.Temperature = config.Temperature
	}
	if config.TopP != nil {
		params.TopP = config.TopP
	}
	if config.Logprobs != nil {
		params.TopLogProbs = schemas.Ptr(int(*config.Logprobs))
	}
	if config.TopK != nil {
		params.ExtraParams["top_k"] = *config.TopK
	}
	if config.MaxOutputTokens > 0 {
		params.MaxOutputTokens = schemas.Ptr(int(config.MaxOutputTokens))
	}
	if config.MediaResolution != "" {
		params.ExtraParams["media_resolution"] = config.MediaResolution
	}
	if config.ThinkingConfig != nil {
		params.Reasoning = &schemas.ResponsesParametersReasoning{}
		if strings.Contains(r.Model, "openai") {
			params.Reasoning.Summary = schemas.Ptr("auto")
		}
		if config.ThinkingConfig.IncludeThoughts != nil && !*config.ThinkingConfig.IncludeThoughts {
			params.Reasoning.Summary = schemas.Ptr("none")
		}

		// Determine max tokens for conversions
		maxTokens := providerUtils.GetMaxOutputTokensOrDefault(provider, capModel, DefaultCompletionMaxTokens)
		if config.MaxOutputTokens > 0 {
			maxTokens = int(config.MaxOutputTokens)
		}
		budgetRange := getThinkingBudgetRange(schemas.ResolveModelCaps(provider, capModel), maxTokens)

		// Priority: Budget first (if present), then Level
		if config.ThinkingConfig.ThinkingBudget != nil {
			// Budget is set - use it directly
			budget := int(*config.ThinkingConfig.ThinkingBudget)
			params.Reasoning.MaxTokens = schemas.Ptr(budget)

			// Also provide effort for compatibility
			effort := providerUtils.GetReasoningEffortFromBudgetTokens(budget, budgetRange.Min, budgetRange.Max)
			params.Reasoning.Effort = schemas.Ptr(effort)

			// Handle special cases
			switch budget {
			case 0:
				params.Reasoning.Effort = schemas.Ptr("none")
			case DynamicReasoningBudget:
				params.Reasoning.Effort = schemas.Ptr("medium") // dynamic
			}
		} else if config.ThinkingConfig.ThinkingLevel != nil && *config.ThinkingConfig.ThinkingLevel != "" {
			// Level is set (only on 3.0+) - convert to effort and budget
			level := *config.ThinkingConfig.ThinkingLevel
			var effort string

			switch strings.ToLower(level) {
			case "minimal":
				effort = "minimal"
			case "low":
				effort = "low"
			case "medium":
				effort = "medium"
			case "high":
				effort = "high"
			default:
				effort = "medium"
			}

			params.Reasoning.Effort = schemas.Ptr(effort)
		}
	}
	if config.CandidateCount > 0 {
		params.ExtraParams["candidate_count"] = config.CandidateCount
	}
	if len(config.StopSequences) > 0 {
		params.ExtraParams["stop_sequences"] = config.StopSequences
	}
	if config.PresencePenalty != nil {
		params.ExtraParams["presence_penalty"] = config.PresencePenalty
	}
	if config.FrequencyPenalty != nil {
		params.ExtraParams["frequency_penalty"] = config.FrequencyPenalty
	}
	if config.Seed != nil {
		params.ExtraParams["seed"] = int(*config.Seed)
	}
	if config.ResponseMIMEType != "" {
		switch config.ResponseMIMEType {
		case "application/json":
			params.Text = buildOpenAIResponseFormat(config.ResponseJSONSchema, config.ResponseSchema)
		case "text/plain":
			params.Text = &schemas.ResponsesTextConfig{
				Format: &schemas.ResponsesTextConfigFormat{
					Type: "text",
				},
			}
		}
	}
	if config.ResponseSchema != nil {
		params.ExtraParams["response_schema"] = config.ResponseSchema
	}
	if config.ResponseJSONSchema != nil {
		params.ExtraParams["response_json_schema"] = config.ResponseJSONSchema
	}
	if config.ResponseLogprobs {
		params.ExtraParams["response_logprobs"] = config.ResponseLogprobs
	}
	return params
}

// mapGeminiServiceTierToBifrost converts a Gemini ServiceTier to an OpenAI-compatible BifrostServiceTier.
func mapGeminiServiceTierToBifrost(tier ServiceTier) schemas.BifrostServiceTier {
	switch tier {
	case ServiceTierStandard:
		return schemas.BifrostServiceTierDefault
	case ServiceTierFlex:
		return schemas.BifrostServiceTierFlex
	case ServiceTierPriority:
		return schemas.BifrostServiceTierPriority
	default:
		return schemas.BifrostServiceTierAuto
	}
}

// mapGeminiTrafficTypeToBifrost converts a Vertex AI usageMetadata.trafficType to a BifrostServiceTier.
// Returns nil for empty or unrecognised values.
func mapGeminiTrafficTypeToBifrost(trafficType TrafficType) *schemas.BifrostServiceTier {
	var tier schemas.BifrostServiceTier
	switch trafficType {
	case TrafficTypeOnDemand:
		tier = schemas.BifrostServiceTierDefault
	case TrafficTypeOnDemandPriority:
		tier = schemas.BifrostServiceTierPriority
	case TrafficTypeOnDemandFlex:
		tier = schemas.BifrostServiceTierFlex
	case TrafficTypeProvisionedThroughput:
		tier = schemas.BifrostServiceTierProvisioned
	default:
		return nil
	}
	return &tier
}

// mapBifrostServiceTierToVertexTrafficType converts a BifrostServiceTier to a Vertex AI trafficType string.
// Returns "" for auto (unresolved) since the actual traffic type cannot be determined.
func mapBifrostServiceTierToVertexTrafficType(tier schemas.BifrostServiceTier) TrafficType {
	switch tier {
	case schemas.BifrostServiceTierDefault:
		return TrafficTypeOnDemand
	case schemas.BifrostServiceTierPriority:
		return TrafficTypeOnDemandPriority
	case schemas.BifrostServiceTierFlex:
		return TrafficTypeOnDemandFlex
	case schemas.BifrostServiceTierProvisioned:
		return TrafficTypeProvisionedThroughput
	default:
		return ""
	}
}

// convertSchemaToFunctionParameters converts genai.Schema to schemas.FunctionParameters
func convertSchemaToFunctionParameters(schema *Schema) schemas.ToolFunctionParameters {
	params := schemas.ToolFunctionParameters{
		Type: strings.ToLower(string(schema.Type)),
	}

	if schema.Description != "" {
		params.Description = &schema.Description
	}

	if len(schema.Required) > 0 {
		params.Required = schema.Required
	}

	if len(schema.Properties) > 0 {
		params.Properties = convertSchemaToMap(schema)
	}

	if len(schema.Enum) > 0 {
		params.Enum = schema.Enum
	}

	// Array schema fields
	if schema.Items != nil {
		params.Items = convertSchemaToOrderedMap(schema.Items)
	}
	if schema.MinItems != nil {
		params.MinItems = schema.MinItems
	}
	if schema.MaxItems != nil {
		params.MaxItems = schema.MaxItems
	}

	// Composition fields (anyOf)
	if len(schema.AnyOf) > 0 {
		anyOf := make([]schemas.OrderedMap, len(schema.AnyOf))
		for i, s := range schema.AnyOf {
			anyOf[i] = *convertSchemaToOrderedMap(s)
		}
		params.AnyOf = anyOf
	}

	// String validation fields
	if schema.Format != "" {
		params.Format = &schema.Format
	}
	if schema.Pattern != "" {
		params.Pattern = &schema.Pattern
	}
	if schema.MinLength != nil {
		params.MinLength = schema.MinLength
	}
	if schema.MaxLength != nil {
		params.MaxLength = schema.MaxLength
	}

	// Number validation fields
	if schema.Minimum != nil {
		params.Minimum = schema.Minimum
	}
	if schema.Maximum != nil {
		params.Maximum = schema.Maximum
	}

	// Misc fields
	if schema.Title != "" {
		params.Title = &schema.Title
	}
	if schema.Default != nil {
		params.Default = schema.Default
	}
	if schema.Nullable != nil {
		params.Nullable = schema.Nullable
	}

	return params
}

// convertSchemaToOrderedMap converts a Gemini Schema to an OrderedMap
func convertSchemaToOrderedMap(schema *Schema) *schemas.OrderedMap {
	if schema == nil {
		return schemas.NewOrderedMap()
	}

	result := schemas.NewOrderedMap()

	if schema.Type != "" {
		result.Set("type", strings.ToLower(string(schema.Type)))
	}
	if schema.Description != "" {
		result.Set("description", schema.Description)
	}
	if len(schema.Enum) > 0 {
		result.Set("enum", schema.Enum)
	}
	if len(schema.Required) > 0 {
		result.Set("required", schema.Required)
	}
	if len(schema.Properties) > 0 {
		props := make(map[string]interface{})
		for k, v := range schema.Properties {
			props[k] = convertSchemaToOrderedMap(v)
		}
		result.Set("properties", props)
	}
	if schema.Items != nil {
		result.Set("items", convertSchemaToOrderedMap(schema.Items))
	}
	if len(schema.AnyOf) > 0 {
		anyOf := make([]interface{}, len(schema.AnyOf))
		for i, s := range schema.AnyOf {
			anyOf[i] = convertSchemaToOrderedMap(s)
		}
		result.Set("anyOf", anyOf)
	}
	if schema.Format != "" {
		result.Set("format", schema.Format)
	}
	if schema.Pattern != "" {
		result.Set("pattern", schema.Pattern)
	}
	if schema.MinLength != nil {
		result.Set("minLength", *schema.MinLength)
	}
	if schema.MaxLength != nil {
		result.Set("maxLength", *schema.MaxLength)
	}
	if schema.MinItems != nil {
		result.Set("minItems", *schema.MinItems)
	}
	if schema.MaxItems != nil {
		result.Set("maxItems", *schema.MaxItems)
	}
	if schema.MinProperties != nil {
		result.Set("minProperties", *schema.MinProperties)
	}
	if schema.MaxProperties != nil {
		result.Set("maxProperties", *schema.MaxProperties)
	}
	if schema.Minimum != nil {
		result.Set("minimum", *schema.Minimum)
	}
	if schema.Maximum != nil {
		result.Set("maximum", *schema.Maximum)
	}
	if schema.Title != "" {
		result.Set("title", schema.Title)
	}
	if schema.Default != nil {
		result.Set("default", schema.Default)
	}
	if schema.Nullable != nil {
		result.Set("nullable", *schema.Nullable)
	}

	return result
}

func convertSchemaToMap(schema *Schema) *schemas.OrderedMap {
	// Convert map[string]*Schema to map[string]interface{} using JSON marshaling
	data, err := providerUtils.MarshalSorted(schema.Properties)
	if err != nil {
		return schemas.NewOrderedMap()
	}

	var properties map[string]interface{}
	if err := sonic.Unmarshal(data, &properties); err != nil {
		return schemas.NewOrderedMap()
	}

	result := convertTypeToLowerCase(properties)

	// Type assert back to map[string]interface{}
	if resultMap, ok := result.(map[string]interface{}); ok {
		return schemas.OrderedMapFromMap(resultMap)
	}
	return schemas.NewOrderedMap()
}

// convertTypeToLowerCase recursively converts all 'type' fields to lowercase in a schema
func convertTypeToLowerCase(schema interface{}) interface{} {
	switch v := schema.(type) {
	case map[string]interface{}:
		// Process map
		newMap := make(map[string]interface{})
		for key, value := range v {
			if key == "type" {
				// Convert type field to lowercase if it's a string
				if strValue, ok := value.(string); ok {
					newMap[key] = strings.ToLower(strValue)
				} else {
					newMap[key] = value
				}
			} else {
				// Recursively process other fields
				newMap[key] = convertTypeToLowerCase(value)
			}
		}
		return newMap
	case []interface{}:
		// Process array
		newSlice := make([]interface{}, len(v))
		for i, item := range v {
			newSlice[i] = convertTypeToLowerCase(item)
		}
		return newSlice
	default:
		// Return primitive values as-is (strings, numbers, booleans, etc.)
		return v
	}
}

// isImageMimeType checks if a MIME type represents an image format
func isImageMimeType(mimeType string) bool {
	if mimeType == "" {
		return false
	}

	// Convert to lowercase for case-insensitive comparison
	mimeType = strings.ToLower(mimeType)

	// Remove any parameters (e.g., "image/jpeg; charset=utf-8" -> "image/jpeg")
	if idx := strings.Index(mimeType, ";"); idx != -1 {
		mimeType = strings.TrimSpace(mimeType[:idx])
	}

	// If it starts with "image/", it's an image
	if strings.HasPrefix(mimeType, "image/") {
		return true
	}

	// Check for common image formats that might not have the "image/" prefix
	commonImageTypes := []string{
		"jpeg",
		"jpg",
		"png",
		"gif",
		"webp",
		"bmp",
		"svg",
		"tiff",
		"ico",
		"avif",
	}

	// Check if the mimeType contains any of the common image type strings
	for _, imageType := range commonImageTypes {
		if strings.Contains(mimeType, imageType) {
			return true
		}
	}

	return false
}

// convertFileDataToBytes converts file data (data URL or base64) to raw bytes for Gemini API.
// Returns the bytes and an extracted mime type (if found in data URL).
func convertFileDataToBytes(fileData string) ([]byte, string) {
	var dataBytes []byte
	var mimeType string

	// Check if it's a data URL (e.g., "data:application/pdf;base64,...")
	if strings.HasPrefix(fileData, "data:") {
		urlInfo := schemas.ExtractURLTypeInfo(fileData)

		if urlInfo.DataURLWithoutPrefix != nil {
			// Decode the base64 content
			decoded, err := base64.StdEncoding.DecodeString(*urlInfo.DataURLWithoutPrefix)
			if err == nil {
				dataBytes = decoded
				if urlInfo.MediaType != nil {
					mimeType = *urlInfo.MediaType
				}
			}
		}
	} else {
		// Try to decode as plain base64
		decoded, err := base64.StdEncoding.DecodeString(fileData)
		if err == nil {
			dataBytes = decoded
		} else {
			// Not base64 - treat as plain text
			dataBytes = []byte(fileData)
		}
	}

	return dataBytes, mimeType
}

var (
	// Maps Gemini finish reasons to Bifrost format
	geminiFinishReasonToBifrost = map[FinishReason]string{
		FinishReasonStop:                    "stop",
		FinishReasonMaxTokens:               "length",
		FinishReasonSafety:                  "content_filter",
		FinishReasonRecitation:              "content_filter",
		FinishReasonLanguage:                "content_filter",
		FinishReasonOther:                   "stop",
		FinishReasonBlocklist:               "content_filter",
		FinishReasonProhibitedContent:       "content_filter",
		FinishReasonSPII:                    "content_filter",
		FinishReasonMalformedFunctionCall:   "stop",
		FinishReasonImageSafety:             "content_filter",
		FinishReasonImageProhibitedContent:  "content_filter",
		FinishReasonImageOther:              "stop",
		FinishReasonNoImage:                 "stop",
		FinishReasonImageRecitation:         "content_filter",
		FinishReasonUnexpectedToolCall:      "stop",
		FinishReasonTooManyToolCalls:        "stop",
		FinishReasonMissingThoughtSignature: "stop",
		FinishReasonMalformedResponse:       "stop",
		FinishReasonContinuation:            "continuation",
	}

	// Maps Bifrost canonical finish reasons back to the most representative Gemini finish reason
	bifrostToGeminiFinishReason = map[string]FinishReason{
		"stop":           FinishReasonStop,
		"length":         FinishReasonMaxTokens,
		"content_filter": FinishReasonSafety,
		"tool_calls":     FinishReasonStop,
		"continuation":   FinishReasonContinuation,
	}
)

// ConvertGeminiFinishReasonToBifrost converts Gemini finish reasons to Bifrost format
func ConvertGeminiFinishReasonToBifrost(providerReason FinishReason) string {
	if bifrostReason, ok := geminiFinishReasonToBifrost[providerReason]; ok {
		return bifrostReason
	}
	return string(providerReason)
}

// MalformedOutputError returns a retryable error when the first candidate ended with
// MALFORMED_FUNCTION_CALL or MALFORMED_RESPONSE, and nil otherwise. Gemini uses these
// when the model produced output it could not encode, typically a broken tool call,
// so the candidate carries nothing usable. The finish reason map above renders them
// as "stop", which a caller sees as a successful, empty turn: an agent client then
// ends its turn mid-task. Failing with a 502 instead lets the retry loop and any
// configured fallbacks treat it like the transient upstream failure it is.
func (response *GenerateContentResponse) MalformedOutputError() *schemas.BifrostError {
	if response == nil || len(response.Candidates) == 0 || response.Candidates[0] == nil {
		return nil
	}
	reason := response.Candidates[0].FinishReason
	if reason != FinishReasonMalformedFunctionCall && reason != FinishReasonMalformedResponse {
		return nil
	}
	message := "gemini returned " + string(reason) + " with no usable output"
	if finishMessage := response.Candidates[0].FinishMessage; finishMessage != "" {
		message += ": " + finishMessage
	}
	return providerUtils.NewProviderAPIError(message, nil, fasthttp.StatusBadGateway, schemas.Ptr(strings.ToLower(string(reason))), nil)
}

// geminiResponsesStatus derives the Responses status and incomplete_details from a
// stop reason already converted by ConvertGeminiFinishReasonToBifrost. Error finish
// reasons are handled by the callers (status "failed") before this is consulted.
func geminiResponsesStatus(stopReason string) (*string, *schemas.ResponsesResponseIncompleteDetails) {
	status, details, mapped := schemas.ResponsesStatusFromFinishReason(stopReason)
	if !mapped {
		// A finish reason with no Responses equivalent is not a confirmed clean finish.
		return schemas.Ptr(schemas.ResponsesResponseStatusIncomplete), nil
	}
	return &status, details
}

// geminiToolTurnStopReason converts finishReason, reporting tool_calls for a turn that hands
// the caller a tool call. Gemini has no tool finish reason and ends such a turn with STOP, as
// the chat conversion also handles. Only a clean STOP qualifies: error reasons such as
// MALFORMED_FUNCTION_CALL also convert to "stop" but can leave a half-streamed call in output.
// Gemini's only tool_search_call is the caller's client tool_search.
func geminiToolTurnStopReason(finishReason FinishReason, output []schemas.ResponsesMessage) string {
	stopReason := ConvertGeminiFinishReasonToBifrost(finishReason)
	if finishReason != FinishReasonStop {
		return stopReason
	}
	for i := range output {
		if t := output[i].Type; t != nil && (*t == schemas.ResponsesMessageTypeFunctionCall || *t == schemas.ResponsesMessageTypeToolSearchCall) {
			return string(schemas.BifrostFinishReasonToolCalls)
		}
	}
	return stopReason
}

// promptBlockError returns the Responses error for a prompt Gemini refused before generating
// (promptFeedback.blockReason set, no candidates), or nil when the prompt was not blocked.
// invalid_prompt is OpenAI's ResponseError code for a refused prompt.
func (response *GenerateContentResponse) promptBlockError() *schemas.ResponsesResponseError {
	feedback := response.PromptFeedback
	if feedback == nil || len(response.Candidates) > 0 || feedback.BlockReason == "" || feedback.BlockReason == "BLOCK_REASON_UNSPECIFIED" {
		return nil
	}
	message := feedback.BlockReasonMessage
	if message == "" {
		message = feedback.BlockReason
	}
	return &schemas.ResponsesResponseError{
		Code:    "invalid_prompt",
		Message: message,
	}
}

// ConvertBifrostFinishReasonToGemini converts Bifrost canonical finish reasons back to Gemini format.
func ConvertBifrostFinishReasonToGemini(bifrostReason string) FinishReason {
	if geminiReason, ok := bifrostToGeminiFinishReason[bifrostReason]; ok {
		return geminiReason
	}
	return FinishReasonStop
}

// ConvertGeminiUsageMetadataToChatUsage converts Gemini usage metadata to Bifrost chat LLM usage
func ConvertGeminiUsageMetadataToChatUsage(metadata *GenerateContentResponseUsageMetadata) *schemas.BifrostLLMUsage {
	if metadata == nil {
		return nil
	}

	usage := &schemas.BifrostLLMUsage{
		PromptTokens:     int(metadata.PromptTokenCount),
		CompletionTokens: int(metadata.CandidatesTokenCount),
		TotalTokens:      int(metadata.TotalTokenCount),
	}

	// Process prompt token details (modality breakdown + cached tokens)
	if len(metadata.PromptTokensDetails) > 0 || metadata.CachedContentTokenCount > 0 {
		if usage.PromptTokensDetails == nil {
			usage.PromptTokensDetails = &schemas.ChatPromptTokensDetails{}
		}

		// Map modality breakdowns from PromptTokensDetails
		for _, detail := range metadata.PromptTokensDetails {
			switch detail.Modality {
			case ModalityText:
				usage.PromptTokensDetails.TextTokens = int(detail.TokenCount)
			case ModalityAudio:
				usage.PromptTokensDetails.AudioTokens = int(detail.TokenCount)
			case ModalityImage:
				usage.PromptTokensDetails.ImageTokens = int(detail.TokenCount)
			}
		}

		// Add cached tokens if present
		if metadata.CachedContentTokenCount > 0 {
			usage.PromptTokensDetails.CachedReadTokens = int(metadata.CachedContentTokenCount)
		}
	}

	// Process completion token details (modality breakdown + reasoning tokens)
	if len(metadata.CandidatesTokensDetails) > 0 || metadata.ThoughtsTokenCount > 0 {
		if usage.CompletionTokensDetails == nil {
			usage.CompletionTokensDetails = &schemas.ChatCompletionTokensDetails{}
		}

		// Map modality breakdowns from CandidatesTokensDetails
		for _, detail := range metadata.CandidatesTokensDetails {
			switch detail.Modality {
			case ModalityText:
				usage.CompletionTokensDetails.TextTokens = int(detail.TokenCount)
			case ModalityAudio:
				usage.CompletionTokensDetails.AudioTokens = int(detail.TokenCount)
			case ModalityImage:
				usage.CompletionTokensDetails.ImageTokens = schemas.Ptr(int(detail.TokenCount))
			}
		}

		// Add reasoning tokens if present
		if metadata.ThoughtsTokenCount > 0 {
			usage.CompletionTokensDetails.ReasoningTokens = int(metadata.ThoughtsTokenCount)
			usage.CompletionTokens = usage.CompletionTokens + int(metadata.ThoughtsTokenCount)
		}
	}

	return usage
}

// convertGeminiUsageMetadataToSpeechUsage converts Gemini usage metadata to Bifrost speech usage
func convertGeminiUsageMetadataToSpeechUsage(metadata *GenerateContentResponseUsageMetadata) *schemas.SpeechUsage {
	if metadata == nil {
		return nil
	}

	usage := &schemas.SpeechUsage{
		InputTokens:  int(metadata.PromptTokenCount),
		OutputTokens: int(metadata.CandidatesTokenCount),
		TotalTokens:  int(metadata.TotalTokenCount),
	}

	// Process input token details (modality breakdown for audio+text)
	if len(metadata.PromptTokensDetails) > 0 {
		inputDetails := &schemas.SpeechUsageInputTokenDetails{}
		for _, detail := range metadata.PromptTokensDetails {
			switch detail.Modality {
			case ModalityText:
				inputDetails.TextTokens = int(detail.TokenCount)
			case ModalityAudio:
				inputDetails.AudioTokens = int(detail.TokenCount)
			}
		}
		usage.InputTokenDetails = inputDetails
	}

	return usage
}

// convertBifrostSpeechUsageToGeminiUsageMetadata converts Bifrost speech usage to Gemini usage metadata
func convertBifrostSpeechUsageToGeminiUsageMetadata(usage *schemas.SpeechUsage) *GenerateContentResponseUsageMetadata {
	if usage == nil {
		return nil
	}

	metadata := &GenerateContentResponseUsageMetadata{
		PromptTokenCount:     int32(usage.InputTokens),
		CandidatesTokenCount: int32(usage.OutputTokens),
		TotalTokenCount:      int32(usage.TotalTokens),
	}

	// Process input token details to PromptTokensDetails
	if usage.InputTokenDetails != nil {
		if usage.InputTokenDetails.TextTokens > 0 {
			metadata.PromptTokensDetails = append(metadata.PromptTokensDetails, &ModalityTokenCount{
				Modality:   ModalityText,
				TokenCount: int32(usage.InputTokenDetails.TextTokens),
			})
		}
		if usage.InputTokenDetails.AudioTokens > 0 {
			metadata.PromptTokensDetails = append(metadata.PromptTokensDetails, &ModalityTokenCount{
				Modality:   ModalityAudio,
				TokenCount: int32(usage.InputTokenDetails.AudioTokens),
			})
		}
	}

	return metadata
}

// convertGeminiUsageMetadataToTranscriptionUsage converts Gemini usage metadata to Bifrost transcription usage
func convertGeminiUsageMetadataToTranscriptionUsage(metadata *GenerateContentResponseUsageMetadata) *schemas.TranscriptionUsage {
	if metadata == nil {
		return nil
	}

	usage := &schemas.TranscriptionUsage{
		Type:         "tokens",
		InputTokens:  schemas.Ptr(int(metadata.PromptTokenCount)),
		OutputTokens: schemas.Ptr(int(metadata.CandidatesTokenCount)),
		TotalTokens:  schemas.Ptr(int(metadata.TotalTokenCount)),
	}

	// Process input token details (modality breakdown for audio+text)
	if len(metadata.PromptTokensDetails) > 0 {
		inputDetails := &schemas.TranscriptionUsageInputTokenDetails{}
		for _, detail := range metadata.PromptTokensDetails {
			switch detail.Modality {
			case ModalityText:
				inputDetails.TextTokens = int(detail.TokenCount)
			case ModalityAudio:
				inputDetails.AudioTokens = int(detail.TokenCount)
			}
		}
		usage.InputTokenDetails = inputDetails
	}

	return usage
}

// convertBifrostTranscriptionUsageToGeminiUsageMetadata converts Bifrost transcription usage to Gemini usage metadata
func convertBifrostTranscriptionUsageToGeminiUsageMetadata(usage *schemas.TranscriptionUsage) *GenerateContentResponseUsageMetadata {
	if usage == nil {
		return nil
	}

	metadata := &GenerateContentResponseUsageMetadata{}

	if usage.InputTokens != nil {
		metadata.PromptTokenCount = int32(*usage.InputTokens)
	}
	if usage.OutputTokens != nil {
		metadata.CandidatesTokenCount = int32(*usage.OutputTokens)
	}
	if usage.TotalTokens != nil {
		metadata.TotalTokenCount = int32(*usage.TotalTokens)
	}

	// Process input token details to PromptTokensDetails
	if usage.InputTokenDetails != nil {
		if usage.InputTokenDetails.TextTokens > 0 {
			metadata.PromptTokensDetails = append(metadata.PromptTokensDetails, &ModalityTokenCount{
				Modality:   ModalityText,
				TokenCount: int32(usage.InputTokenDetails.TextTokens),
			})
		}
		if usage.InputTokenDetails.AudioTokens > 0 {
			metadata.PromptTokensDetails = append(metadata.PromptTokensDetails, &ModalityTokenCount{
				Modality:   ModalityAudio,
				TokenCount: int32(usage.InputTokenDetails.AudioTokens),
			})
		}
	}

	return metadata
}

// convertGeminiUsageMetadataToImageUsage converts Gemini usage metadata to Bifrost image usage
func convertGeminiUsageMetadataToImageUsage(metadata *GenerateContentResponseUsageMetadata) *schemas.ImageUsage {
	if metadata == nil {
		return nil
	}

	usage := &schemas.ImageUsage{
		InputTokens:  int(metadata.PromptTokenCount),
		OutputTokens: int(metadata.CandidatesTokenCount),
		TotalTokens:  int(metadata.TotalTokenCount),
	}

	// Process input token details (modality breakdown)
	if len(metadata.PromptTokensDetails) > 0 {
		inputDetails := &schemas.ImageTokenDetails{}
		for _, detail := range metadata.PromptTokensDetails {
			switch detail.Modality {
			case ModalityText:
				inputDetails.TextTokens = int(detail.TokenCount)
			case ModalityImage:
				inputDetails.ImageTokens = int(detail.TokenCount)
			}
		}
		usage.InputTokensDetails = inputDetails
	}

	// Process output token details (modality breakdown)
	if len(metadata.CandidatesTokensDetails) > 0 {
		outputDetails := &schemas.ImageTokenDetails{}
		for _, detail := range metadata.CandidatesTokensDetails {
			switch detail.Modality {
			case ModalityText:
				outputDetails.TextTokens = int(detail.TokenCount)
			case ModalityImage:
				outputDetails.ImageTokens = int(detail.TokenCount)
			}
		}
		usage.OutputTokensDetails = outputDetails
	}

	// thoughtsTokenCount sits outside candidatesTokenCount; fold it into output like the chat and responses converters
	if metadata.ThoughtsTokenCount > 0 {
		if usage.OutputTokensDetails == nil {
			usage.OutputTokensDetails = &schemas.ImageTokenDetails{}
		}
		usage.OutputTokensDetails.ReasoningTokens = int(metadata.ThoughtsTokenCount)
		usage.OutputTokens += int(metadata.ThoughtsTokenCount)
	}

	return usage
}

// convertBifrostImageUsageToGeminiUsageMetadata converts Bifrost image usage to Gemini usage metadata
func convertBifrostImageUsageToGeminiUsageMetadata(usage *schemas.ImageUsage) *GenerateContentResponseUsageMetadata {
	if usage == nil {
		return nil
	}

	metadata := &GenerateContentResponseUsageMetadata{
		PromptTokenCount:     int32(usage.InputTokens),
		CandidatesTokenCount: int32(usage.OutputTokens),
		TotalTokenCount:      int32(usage.TotalTokens),
	}
	if usage.OutputTokensDetails != nil && usage.OutputTokensDetails.ReasoningTokens > 0 {
		metadata.ThoughtsTokenCount = int32(usage.OutputTokensDetails.ReasoningTokens)
		metadata.CandidatesTokenCount -= metadata.ThoughtsTokenCount
	}

	// Process input token details to PromptTokensDetails
	if usage.InputTokensDetails != nil {
		if usage.InputTokensDetails.TextTokens > 0 {
			metadata.PromptTokensDetails = append(metadata.PromptTokensDetails, &ModalityTokenCount{
				Modality:   ModalityText,
				TokenCount: int32(usage.InputTokensDetails.TextTokens),
			})
		}
		if usage.InputTokensDetails.ImageTokens > 0 {
			metadata.PromptTokensDetails = append(metadata.PromptTokensDetails, &ModalityTokenCount{
				Modality:   ModalityImage,
				TokenCount: int32(usage.InputTokensDetails.ImageTokens),
			})
		}
	}

	// Process output token details to CandidatesTokensDetails
	if usage.OutputTokensDetails != nil {
		if usage.OutputTokensDetails.TextTokens > 0 {
			metadata.CandidatesTokensDetails = append(metadata.CandidatesTokensDetails, &ModalityTokenCount{
				Modality:   ModalityText,
				TokenCount: int32(usage.OutputTokensDetails.TextTokens),
			})
		}
		if usage.OutputTokensDetails.ImageTokens > 0 {
			metadata.CandidatesTokensDetails = append(metadata.CandidatesTokensDetails, &ModalityTokenCount{
				Modality:   ModalityImage,
				TokenCount: int32(usage.OutputTokensDetails.ImageTokens),
			})
		}
	}

	return metadata
}

// ConvertGeminiUsageMetadataToResponsesUsage converts Gemini usage metadata to Bifrost responses usage
func ConvertGeminiUsageMetadataToResponsesUsage(metadata *GenerateContentResponseUsageMetadata) *schemas.ResponsesResponseUsage {
	if metadata == nil {
		return nil
	}

	usage := &schemas.ResponsesResponseUsage{
		TotalTokens:         int(metadata.TotalTokenCount),
		InputTokens:         int(metadata.PromptTokenCount),
		OutputTokens:        int(metadata.CandidatesTokenCount),
		OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{},
		InputTokensDetails:  &schemas.ResponsesResponseInputTokens{},
	}

	// Process input token details (modality breakdown + cached tokens)
	if len(metadata.PromptTokensDetails) > 0 {
		for _, detail := range metadata.PromptTokensDetails {
			switch detail.Modality {
			case ModalityText:
				usage.InputTokensDetails.TextTokens = int(detail.TokenCount)
			case ModalityAudio:
				usage.InputTokensDetails.AudioTokens = int(detail.TokenCount)
			case ModalityImage:
				usage.InputTokensDetails.ImageTokens = int(detail.TokenCount)
			}
		}
	}

	// Add cached tokens if present
	if metadata.CachedContentTokenCount > 0 {
		usage.InputTokensDetails.CachedReadTokens = int(metadata.CachedContentTokenCount)
	}

	// Process output token details (modality breakdown + reasoning tokens)
	if len(metadata.CandidatesTokensDetails) > 0 {
		for _, detail := range metadata.CandidatesTokensDetails {
			switch detail.Modality {
			case ModalityText:
				usage.OutputTokensDetails.TextTokens = int(detail.TokenCount)
			case ModalityAudio:
				usage.OutputTokensDetails.AudioTokens = int(detail.TokenCount)
			case ModalityImage:
				usage.OutputTokensDetails.ImageTokens = schemas.Ptr(int(detail.TokenCount))
			}
		}
	}

	// Add reasoning tokens if present
	if metadata.ThoughtsTokenCount > 0 {
		usage.OutputTokensDetails.ReasoningTokens = int(metadata.ThoughtsTokenCount)
		usage.OutputTokens = usage.OutputTokens + int(metadata.ThoughtsTokenCount)
	}

	return usage
}

func ConvertBifrostResponsesUsageToGeminiUsageMetadata(usage *schemas.ResponsesResponseUsage) *GenerateContentResponseUsageMetadata {
	if usage == nil {
		return nil
	}
	metadata := &GenerateContentResponseUsageMetadata{
		PromptTokenCount:     int32(usage.InputTokens),
		CandidatesTokenCount: int32(usage.OutputTokens),
		TotalTokenCount:      int32(usage.TotalTokens),
	}
	if usage.OutputTokensDetails != nil {
		metadata.ThoughtsTokenCount = int32(usage.OutputTokensDetails.ReasoningTokens)
		metadata.CandidatesTokenCount = metadata.CandidatesTokenCount - metadata.ThoughtsTokenCount
	}

	promptTokensDetails := make([]*ModalityTokenCount, 0)
	candidatesTokensDetails := make([]*ModalityTokenCount, 0)

	if usage.InputTokensDetails != nil {
		if usage.InputTokensDetails.CachedReadTokens > 0 {
			metadata.CachedContentTokenCount = int32(usage.InputTokensDetails.CachedReadTokens)
		}
		promptTokensDetails = append(promptTokensDetails, &ModalityTokenCount{
			Modality:   ModalityText,
			TokenCount: int32(usage.InputTokensDetails.TextTokens),
		})
		if usage.InputTokensDetails.AudioTokens > 0 {
			promptTokensDetails = append(promptTokensDetails, &ModalityTokenCount{
				Modality:   ModalityAudio,
				TokenCount: int32(usage.InputTokensDetails.AudioTokens),
			})
		}
		if usage.InputTokensDetails.ImageTokens > 0 {
			promptTokensDetails = append(promptTokensDetails, &ModalityTokenCount{
				Modality:   ModalityImage,
				TokenCount: int32(usage.InputTokensDetails.ImageTokens),
			})
		}
	}
	metadata.PromptTokensDetails = promptTokensDetails
	if usage.OutputTokensDetails != nil {
		candidatesTokensDetails = append(candidatesTokensDetails, &ModalityTokenCount{
			Modality:   ModalityText,
			TokenCount: int32(usage.OutputTokensDetails.TextTokens),
		})
		if usage.OutputTokensDetails.AudioTokens > 0 {
			candidatesTokensDetails = append(candidatesTokensDetails, &ModalityTokenCount{
				Modality:   ModalityAudio,
				TokenCount: int32(usage.OutputTokensDetails.AudioTokens),
			})
		}
		if usage.OutputTokensDetails.ImageTokens != nil && *usage.OutputTokensDetails.ImageTokens > 0 {
			candidatesTokensDetails = append(candidatesTokensDetails, &ModalityTokenCount{
				Modality:   ModalityImage,
				TokenCount: int32(*usage.OutputTokensDetails.ImageTokens),
			})
		}
	}
	metadata.CandidatesTokensDetails = candidatesTokensDetails
	return metadata
}

// toGeminiSeed narrows a caller-supplied seed to the int32 Gemini accepts, refusing
// out-of-range values as a caller error instead of letting them wrap around.
func toGeminiSeed(seed int) (*int32, error) {
	if seed < math.MinInt32 || seed > math.MaxInt32 {
		return nil, providerUtils.InvalidRequestErrorf("seed must be between %d and %d for Gemini generationConfig.seed, got %d", math.MinInt32, math.MaxInt32, seed)
	}
	return schemas.Ptr(int32(seed)), nil
}

// convertParamsToGenerationConfig converts Bifrost parameters to Gemini GenerationConfig
func convertParamsToGenerationConfig(params *schemas.ChatParameters, responseModalities []string, provider schemas.ModelProvider, model string) (GenerationConfig, error) {
	config := GenerationConfig{}

	// Add response modalities if specified
	if len(responseModalities) > 0 {
		var modalities []Modality
		for _, mod := range responseModalities {
			modalities = append(modalities, Modality(mod))
		}
		config.ResponseModalities = modalities
	}

	// Map standard parameters
	if params.N != nil {
		if *params.N < 1 || *params.N > math.MaxInt32 {
			return config, fmt.Errorf("n must be between 1 and %d for Gemini candidateCount, got %d", math.MaxInt32, *params.N)
		}
		config.CandidateCount = int32(*params.N)
	}
	if params.Stop != nil {
		config.StopSequences = params.Stop
	}
	if params.Seed != nil {
		seed, err := toGeminiSeed(*params.Seed)
		if err != nil {
			return config, err
		}
		config.Seed = seed
	}
	if params.MaxCompletionTokens != nil {
		config.MaxOutputTokens = int32(*params.MaxCompletionTokens)
	}
	if params.Temperature != nil {
		temp := float64(*params.Temperature)
		config.Temperature = &temp
	}
	if params.TopP != nil {
		topP := float64(*params.TopP)
		config.TopP = &topP
	}
	if params.PresencePenalty != nil {
		penalty := float64(*params.PresencePenalty)
		config.PresencePenalty = &penalty
	}
	if params.FrequencyPenalty != nil {
		penalty := float64(*params.FrequencyPenalty)
		config.FrequencyPenalty = &penalty
	}
	// Only set ThinkingConfig if the model actually supports thinking
	caps := schemas.ResolveModelCaps(provider, model)
	if params.Reasoning != nil && caps.SupportsReasoning(defaultSupportsReasoning(model)) {
		includeThoughts := params.Reasoning.Summary == nil || *params.Reasoning.Summary != "none"
		config.ThinkingConfig = &GenerationConfigThinkingConfig{
			IncludeThoughts: schemas.Ptr(includeThoughts),
		}

		hasMaxTokens := params.Reasoning.MaxTokens != nil
		hasEffort := params.Reasoning.Effort != nil
		supportsLevel := caps.SupportsReasoningEffort(isGemini3Plus(model)) // thinkingLevel vs thinkingBudget

		// PRIORITY RULE: If both max_tokens and effort are present, use ONLY max_tokens (budget)
		// This ensures we send only thinkingBudget to Gemini, not thinkingLevel

		// Handle "none" effort explicitly (only if max_tokens not present)
		if !hasMaxTokens && hasEffort && *params.Reasoning.Effort == "none" {
			setThinkingBudgetZeroIfSupported(&config, caps)
		} else if hasMaxTokens {
			// User provided max_tokens - use thinkingBudget, or the nearest level on models without one
			// If both max_tokens and effort are present, we ignore effort and use ONLY max_tokens
			if err := applyThinkingBudget(&config, caps, *params.Reasoning.MaxTokens); err != nil {
				return config, err
			}
		} else if hasEffort {
			// User provided effort only (no max_tokens)
			if supportsLevel {
				// Gemini 3.0+ - use thinkingLevel (more native)
				if level := effortToThinkingLevel(caps, *params.Reasoning.Effort); level != "" {
					config.ThinkingConfig.ThinkingLevel = &level
				}
			} else {
				maxTokens := providerUtils.GetMaxOutputTokensOrDefault(provider, model, DefaultCompletionMaxTokens)
				if config.MaxOutputTokens > 0 {
					maxTokens = int(config.MaxOutputTokens)
				}
				budgetRange := getThinkingBudgetRange(caps, maxTokens)
				// Gemini < 3.0 - must convert effort to budget
				budgetTokens, err := providerUtils.GetBudgetTokensFromReasoningEffort(
					*params.Reasoning.Effort,
					budgetRange.Min,
					budgetRange.Max,
				)
				if err == nil {
					config.ThinkingConfig.ThinkingBudget = schemas.Ptr(int32(budgetTokens))
				}
			}
		}
	}
	// Handle response_format to response_schema conversion
	if rf, ok := schemas.ParseChatResponseFormat(params.ResponseFormat); ok {
		switch rf.Type {
		case "json_schema":
			// OpenAI Structured Outputs: {"type": "json_schema", "json_schema": {...}}
			if schemaMap := extractSchemaMapFromResponseFormat(params.ResponseFormat); schemaMap != nil {
				config.ResponseMIMEType = "application/json"
				config.ResponseJSONSchema = schemaMap
			}
		case "json_object":
			// Maps to Gemini's responseMimeType without schema
			config.ResponseMIMEType = "application/json"
		}
	}
	if params.ExtraParams != nil {
		if topK, ok := params.ExtraParams["top_k"]; ok {
			if val, success := schemas.SafeExtractInt(topK); success {
				config.TopK = schemas.Ptr(val)
			}
		}
		if responseMimeType, ok := schemas.SafeExtractString(params.ExtraParams["response_mime_type"]); ok {
			config.ResponseMIMEType = responseMimeType
		}
		// Override with explicit response_json_schema if provided in ExtraParams
		if responseJsonSchema, ok := params.ExtraParams["response_json_schema"]; ok {
			config.ResponseJSONSchema = responseJsonSchema
		}
	}
	// Mapping logprobs to generation config
	if params.LogProbs != nil {
		config.ResponseLogprobs = *params.LogProbs
	}
	// Mapping top_logprobs to generation config
	if params.TopLogProbs != nil {
		topLogProbs := *params.TopLogProbs
		if topLogProbs > 20 {
			topLogProbs = 20
		}
		if topLogProbs > 0 {
			config.ResponseLogprobs = true
			config.Logprobs = schemas.Ptr(int32(topLogProbs))
		}
	}
	dropJSONResponseFormatWithToolsIfUnsupported(&config, len(params.Tools) > 0, caps, model)
	return config, nil
}

// dropJSONResponseFormatWithToolsIfUnsupported clears the JSON response format when
// tools ride along on a model that cannot combine them. Gemini 2.5 and earlier reject
// function declarations sent together with responseMimeType "application/json"
// (structured output / JSON mode); the pairing is only supported on Gemini 3.x. Function
// calling is kept working by dropping the JSON response-format hint for older models.
// Shared by the chat and Responses converters so the two paths cannot drift.
// Docs: https://ai.google.dev/gemini-api/docs/structured-output
func dropJSONResponseFormatWithToolsIfUnsupported(config *GenerationConfig, hasTools bool, caps schemas.ModelCaps, model string) {
	if !hasTools || config.ResponseMIMEType != "application/json" {
		return
	}
	if caps.SupportsResponseSchemaWithTools(isGemini3Plus(model)) {
		return
	}
	config.ResponseMIMEType = ""
	config.ResponseJSONSchema = nil
}

// mapBifrostServiceTierToGemini converts a BifrostServiceTier to a Gemini ServiceTier.
func mapBifrostServiceTierToGemini(tier schemas.BifrostServiceTier) ServiceTier {
	switch tier {
	case schemas.BifrostServiceTierDefault:
		return ServiceTierStandard
	case schemas.BifrostServiceTierFlex:
		return ServiceTierFlex
	case schemas.BifrostServiceTierPriority:
		return ServiceTierPriority
	default:
		return ServiceTierUnspecified
	}
}

// marshalGeminiToolParameters marshals tool parameters for Gemini's parametersJsonSchema,
// dropping an explicit empty root required and bounding recursive maps that Gemini and
// Vertex both reject.
func marshalGeminiToolParameters(params *schemas.ToolFunctionParameters, flattenRoot, bound bool) (json.RawMessage, error) {
	params = schemas.FlattenRootCompositionIf(params, flattenRoot && params.Properties.Len() == 0)
	raw, err := providerUtils.MarshalSorted(withoutEmptyRootRequired(params))
	if err != nil || !bound {
		return raw, err
	}
	return schemas.BoundRecursiveToolSchemaMaps(raw), nil
}

// withoutEmptyRootRequired returns params without an explicit empty root required, copying
// rather than mutating. Gemini has no strict mode that needs it, so it is omitted as before.
func withoutEmptyRootRequired(params *schemas.ToolFunctionParameters) *schemas.ToolFunctionParameters {
	if params == nil || params.Required == nil || len(params.Required) > 0 {
		return params
	}
	cp := *params
	cp.Required = nil
	return &cp
}

// boundGeminiInteractionsParameters bounds recursive maps in parameters that carry definitions.
func boundGeminiInteractionsParameters(params *schemas.ToolFunctionParameters) (*schemas.ToolFunctionParameters, error) {
	if params == nil || (params.Defs.Len() == 0 && params.Definitions.Len() == 0) {
		return params, nil
	}
	raw, err := providerUtils.MarshalSorted(params)
	if err != nil {
		return nil, err
	}
	out := schemas.BoundRecursiveToolSchemaMaps(raw)
	if bytes.Equal(out, raw) {
		return params, nil
	}
	var bounded schemas.ToolFunctionParameters
	if err := schemas.Unmarshal(out, &bounded); err != nil {
		return nil, err
	}
	return &bounded, nil
}

// convertBifrostToolsToGemini converts Bifrost tools to Gemini format. flattenRoot merges a
// root oneOf/anyOf/allOf that carries every parameter for models that cannot read one in
// every function-calling mode; a schema with root properties is sent as declared.
func convertBifrostToolsToGemini(bifrostTools []schemas.ChatTool, flattenRoot, bound bool) ([]Tool, error) {
	geminiTool := Tool{}

	for _, tool := range bifrostTools {
		if tool.Type == "" {
			continue
		}
		if tool.Type == "function" && tool.Function != nil {
			fd := &FunctionDeclaration{
				Name: tool.Function.Name,
			}
			if tool.Function.Parameters != nil {
				raw, err := marshalGeminiToolParameters(tool.Function.Parameters, flattenRoot, bound)
				if err != nil {
					return nil, fmt.Errorf("marshal tool %q parameters: %w", tool.Function.Name, err)
				}
				fd.ParametersJSONSchema = raw
			}
			if tool.Function.Description != nil {
				fd.Description = *tool.Function.Description
			}
			geminiTool.FunctionDeclarations = append(geminiTool.FunctionDeclarations, fd)
		}
	}

	if len(geminiTool.FunctionDeclarations) > 0 {
		return []Tool{geminiTool}, nil
	}
	return []Tool{}, nil
}

// convertFunctionParametersToSchema converts Bifrost function parameters to Gemini Schema
func convertFunctionParametersToSchema(params schemas.ToolFunctionParameters) *Schema {
	schema := &Schema{
		Type: Type(params.Type),
	}

	if params.Description != nil {
		schema.Description = *params.Description
	}

	if len(params.Required) > 0 {
		schema.Required = params.Required
	}

	if len(params.Enum) > 0 {
		schema.Enum = params.Enum
	}

	if params.Properties != nil && params.Properties.Len() > 0 {
		schema.Properties = make(map[string]*Schema)
		schema.PropertyOrdering = params.Properties.Keys()
		params.Properties.Range(func(k string, v interface{}) bool {
			schema.Properties[k] = convertPropertyToSchema(v)
			return true
		})
	}

	// Array schema fields
	if params.Items != nil {
		schema.Items = convertPropertyToSchema(params.Items)
	}
	if params.MinItems != nil {
		schema.MinItems = params.MinItems
	}
	if params.MaxItems != nil {
		schema.MaxItems = params.MaxItems
	}

	// Composition fields (anyOf, oneOf, allOf)
	if len(params.AnyOf) > 0 {
		schema.AnyOf = make([]*Schema, len(params.AnyOf))
		for i, item := range params.AnyOf {
			schema.AnyOf[i] = convertPropertyToSchema(item)
		}
	}
	// Note: Gemini treats oneOf the same as anyOf, so we map it to AnyOf
	if len(params.OneOf) > 0 && len(schema.AnyOf) == 0 {
		schema.AnyOf = make([]*Schema, len(params.OneOf))
		for i, item := range params.OneOf {
			schema.AnyOf[i] = convertPropertyToSchema(item)
		}
	}
	// Note: Gemini doesn't have native allOf support, but we can still attempt to pass it through AnyOf
	// This is a best-effort conversion as allOf semantics differ from anyOf

	// Gemini requires any_of to be the only populated schema-composition field.
	// Unsupported siblings must be removed or folded before sending.
	if len(schema.AnyOf) > 0 {
		return schemaWithAnyOfOnly(schema.AnyOf, params.Nullable)
	}

	// String validation fields
	if params.Format != nil {
		schema.Format = *params.Format
	}
	if params.Pattern != nil {
		schema.Pattern = *params.Pattern
	}
	if params.MinLength != nil {
		schema.MinLength = params.MinLength
	}
	if params.MaxLength != nil {
		schema.MaxLength = params.MaxLength
	}

	// Number validation fields
	if params.Minimum != nil {
		schema.Minimum = params.Minimum
	}
	if params.Maximum != nil {
		schema.Maximum = params.Maximum
	}

	// Misc fields
	if params.Title != nil {
		schema.Title = *params.Title
	}
	if params.Default != nil {
		schema.Default = params.Default
	}
	if params.Nullable != nil {
		schema.Nullable = params.Nullable
	}

	return schema
}

// extractUnionTypes parses a JSON Schema "type" value into the set of non-null
// type strings and a boolean indicating whether "null" was present. It reuses
// extractTypesFromValue for supported input shapes; duplicates are deduplicated.
func extractUnionTypes(v interface{}) (nonNullTypes []string, hasNull bool) {
	seen := make(map[string]struct{})
	for _, s := range extractTypesFromValue(v) {
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		if s == "null" {
			hasNull = true
		} else {
			nonNullTypes = append(nonNullTypes, s)
		}
	}

	return nonNullTypes, hasNull
}

// applyUnionType applies the result of extractUnionTypes to a Schema, following
// Gemini/Vertex normalisation rules:
//
//	["T", "null"]      → Type=T,  Nullable=true
//	["T1", "T2", ...]  → anyOf:[{type:T1},{type:T2},...], optionally with a null branch
//	["null"]           → Type=TypeNULL
//	[1, 2]             → no type set (all elements were non-string; invalid input)
func applyUnionType(schema *Schema, nonNullTypes []string, hasNull bool) {
	switch len(nonNullTypes) {
	case 0:
		// Only "null" was in the array (or all elements were invalid non-string values).
		// Emit TypeNULL only when "null" was explicitly present.
		if hasNull {
			schema.Type = TypeNULL
		}
		// Otherwise leave Type as zero-value — the array carried no usable type info.
	case 1:
		schema.Type = Type(nonNullTypes[0])
		if hasNull {
			schema.Nullable = schemas.Ptr(true)
		}
	default:
		anyOfSchemas := make([]*Schema, 0, len(nonNullTypes))
		for _, t := range nonNullTypes {
			anyOfSchemas = append(anyOfSchemas, &Schema{Type: Type(t)})
		}
		if hasNull {
			schema.AnyOf = append(anyOfSchemas, &Schema{Type: Type("null")})
			return
		}
		schema.AnyOf = anyOfSchemas
	}
}

func schemaWithAnyOfOnly(anyOf []*Schema, nullable *bool) *Schema {
	if nullable != nil && *nullable {
		hasNull := false
		for _, item := range anyOf {
			if item != nil && strings.EqualFold(string(item.Type), "null") {
				hasNull = true
				break
			}
		}
		if !hasNull {
			anyOf = append(anyOf, &Schema{Type: Type("null")})
		}
	}

	return &Schema{AnyOf: anyOf}
}

// convertPropertyToSchema recursively converts a property to Gemini Schema
func convertPropertyToSchema(prop interface{}) *Schema {
	schema := &Schema{}

	// Handle property as map[string]interface{} or schemas.OrderedMap
	var propMap map[string]interface{}
	switch v := prop.(type) {
	case map[string]interface{}:
		propMap = v
	case *schemas.OrderedMap:
		propMap = v.ToMap()
	case schemas.OrderedMap:
		propMap = v.ToMap()
	}
	if propMap != nil {
		if propType, exists := propMap["type"]; exists {
			switch v := propType.(type) {
			case string:
				schema.Type = Type(v)
			case []interface{}, []string:
				// Handle JSON Schema union types like ["integer", "null"].
				// Gemini/Vertex AI does not support array-typed "type" fields in
				// tool parameter schemas (Vertex rejects with "schema didn't specify
				// the schema type field"), so we normalise to the closest supported
				// form via extractUnionTypes + applyUnionType.
				nonNullTypes, hasNull := extractUnionTypes(v)
				applyUnionType(schema, nonNullTypes, hasNull)
			}
		}

		if desc, exists := propMap["description"]; exists {
			if descStr, ok := desc.(string); ok {
				schema.Description = descStr
			}
		}

		if enum, exists := propMap["enum"]; exists {
			if enumSlice, ok := enum.([]interface{}); ok {
				var enumStrs []string
				for _, item := range enumSlice {
					if str, ok := item.(string); ok {
						enumStrs = append(enumStrs, str)
					}
				}
				schema.Enum = enumStrs
			} else if enumStrs, ok := enum.([]string); ok {
				schema.Enum = enumStrs
			}
		}

		// Handle nested properties for object types
		// Note: properties may be *OrderedMap when deserialized from JSON (e.g. via
		// ToolFunctionParameters), not just map[string]interface{}.
		if props, exists := propMap["properties"]; exists {
			switch p := props.(type) {
			case map[string]interface{}:
				schema.Properties = make(map[string]*Schema)
				for key, nestedProp := range p {
					schema.Properties[key] = convertPropertyToSchema(nestedProp)
				}
			case *schemas.OrderedMap:
				schema.Properties = make(map[string]*Schema)
				schema.PropertyOrdering = p.Keys()
				p.Range(func(key string, nestedProp interface{}) bool {
					schema.Properties[key] = convertPropertyToSchema(nestedProp)
					return true
				})
			case schemas.OrderedMap:
				schema.Properties = make(map[string]*Schema)
				schema.PropertyOrdering = p.Keys()
				p.Range(func(key string, nestedProp interface{}) bool {
					schema.Properties[key] = convertPropertyToSchema(nestedProp)
					return true
				})
			}
		}

		// Handle array items
		if items, exists := propMap["items"]; exists {
			schema.Items = convertPropertyToSchema(items)
		}

		// Handle required fields
		if required, exists := propMap["required"]; exists {
			if reqSlice, ok := required.([]interface{}); ok {
				var reqStrs []string
				for _, item := range reqSlice {
					if str, ok := item.(string); ok {
						reqStrs = append(reqStrs, str)
					}
				}
				schema.Required = reqStrs
			} else if reqStrs, ok := required.([]string); ok {
				schema.Required = reqStrs
			}
		}

		// Handle anyOf composition
		if anyOf, exists := propMap["anyOf"]; exists {
			if anyOfSlice, ok := anyOf.([]interface{}); ok {
				schema.AnyOf = make([]*Schema, len(anyOfSlice))
				for i, item := range anyOfSlice {
					schema.AnyOf[i] = convertPropertyToSchema(item)
				}
			}
		}

		// Handle oneOf composition (Gemini treats it as anyOf)
		if oneOf, exists := propMap["oneOf"]; exists {
			if oneOfSlice, ok := oneOf.([]interface{}); ok && len(schema.AnyOf) == 0 {
				schema.AnyOf = make([]*Schema, len(oneOfSlice))
				for i, item := range oneOfSlice {
					schema.AnyOf[i] = convertPropertyToSchema(item)
				}
			}
		}

		// Handle string validation fields
		if format, exists := propMap["format"]; exists {
			if formatStr, ok := format.(string); ok {
				schema.Format = formatStr
			}
		}

		if pattern, exists := propMap["pattern"]; exists {
			if patternStr, ok := pattern.(string); ok {
				schema.Pattern = patternStr
			}
		}

		if minLength, exists := propMap["minLength"]; exists {
			if minLengthVal, ok := toInt64(minLength); ok {
				schema.MinLength = &minLengthVal
			}
		}

		if maxLength, exists := propMap["maxLength"]; exists {
			if maxLengthVal, ok := toInt64(maxLength); ok {
				schema.MaxLength = &maxLengthVal
			}
		}

		// Handle number validation fields
		if minimum, exists := propMap["minimum"]; exists {
			if minVal, ok := toFloat64(minimum); ok {
				schema.Minimum = &minVal
			}
		}

		if maximum, exists := propMap["maximum"]; exists {
			if maxVal, ok := toFloat64(maximum); ok {
				schema.Maximum = &maxVal
			}
		}

		// Handle array validation fields
		if minItems, exists := propMap["minItems"]; exists {
			if minItemsVal, ok := toInt64(minItems); ok {
				schema.MinItems = &minItemsVal
			}
		}

		if maxItems, exists := propMap["maxItems"]; exists {
			if maxItemsVal, ok := toInt64(maxItems); ok {
				schema.MaxItems = &maxItemsVal
			}
		}

		// Handle misc fields
		if title, exists := propMap["title"]; exists {
			if titleStr, ok := title.(string); ok {
				schema.Title = titleStr
			}
		}

		if defaultVal, exists := propMap["default"]; exists {
			schema.Default = defaultVal
		}

		if nullable, exists := propMap["nullable"]; exists {
			if nullableBool, ok := nullable.(bool); ok {
				schema.Nullable = &nullableBool
			}
		}
	}

	// Gemini requires any_of to be the only populated schema-composition field.
	// Unsupported siblings must be removed or folded before sending.
	if len(schema.AnyOf) > 0 {
		return schemaWithAnyOfOnly(schema.AnyOf, schema.Nullable)
	}

	return schema
}

// toInt64 converts various numeric types to int64
func toInt64(v interface{}) (int64, bool) {
	switch val := v.(type) {
	case int:
		return int64(val), true
	case int64:
		return val, true
	case float64:
		return int64(val), true
	case float32:
		return int64(val), true
	default:
		return 0, false
	}
}

// toFloat64 converts various numeric types to float64
func toFloat64(v interface{}) (float64, bool) {
	switch val := v.(type) {
	case float64:
		return val, true
	case float32:
		return float64(val), true
	case int:
		return float64(val), true
	case int64:
		return float64(val), true
	default:
		return 0, false
	}
}

// convertToolChoiceToToolConfig converts Bifrost tool choice to Gemini tool config
func convertToolChoiceToToolConfig(toolChoice *schemas.ChatToolChoice) *ToolConfig {
	if toolChoice == nil || (toolChoice.ChatToolChoiceStr == nil && toolChoice.ChatToolChoiceStruct == nil) {
		return nil
	}
	config := &ToolConfig{}
	functionCallingConfig := FunctionCallingConfig{}

	if toolChoice.ChatToolChoiceStr != nil {
		// Map string values to Gemini's enum values
		switch *toolChoice.ChatToolChoiceStr {
		case "none":
			functionCallingConfig.Mode = FunctionCallingConfigModeNone
		case "auto":
			functionCallingConfig.Mode = FunctionCallingConfigModeAuto
		case "any", "required":
			functionCallingConfig.Mode = FunctionCallingConfigModeAny
		default:
			functionCallingConfig.Mode = FunctionCallingConfigModeAuto
		}
	} else if toolChoice.ChatToolChoiceStruct != nil {
		switch toolChoice.ChatToolChoiceStruct.Type {
		case schemas.ChatToolChoiceTypeNone:
			functionCallingConfig.Mode = FunctionCallingConfigModeNone
		case schemas.ChatToolChoiceTypeFunction:
			functionCallingConfig.Mode = FunctionCallingConfigModeAny
		case schemas.ChatToolChoiceTypeRequired:
			functionCallingConfig.Mode = FunctionCallingConfigModeAny
		default:
			functionCallingConfig.Mode = FunctionCallingConfigModeAuto
		}

		// Handle specific function selection
		if toolChoice.ChatToolChoiceStruct.Function != nil && toolChoice.ChatToolChoiceStruct.Function.Name != "" {
			functionCallingConfig.AllowedFunctionNames = []string{toolChoice.ChatToolChoiceStruct.Function.Name}
		}
	}

	config.FunctionCallingConfig = &functionCallingConfig
	return config
}

// countGeminiSearchQueries returns the number of billable Google Search units for a
// grounded response, or nil when the response was not grounded. Gemini 3+ is billed per
// search query the model executed; Gemini 2.5 and older are billed per grounded prompt
// however many queries ran. Empty queries are not billable and duplicates count once.
func countGeminiSearchQueries(metadata *GroundingMetadata, model string) *int {
	if metadata == nil {
		return nil
	}
	unique := make(map[string]struct{}, len(metadata.WebSearchQueries))
	for _, query := range metadata.WebSearchQueries {
		if trimmed := strings.TrimSpace(query); trimmed != "" {
			unique[trimmed] = struct{}{}
		}
	}
	if len(unique) == 0 {
		return nil
	}
	if !isGemini3Plus(model) {
		return new(1)
	}
	return new(len(unique))
}

// applyGeminiSearchQueryChatUsage records billable Google Search units on chat usage so
// CalculateCost can charge the per-query search fee.
func applyGeminiSearchQueryChatUsage(usage *schemas.BifrostLLMUsage, metadata *GroundingMetadata, model string) {
	count := countGeminiSearchQueries(metadata, model)
	if usage == nil || count == nil {
		return
	}
	if usage.CompletionTokensDetails == nil {
		usage.CompletionTokensDetails = &schemas.ChatCompletionTokensDetails{}
	}
	usage.CompletionTokensDetails.NumSearchQueries = count
	usage.ToolUsage = &schemas.ToolUsage{WebSearch: &schemas.WebSearchToolUsage{NumRequests: *count}}
}

// applyGeminiSearchQueryResponsesUsage is the Responses-shaped counterpart of
// applyGeminiSearchQueryChatUsage.
func applyGeminiSearchQueryResponsesUsage(usage *schemas.ResponsesResponseUsage, metadata *GroundingMetadata, model string) {
	count := countGeminiSearchQueries(metadata, model)
	if usage == nil || count == nil {
		return
	}
	if usage.OutputTokensDetails == nil {
		usage.OutputTokensDetails = &schemas.ResponsesResponseOutputTokens{}
	}
	usage.OutputTokensDetails.NumSearchQueries = count
	usage.ToolUsage = &schemas.ToolUsage{WebSearch: &schemas.WebSearchToolUsage{NumRequests: *count}}
}

// applyServerSideToolInvocations opts the request into Gemini's tool combination mode,
// which is what lets built-in tools (Google Search) run in the same turn as function
// declarations. Gemini rejects AUTO in this mode, so an existing AUTO (or unset, which
// the server treats as AUTO) is promoted to VALIDATED. A functionCallingConfig is never
// synthesized here — Gemini rejects one without function declarations.
func applyServerSideToolInvocations(req *GeminiGenerationRequest) {
	if req == nil {
		return
	}
	if req.ToolConfig == nil {
		req.ToolConfig = &ToolConfig{}
	}
	req.ToolConfig.IncludeServerSideToolInvocations = schemas.Ptr(true)
	if fc := req.ToolConfig.FunctionCallingConfig; fc != nil {
		if fc.Mode == FunctionCallingConfigModeAuto || fc.Mode == "" {
			fc.Mode = FunctionCallingConfigModeValidated
		}
	}
}

// addSpeechConfigToGenerationConfig adds speech configuration to the generation config
func addSpeechConfigToGenerationConfig(config *GenerationConfig, voiceConfig *schemas.SpeechVoiceInput) {
	speechConfig := SpeechConfig{}

	// Handle single voice configuration
	if voiceConfig != nil && voiceConfig.Voice != nil {
		speechConfig.VoiceConfig = &VoiceConfig{
			PrebuiltVoiceConfig: &PrebuiltVoiceConfig{
				VoiceName: *voiceConfig.Voice,
			},
		}
	}

	// Handle multi-speaker voice configuration
	if voiceConfig != nil && len(voiceConfig.MultiVoiceConfig) > 0 {
		var speakerVoiceConfigs []*SpeakerVoiceConfig
		for _, vc := range voiceConfig.MultiVoiceConfig {
			speakerVoiceConfigs = append(speakerVoiceConfigs, &SpeakerVoiceConfig{
				Speaker: vc.Speaker,
				VoiceConfig: &VoiceConfig{
					PrebuiltVoiceConfig: &PrebuiltVoiceConfig{
						VoiceName: vc.Voice,
					},
				},
			})
		}

		speechConfig.MultiSpeakerVoiceConfig = &MultiSpeakerVoiceConfig{
			SpeakerVoiceConfigs: speakerVoiceConfigs,
		}
	}

	config.SpeechConfig = &speechConfig
}

// fetchAudioURL downloads URL-only audio. It is providerUtils.FetchAndEncodeURLWithLimit
// (SSRF-checked at dial time, provider-proxy aware, capped at the remaining request budget
// up to 25 MiB per URL, errors redact the URL); a variable only so tests can stand in for
// the network, since that fetcher refuses the loopback httptest uses.
var fetchAudioURL = providerUtils.FetchAndEncodeURLWithLimit

// maxAudioURLBytesPerRequest bounds the decoded audio one request, or one inline batch, may pull
// from URLs. Gemini caps an inline request at 20 MB anyway, so a larger total can never succeed
// upstream; refusing early keeps a request with many URL blocks from holding N x 25 MiB.
const maxAudioURLBytesPerRequest = 25 * 1024 * 1024

// maxAudioURLFetchesPerRequest bounds how many audio URLs one request, or one inline batch, may
// fetch. Tiny responses barely touch the byte total, so without a count a caller could make the
// gateway send thousands of requests to a host of their choice.
const maxAudioURLFetchesPerRequest = 32

// AudioURLBudget tracks how much URL-fetched audio a request has used, in bytes and in fetches.
// Create one per request (or one per inline batch, shared by every item) with NewAudioURLBudget.
// Not safe for concurrent use; resolution is sequential.
type AudioURLBudget struct {
	remaining        int
	remainingFetches int
}

// NewAudioURLBudget returns a budget of maxAudioURLBytesPerRequest decoded bytes over at most
// maxAudioURLFetchesPerRequest fetches.
func NewAudioURLBudget() *AudioURLBudget {
	return &AudioURLBudget{remaining: maxAudioURLBytesPerRequest, remainingFetches: maxAudioURLFetchesPerRequest}
}

// fetch downloads audioURL as base64 and charges its decoded size to the budget. It also returns
// the response's media type when it is audio/*, else "". location names the block (e.g.
// "messages[2].content[1]") in errors. A fetch failure or an exhausted budget is the caller's
// input, so it is returned as InvalidRequestErrorf and reaches the client as a 400; a cancelled
// or expired request context is returned as-is.
func (b *AudioURLBudget) fetch(ctx context.Context, audioURL, location string) (encoded, audioType string, err error) {
	// Checked before the cap, so a request that is already over reads as cancelled or timed out.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", "", ctxErr
	}
	if b.remainingFetches <= 0 {
		return "", "", providerUtils.InvalidRequestErrorf("more than %d audio URLs in one request (at %s)", maxAudioURLFetchesPerRequest, location)
	}
	if b.remaining <= 0 {
		return "", "", providerUtils.InvalidRequestErrorf("audio downloaded from URLs exceeds the %d-byte total allowed per request (at %s)", maxAudioURLBytesPerRequest, location)
	}
	b.remainingFetches--
	mediaType, encoded, err := fetchAudioURL(ctx, audioURL, b.remaining)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", "", ctxErr
		}
		if errors.Is(err, providerUtils.ErrFetchedBodyTooLarge) && b.remaining < maxAudioURLBytesPerRequest {
			return "", "", providerUtils.InvalidRequestErrorf("audio downloaded from URLs exceeds the %d-byte total allowed per request (at %s)", maxAudioURLBytesPerRequest, location)
		}
		return "", "", providerUtils.InvalidRequestErrorf("failed to download audio for %s: %v", location, err)
	}
	size := schemas.Base64PayloadSize(encoded)
	if size == 0 {
		return "", "", providerUtils.InvalidRequestErrorf("audio downloaded for %s is empty", location)
	}
	if size > b.remaining {
		return "", "", providerUtils.InvalidRequestErrorf("audio downloaded from URLs exceeds the %d-byte total allowed per request (at %s)", maxAudioURLBytesPerRequest, location)
	}
	b.remaining -= size
	if mediaType = strings.ToLower(mediaType); strings.HasPrefix(mediaType, "audio/") {
		audioType = mediaType
	}
	return encoded, audioType, nil
}

// ResolveChatAudioURLs returns request with URL-only input audio replaced by inline
// data. It does network I/O, so provider methods call it before
// ToGeminiChatCompletionRequest and the converter stays pure. A request with no
// URL-only audio comes back unchanged, with no allocation. Trailing assistant prefill
// turns that ToGeminiChatCompletionRequestWithImageURLSchemes will discard are skipped
// and left unmodified.
func ResolveChatAudioURLs(ctx *schemas.BifrostContext, request *schemas.BifrostChatRequest) (*schemas.BifrostChatRequest, error) {
	if request == nil || !slices.ContainsFunc(request.Input, chatMessageHasAudioURL) {
		return request, nil
	}
	retained := RetainedChatInputLen(ctx, request)
	if !slices.ContainsFunc(request.Input[:retained], chatMessageHasAudioURL) {
		return request, nil
	}
	input, err := resolveAudioURLsPrefix(ctx, request.Input, retained, NewAudioURLBudget())
	if err != nil {
		return nil, err
	}
	// The converter normalizes Model in place and callers read it back for the
	// upstream URL, so it has to change on their request and not only on this copy.
	request.Model = NormalizeModelName(request.Model)
	resolved := *request
	resolved.Input = input
	return &resolved, nil
}

// ActiveChatBlockAudio returns block's InputAudio when convertBifrostMessagesToGemini
// selects it, and nil when an earlier field in the converter's precedence order
// (Text, File, ImageURLStruct) wins instead.
func ActiveChatBlockAudio(block *schemas.ChatContentBlock) *schemas.ChatInputAudio {
	if block == nil || block.Text != nil || block.File != nil || block.ImageURLStruct != nil {
		return nil
	}
	return block.InputAudio
}

func chatMessageHasAudioURL(msg schemas.ChatMessage) bool {
	if msg.Content == nil || (msg.Content.ContentStr != nil && *msg.Content.ContentStr != "") {
		return false
	}
	// The converter flattens tool result media to text, so that audio is never
	// sent and a dead URL must not fail the request.
	if msg.Role == schemas.ChatMessageRoleTool && msg.ChatToolMessage != nil {
		return false
	}
	// System and developer messages keep only their text, so their audio is dropped too.
	if msg.Role == schemas.ChatMessageRoleSystem || msg.Role == schemas.ChatMessageRoleDeveloper {
		return false
	}
	for i := range msg.Content.ContentBlocks {
		if audio := ActiveChatBlockAudio(&msg.Content.ContentBlocks[i]); audio != nil && audio.Data == "" && audio.URL != "" {
			return true
		}
	}
	return false
}

// resolveAudioURLs returns messages with URL-only input audio downloaded into Data,
// charging every download to budget. It returns messages itself when nothing needs
// downloading, and otherwise copies only the messages that change, so a retry still
// sees the original request.
func resolveAudioURLs(ctx context.Context, messages []schemas.ChatMessage, budget *AudioURLBudget) ([]schemas.ChatMessage, error) {
	return resolveAudioURLsPrefix(ctx, messages, len(messages), budget)
}

func resolveAudioURLsPrefix(ctx context.Context, messages []schemas.ChatMessage, limit int, budget *AudioURLBudget) ([]schemas.ChatMessage, error) {
	if limit > len(messages) {
		limit = len(messages)
	}
	if !slices.ContainsFunc(messages[:limit], chatMessageHasAudioURL) {
		return messages, nil
	}

	resolved := slices.Clone(messages)
	for msgIndex := 0; msgIndex < limit; msgIndex++ {
		if !chatMessageHasAudioURL(resolved[msgIndex]) {
			continue
		}

		content := *resolved[msgIndex].Content
		content.ContentBlocks = slices.Clone(content.ContentBlocks)
		resolved[msgIndex].Content = &content

		for blockIndex := range content.ContentBlocks {
			block := &content.ContentBlocks[blockIndex]
			activeAudio := ActiveChatBlockAudio(block)
			if activeAudio == nil || activeAudio.Data != "" || activeAudio.URL == "" {
				continue
			}

			audio := *activeAudio
			audioData, audioType, err := budget.fetch(ctx, audio.URL, fmt.Sprintf("messages[%d].content[%d]", msgIndex, blockIndex))
			if err != nil {
				return nil, err
			}
			audio.Data = audioData
			// Without a format the converter labels the audio audio/mpeg; the download knows better.
			if (audio.Format == nil || strings.TrimSpace(*audio.Format) == "") && audioType != "" {
				audio.Format = &audioType
			}
			block.InputAudio = &audio
		}
	}

	return resolved, nil
}

// inlineGeminiChatSystemReminder is the Chat Completions twin of inlineGeminiSystemReminder: a
// mid-conversation role:"system" chat message rendered as a user turn, each text wrapped in the
// <system-reminder> envelope, kept at its original position. Text-only, like the systemInstruction
// branch it replaces for these messages. Returns nil when the message yields no text.
func inlineGeminiChatSystemReminder(message schemas.ChatMessage) *Content {
	if message.Content == nil {
		return nil
	}
	wrap := func(text string) *Part {
		return &Part{Text: "<system-reminder>\n" + text + "\n</system-reminder>\n"}
	}
	content := &Content{Role: "user"}
	if message.Content.ContentStr != nil {
		if *message.Content.ContentStr != "" {
			content.Parts = append(content.Parts, wrap(*message.Content.ContentStr))
		}
	} else if message.Content.ContentBlocks != nil {
		for _, block := range message.Content.ContentBlocks {
			if block.Text != nil && *block.Text != "" {
				content.Parts = append(content.Parts, wrap(*block.Text))
			}
		}
	}
	if len(content.Parts) == 0 {
		return nil
	}
	return content
}

// thoughtSignatureFromExtraContent reads extra_content.google.thought_signature, the base64 field
// Google's OpenAI-compatible endpoint uses to carry a function call's thought signature.
func thoughtSignatureFromExtraContent(extraContent json.RawMessage) []byte {
	if len(extraContent) == 0 {
		return nil
	}
	signature := gjson.GetBytes(extraContent, "google.thought_signature")
	if signature.Type != gjson.String || signature.Str == "" {
		return nil
	}
	// the field's alphabet and padding are not specified, so accept all four base64 variants
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if decoded, err := encoding.DecodeString(signature.Str); err == nil {
			return decoded
		}
	}
	return nil
}

// convertBifrostMessagesToGemini converts Bifrost messages to Gemini format
func convertBifrostMessagesToGemini(messages []schemas.ChatMessage, allowedImageURLSchemes ...string) ([]Content, *Content, error) {
	if len(allowedImageURLSchemes) == 0 {
		allowedImageURLSchemes = defaultGeminiImageURLSchemes
	}

	// if only system / developer message is there, convert it to user message (since openai allows it)
	if len(messages) == 1 && (messages[0].Role == schemas.ChatMessageRoleSystem || messages[0].Role == schemas.ChatMessageRoleDeveloper) {
		content := convertSystemChatMessageToGeminiUserContent(messages[0])
		if len(content.Parts) > 0 {
			return []Content{content}, nil, nil
		}
	}

	var contents []Content
	var systemInstruction *Content

	// Track consecutive tool response messages to group them for parallel function calling
	// According to Gemini docs, all function responses must be in a single message
	var pendingToolResponseParts []*Part
	// Map callID to function name for correlating tool responses with function declarations
	callIDToFunctionName := make(map[string]string)

	// Set once the leading system prompt ends (first non-system message). A system/developer
	// message after that point is a mid-conversation reminder and is inlined in place as a
	// user turn (see inlineGeminiChatSystemReminder) rather than hoisted into systemInstruction,
	// which renders ahead of every message and, when it grows by one reminder per turn,
	// invalidates Gemini's prefix-based implicit cache for the whole conversation behind it.
	// Same rule as the Responses path (inlineGeminiSystemReminder).
	seenNonSystemMessage := false

	for i, message := range messages {
		isSystemMessage := message.Role == schemas.ChatMessageRoleSystem || message.Role == schemas.ChatMessageRoleDeveloper
		if !isSystemMessage {
			seenNonSystemMessage = true
		}
		if isSystemMessage && seenNonSystemMessage {
			// Flush first: the reminder is a user turn of its own and must not be filed
			// behind function responses that precede it.
			if len(pendingToolResponseParts) > 0 {
				contents = append(contents, Content{Parts: pendingToolResponseParts, Role: "user"})
				pendingToolResponseParts = nil
			}
			if inlined := inlineGeminiChatSystemReminder(message); inlined != nil {
				contents = append(contents, *inlined)
			}
			continue
		}
		// Handle system messages separately - Gemini requires them in SystemInstruction field
		// Gemini has no support for role "developer", so we treat it as "system"
		if isSystemMessage {
			if systemInstruction == nil {
				systemInstruction = &Content{}
			}

			// Extract system message content
			if message.Content != nil {
				if message.Content.ContentStr != nil && *message.Content.ContentStr != "" {
					systemInstruction.Parts = append(systemInstruction.Parts, &Part{
						Text: *message.Content.ContentStr,
					})
				} else if message.Content.ContentBlocks != nil {
					for _, block := range message.Content.ContentBlocks {
						if block.Text != nil && *block.Text != "" {
							systemInstruction.Parts = append(systemInstruction.Parts, &Part{
								Text: *block.Text,
							})
						}
					}
				}
			}
			continue
		}

		// Check if this is a tool response message
		isToolResponse := message.Role == schemas.ChatMessageRoleTool && message.ChatToolMessage != nil

		// If we have pending tool responses and current message is NOT a tool response,
		// flush the pending tool responses as a single Content (for parallel function calling)
		if len(pendingToolResponseParts) > 0 && !isToolResponse {
			contents = append(contents, Content{
				Parts: pendingToolResponseParts,
				Role:  "user", // Function responses use "user" role in Gemini
			})
			pendingToolResponseParts = nil
		}

		// Handle tool response messages - collect them for grouping
		// According to Gemini parallel function calling docs, multiple function responses
		// must be sent in a single message with only functionResponse parts (no text parts)
		if isToolResponse {
			// Parse the response content
			var responseData json.RawMessage
			var contentStr string

			if content := schemas.FlattenToolResultMedia(message.Content, nil); content != nil {
				// Extract content string from ContentStr or ContentBlocks
				if content.ContentStr != nil && *content.ContentStr != "" {
					contentStr = *content.ContentStr
				} else if content.ContentBlocks != nil {
					// Fallback: try to extract text from content blocks
					var textParts []string
					for _, block := range content.ContentBlocks {
						if block.Text != nil && *block.Text != "" {
							textParts = append(textParts, *block.Text)
						}
					}
					if len(textParts) > 0 {
						contentStr = strings.Join(textParts, "\n")
					}
				}
			}

			// Try to use raw JSON if it's a valid JSON object (Gemini requires Struct/object).
			// An object carrying a "$ref" key anywhere is wrapped instead: see containsJSONRefKey.
			if contentStr != "" {
				var buf bytes.Buffer
				if err := json.Compact(&buf, []byte(contentStr)); err == nil && buf.Len() > 0 && buf.Bytes()[0] == '{' && !containsJSONRefKey(buf.Bytes()) {
					// Valid JSON object without reserved keys — use raw bytes directly
					responseData = json.RawMessage(buf.Bytes())
				} else {
					// Not valid JSON, not an object, or holds "$ref" — wrap to preserve content
					responseData, _ = providerUtils.MarshalSorted(map[string]any{
						"content": contentStr,
					})
				}
			} else {
				// If no content at all, use empty object to avoid nil
				responseData = json.RawMessage(`{}`)
			}

			// Use ToolCallID if available, ensuring it's not nil
			callID := ""
			if message.ChatToolMessage.ToolCallID != nil {
				callID = *message.ChatToolMessage.ToolCallID
			}

			// Get the function name from our mapping (fallback to callID if not found)
			functionName := callID
			if mappedName, ok := callIDToFunctionName[callID]; ok {
				functionName = mappedName
			}

			// Add ONLY the functionResponse part (no text part)
			// This ensures the number of functionResponse parts equals functionCall parts
			pendingToolResponseParts = append(pendingToolResponseParts, &Part{
				FunctionResponse: &FunctionResponse{
					// Stripped to match the FunctionCall.ID sent for this call, so the two
					// still pair up. The lookup above still uses the full id as its key.
					ID:       providerUtils.StripThoughtSignature(callID),
					Name:     functionName,
					Response: responseData,
				},
			})

			// If this is the last message, flush pending tool responses
			if i == len(messages)-1 && len(pendingToolResponseParts) > 0 {
				contents = append(contents, Content{
					Parts: pendingToolResponseParts,
					Role:  "user",
				})
				pendingToolResponseParts = nil
			}

			continue // Skip the normal content handling below
		}

		// For non-tool messages, proceed with normal handling
		var parts []*Part

		// Handle content
		if message.Content != nil {
			if message.Content.ContentStr != nil && *message.Content.ContentStr != "" {
				parts = append(parts, &Part{
					Text: *message.Content.ContentStr,
				})
			} else if message.Content.ContentBlocks != nil {
				for _, block := range message.Content.ContentBlocks {
					if block.Text != nil {
						parts = append(parts, &Part{
							Text: *block.Text,
						})
					} else if block.File != nil {
						// Handle file blocks - use FileURL if available (uploaded file)
						if block.File.FileURL != nil && *block.File.FileURL != "" {
							// Prefer the caller's MIMEType; otherwise take whatever the URI itself
							// states. Vertex rejects a fileData with no mimeType outright, and the
							// OpenAI dialect has no field to carry one - see mimeTypeFromURI.
							fileData := &FileData{FileURI: *block.File.FileURL}
							if block.File.FileType != nil {
								fileData.MIMEType = *block.File.FileType
							} else {
								fileData.MIMEType = mimeTypeFromURI(*block.File.FileURL)
							}
							parts = append(parts, &Part{FileData: fileData})
						} else if block.File.FileData != nil {
							// Inline file data - convert to InlineData (Blob)
							fileData := *block.File.FileData
							mimeType := "application/pdf"
							if block.File.FileType != nil {
								mimeType = *block.File.FileType
							}

							// Convert file data to bytes for Gemini Blob
							dataBytes, extractedMimeType := convertFileDataToBytes(fileData)
							if extractedMimeType != "" {
								mimeType = extractedMimeType
							}

							if len(dataBytes) > 0 {
								parts = append(parts, &Part{
									InlineData: &Blob{
										MIMEType: mimeType,
										Data:     encodeBytesToBase64String(dataBytes),
									},
								})
							}
						}
					} else if block.ImageURLStruct != nil {
						// Handle image blocks
						imageURL := block.ImageURLStruct.URL

						// Sanitize and parse the image URL
						sanitizedURL, err := schemas.SanitizeImageURLWithAllowedSchemes(imageURL, allowedImageURLSchemes...)
						if err != nil {
							return nil, nil, fmt.Errorf("failed to sanitize image URL: %w", err)
						}

						urlInfo := schemas.ExtractURLTypeInfo(sanitizedURL)

						// Determine MIME type
						mimeType := "image/jpeg" // default
						if urlInfo.MediaType != nil {
							mimeType = *urlInfo.MediaType
						}

						if urlInfo.Type == schemas.ImageContentTypeBase64 {
							// Data URL - convert to InlineData (Blob)
							if urlInfo.DataURLWithoutPrefix != nil {
								decodedData, err := base64.StdEncoding.DecodeString(*urlInfo.DataURLWithoutPrefix)
								if err == nil && len(decodedData) > 0 {
									parts = append(parts, &Part{
										InlineData: &Blob{
											MIMEType: mimeType,
											Data:     encodeBytesToBase64String(decodedData),
										},
									})
								}
							}
						} else {
							// Regular URL - use FileData
							parts = append(parts, &Part{
								FileData: &FileData{
									MIMEType: mimeType,
									FileURI:  sanitizedURL,
								},
							})
						}
					} else if block.InputAudio != nil {
						if block.InputAudio.Data == "" && block.InputAudio.URL != "" {
							return nil, nil, errUnresolvedAudioURL
						}
						// Decode the audio data (handles both standard and URL-safe base64)
						decodedData, err := decodeBase64StringToBytes(block.InputAudio.Data)
						if err != nil || len(decodedData) == 0 {
							continue
						}

						// Determine MIME type
						mimeType := "audio/mpeg" // default
						if block.InputAudio.Format != nil {
							format := strings.ToLower(strings.TrimSpace(*block.InputAudio.Format))
							if format != "" {
								if strings.HasPrefix(format, "audio/") {
									mimeType = format
								} else {
									mimeType = "audio/" + format
								}
							}
						}

						parts = append(parts, &Part{
							InlineData: &Blob{
								MIMEType: mimeType,
								Data:     encodeBytesToBase64String(decodedData),
							},
						})
					}
				}
			}
		}

		// Handle tool calls for assistant messages
		if message.ChatAssistantMessage != nil && message.ChatAssistantMessage.ToolCalls != nil {
			for _, toolCall := range message.ChatAssistantMessage.ToolCalls {
				// Convert tool call to function call part
				if toolCall.Function.Name != nil {
					// Preserve original key ordering of tool arguments for prompt caching.
					var argsRaw json.RawMessage
					if toolCall.Function.Arguments != "" {
						var buf bytes.Buffer
						if err := json.Compact(&buf, []byte(toolCall.Function.Arguments)); err == nil {
							argsRaw = buf.Bytes()
						} else {
							argsRaw = json.RawMessage("{}")
						}
					} else {
						argsRaw = json.RawMessage("{}")
					}
					// Handle ID: use it if available, otherwise fallback to function name
					callID := *toolCall.Function.Name
					if toolCall.ID != nil && strings.TrimSpace(*toolCall.ID) != "" {
						callID = *toolCall.ID
					}

					// Extract thought signature from CallID if embedded (matches responses.go pattern)
					var thoughtSig string
					if strings.Contains(callID, thoughtSignatureSeparator) {
						parts := strings.SplitN(callID, thoughtSignatureSeparator, 2)
						if len(parts) == 2 {
							thoughtSig = parts[1]
						}
					}

					part := &Part{
						FunctionCall: &FunctionCall{
							// Send Gemini the id it issued. The signature extracted above
							// travels in the dedicated thoughtSignature field, so leaving it
							// joined to the id as well would ship a ~500-char id whose base64
							// tail the model can read and echo into its own output.
							ID:   providerUtils.StripThoughtSignature(callID),
							Name: *toolCall.Function.Name,
							Args: argsRaw,
						},
					}
					// Store the mapping for later use in FunctionResponse. Keyed on the full
					// id, which is what the client echoes back on the tool result message.
					callIDToFunctionName[callID] = *toolCall.Function.Name

					// Decode thought signature if extracted from ID
					if thoughtSig != "" {
						decoded, err := base64.RawURLEncoding.DecodeString(thoughtSig)
						if err == nil {
							part.ThoughtSignature = decoded
						}
					}

					// Also check in reasoning details array for thought signature (fallback)
					if part.ThoughtSignature == nil && len(message.ChatAssistantMessage.ReasoningDetails) > 0 {
						// Extract base ID for lookup (strip signature if present)
						baseCallID := callID
						if strings.Contains(callID, thoughtSignatureSeparator) {
							splitParts := strings.SplitN(callID, thoughtSignatureSeparator, 2)
							if len(splitParts) == 2 {
								baseCallID = splitParts[0]
							}
						}
						lookupID := fmt.Sprintf("tool_call_%s", baseCallID)
						for _, reasoningDetail := range message.ChatAssistantMessage.ReasoningDetails {
							if reasoningDetail.ID != nil && *reasoningDetail.ID == lookupID &&
								reasoningDetail.Type == schemas.BifrostReasoningDetailsTypeEncrypted &&
								reasoningDetail.Signature != nil {
								// Decode the base64 string to raw bytes
								decoded, err := base64.StdEncoding.DecodeString(*reasoningDetail.Signature)
								if err == nil {
									part.ThoughtSignature = decoded
								}
								break
							}
						}
					}

					// Google's OpenAI-compatible endpoint hands the signature back in extra_content
					if len(part.ThoughtSignature) == 0 {
						part.ThoughtSignature = thoughtSignatureFromExtraContent(toolCall.ExtraContent)
					}

					if len(part.ThoughtSignature) == 0 {
						part.ThoughtSignature = []byte(skipThoughtSignatureValidator)
					}

					parts = append(parts, part)
				}
			}
		}

		if len(parts) > 0 {
			content := Content{
				Parts: parts,
				Role:  string(message.Role),
			}
			if message.Role == schemas.ChatMessageRoleUser {
				content.Role = "user"
			} else {
				content.Role = "model"
			}
			contents = append(contents, content)
		}
	}

	return contents, systemInstruction, nil
}

func convertSystemChatMessageToGeminiUserContent(message schemas.ChatMessage) Content {
	content := Content{Role: "user"}

	if message.Content == nil {
		return content
	}

	if message.Content.ContentStr != nil && *message.Content.ContentStr != "" {
		content.Parts = append(content.Parts, &Part{
			Text: *message.Content.ContentStr,
		})
		return content
	}

	if message.Content.ContentBlocks != nil {
		for _, block := range message.Content.ContentBlocks {
			if block.Text != nil && *block.Text != "" {
				content.Parts = append(content.Parts, &Part{
					Text: *block.Text,
				})
			}
		}
	}

	return content
}

// normalizeSchemaTypes recursively normalizes type values from uppercase to lowercase
func normalizeSchemaTypes(schema map[string]interface{}) map[string]interface{} {
	if schema == nil {
		return nil
	}

	normalized := make(map[string]interface{}, len(schema))
	for k, v := range schema {
		normalized[k] = v
	}

	// Normalize type field if it exists
	if typeVal, ok := normalized["type"].(string); ok {
		normalized["type"] = strings.ToLower(typeVal)
	}

	// Recursively normalize properties (create new map only if present)
	if properties, ok := schema["properties"].(map[string]interface{}); ok {
		newProps := make(map[string]interface{}, len(properties))
		for key, prop := range properties {
			if propMap, ok := prop.(map[string]interface{}); ok {
				newProps[key] = normalizeSchemaTypes(propMap)
			} else {
				newProps[key] = prop
			}
		}
		normalized["properties"] = newProps
	}

	// Recursively normalize items (for arrays)
	if items, ok := schema["items"].(map[string]interface{}); ok {
		normalized["items"] = normalizeSchemaTypes(items)
	}

	// Recursively normalize anyOf
	if anyOf, ok := schema["anyOf"].([]interface{}); ok {
		newAnyOf := make([]interface{}, len(anyOf))
		for i, item := range anyOf {
			if itemMap, ok := item.(map[string]interface{}); ok {
				newAnyOf[i] = normalizeSchemaTypes(itemMap)
			} else {
				newAnyOf[i] = item
			}
		}
		normalized["anyOf"] = newAnyOf
	}

	// Recursively normalize oneOf
	if oneOf, ok := schema["oneOf"].([]interface{}); ok {
		newOneOf := make([]interface{}, len(oneOf))
		for i, item := range oneOf {
			if itemMap, ok := item.(map[string]interface{}); ok {
				newOneOf[i] = normalizeSchemaTypes(itemMap)
			} else {
				newOneOf[i] = item
			}
		}
		normalized["oneOf"] = newOneOf
	}

	return normalized
}

// buildJSONSchemaFromMap converts a schema map to ResponsesTextConfigFormatJSONSchema
// with individual fields properly populated (not nested under Schema field)
func buildJSONSchemaFromMap(schemaMap map[string]interface{}) *schemas.ResponsesTextConfigFormatJSONSchema {
	// Normalize types (OBJECT → object, STRING → string, etc.)
	normalizedSchemaMap := normalizeSchemaTypes(schemaMap)

	jsonSchema := &schemas.ResponsesTextConfigFormatJSONSchema{}

	// Extract type
	if typeVal, ok := normalizedSchemaMap["type"].(string); ok {
		jsonSchema.Type = schemas.Ptr(typeVal)
	}

	// Extract properties
	if properties, ok := schemas.SafeExtractOrderedMap(normalizedSchemaMap["properties"]); ok {
		jsonSchema.Properties = properties
	}

	// Extract required fields
	if required, ok := normalizedSchemaMap["required"].([]interface{}); ok {
		requiredStrs := make([]string, 0, len(required))
		for _, r := range required {
			if str, ok := r.(string); ok {
				requiredStrs = append(requiredStrs, str)
			}
		}
		if len(requiredStrs) > 0 {
			jsonSchema.Required = requiredStrs
		}
	} else if requiredStrs, ok := normalizedSchemaMap["required"].([]string); ok && len(requiredStrs) > 0 {
		jsonSchema.Required = requiredStrs
	}

	// Extract description
	if description, ok := normalizedSchemaMap["description"].(string); ok {
		jsonSchema.Description = schemas.Ptr(description)
	}

	// Extract additionalProperties
	if additionalProps, ok := normalizedSchemaMap["additionalProperties"].(bool); ok {
		jsonSchema.AdditionalProperties = &schemas.AdditionalPropertiesStruct{
			AdditionalPropertiesBool: &additionalProps,
		}
	}

	if additionalProps, ok := schemas.SafeExtractOrderedMap(normalizedSchemaMap["additionalProperties"]); ok {
		jsonSchema.AdditionalProperties = &schemas.AdditionalPropertiesStruct{
			AdditionalPropertiesMap: additionalProps,
		}
	}

	// Extract name/title
	if name, ok := normalizedSchemaMap["name"].(string); ok {
		jsonSchema.Name = schemas.Ptr(name)
	} else if title, ok := normalizedSchemaMap["title"].(string); ok {
		jsonSchema.Name = schemas.Ptr(title)
	}

	// Extract $defs (JSON Schema draft 2019-09+)
	if defs, ok := schemas.SafeExtractOrderedMap(normalizedSchemaMap["$defs"]); ok {
		jsonSchema.Defs = defs
	}

	// Extract definitions (legacy JSON Schema draft-07)
	if definitions, ok := schemas.SafeExtractOrderedMap(normalizedSchemaMap["definitions"]); ok {
		jsonSchema.Definitions = definitions
	}

	// Extract $ref
	if ref, ok := normalizedSchemaMap["$ref"].(string); ok {
		jsonSchema.Ref = schemas.Ptr(ref)
	}

	// Extract items (array element schema)
	if items, ok := schemas.SafeExtractOrderedMap(normalizedSchemaMap["items"]); ok {
		jsonSchema.Items = items
	}

	// Extract minItems
	if minItems, ok := toInt64(normalizedSchemaMap["minItems"]); ok {
		jsonSchema.MinItems = &minItems
	}

	// Extract maxItems
	if maxItems, ok := toInt64(normalizedSchemaMap["maxItems"]); ok {
		jsonSchema.MaxItems = &maxItems
	}

	// Extract anyOf
	if anyOf, ok := normalizedSchemaMap["anyOf"].([]interface{}); ok {
		anyOfMaps := make([]schemas.OrderedMap, 0, len(anyOf))
		for _, item := range anyOf {
			if om, ok := schemas.SafeExtractOrderedMap(item); ok {
				anyOfMaps = append(anyOfMaps, *om)
			}
		}
		if len(anyOfMaps) > 0 {
			jsonSchema.AnyOf = anyOfMaps
		}
	}

	// Extract oneOf
	if oneOf, ok := normalizedSchemaMap["oneOf"].([]interface{}); ok {
		oneOfMaps := make([]schemas.OrderedMap, 0, len(oneOf))
		for _, item := range oneOf {
			if om, ok := schemas.SafeExtractOrderedMap(item); ok {
				oneOfMaps = append(oneOfMaps, *om)
			}
		}
		if len(oneOfMaps) > 0 {
			jsonSchema.OneOf = oneOfMaps
		}
	}

	// Extract allOf
	if allOf, ok := normalizedSchemaMap["allOf"].([]interface{}); ok {
		allOfMaps := make([]schemas.OrderedMap, 0, len(allOf))
		for _, item := range allOf {
			if om, ok := schemas.SafeExtractOrderedMap(item); ok {
				allOfMaps = append(allOfMaps, *om)
			}
		}
		if len(allOfMaps) > 0 {
			jsonSchema.AllOf = allOfMaps
		}
	}

	// Extract format
	if format, ok := normalizedSchemaMap["format"].(string); ok {
		jsonSchema.Format = schemas.Ptr(format)
	}

	// Extract pattern
	if pattern, ok := normalizedSchemaMap["pattern"].(string); ok {
		jsonSchema.Pattern = schemas.Ptr(pattern)
	}

	// Extract minLength
	if minLength, ok := toInt64(normalizedSchemaMap["minLength"]); ok {
		jsonSchema.MinLength = &minLength
	}

	// Extract maxLength
	if maxLength, ok := toInt64(normalizedSchemaMap["maxLength"]); ok {
		jsonSchema.MaxLength = &maxLength
	}

	// Extract minimum
	if minimum, ok := toFloat64(normalizedSchemaMap["minimum"]); ok {
		jsonSchema.Minimum = &minimum
	}

	// Extract maximum
	if maximum, ok := toFloat64(normalizedSchemaMap["maximum"]); ok {
		jsonSchema.Maximum = &maximum
	}

	// Extract title (separate from name)
	if title, ok := normalizedSchemaMap["title"].(string); ok {
		jsonSchema.Title = schemas.Ptr(title)
	}

	// Extract default
	if defaultVal, exists := normalizedSchemaMap["default"]; exists {
		jsonSchema.Default = defaultVal
	}

	// Extract nullable
	if nullable, ok := normalizedSchemaMap["nullable"].(bool); ok {
		jsonSchema.Nullable = &nullable
	}

	// Extract enum
	if enum, ok := normalizedSchemaMap["enum"].([]interface{}); ok {
		enumStrs := make([]string, 0, len(enum))
		for _, e := range enum {
			if str, ok := e.(string); ok {
				enumStrs = append(enumStrs, str)
			}
		}
		if len(enumStrs) > 0 {
			jsonSchema.Enum = enumStrs
		}
	} else if enumStrs, ok := normalizedSchemaMap["enum"].([]string); ok && len(enumStrs) > 0 {
		jsonSchema.Enum = enumStrs
	}

	return jsonSchema
}

func NormalizeModelName(model string) string {
	model = strings.TrimSpace(model)
	if len(model) >= len("google/") && strings.EqualFold(model[:len("google/")], "google/") {
		strippedModel := model[len("google/"):]
		if schemas.IsGeminiModel(strippedModel) || schemas.IsVeoModel(strippedModel) || schemas.IsImagenModel(strippedModel) || schemas.IsGemmaModel(strippedModel) {
			return strippedModel
		}
	}
	return model
}

// buildOpenAIResponseFormat builds OpenAI response_format for JSON types
func buildOpenAIResponseFormat(responseJsonSchema interface{}, responseSchema *Schema) *schemas.ResponsesTextConfig {
	name := "json_response"

	var schemaMap map[string]interface{}

	// Try to use responseJsonSchema first
	if responseJsonSchema != nil {
		// The schema may be a plain map or an order-preserving OrderedMap
		// (e.g. when extracted from a Responses request).
		switch tv := responseJsonSchema.(type) {
		case map[string]interface{}:
			schemaMap = tv
		case *schemas.OrderedMap:
			if tv != nil {
				schemaMap = tv.ToMap() // shallow: nested OrderedMap values keep their order
			}
		case schemas.OrderedMap:
			schemaMap = tv.ToMap()
		}
		if schemaMap == nil {
			// Unsupported shape - fall back to json_object mode
			return &schemas.ResponsesTextConfig{
				Format: &schemas.ResponsesTextConfigFormat{
					Type: "json_object",
				},
			}
		}
	} else if responseSchema != nil {
		// Convert responseSchema to map using JSON marshaling and type normalization
		data, err := providerUtils.MarshalSorted(responseSchema)
		if err != nil {
			// If marshaling fails, fall back to json_object mode
			return &schemas.ResponsesTextConfig{
				Format: &schemas.ResponsesTextConfigFormat{
					Type: "json_object",
				},
			}
		}

		var rawMap map[string]interface{}
		if err := sonic.Unmarshal(data, &rawMap); err != nil {
			// If unmarshaling fails, fall back to json_object mode
			return &schemas.ResponsesTextConfig{
				Format: &schemas.ResponsesTextConfigFormat{
					Type: "json_object",
				},
			}
		}

		// Apply type normalization (convert types to lowercase)
		normalized := convertTypeToLowerCase(rawMap)
		var ok bool
		schemaMap, ok = normalized.(map[string]interface{})
		if !ok {
			// If type assertion fails, fall back to json_object mode
			return &schemas.ResponsesTextConfig{
				Format: &schemas.ResponsesTextConfigFormat{
					Type: "json_object",
				},
			}
		}
	} else {
		// No schema provided - use json_object mode
		return &schemas.ResponsesTextConfig{
			Format: &schemas.ResponsesTextConfigFormat{
				Type: "json_object",
			},
		}
	}

	// Extract name/title if present
	if title, ok := schemaMap["title"].(string); ok && title != "" {
		name = title
	}

	// Build JSONSchema with individual fields spread out
	jsonSchema := buildJSONSchemaFromMap(schemaMap)

	return &schemas.ResponsesTextConfig{
		Format: &schemas.ResponsesTextConfigFormat{
			Type:       "json_schema",
			Name:       schemas.Ptr(name),
			Strict:     schemas.Ptr(false),
			JSONSchema: jsonSchema,
		},
	}
}

// extractTypesFromValue extracts type strings from various formats (string, []string, []interface{})
func extractTypesFromValue(typeVal interface{}) []string {
	switch t := typeVal.(type) {
	case string:
		return []string{t}
	case []string:
		return t
	case []interface{}:
		types := make([]string, 0, len(t))
		for _, item := range t {
			if typeStr, ok := item.(string); ok {
				types = append(types, typeStr)
			}
		}
		return types
	default:
		return nil
	}
}

// normalizeSchemaForGemini recursively normalizes a JSON schema to be compatible with Gemini's API.
// This handles cases where:
// 1. type is an array like ["string", "null"] - kept as-is (Gemini supports this)
// 2. type is an array with multiple non-null types like ["string", "integer"] - converted to anyOf
// 3. Enums with nullable types need special handling
func normalizeSchemaForGemini(schema map[string]interface{}) map[string]interface{} {
	if schema == nil {
		return nil
	}

	normalized := make(map[string]interface{})
	for k, v := range schema {
		normalized[k] = v
	}

	// Handle type field if it's an array (e.g., ["string", "null"] or ["string", "integer"])
	if typeVal, exists := normalized["type"]; exists {
		types := extractTypesFromValue(typeVal)
		if len(types) > 1 {
			// Count non-null types
			nonNullTypes := make([]string, 0, len(types))
			hasNull := false
			for _, t := range types {
				if t != "null" {
					nonNullTypes = append(nonNullTypes, t)
				} else {
					hasNull = true
				}
			}

			// If we have multiple non-null types, we need to convert to anyOf
			// because Gemini only supports ["type", "null"] but not ["type1", "type2"]
			if len(nonNullTypes) > 1 {
				// Multiple non-null types - must use anyOf
				delete(normalized, "type")

				// Build anyOf with each non-null type
				anyOfSchemas := make([]interface{}, 0, len(types))
				for _, t := range nonNullTypes {
					typeSchema := map[string]interface{}{"type": t}
					anyOfSchemas = append(anyOfSchemas, typeSchema)
				}

				// If original had null, add it to anyOf
				if hasNull {
					anyOfSchemas = append(anyOfSchemas, map[string]interface{}{"type": "null"})
				}

				normalized["anyOf"] = anyOfSchemas

				// Remove enum from top level if present, as it may not be compatible with anyOf
				delete(normalized, "enum")
			} else if len(nonNullTypes) == 1 && hasNull {
				// Single non-null type with null - keep as array (Gemini supports this)
				normalized["type"] = []interface{}{nonNullTypes[0], "null"}
			} else if len(nonNullTypes) == 1 && !hasNull {
				// Single type only - simplify to string
				normalized["type"] = nonNullTypes[0]
			} else if len(nonNullTypes) == 0 && hasNull {
				// Only null type
				normalized["type"] = "null"
			}
		}
	}

	// Recursively normalize properties
	switch properties := schema["properties"].(type) {
	case map[string]interface{}:
		newProps := make(map[string]interface{})
		for key, prop := range properties {
			newProps[key] = normalizeSchemaValueForGemini(prop)
		}
		normalized["properties"] = newProps
	case *schemas.OrderedMap:
		newProps := schemas.NewOrderedMapWithCapacity(properties.Len())
		properties.Range(func(key string, prop interface{}) bool {
			newProps.Set(key, normalizeSchemaValueForGemini(prop))
			return true
		})
		normalized["properties"] = newProps
	case schemas.OrderedMap:
		newProps := schemas.NewOrderedMapWithCapacity(properties.Len())
		properties.Range(func(key string, prop interface{}) bool {
			newProps.Set(key, normalizeSchemaValueForGemini(prop))
			return true
		})
		normalized["properties"] = newProps
	}

	// Recursively normalize items (for arrays)
	switch schema["items"].(type) {
	case map[string]interface{}, *schemas.OrderedMap, schemas.OrderedMap:
		normalized["items"] = normalizeSchemaValueForGemini(schema["items"])
	}

	// Recursively normalize composition fields (anyOf, oneOf, allOf), which may
	// be []interface{} (JSON-decoded) or []schemas.OrderedMap (typed struct fields).
	for _, key := range []string{"anyOf", "oneOf", "allOf"} {
		switch schema[key].(type) {
		case []interface{}, []schemas.OrderedMap:
			normalized[key] = normalizeSchemaValueForGemini(schema[key])
		}
	}

	return normalized
}

// normalizeSchemaValueForGemini applies normalizeSchemaForGemini to a schema
// value that may be a plain map or an order-preserving OrderedMap; other values
// pass through unchanged.
func normalizeSchemaValueForGemini(v interface{}) interface{} {
	switch tv := v.(type) {
	case []interface{}:
		out := make([]interface{}, len(tv))
		for i, item := range tv {
			out[i] = normalizeSchemaValueForGemini(item)
		}
		return out
	case []schemas.OrderedMap:
		out := make([]schemas.OrderedMap, len(tv))
		for i := range tv {
			if normalized := normalizeOrderedSchemaForGemini(&tv[i]); normalized != nil {
				out[i] = *normalized
			} else {
				out[i] = tv[i]
			}
		}
		return out
	case map[string]interface{}:
		return normalizeSchemaForGemini(tv)
	case *schemas.OrderedMap:
		return normalizeOrderedSchemaForGemini(tv)
	case schemas.OrderedMap:
		if normalized := normalizeOrderedSchemaForGemini(&tv); normalized != nil {
			return *normalized
		}
		return tv
	}
	return v
}

// normalizeOrderedSchemaForGemini runs normalizeSchemaForGemini over an
// OrderedMap schema while preserving the original key order. Keys added by
// normalization (e.g. anyOf replacing a union type) are appended after the
// original keys in sorted order for determinism.
func normalizeOrderedSchemaForGemini(om *schemas.OrderedMap) *schemas.OrderedMap {
	if om == nil {
		return nil
	}
	normalized := normalizeSchemaForGemini(om.ToMap())
	out := schemas.NewOrderedMapWithCapacity(om.Len())
	for _, key := range om.Keys() {
		if value, ok := normalized[key]; ok {
			out.Set(key, value)
			delete(normalized, key)
		}
	}
	added := make([]string, 0, len(normalized))
	for key := range normalized {
		added = append(added, key)
	}
	sort.Strings(added)
	for _, key := range added {
		out.Set(key, normalized[key])
	}
	return out
}

// extractSchemaMapFromResponseFormat extracts the JSON schema from OpenAI's response_format
// structure. The schema may be a plain map or an order-preserving OrderedMap (e.g. when built
// from a Responses request); the result is used with ResponseJSONSchema.
func extractSchemaMapFromResponseFormat(responseFormat *interface{}) interface{} {
	rf, ok := schemas.ParseChatResponseFormat(responseFormat)
	if !ok || rf.Type != "json_schema" {
		return nil
	}

	// normalizeSchemaForGemini only rewrites union `type` arrays; on a schema
	// without any, it is an identity transform. Detect that case and hand Gemini
	// the client's own bytes instead of a re-encoding of them.
	if raw := rf.RawSchema(); len(raw) > 0 && !schemaNeedsGeminiNormalization(raw) {
		return raw
	}

	schemaObj, ok := rf.Schema()
	if !ok {
		return nil
	}

	switch schemaObj.(type) {
	case map[string]interface{}, *schemas.OrderedMap, schemas.OrderedMap:
		// Normalize the schema for Gemini compatibility
		return normalizeSchemaValueForGemini(schemaObj)
	}
	return nil
}

// containsJSONRefKey reports whether any object nested anywhere in raw carries a "$ref" key.
//
// Gemini reads {"$ref": "<displayName>"} inside function_response.response as a pointer to a
// multimodal part in function_response.parts and rejects the whole request with 400 ("does not
// match to a display_name") when no such part exists. Tool output uses "$ref" for ordinary
// reasons (JSON Schema, OpenAPI), so the converters send such a result as opaque text instead of
// a structured object (#7694). There is deliberately no byte-level pre-check: JSON lets any
// character of a key be written as a \uXXXX escape, and only the parser walk, which compares the
// unescaped key, catches every spelling.
func containsJSONRefKey(raw []byte) bool {
	found := false
	var walk func(v gjson.Result)
	walk = func(v gjson.Result) {
		isObject := v.IsObject()
		v.ForEach(func(key, value gjson.Result) bool {
			if isObject && key.String() == "$ref" {
				found = true
				return false
			}
			if value.IsObject() || value.IsArray() {
				walk(value)
			}
			return !found
		})
	}
	walk(gjson.ParseBytes(raw))
	return found
}

// geminiFunctionOutputValue returns a function result for embedding under a key of
// function_response.response: raw JSON when output is valid JSON with no "$ref" key at any
// depth, otherwise the string itself so Gemini treats it as opaque text (#7694).
func geminiFunctionOutputValue(output string) any {
	if json.Valid([]byte(output)) && !containsJSONRefKey([]byte(output)) {
		return json.RawMessage(output)
	}
	return output
}

// extractFunctionResponseOutput extracts the output text from a FunctionResponse.
// It unwraps only the documented {"output": X} envelope, where "output" is the sole key.
// Any sibling field (stderr, ok, error, ...) means the whole object is the tool result,
// so the raw response is returned intact rather than dropping the siblings.
// Returns an empty string if the response is nil.
func extractFunctionResponseOutput(funcResp *FunctionResponse) string {
	if funcResp == nil || funcResp.Response == nil {
		return ""
	}

	var respMap map[string]json.RawMessage
	if err := sonic.Unmarshal(funcResp.Response, &respMap); err == nil && len(respMap) == 1 {
		if outputVal, ok := respMap["output"]; ok {
			var outputStr string
			if err := sonic.Unmarshal(outputVal, &outputStr); err == nil {
				return outputStr
			}
			return string(outputVal)
		}
	}

	// No sole "output" key, or not a JSON object: return the raw JSON
	return string(funcResp.Response)
}

// decodeBase64StringToBytes decodes a base64-encoded string into raw bytes.
//
// It accepts both standard base64 and URL-safe base64 encodings.
// URL-safe characters ('_' and '-') are converted back to their
// standard equivalents ('/' and '+') before decoding.
//
// If the input is missing padding, decodeBase64StringToBytes appends the required
// '=' characters so that the length becomes a multiple of 4.
// Returns an error if the base64 input is invalid.
func decodeBase64StringToBytes(b64 string) ([]byte, error) {
	// Convert URL-safe base64 to standard base64
	standardBase64 := strings.ReplaceAll(strings.ReplaceAll(b64, "_", "/"), "-", "+")

	// Add padding if necessary to make length a multiple of 4
	switch len(standardBase64) % 4 {
	case 2:
		standardBase64 += "=="
	case 3:
		standardBase64 += "="
	}

	decoded, err := base64.StdEncoding.DecodeString(standardBase64)
	if err != nil {
		return nil, err
	}
	return decoded, nil
}

// encodeBytesToBase64String encodes raw bytes into a standard base64 string.
//
// It uses standard base64 encoding (not URL-safe) to ensure compatibility
// with APIs and SDKs that expect RFC 4648 base64 format.
//
// If the input byte slice is empty or nil, an empty string is returned.
func encodeBytesToBase64String(bytes []byte) string {
	var base64str string

	if len(bytes) > 0 {
		// Use standard base64 encoding to match external SDK expectations
		base64str = base64.StdEncoding.EncodeToString(bytes)
	}

	return base64str
}

// downloadImageFromURL downloads an image from a URL and returns the base64-encoded string.
// It goes through the shared resource fetcher, so the download uses the serving
// provider's proxy, accepts http/https only, connects to public addresses only and
// is bounded in size and time like every other remote resource Bifrost fetches.
func downloadImageFromURL(ctx context.Context, imageURL string) (string, error) {
	_, encoded, err := providerUtils.FetchAndEncodeURL(ctx, imageURL)
	if err != nil {
		return "", fmt.Errorf("failed to download image: %w", err)
	}
	return encoded, nil
}

// tokenToBytes converts a token string to its UTF-8 byte representation as []int
func tokenToBytes(token string) []int {
	bytes := []byte(token)
	result := make([]int, len(bytes))
	for i, b := range bytes {
		result[i] = int(b)
	}
	return result
}

// ConvertGeminiLogprobsResultToBifrost converts a Gemini LogprobsResult to Bifrost BifrostLogProbs
func ConvertGeminiLogprobsResultToBifrost(result *LogprobsResult) *schemas.BifrostLogProbs {
	if result == nil || len(result.ChosenCandidates) == 0 {
		return nil
	}

	content := make([]schemas.ContentLogProb, len(result.ChosenCandidates))
	for i, chosen := range result.ChosenCandidates {
		content[i] = schemas.ContentLogProb{
			Token:   chosen.Token,
			LogProb: float64(chosen.LogProbability),
			Bytes:   tokenToBytes(chosen.Token),
		}
		if i < len(result.TopCandidates) && result.TopCandidates[i] != nil {
			for _, tc := range result.TopCandidates[i].Candidates {
				content[i].TopLogProbs = append(content[i].TopLogProbs, schemas.LogProb{
					Token:   tc.Token,
					LogProb: float64(tc.LogProbability),
					Bytes:   tokenToBytes(tc.Token),
				})
			}
		}
	}
	return &schemas.BifrostLogProbs{Content: content}
}

// mimeTypeFromURI returns the IANA MIME type a URI's own file extension declares, or "" when the
// URI does not state one.
//
// Vertex rejects a fileData part that carries no mimeType ("Unable to submit request because it
// has an empty mimeType parameter in fileData"), while the Gemini API infers it. The OpenAI
// dialect has no field for a file's type, so a PDF referenced by URL through /openai reached
// Vertex typeless and 400'd - with a body byte-identical to the one gemini accepted.
//
// Deliberately NOT a default. Bifrost previously stamped every typeless fileData as
// application/pdf, which sent a lie upstream for non-PDF content; filedata_mime_test.go pins that
// bug shut. Reading an extension the caller already wrote is not the same as inventing a type, so
// an extensionless URI - notably the Files API form https://.../v1beta/files/abc - still yields "".
// The one exception is a YouTube URL, which Gemini only reads as a video: it yields video/mp4.
//
// The table is explicit rather than mime.TypeByExtension because that consults the host's
// /etc/mime.types and appends charset parameters, making the wire format depend on the machine
// Bifrost happens to run on.
var uriExtensionMIMETypes = map[string]string{
	".pdf":  "application/pdf",
	".txt":  "text/plain",
	".csv":  "text/csv",
	".md":   "text/markdown",
	".html": "text/html",
	".json": "application/json",
	".xml":  "application/xml",
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".webp": "image/webp",
	".gif":  "image/gif",
	".heic": "image/heic",
	".heif": "image/heif",
	".mp3":  "audio/mpeg",
	".wav":  "audio/wav",
	".ogg":  "audio/ogg",
	".flac": "audio/flac",
	".aac":  "audio/aac",
	".m4a":  "audio/m4a",
	".mp4":  "video/mp4",
	".mov":  "video/quicktime",
	".webm": "video/webm",
	".avi":  "video/x-msvideo",
	".mpeg": "video/mpeg",
}

// AudioMIMETypeFromURI returns the audio/* type a URI's own file extension declares, or "" when
// the URI states no extension or a non-audio one. Vertex forwards gs:// audio as fileData and
// needs a type it can send; this never invents one.
func AudioMIMETypeFromURI(uri string) string {
	if mimeType := mimeTypeFromURI(uri); strings.HasPrefix(mimeType, "audio/") {
		return mimeType
	}
	return ""
}

func mimeTypeFromURI(uri string) string {
	if uri == "" {
		return ""
	}
	// Strip query and fragment first: "report.pdf?sig=abc" must still resolve, and a "." inside a
	// query value must not be mistaken for the extension.
	name := uri
	if i := strings.IndexAny(name, "?#"); i >= 0 {
		name = name[:i]
	}
	// Only the LAST path segment can carry the extension. Without this, a versioned directory such
	// as "/v1.2/files/abc" would look like an ".2/files/abc" extension.
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	if dot := strings.LastIndex(name, "."); dot >= 0 {
		if mimeType, ok := uriExtensionMIMETypes[strings.ToLower(name[dot:])]; ok {
			return mimeType
		}
	}
	if IsYouTubeHost(uriHost(uri)) {
		return "video/mp4"
	}
	return ""
}

// uriHost returns an absolute URI's host without allocating: the authority after "://", minus any
// userinfo and port. It returns "" when the URI has no scheme.
func uriHost(uri string) string {
	scheme, rest, ok := strings.Cut(uri, "://")
	if !ok || scheme == "" || strings.ContainsAny(scheme, "/?#") {
		return ""
	}
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	if i := strings.LastIndexByte(rest, '@'); i >= 0 {
		rest = rest[i+1:]
	}
	if i := strings.LastIndexByte(rest, ':'); i >= 0 && !strings.HasSuffix(rest, "]") {
		rest = rest[:i]
	}
	return rest
}

// youTubeHosts are the hosts whose video URLs Gemini and Vertex read themselves from a fileUri.
var youTubeHosts = map[string]bool{"youtube.com": true, "www.youtube.com": true, "m.youtube.com": true, "youtu.be": true}

// IsYouTubeHost reports whether host is a YouTube host, compared case-insensitively.
func IsYouTubeHost(host string) bool {
	if len(host) > len("www.youtube.com") { // the longest entry; skips lowercasing and hashing other hosts
		return false
	}
	return youTubeHosts[strings.ToLower(host)]
}

// schemaNeedsGeminiNormalization reports whether a raw JSON Schema contains any
// `type` whose value is an array (e.g. ["string","null"]). That is the only
// construct normalizeSchemaForGemini rewrites, so a schema without one can be
// forwarded byte for byte instead of being decoded and re-encoded.
func schemaNeedsGeminiNormalization(raw []byte) bool {
	return resultNeedsGeminiNormalization(gjson.ParseBytes(raw))
}

// geminiTypeArrayNeedsRewrite reports whether normalizeSchemaForGemini would actually
// change an array-valued "type", rather than reproduce it.
//
// The distinction matters because flagging every type array kept the very common nullable
// shape ["string","null"] off the raw-bytes fast path, for a rewrite that reproduces the
// same two entries -- and the decode/re-encode round trip that came with it reformatted
// unrelated numeric literals elsewhere in the schema (1.50 arriving as 1.5).
//
// It mirrors extractTypesFromValue, which silently drops non-string entries: if any are
// present the normalizer's output cannot equal the input, so that forces a rewrite too.
func geminiTypeArrayNeedsRewrite(value gjson.Result) bool {
	stringEntries, nonNull, foreign := 0, 0, 0
	value.ForEach(func(_, entry gjson.Result) bool {
		if entry.Type != gjson.String {
			foreign++
			return true
		}
		stringEntries++
		if entry.String() != "null" {
			nonNull++
		}
		return true
	})

	if foreign > 0 {
		// Dropped by extractTypesFromValue, so the rewritten array differs from the input.
		return true
	}
	if stringEntries <= 1 {
		// normalizeSchemaForGemini's entire type block is guarded by len(types) > 1.
		return false
	}
	if nonNull > 1 {
		return true // multiple non-null types are rebuilt as anyOf
	}
	if nonNull == 0 {
		return true // an all-null array collapses to the "null" scalar
	}
	// One non-null type beside null is rewritten to exactly two entries, so it is the
	// identity only when the input already had exactly those two.
	return stringEntries != 2
}

func resultNeedsGeminiNormalization(result gjson.Result) bool {
	needs := false
	switch {
	case result.IsObject():
		result.ForEach(func(key, value gjson.Result) bool {
			if key.String() == "type" && value.IsArray() && geminiTypeArrayNeedsRewrite(value) {
				needs = true
				return false
			}
			if resultNeedsGeminiNormalization(value) {
				needs = true
				return false
			}
			return true
		})
	case result.IsArray():
		result.ForEach(func(_, value gjson.Result) bool {
			if resultNeedsGeminiNormalization(value) {
				needs = true
				return false
			}
			return true
		})
	}
	return needs
}

func ptrEqual[T comparable](a, b *T) bool {
	return a == b || (a != nil && b != nil && *a == *b)
}
