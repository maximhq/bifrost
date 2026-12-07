package openai

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// CustomResponseHandler is a function that produces a Bifrost response from a Bifrost request.
// T is the concrete Bifrost response type (e.g. BifrostEmbeddingResponse, BifrostTextCompletionResponse, BifrostChatResponse, BifrostResponsesResponse, BifrostImageGenerationResponse, BifrostTranscriptionResponse).
type responseHandler[T any] func(responseBody []byte, response *T, requestBody []byte, sendBackRawRequest bool, sendBackRawResponse bool) (rawRequest interface{}, rawResponse interface{}, bifrostErr *schemas.BifrostError)

// ---- Name-based capability defaults ----
//
// Used when the datasheet publishes no row for a (provider, model) pair. Caps
// gates in this package pass one of these as their fallback.

// defaultSupportsReasoningContentBlocks: gpt-oss and every vLLM-served model carry
// replayed reasoning as content blocks; the o-series and GPT-5 carry it as summary[] entries.
func defaultSupportsReasoningContentBlocks(provider schemas.ModelProvider, model string) bool {
	return provider == schemas.VLLM || isGPTOSS(model)
}

// isGPTOSS reports whether model is gpt-oss, which accepts sampling params at any effort.
func isGPTOSS(model string) bool { return strings.Contains(strings.ToLower(model), "gpt-oss") }

// reasoningEffortUnsupported reports whether the row says the model takes no
// reasoning effort: the unsupported_fields entry wins, then the boolean flag.
func reasoningEffortUnsupported(caps schemas.ModelCaps) bool {
	if caps.FieldUnsupported(schemas.FieldReasoningEffort, false) {
		return true
	}
	return !caps.SupportsReasoningEffort(true)
}

// withoutReasoningEffort removes the effort from caller-supplied passthrough
// params, in both the nested reasoning.effort and the flat reasoning_effort
// spelling: a row that rejects reasoning_effort must keep the field out of the
// merged body too. Returns the map unchanged when it carries neither.
func withoutReasoningEffort(extra map[string]interface{}) map[string]interface{} {
	if extra == nil {
		return nil
	}
	_, dropFlat := extra["reasoning_effort"]
	dropNested, dropReasoning := false, false
	var reasoning interface{}
	switch r := extra["reasoning"].(type) {
	case map[string]interface{}:
		if _, ok := r["effort"]; ok {
			stripped := maps.Clone(r)
			delete(stripped, "effort")
			dropNested, dropReasoning, reasoning = true, len(stripped) == 0, stripped
		}
	case map[string]string:
		if _, ok := r["effort"]; ok {
			remaining := make(map[string]interface{}, len(r))
			for k, v := range r {
				if k != "effort" {
					remaining[k] = v
				}
			}
			dropNested, dropReasoning, reasoning = true, len(remaining) == 0, remaining
		}
	case json.RawMessage:
		// Edited as bytes: decoding would round an unrelated integer past 2^53.
		if stripped, drop := stripRawEffort(r); drop {
			dropNested, dropReasoning, reasoning = true, stripped == nil, stripped
		}
	default:
		// Any other value (a Go struct, a typed map) reaches the wire through
		// its own marshal, so it is marshaled here and edited as bytes, which
		// keeps the shape the caller wrote. The marshal is the sorted one the
		// passthrough merge uses, so the filter inspects the same representation
		// it sends. A value carrying no effort, or failing to marshal, is left
		// untouched.
		if r == nil {
			break
		}
		encoded, err := utils.MarshalSorted(r)
		if err != nil {
			break
		}
		if stripped, drop := stripRawEffort(encoded); drop {
			dropNested, dropReasoning, reasoning = true, stripped == nil, stripped
		}
	}
	if !dropFlat && !dropNested {
		return extra
	}
	clone := maps.Clone(extra)
	if dropFlat {
		delete(clone, "reasoning_effort")
	}
	if dropNested {
		if dropReasoning {
			delete(clone, "reasoning")
		} else {
			clone["reasoning"] = reasoning
		}
	}
	return clone
}

// stripRawEffort removes effort from a raw reasoning object without decoding it,
// so every other value keeps its exact bytes. It reports whether effort was
// there; a nil result means the object held nothing else and must be dropped
// whole. Every occurrence of the key is removed, so a document that repeats it
// cannot leave an effort behind, and the leftover object is compared compacted,
// so a formatted one that only held the effort counts as empty too. A value that
// is not a JSON object, or does not parse, is left alone.
func stripRawEffort(raw json.RawMessage) (json.RawMessage, bool) {
	if !utils.JSONFieldExists(raw, "effort") {
		return raw, false
	}
	// One delete removes one member, so the loop is what makes a duplicate key
	// safe: a single pass would leave the last one on the wire.
	current := []byte(raw)
	for utils.JSONFieldExists(current, "effort") {
		stripped, err := utils.DeleteJSONField(current, "effort")
		if err != nil || len(stripped) == len(current) {
			// The key could not be removed, so the value is left as it came rather
			// than reported stripped while still carrying an effort.
			return raw, false
		}
		current = stripped
	}
	if len(bytes.TrimSpace(current)) == 0 {
		return nil, true
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, current); err == nil && compacted.String() == "{}" {
		return nil, true
	}
	return json.RawMessage(current), true
}

// rowlessCustomProvider reports whether the request targets a custom provider
// that has no capability row for its model. With no row there is nothing to
// normalize an effort against, so the name-based fallback ladder must not be
// applied to it. The custom-provider marker alone misses a custom hosted on a
// standard base family, which bifrost marks false, so the base identity is
// checked too.
func rowlessCustomProvider(ctx *schemas.BifrostContext, provider schemas.ModelProvider, caps schemas.ModelCaps) bool {
	if caps.Record() != nil {
		return false
	}
	if ctx != nil {
		if custom, ok := ctx.Value(schemas.BifrostContextKeyIsCustomProvider).(bool); ok && custom {
			return true
		}
	}
	return schemas.ResolveBaseProvider(ctx, provider) != provider
}

// joinReasoningBlocks collapses reasoning text blocks into one, in order, joined by "\n" as
// vLLM's harmony reader does; vLLM's general reader keeps only content[0]. Blocks holding
// anything but reasoning text are returned unchanged.
func joinReasoningBlocks(blocks []schemas.ResponsesMessageContentBlock) []schemas.ResponsesMessageContentBlock {
	if len(blocks) < 2 {
		return blocks
	}
	var b strings.Builder
	for _, block := range blocks {
		if block.Type != schemas.ResponsesOutputMessageContentTypeReasoning || block.Text == nil {
			return blocks
		}
		if *block.Text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(*block.Text)
	}
	return []schemas.ResponsesMessageContentBlock{{Type: schemas.ResponsesOutputMessageContentTypeReasoning, Text: schemas.Ptr(b.String())}}
}

// IsOpenAIReasoningModel matches OpenAI-family models that accept
// reasoning.effort: the o1/o3/o4 series, GPT-5.x, GPT-6.x, and gpt-oss. Broader
// than isOSeriesModel, which covers the o-series alone.
func IsOpenAIReasoningModel(model string) bool {
	_, parsedModel := schemas.ParseModelString(model, schemas.OpenAI)
	if parsedModel != "" {
		model = parsedModel
	}
	modelLower := strings.ToLower(model)
	if strings.Contains(modelLower, "gpt-oss") {
		return true
	}
	for _, prefix := range []string{"o1", "o3", "o4"} {
		if strings.HasPrefix(modelLower, prefix) {
			if len(modelLower) == len(prefix) ||
				modelLower[len(prefix)] == '-' ||
				modelLower[len(prefix)] == '_' {
				return true
			}
		}
		if strings.Contains(modelLower, "-"+prefix+"-") ||
			strings.Contains(modelLower, "_"+prefix+"_") ||
			strings.HasSuffix(modelLower, "-"+prefix) ||
			strings.HasSuffix(modelLower, "_"+prefix) {
			return true
		}
	}
	return strings.Contains(modelLower, "gpt-5") || strings.Contains(modelLower, "gpt-6")
}

// defaultCanDisableReasoning: reasoning.effort "none" exists from GPT-5.1 on.
// GPT-6 Sol and Luna support it, while GPT-6 Astra and unknown GPT-6 variants
// conservatively remain always-reasoning.
func defaultCanDisableReasoning(model string) bool {
	m := bareModelLower(model)
	switch {
	case strings.Contains(m, "gpt-6-sol"), strings.Contains(m, "gpt-6-luna"):
		return true
	case strings.Contains(m, "gpt-6"), acceptsMinimalEffort(m):
		return false
	case strings.Contains(m, "gpt-5"):
		return !strings.Contains(m, "-pro")
	default:
		return !IsOpenAIReasoningModel(m) || strings.Contains(m, "gpt-oss")
	}
}

// defaultSupportsToolSearch is the name-based fallback for
// ModelCaps.SupportsToolSearch on OpenAI wires. OpenAI documents tool_search and
// defer_loading on the Responses API for gpt-5.4 and later
// (https://developers.openai.com/api/docs/guides/tools-tool-search). Azure and
// Bedrock serve the same OpenAI models on the same wire; other OpenAI-compatible
// backends are not assumed to understand defer_loading.
// SupportsToolSearch reports whether provider serves model with OpenAI's tool search
// (and so accepts defer_loading), the gate ToOpenAIResponsesRequest applies.
func SupportsToolSearch(provider schemas.ModelProvider, model string) bool {
	return schemas.ResolveModelCaps(provider, model).SupportsToolSearch(defaultSupportsToolSearch(provider, model))
}

func defaultSupportsToolSearch(provider schemas.ModelProvider, model string) bool {
	switch provider {
	case schemas.OpenAI, schemas.Azure, schemas.Bedrock, schemas.BedrockMantle:
	default:
		return false
	}
	m := bareModelLower(model)
	return strings.Contains(m, "gpt-5.4") ||
		strings.Contains(m, "gpt-5.5") ||
		strings.Contains(m, "gpt-5.6") ||
		strings.Contains(m, "gpt-6")
}

// defaultSupportsAsyncTools: async tool calling is GPT-6 Astra and later.
func defaultSupportsAsyncTools(model string) bool {
	return strings.Contains(bareModelLower(model), "gpt-6")
}

// defaultReasoningEffort is the name-based fallback for
// ModelCaps.DefaultReasoningEffort, per OpenAI's model pages: GPT-5.1 through
// GPT-5.4 default to "none", the -pro variants to "high", and every other
// reasoning model (o-series, gpt-5, gpt-5.5, gpt-5.6, gpt-6) to "medium".
// Non-reasoning models answer "".
func defaultReasoningEffort(model string) string {
	if !IsOpenAIReasoningModel(model) {
		return ""
	}
	m := bareModelLower(model)
	switch {
	case strings.Contains(m, "-pro"):
		return schemas.ReasoningEffortHigh
	case strings.Contains(m, "gpt-5.1"), strings.Contains(m, "gpt-5.2"),
		strings.Contains(m, "gpt-5.3"), strings.Contains(m, "gpt-5.4"):
		return schemas.ReasoningEffortNone
	default:
		return schemas.ReasoningEffortMedium
	}
}

// omittedEffortReasons reports whether the model still reasons when
// reasoning.effort is omitted: the datasheet's default_reasoning_effort, else
// the name-based default.
func omittedEffortReasons(caps schemas.ModelCaps, model string) bool {
	record := caps.Record()
	// A row saying outright that the model does not reason outranks the name-based
	// default: no default effort can make an omitted effort count as reasoning.
	if record != nil && record.SupportsReasoning != nil && !*record.SupportsReasoning {
		return false
	}
	// An explicit empty default means the model never reasons; only an absent
	// default falls through to ladder inference.
	if record != nil && record.DefaultReasoningEffort != nil && *record.DefaultReasoningEffort == "" {
		return false
	}
	effort := caps.DefaultReasoningEffort(defaultReasoningEffort(model))
	if effort == "" {
		// No declared default: a row that can never disable reasoning still
		// reasons when the caller omits effort. A row that leaves
		// supports_reasoning unset answers from its effort ladder.
		supports := caps.SupportsReasoning(false)
		if record != nil && record.SupportsReasoning == nil {
			supports = caps.SupportsReasoningEffort(false)
		}
		return supports && !caps.CanDisableReasoning(true)
	}
	if effort == schemas.ReasoningEffortNone {
		// A row that cannot disable reasoning keeps reasoning on when effort is
		// omitted, even when its name-based default is "none".
		return !caps.CanDisableReasoning(defaultCanDisableReasoning(model))
	}
	// A row can spell its disabled default in its own dialect (none → off), and a
	// default inherited from a base row arrives in THAT row's dialect while the
	// custom row may rename the disabled state differently. Comparing the strings
	// would read either as reasoning, so the test is semantic: the default disables
	// reasoning when the row recognises it as its disabled label, or when it names no
	// effort at all. Only on a model that can disable reasoning — an always-reasoning
	// row maps "none" onto its lowest rung, which is not the disabled state.
	if caps.CanDisableReasoning(defaultCanDisableReasoning(model)) &&
		(caps.IsDisabledEffortLabel(effort) || !caps.NamesReasoningEffort(effort, nil)) {
		return false
	}
	return true
}

// defaultEffortControl widens the base low/medium/high ladder with the effort
// levels a model natively accepts. Only the widening is name-derived; the
// datasheet's per-level booleans take precedence when a row exists.
func defaultEffortControl(provider schemas.ModelProvider, model string) *schemas.EffortControl {
	levels := []string{schemas.ReasoningEffortLow, schemas.ReasoningEffortMedium, schemas.ReasoningEffortHigh}
	// BytePlus Ark accepts minimal/low/medium/high on every reasoning model; Baseten
	// Model APIs accepts minimal through max, and models without a level ignore it.
	if acceptsMinimalEffort(model) || provider == schemas.BytePlus || provider == schemas.Baseten {
		levels = append([]string{schemas.ReasoningEffortMinimal}, levels...)
	}
	if includeXHighInDefaultLadder(provider, model) {
		levels = append(levels, schemas.ReasoningEffortXHigh)
	}
	// MiniMax accepts "max" on every chat model (and defaults to it); M2.x ignores effort entirely.
	if acceptsMaxEffort(model) || provider == schemas.MiniMax || provider == schemas.Baseten {
		levels = append(levels, schemas.ReasoningEffortMax)
	}
	return &schemas.EffortControl{Levels: levels}
}

// defaultEffortControlFor applies the base family's provider-keyed ladder rules
// (BytePlus, MiniMax, Baseten) to a custom provider; OpenAI/Azure/xAI stay
// name-based on the hosted catalog, so a custom key keeps the client's xhigh.
func defaultEffortControlFor(provider, base schemas.ModelProvider, model string) *schemas.EffortControl {
	custom := provider != base
	switch base {
	case schemas.BytePlus, schemas.MiniMax, schemas.Baseten:
		provider = base
	}
	control := defaultEffortControl(provider, model)
	// Ark's no-max cap is scoped to custom providers; built-in BytePlus keeps the name ladder.
	if custom && base == schemas.BytePlus {
		control.Levels = slices.DeleteFunc(control.Levels, func(l string) bool { return l == schemas.ReasoningEffortMax })
	}
	return control
}

// includeXHighInDefaultLadder reports whether the OpenAI-dialect fallback
// ladder should list "xhigh". OpenAI, Azure, and xAI still use the hosted
// catalog (gpt-5.2+ / Grok prefixes). Every other destination — built-in
// vLLM/Ollama/SGL and custom providers with base_provider_type openai —
// keeps the client value, because OpenAI model prefixes are the wrong
// oracle for those upstreams.
func includeXHighInDefaultLadder(provider schemas.ModelProvider, model string) bool {
	switch provider {
	case schemas.OpenAI, schemas.Azure, schemas.XAI:
		return acceptsXHighEffort(model)
	case schemas.BytePlus:
		// Ark's ladder tops out at high and rejects xhigh.
		return false
	default:
		return true
	}
}

// normalizeReasoningEffort maps effort onto the levels the destination accepts.
// A datasheet record for the provider wins; without one, the fallback ladder
// keeps xhigh for OpenAI-compatible destinations (see includeXHighInDefaultLadder).
func normalizeReasoningEffort(provider schemas.ModelProvider, caps schemas.ModelCaps, effort string) string {
	if provider == "" {
		provider = caps.Provider()
	}
	return caps.NormalizeReasoningEffort(effort, defaultEffortControlFor(provider, caps.Provider(), caps.Model()))
}

// acceptsXHighEffort reports models that natively accept "xhigh" effort. The
// ladder is shared by every OpenAI-dialect provider, so non-OpenAI families
// supporting the tier are recognised here too — otherwise their "xhigh" is
// downgraded to "high" before the provider-specific compat pass ever runs.
func acceptsXHighEffort(model string) bool {
	modelLower := bareModelLower(model)
	if schemas.SupportsGrokXHighReasoningEffort(modelLower) {
		return true
	}
	// Substring, not prefix: bareModelLower strips only one leading segment, so
	// real catalog IDs keep a region or vendor namespace ("azure/eu/gpt-5.2" →
	// "eu/gpt-5.2"). These needles carry the full version, so they cannot
	// over-match a different revision.
	return strings.Contains(modelLower, "gpt-5.2") ||
		strings.Contains(modelLower, "gpt-5.3-codex") ||
		strings.Contains(modelLower, "gpt-5.4") ||
		strings.Contains(modelLower, "gpt-5.5") ||
		strings.Contains(modelLower, "gpt-5.6") ||
		strings.Contains(modelLower, "gpt-6")
}

// defaultReasoningContexts is the name-based fallback for
// ModelCaps.SupportedReasoningContexts, used when the datasheet says nothing:
// the base "auto"/"current_turn" pair, widened with "all_turns" for the
// families that accept it.
func defaultReasoningContexts(model string) []string {
	contexts := []string{schemas.ReasoningContextAuto, schemas.ReasoningContextCurrentTurn}
	if acceptsAllTurnsContext(model) {
		contexts = append(contexts, schemas.ReasoningContextAllTurns)
	}
	return contexts
}

// acceptsAllTurnsContext reports models that accept reasoning.context
// "all_turns". OpenAI documents it as the GPT-5.6 default
// with earlier models defaulting to "current_turn"
// (https://developers.openai.com/api/docs/guides/reasoning); gpt-5.4 and
// gpt-5.5 (incl. -pro) accept it too, while the original gpt-5 family (incl.
// -pro), gpt-5.1..5.3 and the o-series answer 400 "Supported values are:
// 'auto' and 'current_turn'". Same substring matching as acceptsXHighEffort.
func acceptsAllTurnsContext(model string) bool {
	m := bareModelLower(model)
	return strings.Contains(m, "gpt-5.4") ||
		strings.Contains(m, "gpt-5.5") ||
		strings.Contains(m, "gpt-5.6") ||
		strings.Contains(m, "gpt-6")
}

// acceptsMinimalEffort reports models that natively accept "minimal" effort:
// only the original GPT-5 trio. Every later dot-revision dropped it from the
// reasoning.effort enum in favour of "none"/"xhigh"/"max".
//
// Matched on a boundary rather than a substring: "gpt-5" is a literal prefix of
// "gpt-5.1", "gpt-5.2" and so on, so strings.Contains would grant minimal to
// exactly the revisions that removed it.
func acceptsMinimalEffort(model string) bool {
	m := bareModelLower(model)
	i := strings.Index(m, "gpt-5")
	if i < 0 {
		return false
	}
	rest := strings.TrimPrefix(m[i+len("gpt-5"):], "-mini")
	rest = strings.TrimPrefix(rest, "-nano")
	// "" is the base model and "-2025-08-07" a dated snapshot. A leading "." is
	// a dot-revision; anything else is a variant (-codex, -pro, -chat, -search).
	return rest == "" || strings.HasPrefix(rest, "-2")
}

// acceptsMaxEffort reports models that natively accept "max" effort.
func acceptsMaxEffort(model string) bool {
	modelLower := bareModelLower(model)
	return strings.Contains(modelLower, "gpt-5.6") ||
		strings.Contains(modelLower, "gpt-6") ||
		strings.Contains(modelLower, "deepseek-v4") ||
		strings.Contains(modelLower, "glm-5.2")
}

// bareModelLower strips any provider prefix and lowercases, so the effort
// ladders match on "gpt-5.4" whether or not the caller sent "openai/gpt-5.4".
func bareModelLower(model string) string {
	if _, parsed := schemas.ParseModelString(model, schemas.OpenAI); parsed != "" {
		model = parsed
	}
	return strings.ToLower(model)
}

func ConvertOpenAIMessagesToBifrostMessages(messages []OpenAIMessage) []schemas.ChatMessage {
	bifrostMessages := make([]schemas.ChatMessage, len(messages))
	for i, message := range messages {
		bifrostMessages[i] = schemas.ChatMessage{
			Name:            message.Name,
			Role:            message.Role,
			Content:         message.Content,
			ChatToolMessage: message.ChatToolMessage,
		}
		if message.OpenAIChatAssistantMessage != nil {
			// Callers replay assistant reasoning under any of three keys. Normalize them
			// onto Reasoning so downstream provider logic sees replayed reasoning
			// regardless of spelling — DeepSeek in particular gates thinking on it.
			reasoning := message.OpenAIChatAssistantMessage.Reasoning
			if reasoning == nil {
				reasoning = message.OpenAIChatAssistantMessage.ReasoningAlias
			}
			if reasoning == nil {
				for _, detail := range message.OpenAIChatAssistantMessage.ReasoningDetails {
					if detail.Text != nil {
						reasoning = detail.Text
						break
					}
				}
			}
			bifrostMessages[i].ChatAssistantMessage = &schemas.ChatAssistantMessage{
				Refusal:          message.OpenAIChatAssistantMessage.Refusal,
				Reasoning:        reasoning,
				ReasoningDetails: message.OpenAIChatAssistantMessage.ReasoningDetails,
				Annotations:      message.OpenAIChatAssistantMessage.Annotations,
				ToolCalls:        message.OpenAIChatAssistantMessage.ToolCalls,
			}
		}
		bifrostMessages[i].AttachMessageCacheControl(message.CacheControl)
	}
	return bifrostMessages
}

// ConvertBifrostMessagesToOpenAIMessages converts Bifrost chat messages to the
// OpenAI wire format, dropping neutral-format fields the OpenAI wire has no
// carrier for. Over-long tool call IDs are stripped of embedded provider
// reasoning signatures, and tool messages lose is_error so providers that reject
// unknown message parameters never see it.
// Media a tool returned becomes a text placeholder, since a Chat tool message
// takes text only; ToOpenAIChatRequest moves the images into user content
// instead when the destination model accepts images.
// The caller's messages are never mutated: shared pointers are cloned before edit.
func ConvertBifrostMessagesToOpenAIMessages(messages []schemas.ChatMessage) []OpenAIMessage {
	return convertBifrostMessagesToOpenAIMessages(messages, false)
}

// convertBifrostMessagesToOpenAIMessages is ConvertBifrostMessagesToOpenAIMessages
// with hoistToolImages choosing what happens to a tool's images. When it is
// true they move into user content after the run of tool results; when false
// they become placeholders, because a model without image input rejects an
// image_url part outright and the placeholder keeps the request valid.
func convertBifrostMessagesToOpenAIMessages(messages []schemas.ChatMessage, hoistToolImages bool) []OpenAIMessage {
	hasToolImages := false
	keepToolImage := func(block schemas.ChatContentBlock) bool {
		if !hoistToolImages || !schemas.IsImageBlock(block) || block.ImageURLStruct.URL == "" {
			return false
		}
		hasToolImages = true
		return true
	}
	openaiMessages := make([]OpenAIMessage, len(messages))
	for i, message := range messages {
		openaiMessages[i] = OpenAIMessage{
			Name:            message.Name,
			Role:            message.Role,
			Content:         message.Content,
			ChatToolMessage: message.ChatToolMessage,
		}
		// Preserve portable images until they can be moved after all tool results.
		// Other media still becomes a text placeholder.
		if message.Role == schemas.ChatMessageRoleTool {
			openaiMessages[i].Content = schemas.FlattenToolResultMedia(message.Content, keepToolImage)
		}
		// Strip provider reasoning signatures (e.g. Gemini thoughtSignatures embedded in
		// call_id as "<baseID>_ts_<sig>") from the tool result's tool_call_id, but only when it
		// exceeds OpenAI's limit — shorter IDs are left intact so distinct upstream IDs are
		// preserved. Clone first — ChatToolMessage is shared with the caller's input.
		if message.ChatToolMessage != nil && message.ChatToolMessage.ToolCallID != nil &&
			len(*message.ChatToolMessage.ToolCallID) > MaxToolCallIDLength {
			if stripped := utils.StripThoughtSignature(*message.ChatToolMessage.ToolCallID); stripped != *message.ChatToolMessage.ToolCallID {
				toolMsgCopy := *message.ChatToolMessage
				toolMsgCopy.ToolCallID = &stripped
				openaiMessages[i].ChatToolMessage = &toolMsgCopy
			}
		}
		// The OpenAI wire format has no tool-error field; strip is_error so
		// providers that reject unknown message parameters never see it. Clone
		// first — ChatToolMessage is shared with the caller's input.
		if openaiMessages[i].ChatToolMessage != nil && openaiMessages[i].ChatToolMessage.IsError != nil {
			toolMsgCopy := *openaiMessages[i].ChatToolMessage
			toolMsgCopy.IsError = nil
			openaiMessages[i].ChatToolMessage = &toolMsgCopy
		}
		if message.ChatAssistantMessage != nil {
			// Strip the same embedded signature from over-long assistant tool call IDs. Clone the
			// slice only when a strip is actually needed so the caller's input is never mutated.
			toolCalls := message.ChatAssistantMessage.ToolCalls
			needsStrip := false
			for j := range toolCalls {
				if toolCalls[j].ID != nil && len(*toolCalls[j].ID) > MaxToolCallIDLength &&
					strings.Contains(*toolCalls[j].ID, utils.ThoughtSignatureSeparator) {
					needsStrip = true
					break
				}
			}
			if needsStrip {
				cloned := make([]schemas.ChatAssistantMessageToolCall, len(toolCalls))
				copy(cloned, toolCalls)
				for j := range cloned {
					if cloned[j].ID != nil && len(*cloned[j].ID) > MaxToolCallIDLength {
						stripped := utils.StripThoughtSignature(*cloned[j].ID)
						cloned[j].ID = &stripped
					}
				}
				toolCalls = cloned
			}
			openaiMessages[i].OpenAIChatAssistantMessage = &OpenAIChatAssistantMessage{
				Refusal:     message.ChatAssistantMessage.Refusal,
				Reasoning:   message.ChatAssistantMessage.Reasoning,
				Annotations: message.ChatAssistantMessage.Annotations,
				ToolCalls:   toolCalls,
			}
		}
	}
	if hasToolImages {
		return hoistChatToolResultImages(openaiMessages)
	}
	return openaiMessages
}

// hoistChatToolResultImages moves images after each complete run of tool results.
// It prepends them to an existing following user turn when possible, avoiding
// consecutive user turns. Message content still aliases the caller and is copied
// before edit; image payloads themselves are reused, not decoded or copied.
func hoistChatToolResultImages(messages []OpenAIMessage) []OpenAIMessage {
	out := make([]OpenAIMessage, 0, len(messages)+1)
	var attachments []schemas.ChatContentBlock
	for i := 0; i < len(messages); i++ {
		message := messages[i]
		if message.Role == schemas.ChatMessageRoleTool && message.Content != nil {
			var blocks []schemas.ChatContentBlock
			for j, block := range message.Content.ContentBlocks {
				if block.Type != schemas.ChatContentBlockTypeImage {
					continue
				}
				if blocks == nil {
					blocks = slices.Clone(message.Content.ContentBlocks)
					caption := "Images returned by tool:"
					if message.ChatToolMessage != nil && message.ToolCallID != nil {
						caption = "Images returned by tool call " + *message.ToolCallID + ":"
					}
					attachments = append(attachments, schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeText, Text: &caption})
				}
				// Keep the original cache boundary on a text part, where Chat
				// accepts it, rather than duplicating it on the moved image.
				blocks[j] = schemas.ChatContentBlock{
					Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("Image attached below."),
					CacheControl: block.CacheControl, PromptCacheBreakpoint: block.PromptCacheBreakpoint,
				}
				block.CacheControl = nil
				block.PromptCacheBreakpoint = nil
				block.CachePoint = nil
				block.GuardContent = nil
				attachments = append(attachments, block)
			}
			if blocks != nil {
				// Flattening previously joined refusal text into the tool's
				// string. Retain that text, not an assistant-only refusal part.
				for j, block := range blocks {
					if block.Type != schemas.ChatContentBlockTypeRefusal {
						continue
					}
					block.Type = schemas.ChatContentBlockTypeText
					if block.Text == nil {
						block.Text = block.Refusal
					}
					if block.Text == nil {
						block.Text = schemas.Ptr("")
					}
					block.Refusal = nil
					blocks[j] = block
				}
				message.Content = toolTextContent(message.Content, blocks)
			}
		}
		out = append(out, message)
		if len(attachments) == 0 || (i+1 < len(messages) && messages[i+1].Role == schemas.ChatMessageRoleTool) {
			continue
		}

		user := OpenAIMessage{Role: schemas.ChatMessageRoleUser}
		content := &schemas.ChatMessageContent{ContentBlocks: attachments}
		if i+1 < len(messages) && messages[i+1].Role == schemas.ChatMessageRoleUser {
			i++
			user = messages[i]
			if user.Content != nil {
				if user.Content.ContentStr != nil {
					content.ContentBlocks = append(content.ContentBlocks, schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeText, Text: user.Content.ContentStr})
				} else {
					content.ContentBlocks = append(content.ContentBlocks, user.Content.ContentBlocks...)
				}
			}
		}
		user.Content = content
		out = append(out, user)
		attachments = nil
	}
	return out
}

// toolTextContent is content with blocks, all text, in place of its parts. They
// are joined into one string, the form FlattenToolResultMedia gives a text-only
// tool result and the one strict servers accept, unless a part carries a cache
// marker that needs a part to stay on.
func toolTextContent(content *schemas.ChatMessageContent, blocks []schemas.ChatContentBlock) *schemas.ChatMessageContent {
	out := *content
	for _, block := range blocks {
		if block.CacheControl != nil || block.PromptCacheBreakpoint != nil {
			out.ContentBlocks = blocks
			return &out
		}
	}
	texts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Text != nil {
			texts = append(texts, *block.Text)
		}
	}
	joined := strings.Join(texts, "\n")
	out.ContentBlocks = nil
	out.ContentStr = &joined
	return &out
}

// MaxUserFieldLength for OpenAI enforces a 64 character maximum on the user field
const MaxUserFieldLength = 64

// MaxToolCallIDLength is OpenAI's 64 character maximum on tool call IDs (call_id / input[].id).
const MaxToolCallIDLength = 64

// SanitizeUserField returns nil if user exceeds MaxUserFieldLength, otherwise returns the original value
func SanitizeUserField(user *string) *string {
	if user != nil && len(*user) > MaxUserFieldLength {
		return nil
	}
	return user
}

// toolChoiceAnySupported is the name-based fallback for
// ModelCaps.ToolChoiceAnySupported, used when the datasheet says nothing. It
// reports whether the target accepts the provider-generic forced tool choice
// "any" on the wire. Mistral accepts it natively (including Mistral models
// served through Vertex), and Fireworks documents it with "required" as an
// alias; every other OpenAI-compatible destination rejects it with a 400.
func toolChoiceAnySupported(provider schemas.ModelProvider, model string) bool {
	switch provider {
	case schemas.Mistral, schemas.Fireworks:
		return true
	case schemas.Vertex:
		return schemas.IsMistralModel(model)
	default:
		return false
	}
}

// wrapSystemReminder renders system text for a user turn, matching the Anthropic converter's fallback.
func wrapSystemReminder(text string) string {
	return "<system-reminder>\n" + text + "\n</system-reminder>\n"
}

// inlineChatMidConversationSystem rewrites system / developer messages after the leading run as
// user turns, prefixed with <system-reminder>
func inlineChatMidConversationSystem(messages []OpenAIMessage) []OpenAIMessage {
	leading := true
	for i := range messages {
		m := &messages[i]
		isSystem := m.Role == schemas.ChatMessageRoleSystem || m.Role == schemas.ChatMessageRoleDeveloper
		if leading && isSystem {
			continue
		}
		leading = false
		if !isSystem {
			continue
		}
		if m.Content == nil {
			*m = OpenAIMessage{Name: m.Name, Role: schemas.ChatMessageRoleUser}
			continue
		}
		content := &schemas.ChatMessageContent{}
		if m.Content.ContentStr != nil {
			content.ContentStr = new(wrapSystemReminder(*m.Content.ContentStr))
		}
		for _, block := range m.Content.ContentBlocks {
			if block.Text != nil {
				block.Text = new(wrapSystemReminder(*block.Text))
			}
			content.ContentBlocks = append(content.ContentBlocks, block)
		}
		*m = OpenAIMessage{Name: m.Name, Role: schemas.ChatMessageRoleUser, Content: content}
	}
	return messages
}

func inlineResponsesMidConversationSystem(messages []schemas.ResponsesMessage) []schemas.ResponsesMessage {
	leading := true
	for i := range messages {
		m := &messages[i]
		// Tool declarations and configuration updates are not conversation turns, so they do not end the leading run.
		if m.Type != nil && (*m.Type == schemas.ResponsesMessageTypeAdditionalTools || *m.Type == schemas.ResponsesMessageTypeConfigurationUpdate) {
			continue
		}
		isSystem := m.Role != nil &&
			(*m.Role == schemas.ResponsesInputMessageRoleSystem || *m.Role == schemas.ResponsesInputMessageRoleDeveloper) &&
			(m.Type == nil || *m.Type == schemas.ResponsesMessageTypeMessage)
		if leading && isSystem {
			continue
		}
		leading = false
		if !isSystem {
			continue
		}
		m.Role = schemas.Ptr(schemas.ResponsesInputMessageRoleUser)
		if m.Content == nil {
			continue
		}
		content := &schemas.ResponsesMessageContent{}
		if m.Content.ContentStr != nil {
			content.ContentStr = schemas.Ptr(wrapSystemReminder(*m.Content.ContentStr))
		}
		for _, block := range m.Content.ContentBlocks {
			if block.Text != nil {
				block.Text = schemas.Ptr(wrapSystemReminder(*block.Text))
			}
			content.ContentBlocks = append(content.ContentBlocks, block)
		}
		m.Content = content
	}
	return messages
}
