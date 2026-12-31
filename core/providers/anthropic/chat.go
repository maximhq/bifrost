package anthropic

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// documentPlaceholderText is prepended to a message whose content holds
// document blocks but no text block. Anthropic requires a text block alongside
// documents ("A text block must be included when using documents") and
// separately rejects text blocks that are empty or whitespace-only ("text
// content blocks must contain non-whitespace text"), so the placeholder has to
// be non-whitespace. Being non-whitespace also makes it survive the
// trailing-whitespace trim applied to a final assistant prefill below.
const documentPlaceholderText = "."

// hasAnthropicDocumentBlock reports whether any of the content blocks is a
// document block, i.e. whether the message needs an accompanying text block.
func hasAnthropicDocumentBlock(blocks []AnthropicContentBlock) bool {
	for _, b := range blocks {
		if b.Type == AnthropicContentBlockTypeDocument {
			return true
		}
	}
	return false
}

// leadingAnthropicReasoningBlockCount returns the number of thinking and
// redacted_thinking blocks at the head of the content slice. Anthropic requires
// a thinking-enabled assistant turn to begin with its thinking blocks, so any
// block injected into the message has to start at this index instead of 0.
func leadingAnthropicReasoningBlockCount(blocks []AnthropicContentBlock) int {
	count := 0
	for _, b := range blocks {
		if b.Type != AnthropicContentBlockTypeThinking && b.Type != AnthropicContentBlockTypeRedactedThinking {
			break
		}
		count++
	}
	return count
}

// convertFunctionToolToAnthropic turns an OpenAI-style function tool
// (schemas.ChatTool with non-nil Function) into an AnthropicTool.
// Factored out from ToAnthropicChatRequest's tool loop so the loop can branch
// cleanly between function and server-tool shapes.
func convertFunctionToolToAnthropic(tool schemas.ChatTool) (AnthropicTool, error) {
	anthropicTool := AnthropicTool{
		Name: tool.Function.Name,
	}
	if tool.Function.Description != nil {
		anthropicTool.Description = tool.Function.Description
	}

	// Convert function parameters to input_schema. Anthropic rejects a custom
	// tool without input_schema, and requires `"type":"object"` at its root.
	// Every schema is carried with every key it has, including a root without
	// `type`: a root oneOf/anyOf/allOf is rewritten into an object schema by
	// NormalizeAnthropicToolInputSchema, and any other typeless root (a bare
	// `properties`, `description` or `$ref` object, a raw `{}`) gets
	// `"type":"object"` from withAnthropicObjectRootType. Neither step, nor
	// Normalized, writes through its input, so the deep copy here is not what
	// keeps the caller's parameters unmutated.
	if tool.Function.Parameters != nil {
		anthropicTool.InputSchema = schemas.DeepCopyToolFunctionParameters(tool.Function.Parameters)
	}

	if anthropicTool.InputSchema != nil {
		var err error
		anthropicTool.InputSchema, err = NormalizeAnthropicToolInputSchema(anthropicTool.InputSchema)
		if err != nil {
			return AnthropicTool{}, err
		}
		anthropicTool.InputSchema = withAnthropicObjectRootType(anthropicTool.InputSchema).Normalized()
	}

	if tool.CacheControl != nil {
		anthropicTool.CacheControl = tool.CacheControl
	}
	if tool.DeferLoading != nil {
		anthropicTool.DeferLoading = tool.DeferLoading
	}
	if len(tool.AllowedCallers) > 0 {
		anthropicTool.AllowedCallers = tool.AllowedCallers
	}
	if len(tool.InputExamples) > 0 {
		anthropicTool.InputExamples = make([]AnthropicToolInputExample, len(tool.InputExamples))
		for i, ex := range tool.InputExamples {
			anthropicTool.InputExamples[i] = AnthropicToolInputExample{
				Input:       ex.Input,
				Description: ex.Description,
			}
		}
	}
	if tool.EagerInputStreaming != nil {
		anthropicTool.EagerInputStreaming = tool.EagerInputStreaming
	}
	// ChatToolFunction.Strict is the canonical neutral slot for Anthropic's strict.
	if tool.Function.Strict != nil {
		anthropicTool.Strict = tool.Function.Strict
	}
	return anthropicTool, nil
}

// convertServerToolToAnthropic reconstructs an AnthropicTool from the
// server-tool shape of a schemas.ChatTool (Function=nil, Name+Type+variant
// fields populated). Returns (tool, true) when Type looks like a known
// server-tool; (zero, false) when it doesn't, so the caller can drop it
// cleanly rather than forward a malformed tool.
//
// Supported type prefixes:
//   - web_search_*    → AnthropicToolWebSearch
//   - web_fetch_*     → AnthropicToolWebFetch
//   - computer_*      → AnthropicToolComputerUse
//   - text_editor_*   → AnthropicToolTextEditor
//   - mcp_toolset     → AnthropicMCPToolsetTool (via MCPToolset pointer)
//
// bash_*, memory_*, code_execution_*, and tool_search_* carry no variant
// config — their Type + Name alone are enough, handled in the default branch.
func convertServerToolToAnthropic(tool schemas.ChatTool, caps schemas.ModelCaps, provider schemas.ModelProvider) (AnthropicTool, bool) {
	typeStr := string(tool.Type)
	if typeStr == "" {
		return AnthropicTool{}, false
	}

	// mcp_toolset is serialized via a dedicated embedded type (AnthropicMCPToolsetTool)
	// and carries its identity in MCPServerName, not Name — handle before the
	// generic Name guard below.
	if typeStr == "mcp_toolset" {
		if tool.MCPServerName == "" {
			return AnthropicTool{}, false
		}
		toolset := &AnthropicMCPToolsetTool{
			Type:          "mcp_toolset",
			MCPServerName: tool.MCPServerName,
			DefaultConfig: convertMCPToolsetConfig(tool.DefaultConfig),
			Configs:       convertMCPToolsetConfigMap(tool.Configs),
			CacheControl:  tool.CacheControl,
		}
		return AnthropicTool{MCPToolset: toolset}, true
	}

	// Remaining server tools (web_search, web_fetch, computer, text_editor, etc.)
	// identify themselves via Name.
	toolName := tool.Name
	// Normalize computer-use family (computer / text_editor / bash) to the
	// canonical {type, name} pair for the model's generation. Keeps callers
	// from having to memorize Anthropic's per-generation tool naming matrix.
	if baseTool := computerUseBaseTool(typeStr); baseTool != "" {
		generation := ComputerUseGeneration(caps)
		if baseTool == "text_editor" {
			generation = TextEditorGeneration(caps)
		}
		if wantType, wantName := NormalizedToolSpec(generation, baseTool); wantType != "" {
			typeStr = wantType
			if toolName == "" || toolName != wantName {
				toolName = wantName
			}
			// A toolset is named by its type alone, so it is the one entry that
			// legitimately carries no name and must skip the guard below.
			if wantName == "" {
				atype := AnthropicToolType(typeStr)
				return AnthropicTool{Type: &atype, CacheControl: tool.CacheControl}, true
			}
		}
	}
	if toolName == "" {
		return AnthropicTool{}, false
	}

	atype := AnthropicToolType(typeStr)
	anthropicTool := AnthropicTool{
		Name:                toolName,
		Type:                &atype,
		CacheControl:        tool.CacheControl,
		DeferLoading:        tool.DeferLoading,
		AllowedCallers:      tool.AllowedCallers,
		EagerInputStreaming: tool.EagerInputStreaming,
	}
	if len(tool.InputExamples) > 0 {
		anthropicTool.InputExamples = make([]AnthropicToolInputExample, len(tool.InputExamples))
		for i, ex := range tool.InputExamples {
			anthropicTool.InputExamples[i] = AnthropicToolInputExample{
				Input:       ex.Input,
				Description: ex.Description,
			}
		}
	}

	switch {
	case strings.HasPrefix(typeStr, "web_search_"):
		anthropicTool.AnthropicToolWebSearch = &AnthropicToolWebSearch{
			MaxUses:        tool.MaxUses,
			AllowedDomains: tool.AllowedDomains,
			BlockedDomains: tool.BlockedDomains,
			UserLocation:   convertUserLocation(tool.UserLocation),
		}
	case strings.HasPrefix(typeStr, "web_fetch_"):
		anthropicTool.AnthropicToolWebFetch = &AnthropicToolWebFetch{
			MaxUses:          tool.MaxUses,
			AllowedDomains:   tool.AllowedDomains,
			BlockedDomains:   tool.BlockedDomains,
			MaxContentTokens: tool.MaxContentTokens,
			Citations:        convertCitationsConfig(tool.Citations),
			UseCache:         tool.UseCache,
		}
	case strings.HasPrefix(typeStr, "computer_"):
		anthropicTool.AnthropicToolComputerUse = &AnthropicToolComputerUse{
			DisplayWidthPx:  tool.DisplayWidthPx,
			DisplayHeightPx: tool.DisplayHeightPx,
			DisplayNumber:   tool.DisplayNumber,
			EnableZoom:      tool.EnableZoom,
		}
	case strings.HasPrefix(typeStr, "text_editor_"):
		anthropicTool.AnthropicToolTextEditor = &AnthropicToolTextEditor{
			MaxCharacters: tool.MaxCharacters,
		}
	case strings.HasPrefix(typeStr, "bash_"),
		strings.HasPrefix(typeStr, "memory_"),
		strings.HasPrefix(typeStr, "code_execution_"),
		strings.HasPrefix(typeStr, "tool_search_tool_"):
		// No variant-specific config — Type + Name alone.
	default:
		// Unknown type — pass through Type + Name and let Anthropic reject
		// if it's truly invalid. This keeps forward-compat for new tool
		// versions that aren't yet known to Bifrost.
	}
	return anthropicTool, true
}

// convertUserLocation mirrors schemas.ChatToolUserLocation onto
// AnthropicToolWebSearchUserLocation.
func convertUserLocation(loc *schemas.ChatToolUserLocation) *AnthropicToolWebSearchUserLocation {
	if loc == nil {
		return nil
	}
	return &AnthropicToolWebSearchUserLocation{
		Type:     loc.Type,
		City:     loc.City,
		Region:   loc.Region,
		Country:  loc.Country,
		Timezone: loc.Timezone,
	}
}

// convertCitationsConfig mirrors the request-side citations config
// ({"enabled": true/false}) onto AnthropicCitations' request form.
func convertCitationsConfig(c *schemas.ChatToolCitationsConfig) *AnthropicCitations {
	if c == nil {
		return nil
	}
	return &AnthropicCitations{Config: &schemas.Citations{Enabled: c.Enabled}}
}

// convertMCPToolsetConfig mirrors a single mcp_toolset config.
func convertMCPToolsetConfig(c *schemas.ChatMCPToolsetConfig) *AnthropicMCPToolsetConfig {
	if c == nil {
		return nil
	}
	return &AnthropicMCPToolsetConfig{
		Enabled:      c.Enabled,
		DeferLoading: c.DeferLoading,
	}
}

// convertMCPToolsetConfigMap mirrors the per-tool mcp_toolset configs map.
func convertMCPToolsetConfigMap(m map[string]*schemas.ChatMCPToolsetConfig) map[string]*AnthropicMCPToolsetConfig {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]*AnthropicMCPToolsetConfig, len(m))
	for k, v := range m {
		out[k] = convertMCPToolsetConfig(v)
	}
	return out
}

// promoteThinkingFromExtraParams translates Anthropic's native top-level "thinking"
// object into this converter's inputs.
//
// The unified /v1/chat/completions schema has no "thinking" field (ChatParameters
// only understands the neutral "reasoning" object plus the reasoning_* shorthands),
// so a caller writing Anthropic's spelling has it decoded into ExtraParams. Those
// only reach the wire when BifrostContextKeyPassthroughExtraParams is set - see
// providerUtils.CheckContextAndGetRequestBody - which the plain unified route does
// not set. Absent this promotion the directive is silently dropped: the model never
// thinks and the response carries no reasoning_details.
//
// Two return values because Anthropic has one thinking mode the neutral type cannot
// express. "enabled"/"disabled"/"between_tools" map cleanly onto ChatReasoning and are returned as
// reasoning so they flow through the model-aware mapping in ToAnthropicChatRequest -
// budget_tokens was removed on Opus 4.7+, so copying the caller's object verbatim
// would turn a valid request into an upstream 400. "adaptive" has no neutral
// spelling and is returned as a ready-made AnthropicThinking instead.
//
// Returns (nil, nil) for anything unrecognised, leaving existing behaviour intact.
func promoteThinkingFromExtraParams(value interface{}) (*schemas.ChatReasoning, *AnthropicThinking) {
	thinking, ok := decodeThinkingExtraParam(value)
	if !ok {
		return nil, nil
	}

	switch thinking.Type {
	case "adaptive":
		return nil, &AnthropicThinking{Type: "adaptive", Display: thinking.Display}
	case "enabled":
		if thinking.BudgetTokens == nil {
			// "enabled" without a budget is not expressible as ChatReasoning
			// (a nil MaxTokens with no Effort falls through to the disabled
			// branch, inverting the caller's intent). Hand it back verbatim and
			// let Anthropic validate it against the model.
			return nil, &AnthropicThinking{Type: "enabled", Display: thinking.Display}
		}
		return &schemas.ChatReasoning{MaxTokens: thinking.BudgetTokens, Display: thinking.Display}, nil
	case "disabled":
		// Routed through Effort "none" rather than set directly so the
		// Fable/Mythos carve-out below (that family rejects an explicit
		// thinking:{type:"disabled"}) still applies.
		return &schemas.ChatReasoning{Effort: schemas.Ptr("none")}, nil
	case "between_tools":
		return &schemas.ChatReasoning{Type: schemas.Ptr("between_tools")}, nil
	default:
		return nil, nil
	}
}

// decodeThinkingExtraParam decodes an ExtraParams "thinking" value, accepting the
// typed form as well as the decoded-JSON map, mirroring the
// context_management/diagnostics promotions.
func decodeThinkingExtraParam(value interface{}) (AnthropicThinking, bool) {
	var thinking AnthropicThinking
	switch v := value.(type) {
	case nil:
		return thinking, false
	case *AnthropicThinking:
		if v == nil {
			return thinking, false
		}
		thinking = *v
	case AnthropicThinking:
		thinking = v
	default:
		data, err := providerUtils.MarshalSorted(value)
		if err != nil {
			return thinking, false
		}
		if err := sonic.Unmarshal(data, &thinking); err != nil {
			return thinking, false
		}
	}
	return thinking, true
}

// ToAnthropicChatRequest converts a Bifrost request to Anthropic format
// This is the reverse of ConvertChatRequestToBifrost for provider-side usage
func ToAnthropicChatRequest(ctx *schemas.BifrostContext, bifrostReq *schemas.BifrostChatRequest) (*AnthropicMessageRequest, error) {
	return toAnthropicChatRequest(ctx, bifrostReq, false, false)
}

// toAnthropicChatRequest is ToAnthropicChatRequest; nativeStructuredOutput sends response_format as
// output_config.format on hosts that otherwise get the synthetic tool, and keeps tool strict there.
// syntheticFormat forces the synthetic tool for a request Claude rejects beside output_config.format.
func toAnthropicChatRequest(ctx *schemas.BifrostContext, bifrostReq *schemas.BifrostChatRequest, nativeStructuredOutput, syntheticFormat bool) (*AnthropicMessageRequest, error) {
	if bifrostReq == nil || bifrostReq.Input == nil {
		return nil, fmt.Errorf("bifrost request is nil or input is nil")
	}

	messages := providerUtils.ChatBreakpointsAsCacheControl(bifrostReq.Input, bifrostReq.Params, AnthropicMaxCacheBreakpoints)
	if ctx.Value(schemas.BifrostContextKeySupportsAssistantPrefill) == false {
		trimmed := len(messages)
		for trimmed > 0 && messages[trimmed-1].Role == schemas.ChatMessageRoleAssistant {
			trimmed--
		}
		messages = messages[:trimmed]
	}

	anthropicReq := &AnthropicMessageRequest{
		Model:     bifrostReq.Model,
		MaxTokens: providerUtils.GetMaxOutputTokensOrDefault(bifrostReq.Provider, bifrostReq.Model, AnthropicDefaultMaxTokens),
	}

	// capModel is the canonical model string used only for capability/version
	capModel := schemas.ResolveCanonicalModel(ctx, bifrostReq.Model)
	// A custom provider resolves to the built-in provider it wraps, so its datasheet row
	// applies here as it already does in the request builder's re-strip.
	caps := schemas.ResolveModelCaps(schemas.ResolveBaseProvider(ctx, bifrostReq.Provider), capModel)
	// Fable 5.1+ rejects tool_choice "any"/"tool" outright, so every forced
	// choice below — the caller's and the synthetic structured-output pin — is
	// dropped and the model answers under the default "auto".
	forcedToolChoiceSupported := caps.SupportsForcedToolChoice(schemas.DefaultSupportsForcedToolChoice(capModel))

	// Convert parameters
	if bifrostReq.Params != nil {
		anthropicReq.ExtraParams = bifrostReq.Params.ExtraParams
		if safeguards, exists := anthropicReq.ExtraParams["safeguards"]; exists {
			// Copy before consuming the key: the input may be reused for a fallback.
			extra := make(map[string]interface{}, len(anthropicReq.ExtraParams))
			for k, v := range anthropicReq.ExtraParams {
				extra[k] = v
			}
			anthropicReq.ExtraParams = extra
			delete(anthropicReq.ExtraParams, "safeguards")
			switch v := safeguards.(type) {
			case json.RawMessage:
				anthropicReq.Safeguards = v
			case []byte:
				anthropicReq.Safeguards = json.RawMessage(v)
			default:
				if data, err := providerUtils.MarshalSorted(v); err == nil {
					anthropicReq.Safeguards = data
				}
			}
		}

		// reasoningParams is the effective reasoning config for this request. It is
		// normally just Params.Reasoning; when the caller used Anthropic's native
		// "thinking" spelling on the unified route it is the promoted equivalent.
		// Resolved here, above the tool_choice and reasoning blocks, because both
		// branch on whether thinking is active.
		//
		// A local rather than a write-back to bifrostReq.Params: ExtraParams is
		// aliased on the line above (assigned, not copied), and a cross-provider
		// fallback re-converts this very request for the next provider, so mutating
		// it here would leak Anthropic's normalisation into that retry.
		//
		// Promotion is skipped when an explicit Reasoning is present (the documented
		// spelling for this route wins) and when the ExtraParams passthrough flag is
		// set (there the caller's object is already merged onto the wire verbatim, so
		// rewriting it would change bytes existing callers depend on, and promoting
		// it would send two conflicting thinking objects).
		reasoningParams := bifrostReq.Params.Reasoning
		var promotedThinking *AnthropicThinking
		// thinking.block_binding: the neutral reasoning.block_binding, else the one in
		// the thinking extra param. Unlike the thinking mode it is taken even when an
		// explicit Reasoning wins: it only says what to do with stale signed blocks,
		// so it composes with any mode.
		var promotedBlockBinding *AnthropicThinkingBlockBinding
		if reasoningParams != nil && reasoningParams.BlockBinding != nil {
			promotedBlockBinding = anthropicThinkingBlockBinding(reasoningParams.BlockBinding)
		}
		if passthrough, ok := ctx.Value(schemas.BifrostContextKeyPassthroughExtraParams).(bool); !ok || !passthrough {
			if reasoningParams == nil {
				reasoningParams, promotedThinking = promoteThinkingFromExtraParams(bifrostReq.Params.ExtraParams["thinking"])
			}
			if promotedBlockBinding == nil {
				if thinking, ok := decodeThinkingExtraParam(bifrostReq.Params.ExtraParams["thinking"]); ok {
					promotedBlockBinding = copyThinkingBlockBinding(thinking.BlockBinding)
				}
			}
		}

		if bifrostReq.Params.MaxCompletionTokens != nil {
			anthropicReq.MaxTokens = clampToModelOutputCeiling(caps, *bifrostReq.Params.MaxCompletionTokens)
		}

		// Opus 4.7+ and the Fable/Mythos family reject temperature, top_p, and
		// top_k with a 400 error.
		if !caps.AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(caps.Model())) {
			// Anthropic doesn't allow both temperature and top_p to be specified.
			// If both are present, prefer temperature (more commonly used).
			if bifrostReq.Params.Temperature != nil {
				anthropicReq.Temperature = bifrostReq.Params.Temperature
			} else if bifrostReq.Params.TopP != nil {
				anthropicReq.TopP = bifrostReq.Params.TopP
			}
		}
		anthropicReq.StopSequences = bifrostReq.Params.Stop

		// TopK — prefer the promoted neutral field; fall back to ExtraParams.
		// Opus 4.7+ and the Fable/Mythos family reject top_k with a 400 error.
		if bifrostReq.Params.TopK != nil {
			if !caps.AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(caps.Model())) {
				anthropicReq.TopK = bifrostReq.Params.TopK
			}
		} else if topK, ok := schemas.SafeExtractIntPointer(bifrostReq.Params.ExtraParams["top_k"]); ok {
			delete(anthropicReq.ExtraParams, "top_k")
			if !caps.AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(caps.Model())) {
				anthropicReq.TopK = topK
			}
		}

		// Speed — prefer neutral field, then ExtraParams.
		if bifrostReq.Params.Speed != nil {
			anthropicReq.Speed = bifrostReq.Params.Speed
		} else if speed, ok := schemas.SafeExtractStringPointer(bifrostReq.Params.ExtraParams["speed"]); ok {
			delete(anthropicReq.ExtraParams, "speed")
			anthropicReq.Speed = speed
		}

		// InferenceGeo — prefer neutral field, then ExtraParams.
		if bifrostReq.Params.InferenceGeo != nil {
			anthropicReq.InferenceGeo = bifrostReq.Params.InferenceGeo
		} else if inferenceGeo, ok := schemas.SafeExtractStringPointer(bifrostReq.Params.ExtraParams["inference_geo"]); ok {
			delete(anthropicReq.ExtraParams, "inference_geo")
			anthropicReq.InferenceGeo = inferenceGeo
		}

		// ContextManagement — the neutral type is json.RawMessage; decode to
		// the Anthropic-shape ContextManagement. Fall back to ExtraParams
		// (legacy map-valued or typed-pointer paths) if the raw is empty.
		// Surface decode errors on the typed path so callers get immediate
		// feedback on malformed config instead of a silent drop.
		if len(bifrostReq.Params.ContextManagement) > 0 {
			var cm ContextManagement
			if err := sonic.Unmarshal(bifrostReq.Params.ContextManagement, &cm); err != nil {
				return nil, fmt.Errorf("context_management: failed to parse: %w", err)
			}
			anthropicReq.ContextManagement = &cm
		} else if cmVal := bifrostReq.Params.ExtraParams["context_management"]; cmVal != nil {
			if cm, ok := cmVal.(*ContextManagement); ok && cm != nil {
				delete(anthropicReq.ExtraParams, "context_management")
				anthropicReq.ContextManagement = cm
			} else if data, err := providerUtils.MarshalSorted(cmVal); err == nil {
				var cm ContextManagement
				if sonic.Unmarshal(data, &cm) == nil {
					delete(anthropicReq.ExtraParams, "context_management")
					anthropicReq.ContextManagement = &cm
				}
			}
		}

		// Container — map the neutral ChatContainer union onto the Anthropic
		// AnthropicContainer union. Both follow the string-or-object pattern.
		if bifrostReq.Params.Container != nil {
			c := &AnthropicContainer{}
			if bifrostReq.Params.Container.ContainerStr != nil {
				c.ContainerStr = bifrostReq.Params.Container.ContainerStr
			} else if bifrostReq.Params.Container.ContainerObject != nil {
				obj := &AnthropicContainerObject{
					ID: bifrostReq.Params.Container.ContainerObject.ID,
				}
				if len(bifrostReq.Params.Container.ContainerObject.Skills) > 0 {
					obj.Skills = make([]AnthropicContainerSkill, len(bifrostReq.Params.Container.ContainerObject.Skills))
					for i, sk := range bifrostReq.Params.Container.ContainerObject.Skills {
						obj.Skills[i] = AnthropicContainerSkill{
							SkillID: sk.SkillID,
							Type:    sk.Type,
							Version: sk.Version,
						}
					}
				}
				c.ContainerObject = obj
			}
			anthropicReq.Container = c
		}

		// Top-level CacheControl on the request.
		if bifrostReq.Params.CacheControl != nil {
			anthropicReq.CacheControl = bifrostReq.Params.CacheControl
		}

		// Diagnostics — cache diagnostics opt-in (Anthropic API only). Promote
		// the raw/typed form from ExtraParams onto the typed field so it is
		// always serialized (parity with cache_control), not gated behind the
		// ExtraParams passthrough flag.
		if dVal := bifrostReq.Params.ExtraParams["diagnostics"]; dVal != nil {
			parsed := false
			switch v := dVal.(type) {
			case *AnthropicDiagnostics:
				anthropicReq.Diagnostics = v
				parsed = true
			case AnthropicDiagnostics:
				anthropicReq.Diagnostics = &v
				parsed = true
			default:
				if data, err := providerUtils.MarshalSorted(v); err == nil {
					var d AnthropicDiagnostics
					if sonic.Unmarshal(data, &d) == nil {
						anthropicReq.Diagnostics = &d
						parsed = true
					}
				}
			}
			if parsed {
				delete(anthropicReq.ExtraParams, "diagnostics")
			}
		}

		// Fallbacks — Anthropic native server-side fallback objects arrive via
		// ExtraParams["fallbacks"]. Promote them onto the typed Fallbacks field so
		// they marshal natively and drive server-side-fallback beta-header injection
		// (mirrors ToAnthropicResponsesRequest); Bifrost string fallbacks are not
		// carried here (they travel on BifrostChatRequest.Fallbacks).
		if fbVal, exists := bifrostReq.Params.ExtraParams["fallbacks"]; exists {
			var natives []AnthropicNativeFallback
			switch v := fbVal.(type) {
			case string:
				// fallbacks:"default" (Opus 5 default fallback routing) — promote onto the
				// typed field so it marshals natively and drives the -07-01 header.
				delete(anthropicReq.ExtraParams, "fallbacks")
				anthropicReq.Fallbacks = &AnthropicFallbacks{Preset: v}
			case []AnthropicNativeFallback:
				natives = v
			default:
				if data, err := providerUtils.MarshalSorted(v); err == nil {
					_ = sonic.Unmarshal(data, &natives)
				}
			}
			if len(natives) > 0 {
				delete(anthropicReq.ExtraParams, "fallbacks")
				entries := make([]AnthropicFallbackEntry, len(natives))
				for i := range natives {
					n := natives[i]
					entries[i] = AnthropicFallbackEntry{Native: &n}
				}
				anthropicReq.Fallbacks = &AnthropicFallbacks{Entries: entries}
			}
		}

		// Fallback credit token — same promotion, so the retry marshals the token
		// top-level and picks up the fallback-credit beta header.
		if tokenVal, exists := bifrostReq.Params.ExtraParams["fallback_credit_token"]; exists {
			if token, ok := tokenVal.(string); ok && token != "" {
				delete(anthropicReq.ExtraParams, "fallback_credit_token")
				anthropicReq.FallbackCreditToken = &token
			}
		}

		// TaskBudget — maps onto output_config.task_budget. If an OutputConfig
		// already exists (e.g. from structured outputs), attach the budget to
		// it; otherwise create one.
		if bifrostReq.Params.TaskBudget != nil {
			tb := &AnthropicTaskBudget{
				Type:      bifrostReq.Params.TaskBudget.Type,
				Total:     bifrostReq.Params.TaskBudget.Total,
				Remaining: bifrostReq.Params.TaskBudget.Remaining,
			}
			if anthropicReq.OutputConfig == nil {
				anthropicReq.OutputConfig = &AnthropicOutputConfig{}
			}
			anthropicReq.OutputConfig.TaskBudget = tb
		}

		// MCPServers — mirror the neutral ChatMCPServer[] to AnthropicMCPServerV2[].
		if len(bifrostReq.Params.MCPServers) > 0 {
			servers := make([]AnthropicMCPServerV2, len(bifrostReq.Params.MCPServers))
			for i, s := range bifrostReq.Params.MCPServers {
				servers[i] = AnthropicMCPServerV2{
					Type:               s.Type,
					URL:                s.URL,
					Name:               s.Name,
					AuthorizationToken: s.AuthorizationToken,
				}
			}
			anthropicReq.MCPServers = servers
		}
		if bifrostReq.Params.ResponseFormat != nil {
			// Vertex, Bedrock Mantle, and Azure don't accept native structured outputs
			// (output_config.format) unless the key opts in, so convert to a tool instead.
			native := nativeStructuredOutput && !syntheticFormat && useNativeStructuredOutput(ctx, caps, capModel)
			if ProviderRequiresSyntheticStructuredOutput(bifrostReq.Provider) && !native {
				responseFormatTool := convertChatResponseFormatToTool(ctx, bifrostReq.Params)
				if responseFormatTool != nil {
					anthropicReq.Tools = append(anthropicReq.Tools, *responseFormatTool)
					// Anthropic rejects forced tool_choice when extended thinking is active.
					// Skip forcing tool_choice in that case; the model may still call the tool.
					thinkingEnabled := (reasoningParams != nil &&
						(reasoningParams.MaxTokens != nil ||
							(reasoningParams.Effort != nil && *reasoningParams.Effort != "none"))) ||
						promotedThinking != nil
					if !thinkingEnabled && forcedToolChoiceSupported {
						anthropicReq.ToolChoice = &AnthropicToolChoice{
							Type: "tool",
							Name: responseFormatTool.Name,
						}
					}
				}
			} else {
				// Use GA structured outputs (output_config.format) instead of beta (output_format)
				outputFormat := convertChatResponseFormatToAnthropicOutputFormat(bifrostReq.Params.ResponseFormat)
				if outputFormat != nil {
					anthropicReq.OutputConfig = &AnthropicOutputConfig{
						Format: outputFormat,
					}
				}
			}
		}

		// Convert tools. Three neutral ChatTool shapes are supported:
		//   (1) Function tool (tool.Function != nil) — existing path.
		//   (2) Anthropic server tool (tool.Function == nil, Type is a
		//       server-tool version string, Name populated at top level) —
		//       new path handled by convertServerToolToAnthropic.
		//   (3) Custom tool (tool.Custom != nil) — not currently forwarded
		//       to Anthropic; skipped.
		if bifrostReq.Params.Tools != nil {
			// Strip server tools the target provider doesn't support per
			// ProviderFeatures (e.g. web_search on Vertex's non-supporting
			// model variants, or MCP on Bedrock when this converter is used
			// by non-Bedrock providers). Function/custom tools are always
			// kept. The dropped set is discarded — "silent strip + continue"
			// policy per user direction. See Bedrock's convertToolConfig for
			// the direct-Bedrock-path equivalent.
			filtered, _ := ValidateChatToolsForProvider(bifrostReq.Params.Tools, caps)
			// Chat has no OpenAI counterpart for allowed_callers, but the neutral
			// ChatTool carries it, so a "programmatic" caller still has to be renamed
			// to the request's code execution version (see the Responses path).
			programmaticCaller := ""
			for _, tool := range filtered {
				if hasProgrammaticCaller(tool.AllowedCallers) {
					declaredVersion, hasCodeExecution := declaredChatCodeExecutionVersion(filtered)
					programmaticCaller, _ = resolveAnthropicProgrammaticCaller(declaredVersion, hasCodeExecution)
					if programmaticCaller == "" {
						return nil, fmt.Errorf("code execution version %q has no allowed_callers value, so a tool restricted to programmatic callers cannot be expressed", declaredVersion)
					}
					break
				}
			}
			tools := make([]AnthropicTool, 0, len(filtered))
			for _, tool := range filtered {
				if tool.Function != nil {
					converted, err := convertFunctionToolToAnthropic(tool)
					if err != nil {
						return nil, err
					}
					converted.AllowedCallers = anthropicAllowedCallers(converted.AllowedCallers, programmaticCaller)
					tools = append(tools, converted)
					continue
				}
				// Non-function tool: attempt server-tool reconstruction.
				if converted, ok := convertServerToolToAnthropic(tool, caps, bifrostReq.Provider); ok {
					converted.AllowedCallers = anthropicAllowedCallers(converted.AllowedCallers, programmaticCaller)
					tools = append(tools, converted)
				}
			}
			if anthropicReq.Tools == nil {
				anthropicReq.Tools = tools
			} else {
				anthropicReq.Tools = append(anthropicReq.Tools, tools...)
			}
		}

		forcedToolChoiceRejected := !forcedToolChoiceSupported && bifrostReq.Params.ToolChoice.IsForced()

		// Convert tool choice
		if bifrostReq.Params.ToolChoice != nil && !forcedToolChoiceRejected {
			toolChoice := &AnthropicToolChoice{}
			if bifrostReq.Params.ToolChoice.ChatToolChoiceStr != nil {
				switch schemas.ChatToolChoiceType(*bifrostReq.Params.ToolChoice.ChatToolChoiceStr) {
				case schemas.ChatToolChoiceTypeAny:
					toolChoice.Type = "any"
				case schemas.ChatToolChoiceTypeRequired:
					toolChoice.Type = "any"
				case schemas.ChatToolChoiceTypeNone:
					toolChoice.Type = "none"
				default:
					toolChoice.Type = "auto"
				}
			} else if bifrostReq.Params.ToolChoice.ChatToolChoiceStruct != nil {
				switch bifrostReq.Params.ToolChoice.ChatToolChoiceStruct.Type {
				case schemas.ChatToolChoiceTypeFunction:
					toolChoice.Type = "tool"
					if bifrostReq.Params.ToolChoice.ChatToolChoiceStruct.Function != nil {
						toolChoice.Name = bifrostReq.Params.ToolChoice.ChatToolChoiceStruct.Function.Name
					}
				case schemas.ChatToolChoiceTypeAllowedTools:
					// Anthropic has no "choose from this subset" form, so the
					// restriction is expressed by removing the declarations the
					// caller did not allow: the model can only call a tool it was
					// given. Mapping straight to "any" kept every tool and also
					// forced a call even when the caller's mode was "auto".
					allowed := bifrostReq.Params.ToolChoice.ChatToolChoiceStruct.AllowedTools
					if allowed != nil {
						anthropicReq.Tools = filterToolsByAllowed(anthropicReq.Tools, allowed.Tools)
						switch {
						case countFunctionTools(anthropicReq.Tools) == 0:
							// The allowed list matched nothing declared. "any" or
							// "auto" with no tools is a request Anthropic rejects,
							// so the restriction is stated as what it means.
							toolChoice.Type = "none"
						case allowed.Mode == "required":
							toolChoice.Type = "any"
						default:
							toolChoice.Type = "auto"
						}
					} else {
						toolChoice.Type = "any"
					}
				case schemas.ChatToolChoiceTypeCustom:
					toolChoice.Type = "auto"
				default:
					toolChoice.Type = "auto"
				}
			}
			applyParallelToolUse(toolChoice, bifrostReq.Params.ParallelToolCalls)
			anthropicReq.ToolChoice = toolChoice
		}

		// A caller can disable parallel tool calls without expressing any
		// preference about *which* tool runs. Anthropic carries that setting on
		// tool_choice only, so without a tool_choice to attach it to the
		// instruction had nowhere to go and was dropped. "auto" is Anthropic's
		// default behaviour, so naming it here restores the flag without
		// changing which tools may be called.
		if anthropicReq.ToolChoice == nil && len(anthropicReq.Tools) > 0 &&
			bifrostReq.Params.ParallelToolCalls != nil && !*bifrostReq.Params.ParallelToolCalls {
			toolChoice := &AnthropicToolChoice{Type: "auto"}
			applyParallelToolUse(toolChoice, bifrostReq.Params.ParallelToolCalls)
			anthropicReq.ToolChoice = toolChoice
		}

		// Convert reasoning
		if reasoningParams != nil {
			if reasoningParams.Type != nil && *reasoningParams.Type == "between_tools" && schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) {
				// A thinking type, independent of effort: the caller's effort is forwarded as-is.
				anthropicReq.Thinking = BetweenToolsThinking(caps, reasoningParams.Effort)
				if reasoningParams.Effort != nil && *reasoningParams.Effort != "none" &&
					caps.SupportsNativeEffort(DefaultSupportsNativeEffort(caps.Model())) {
					setEffortOnOutputConfig(anthropicReq, MapBifrostEffortToAnthropic(*reasoningParams.Effort))
				}
			} else if reasoningParams.MaxTokens != nil {
				if caps.AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(caps.Model())) {
					// Opus 4.7+ and Fable/Mythos: budget_tokens removed; adaptive thinking is the only thinking-on mode.
					anthropicReq.Thinking = &AnthropicThinking{Type: "adaptive"}
				} else {
					budgetTokens := *reasoningParams.MaxTokens
					if *reasoningParams.MaxTokens == -1 {
						// anthropic does not support dynamic reasoning budget like gemini
						// setting it to default max tokens
						budgetTokens = MinimumReasoningMaxTokens
					}
					if budgetTokens < MinimumReasoningMaxTokens {
						return nil, fmt.Errorf("reasoning.max_tokens must be >= %d for anthropic: %w", MinimumReasoningMaxTokens, ErrReasoningMaxTokensTooLow)
					}
					// The output clamp can leave the caller's budget at or above max_tokens; refit it below.
					if requested := bifrostReq.Params.MaxCompletionTokens; requested != nil && *requested > anthropicReq.MaxTokens {
						if fitted, ok := fitThinkingBudget(&budgetTokens, reasoningParams.Effort, anthropicReq.MaxTokens); ok {
							budgetTokens = fitted
						}
					}
					anthropicReq.Thinking = &AnthropicThinking{
						Type:         "enabled",
						BudgetTokens: schemas.Ptr(budgetTokens),
					}
				}
			} else if reasoningParams.Effort != nil && *reasoningParams.Effort != "none" {
				effort := MapBifrostEffortToAnthropic(*reasoningParams.Effort)
				if caps.SupportsAdaptiveThinking(DefaultSupportsAdaptiveThinking(caps.Model())) {
					// Opus 4.6+ and Opus 4.7+: adaptive thinking + native effort
					anthropicReq.Thinking = &AnthropicThinking{Type: "adaptive"}
					setEffortOnOutputConfig(anthropicReq, effort)
				} else if SupportsNativeEffort(caps) {
					// Opus 4.5: native effort + budget_tokens thinking
					setEffortOnOutputConfig(anthropicReq, effort)
					budgetTokens, err := providerUtils.GetBudgetTokensFromReasoningEffort(effort, MinimumReasoningMaxTokens, anthropicReq.MaxTokens)
					if err != nil {
						return nil, fmt.Errorf("%w: %w", ErrReasoningMaxTokensTooLow, err)
					}
					anthropicReq.Thinking = &AnthropicThinking{
						Type:         "enabled",
						BudgetTokens: schemas.Ptr(budgetTokens),
					}
				} else {
					// Older models: budget_tokens only
					budgetTokens, err := providerUtils.GetBudgetTokensFromReasoningEffort(*reasoningParams.Effort, MinimumReasoningMaxTokens, anthropicReq.MaxTokens)
					if err != nil {
						return nil, fmt.Errorf("%w: %w", ErrReasoningMaxTokensTooLow, err)
					}
					anthropicReq.Thinking = &AnthropicThinking{
						Type:         "enabled",
						BudgetTokens: schemas.Ptr(budgetTokens),
					}
				}
			} else if caps.CanDisableReasoning(DefaultCanDisableReasoning(capModel)) {
				// Fable/Mythos reject thinking:{type:"disabled"} with a 400 —
				// adaptive thinking is always on and cannot be disabled. Omit
				// the thinking param entirely for that family; all other models
				// take the explicit disabled path.
				anthropicReq.Thinking = &AnthropicThinking{
					Type: "disabled",
				}
			}

			// thinking.display — map the neutral ChatReasoning.Display onto
			// AnthropicThinking.Display. Valid for "enabled" and "adaptive"
			// modes only; Anthropic rejects display on "disabled" ("there is
			// nothing to display", per the extended-thinking doc). We attach
			// on non-disabled modes and let the upstream provider enforce
			// model-level support.
			// Opus 4.7+ and the Fable/Mythos family omit reasoning text by
			// default; default to "summarized" so the text is visible unless
			// the caller explicitly requests "omitted".
			// between_tools takes no display field.
			if anthropicReq.Thinking != nil && anthropicReq.Thinking.Type != "disabled" && anthropicReq.Thinking.Type != "between_tools" {
				if reasoningParams.Display != nil {
					anthropicReq.Thinking.Display = reasoningParams.Display
				} else if caps.AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(caps.Model())) {
					anthropicReq.Thinking.Display = schemas.Ptr("summarized")
				}
			}
		}

		// The Anthropic-only thinking modes promoted from ExtraParams ("adaptive",
		// and "enabled" with no budget) have no ChatReasoning equivalent, so they
		// bypass the mapping above and land here. Placed before the DeepSeek
		// carve-out below so that carve-out still wins.
		if promotedThinking != nil && anthropicReq.Thinking == nil {
			anthropicReq.Thinking = promotedThinking
			// Same default as the neutral path: adaptive-only models omit reasoning
			// text unless display is set, so make it visible unless asked otherwise.
			if anthropicReq.Thinking.Display == nil && caps.AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(caps.Model())) {
				anthropicReq.Thinking.Display = schemas.Ptr("summarized")
			}
		}

		// DeepSeek rejects a forced tool_choice while thinking is enabled (which is
		// the default). Force thinking off when tool_choice pins a specific tool.
		if bifrostReq.Provider == schemas.DeepSeek && anthropicReq.ToolChoice != nil &&
			anthropicReq.ToolChoice.Type == "tool" {
			anthropicReq.Thinking = &AnthropicThinking{Type: "disabled"}
		}

		// Attached once the thinking mode is final; stripUnsupportedAnthropicFields
		// below drops it again on a host without the beta.
		if promotedBlockBinding != nil && anthropicReq.Thinking != nil && thinkingTypeTakesBlockBinding(anthropicReq.Thinking.Type) {
			anthropicReq.Thinking.BlockBinding = promotedBlockBinding
		}

		// Convert service tier
		if bifrostReq.Params.ServiceTier != nil {
			mapped := MapBifrostServiceTierToAnthropicRequest(*bifrostReq.Params.ServiceTier)
			anthropicReq.ServiceTier = &mapped
		}
	}

	// Convert messages - group consecutive tool messages into single user messages
	var anthropicMessages []AnthropicMessage
	var systemContent *AnthropicContent
	// seenConversation tracks whether any user/assistant message has been processed.
	// A system message after the first user/assistant turn is a mid-conversation
	// system message and is emitted as role:"system" in the messages array
	// (Anthropic API + Opus 4.8+ only).
	seenConversation := false
	midConvSystemSupported := midConversationSystemSupported(caps)
	// See the same gate in ConvertBifrostMessagesToAnthropicMessages: when the native
	// role:"system" form isn't available, inline as a user turn instead of hoisting into the
	// top-level system block, which would invalidate the cached prefix behind it. Every family:
	// these call sites also serve DeepSeek/Fireworks/SGL over the Anthropic wire shape, and
	// DeepSeek's context cache is automatic and prefix-based (a request must fully match a
	// cached prefix unit, api-docs.deepseek.com/guides/kv_cache), so hoisting collapses it the
	// same way. The <system-reminder> envelope is plain text those models read fine.
	inlineMidConvSystem := true
	trimInlineJoin := caps.StripsUserTurnTrailingWhitespace(DefaultStripsUserTurnTrailingWhitespace(caps.Model()))

	i := 0
	for i < len(messages) {
		msg := messages[i]

		switch msg.Role {
		case schemas.ChatMessageRoleSystem, schemas.ChatMessageRoleDeveloper:
			// Anthropic placement rule, both clauses: a mid-conv system message must FOLLOW a
			// user message (or an assistant message ending in server-tool use) AND must end the
			// array or be immediately followed by an assistant turn. Violating either returns a
			// 400 ("messages.N: role 'system' must follow a 'user' message ..."). Checking only
			// the trailing clause lets [.., assistant, system, assistant] through to a 400, so
			// both are checked here; the assistant-ending-in-server-tool-use exception is not
			// recognized, which only costs a cache-preserving fallback, never a rejection.
			midConvPlacementOK := (i == len(messages)-1 ||
				messages[i+1].Role == schemas.ChatMessageRoleAssistant) &&
				i > 0 && messages[i-1].Role == schemas.ChatMessageRoleUser
			if seenConversation && midConvSystemSupported && midConvPlacementOK {
				// Mid-conversation system message — emit directly as role:"system".
				var content AnthropicContent
				if msg.Content != nil {
					if msg.Content.ContentStr != nil && *msg.Content.ContentStr != "" {
						content = AnthropicContent{ContentStr: msg.Content.ContentStr}
					} else if msg.Content.ContentBlocks != nil {
						blocks := make([]AnthropicContentBlock, 0, len(msg.Content.ContentBlocks))
						for _, block := range msg.Content.ContentBlocks {
							if block.Text != nil && *block.Text != "" {
								blocks = append(blocks, AnthropicContentBlock{
									Type:         AnthropicContentBlockTypeText,
									Text:         block.Text,
									CacheControl: block.CacheControl,
								})
							}
						}
						if len(blocks) > 0 {
							content = AnthropicContent{ContentBlocks: blocks}
						}
					}
				}
				if content.ContentStr != nil || len(content.ContentBlocks) > 0 {
					anthropicMessages = append(anthropicMessages, AnthropicMessage{
						Role:    AnthropicMessageRoleSystem,
						Content: content,
					})
				}
			} else {
				var newContent AnthropicContent
				if msg.Content != nil {
					if msg.Content.ContentStr != nil && *msg.Content.ContentStr != "" {
						newContent = AnthropicContent{ContentStr: msg.Content.ContentStr}
					} else if msg.Content.ContentBlocks != nil {
						blocks := make([]AnthropicContentBlock, 0, len(msg.Content.ContentBlocks))
						for _, block := range msg.Content.ContentBlocks {
							if block.Text != nil && *block.Text != "" {
								blocks = append(blocks, AnthropicContentBlock{
									Type:         AnthropicContentBlockTypeText,
									Text:         block.Text,
									CacheControl: block.CacheControl,
								})
							}
						}
						if len(blocks) > 0 {
							newContent = AnthropicContent{ContentBlocks: blocks}
						}
					}
				}
				// Native form unavailable (unsupported model, or a placement Anthropic
				// rejects). Inline in place so the cache anchor stays inside `messages`
				// rather than collapsing the cached prefix from the top-level system block.
				var inlined *AnthropicMessage
				if seenConversation && inlineMidConvSystem {
					inlined = inlineMidConversationSystem(&newContent)
				}
				if inlined != nil {
					if trimInlineJoin {
						trimUserTurnTail(anthropicMessages)
					}
					anthropicMessages = append(anthropicMessages, *inlined)
					i++
					continue
				}
				systemContent = appendToSystemContent(systemContent, newContent)
				// If the entire transcript consists only of system/developer messages
				if i == len(messages)-1 && len(anthropicMessages) == 0 {
					if systemContent != nil {
						content := systemContent
						systemContent = nil
						anthropicMessages = append(anthropicMessages, AnthropicMessage{
							Role:    AnthropicMessageRoleUser,
							Content: *content,
						})
					}
				}
			}
			i++

		case schemas.ChatMessageRoleTool:
			// Group consecutive tool messages into a single user message
			var toolResults []AnthropicContentBlock

			// Collect all consecutive tool messages
			for i < len(messages) && messages[i].Role == schemas.ChatMessageRoleTool {
				toolMsg := messages[i]
				if toolMsg.ChatToolMessage != nil && toolMsg.ChatToolMessage.ToolCallID != nil {
					sanitizedToolUseID := providerUtils.SanitizeAnthropicToolUseID(*toolMsg.ChatToolMessage.ToolCallID)
					toolResult := AnthropicContentBlock{
						Type:      AnthropicContentBlockTypeToolResult,
						ToolUseID: &sanitizedToolUseID,
						IsError:   toolMsg.ChatToolMessage.IsError,
					}

					// Convert tool result content; images are sent as images.
					if content := schemas.FlattenToolResultMedia(toolMsg.Content, schemas.IsImageBlock); content != nil {
						if content.ContentStr != nil && *content.ContentStr != "" {
							toolResult.Content = &AnthropicContent{ContentStr: content.ContentStr}
						} else if content.ContentBlocks != nil {
							blocks := make([]AnthropicContentBlock, 0, len(content.ContentBlocks))
							for _, block := range content.ContentBlocks {
								// Anthropic rejects cache_control nested inside tool_result.content
								// ("cache_control may not be specified within `tool_result.content`.
								// Instead, place it directly on `tool_result`"), so hoist it onto the
								// tool_result block itself rather than copying it onto the nested
								// block -- mirrors the same hoist-to-outer-level pattern already used
								// for Bedrock's nested cachePoint (core/providers/bedrock/responses.go).
								// The hoisted marker ends where the last nested block ends, so the
								// last marker found is the one kept, with its ttl; an earlier
								// nested marker (and its ttl) is dropped, since a tool_result
								// takes only one breakpoint.
								if block.CacheControl != nil {
									toolResult.CacheControl = block.CacheControl
								}
								if block.Text != nil && *block.Text != "" {
									blocks = append(blocks, AnthropicContentBlock{
										Type: AnthropicContentBlockTypeText,
										Text: block.Text,
									})
								} else if block.ImageURLStruct != nil {
									imageBlock := ConvertToAnthropicImageBlock(block)
									// ConvertToAnthropicImageBlock copies CacheControl onto the
									// returned block unconditionally (correct for a top-level image
									// block, but not here -- it's already hoisted above).
									imageBlock.CacheControl = nil
									blocks = append(blocks, imageBlock)
								}
							}
							if len(blocks) > 0 {
								toolResult.Content = &AnthropicContent{ContentBlocks: blocks}
							}
						}
					}

					toolResults = append(toolResults, toolResult)
				}
				i++
			}

			// Create a single user message with all tool results
			if len(toolResults) > 0 {
				anthropicMessages = append(anthropicMessages, AnthropicMessage{
					Role:    "user", // Tool results are sent as user messages in Anthropic
					Content: AnthropicContent{ContentBlocks: toolResults},
				})
				seenConversation = true
			}

		default:
			// Handle user and assistant messages
			anthropicMsg := AnthropicMessage{
				Role: AnthropicMessageRole(msg.Role),
			}

			var content []AnthropicContentBlock

			// First add reasoning details
			if msg.ChatAssistantMessage != nil && msg.ChatAssistantMessage.ReasoningDetails != nil {
				for _, reasoningDetail := range msg.ChatAssistantMessage.ReasoningDetails {
					// reasoning.encrypted details carrying data hold an anthropic
					// redacted_thinking payload; replay the block as-is so the API
					// can decrypt it. A labelled Claude signature (a Bedrock stream's,
					// bridged from Responses) goes back on a thinking block, which is
					// where Claude reads it. Encrypted details without data (e.g. gemini
					// thought signatures) keep the thinking-block mapping below.
					if reasoningDetail.Type == schemas.BifrostReasoningDetailsTypeEncrypted && reasoningDetail.Data != nil && *reasoningDetail.Data != "" {
						kind, payload, labelled := schemas.ClaudeReasoningToken(*reasoningDetail.Data)
						if labelled && kind == schemas.ReasoningTokenKindSignature {
							content = append(content, AnthropicContentBlock{
								Type:      AnthropicContentBlockTypeThinking,
								Signature: new(payload),
								Thinking:  new(""),
							})
							continue
						}
						data := reasoningDetail.Data
						if labelled {
							data = new(payload)
						}
						content = append(content, AnthropicContentBlock{
							Type: AnthropicContentBlockTypeRedactedThinking,
							Data: data,
						})
						continue
					}
					thinking := reasoningDetail.Text
					// Omitted thinking streams as a signature delta with no text; send it back as Anthropic emitted it.
					if thinking == nil && reasoningDetail.Type == schemas.BifrostReasoningDetailsTypeText &&
						reasoningDetail.Signature != nil && *reasoningDetail.Signature != "" {
						thinking = new("")
					}
					content = append(content, AnthropicContentBlock{
						Type:      AnthropicContentBlockTypeThinking,
						Signature: reasoningDetail.Signature,
						Thinking:  thinking,
					})
				}
			}

			if msg.Content != nil {
				// Convert text content
				if msg.Content.ContentStr != nil && *msg.Content.ContentStr != "" {
					content = append(content, AnthropicContentBlock{
						Type: AnthropicContentBlockTypeText,
						Text: msg.Content.ContentStr,
					})
				} else if msg.Content.ContentBlocks != nil {
					for _, block := range msg.Content.ContentBlocks {
						if block.Text != nil && *block.Text != "" {
							content = append(content, AnthropicContentBlock{
								Type:         AnthropicContentBlockTypeText,
								Text:         block.Text,
								CacheControl: block.CacheControl,
							})
						} else if block.ImageURLStruct != nil {
							content = append(content, ConvertToAnthropicImageBlock(block))
						} else if block.File != nil {
							content = append(content, ConvertToAnthropicDocumentBlock(block))
						}
					}
				}
			}

			// Convert tool calls
			if msg.ChatAssistantMessage != nil && msg.ChatAssistantMessage.ToolCalls != nil {
				for _, toolCall := range msg.ChatAssistantMessage.ToolCalls {
					toolUse := AnthropicContentBlock{
						Type:         AnthropicContentBlockTypeToolUse,
						ID:           providerUtils.SanitizeAnthropicToolUseIDPtr(toolCall.ID),
						Name:         toolCall.Function.Name,
						CacheControl: toolCall.CacheControl,
					}

					// Preserve original key ordering of tool arguments for prompt caching.
					// Using json.RawMessage avoids the map[string]interface{} round-trip
					// that would destroy key order.
					if toolCall.Function.Arguments == "" {
						toolUse.Input = json.RawMessage("{}")
					} else if compacted := compactJSONBytes([]byte(toolCall.Function.Arguments)); compacted != nil {
						toolUse.Input = json.RawMessage(compacted)
					} else {
						// OpenAI-shaped history can carry arguments that are not valid JSON
						// (truncated at max_tokens, concatenated objects). Anthropic needs an
						// object here, and raw bytes fail the request marshal with a 500.
						// Replay {} like the Gemini and Bedrock Converse converters do:
						// Anthropic does not check history tool_use inputs against the schema.
						toolUse.Input = json.RawMessage("{}")
					}

					content = append(content, toolUse)
				}
			}

			// Anthropic rejects a message whose content contains a document
			// block with no accompanying text block ("A text block must be
			// included when using documents"). Insert a placeholder so
			// document-only messages still validate.
			if hasAnthropicDocumentBlock(content) {
				filtered := content[:0]
				hasUsableText := false
				for _, b := range content {
					if b.Type == AnthropicContentBlockTypeText {
						if b.Text == nil || strings.TrimSpace(*b.Text) == "" {
							continue
						}
						hasUsableText = true
					}
					filtered = append(filtered, b)
				}
				content = filtered
				if !hasUsableText {
					// A thinking-enabled assistant turn must begin with its
					// thinking/redacted_thinking blocks, so the placeholder goes
					// after them rather than at index 0.
					at := leadingAnthropicReasoningBlockCount(content)
					withPlaceholder := make([]AnthropicContentBlock, 0, len(content)+1)
					withPlaceholder = append(withPlaceholder, content[:at]...)
					withPlaceholder = append(withPlaceholder, AnthropicContentBlock{
						Type: AnthropicContentBlockTypeText,
						Text: schemas.Ptr(documentPlaceholderText),
					})
					withPlaceholder = append(withPlaceholder, content[at:]...)
					content = withPlaceholder
				}
			}

			// Set content
			if len(content) == 1 && content[0].Type == AnthropicContentBlockTypeText {
				// Always use ContentBlocks for consistent array serialization
				anthropicMsg.Content = AnthropicContent{ContentBlocks: content}
			} else if len(content) > 0 {
				// Multiple content blocks
				anthropicMsg.Content = AnthropicContent{ContentBlocks: content}
			}

			anthropicMessages = append(anthropicMessages, anthropicMsg)
			seenConversation = true
			i++
		}
	}

	anthropicReq.Messages = anthropicMessages
	anthropicReq.System = systemContent

	// Trim trailing whitespace from the last assistant message text blocks
	// ContentStr is converted to a single text ContentBlock during message conversion
	// so we trim the text of that block instead.
	lastMsgIndex := len(anthropicReq.Messages) - 1
	if lastMsgIndex >= 0 && anthropicReq.Messages[lastMsgIndex].Role == AnthropicMessageRoleAssistant {
		blocks := anthropicReq.Messages[lastMsgIndex].Content.ContentBlocks
		for j := len(blocks) - 1; j >= 0; j-- {
			if blocks[j].Type == AnthropicContentBlockTypeText && blocks[j].Text != nil {
				anthropicReq.Messages[lastMsgIndex].Content.ContentBlocks[j].Text = schemas.Ptr(strings.TrimRight(*blocks[j].Text, " \n\r\t"))
				break
			}
		}
	}

	// Strip request- and tool-level fields the target Anthropic-family
	// provider does not support. Fail-closed tool validation stays in
	// ValidateToolsForProvider; this is strip-silently for additive fields.
	stripUnsupportedAnthropicFields(anthropicReq, bifrostReq.Provider, capModel, nativeStructuredOutput)

	// An opted-in request whose messages Claude rejects beside output_config.format is built
	// again with the synthetic tool.
	if nativeStructuredOutput && !syntheticFormat && anthropicReq.OutputConfig != nil && anthropicReq.OutputConfig.Format != nil &&
		!nativeStructuredOutputAccepted(anthropicReq.Messages) {
		return toAnthropicChatRequest(ctx, bifrostReq, nativeStructuredOutput, true)
	}

	// Exceeding the provider's cache-checkpoint cap is a hard rejection, not a degradation, so
	// trim the earliest markers rather than let the whole request fail. Runs last, after every
	// converter branch (including the mid-conversation inline fallback) has contributed markers.
	clampAnthropicCacheBreakpoints(anthropicReq)

	return anthropicReq, nil
}

// ToBifrostChatResponse converts an Anthropic message response to Bifrost format
func (response *AnthropicMessageResponse) ToBifrostChatResponse(ctx *schemas.BifrostContext) *schemas.BifrostChatResponse {
	if response == nil {
		return nil
	}

	// Initialize Bifrost response
	bifrostResponse := &schemas.BifrostChatResponse{
		ID:      response.ID,
		Model:   response.Model,
		Created: int(time.Now().Unix()),
	}

	// Record the server-side fallback serving model before usage is flattened —
	// the neutral chat usage has no iterations to recover it from later.
	bifrostResponse.ExtraFields.RoutingInfo.ServerSideFallbackModel = response.Usage.ServerSideFallbackModel()

	// Check if we have a structured output tool
	var structuredOutputToolName string
	if ctx != nil {
		if toolName, ok := ctx.Value(schemas.BifrostContextKeyStructuredOutputToolName).(string); ok {
			structuredOutputToolName = toolName
		}
	}
	var usedStructuredOutputTool bool

	// Collect all content and tool calls into a single message
	var toolCalls []schemas.ChatAssistantMessageToolCall
	var contentBlocks []schemas.ChatContentBlock
	var reasoningDetails []schemas.ChatReasoningDetails
	var reasoningText string
	var contentStr *string
	// Web search citations become url_citation annotations. textOffset is the
	// byte length of the text blocks seen so far, which is where the next
	// block starts in the joined content string (see the join below).
	var annotations []schemas.ChatAssistantMessageAnnotation
	seenAnnotations := make(map[anthropicAnnotationKey]struct{})
	textOffset := 0

	// Process content and tool calls
	if response.Content != nil {
		for _, c := range response.Content {
			switch c.Type {
			case AnthropicContentBlockTypeText:
				if c.Text != nil {
					contentBlocks = append(contentBlocks, schemas.ChatContentBlock{
						Type: schemas.ChatContentBlockTypeText,
						Text: c.Text,
					})
					start := textOffset
					textOffset += len(*c.Text)
					if c.Citations != nil {
						annotations = appendAnthropicWebSearchAnnotations(annotations, c.Citations.TextCitations, start, textOffset, seenAnnotations)
					}
				}
			case AnthropicContentBlockTypeToolUse:
				if c.ID != nil && c.Name != nil {
					// Check if this is the structured output tool - if so, convert to text content
					if structuredOutputToolName != "" && *c.Name == structuredOutputToolName {
						// If the model called the tool again, the first call stays the answer.
						if usedStructuredOutputTool {
							continue
						}
						// This is a structured output tool - convert to text content
						var jsonStr string
						if c.Input != nil {
							if argBytes, err := providerUtils.MarshalSorted(c.Input); err == nil {
								jsonStr = string(argBytes)
							} else {
								jsonStr = fmt.Sprintf("%v", c.Input)
							}
						} else {
							jsonStr = "{}"
						}
						contentStr = &jsonStr
						usedStructuredOutputTool = true
						continue // Skip adding to toolCalls
					}

					function := schemas.ChatAssistantMessageToolCallFunction{
						Name: c.Name,
					}

					// Marshal the input to JSON string
					if c.Input != nil {
						args, err := providerUtils.MarshalSorted(c.Input)
						if err != nil {
							function.Arguments = fmt.Sprintf("%v", c.Input)
						} else {
							function.Arguments = string(args)
						}
					} else {
						function.Arguments = "{}"
					}

					toolCalls = append(toolCalls, schemas.ChatAssistantMessageToolCall{
						Index:    uint16(len(toolCalls)),
						Type:     schemas.Ptr(string(schemas.ChatToolTypeFunction)),
						ID:       c.ID,
						Function: function,
					})
				}
			case AnthropicContentBlockTypeThinking:
				reasoningDetails = append(reasoningDetails, schemas.ChatReasoningDetails{
					Index:     len(reasoningDetails),
					Type:      schemas.BifrostReasoningDetailsTypeText,
					Text:      c.Thinking,
					Signature: c.Signature,
				})
				if c.Thinking != nil {
					reasoningText += *c.Thinking + "\n"
				}
			case AnthropicContentBlockTypeRedactedThinking:
				// Redacted thinking is an opaque encrypted payload. Preserve it as a
				// reasoning.encrypted detail: Anthropic requires thinking and
				// redacted_thinking blocks to be replayed unmodified on the next
				// turn during tool use, and rejects the request when they are
				// dropped from the latest assistant message.
				if c.Data != nil && *c.Data != "" {
					reasoningDetails = append(reasoningDetails, schemas.ChatReasoningDetails{
						Index: len(reasoningDetails),
						Type:  schemas.BifrostReasoningDetailsTypeEncrypted,
						Data:  new(providerUtils.LabelClaudeRedactedData(*c.Data)),
					})
				}
			}
		}
	}

	// choices[].message.content is a string on the chat completions surface, so
	// every text block has to fold into one. Anthropic splits assistant prose
	// into sibling text blocks whenever a server-side tool (code_execution,
	// web_search) interrupts the turn, and leaving those as an array breaks
	// clients that type the field as a string. Only text blocks ever reach
	// contentBlocks here - tool_use goes to toolCalls and thinking to
	// reasoningDetails - so an all-text check is the whole population.
	//
	// The join is empty on purpose: the streaming path forwards each
	// text_delta straight through as a content delta without inserting a
	// separator, so anything else here would make a streamed response and a
	// non-streamed response of the same turn disagree.
	if len(contentBlocks) > 0 {
		allText := true
		for _, block := range contentBlocks {
			if block.Type != schemas.ChatContentBlockTypeText || block.Text == nil {
				allText = false
				break
			}
		}
		if allText {
			var joined strings.Builder
			for _, block := range contentBlocks {
				joined.WriteString(*block.Text)
			}
			contentStr = schemas.Ptr(joined.String())
			contentBlocks = nil
		}
	}

	// Create a single choice with the collected content
	// Create message content
	messageContent := schemas.ChatMessageContent{
		ContentStr:    contentStr,
		ContentBlocks: contentBlocks,
	}

	// Create the assistant message
	var assistantMessage *schemas.ChatAssistantMessage

	// Create AssistantMessage if we have tool calls or thinking
	if len(toolCalls) > 0 {
		assistantMessage = &schemas.ChatAssistantMessage{
			ToolCalls: toolCalls,
		}
	}

	if len(reasoningDetails) > 0 {
		if assistantMessage == nil {
			assistantMessage = &schemas.ChatAssistantMessage{}
		}
		assistantMessage.ReasoningDetails = reasoningDetails
		if reasoningText != "" {
			assistantMessage.Reasoning = &reasoningText
		}
	}

	if len(annotations) > 0 {
		if assistantMessage == nil {
			assistantMessage = &schemas.ChatAssistantMessage{}
		}
		assistantMessage.Annotations = annotations
	}

	// Create message
	message := schemas.ChatMessage{
		Role:                 schemas.ChatMessageRoleAssistant,
		Content:              &messageContent,
		ChatAssistantMessage: assistantMessage,
	}

	// Anthropic only reports a real match when stop_reason is stop_sequence.
	var stopSequence *string
	if response.StopReason == AnthropicStopReasonStopSequence {
		stopSequence = response.StopSequence
	}

	// Create choice
	choice := schemas.BifrostResponseChoice{
		Index:        0,
		StopSequence: stopSequence,
		StopDetails:  stopDetailsToBifrost(response.StopDetails),
		ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
			Message:    &message,
			StopString: stopSequence,
		},
		FinishReason: func() *string {
			if response.StopReason != "" {
				mapped := ConvertAnthropicFinishReasonToBifrost(response.StopReason)
				// When the structured output tool was folded back into text content, the
				// stop reason should be "stop", not "tool_calls".
				if usedStructuredOutputTool && len(toolCalls) == 0 &&
					mapped == string(schemas.BifrostFinishReasonToolCalls) {
					mapped = string(schemas.BifrostFinishReasonStop)
				}
				return &mapped
			}
			return nil
		}(),
	}

	bifrostResponse.Choices = []schemas.BifrostResponseChoice{choice}

	// Convert usage information
	if response.Usage != nil {
		billable := billableAnthropicUsage(response.Usage)
		cacheCreation := anthropicCacheCreationTotal(billable)
		promptTokensDetails := &schemas.ChatPromptTokensDetails{
			CachedReadTokens:  billable.CacheReadInputTokens,
			CachedWriteTokens: cacheCreation,
		}
		if billable.CacheCreation.Ephemeral5mInputTokens > 0 || billable.CacheCreation.Ephemeral1hInputTokens > 0 {
			promptTokensDetails.CachedWriteTokenDetails = &schemas.ChatCachedWriteTokenDetails{
				CachedWriteTokens5m: billable.CacheCreation.Ephemeral5mInputTokens,
				CachedWriteTokens1h: billable.CacheCreation.Ephemeral1hInputTokens,
			}
		}
		bifrostResponse.Usage = &schemas.BifrostLLMUsage{
			PromptTokens:        billable.InputTokens + billable.CacheReadInputTokens + cacheCreation,
			PromptTokensDetails: promptTokensDetails,
			CompletionTokens:    billable.OutputTokens,
		}
		// Forward web search request count so server-tool use is billed.
		if billable.ServerToolUse != nil && billable.ServerToolUse.WebSearchRequests > 0 {
			n := billable.ServerToolUse.WebSearchRequests
			bifrostResponse.Usage.CompletionTokensDetails = &schemas.ChatCompletionTokensDetails{
				NumSearchQueries: &n,
			}
			bifrostResponse.Usage.ToolUsage = &schemas.ToolUsage{WebSearch: &schemas.WebSearchToolUsage{NumRequests: n}}
		}
		// Extended-thinking token count. Already a subset of OutputTokens (see
		// AnthropicOutputTokensDetails), which matches the Bifrost invariant that
		// ReasoningTokens <= CompletionTokens — so no folding is required here. An
		// explicit thinking_tokens: 0 keeps the details object present (#7649).
		if billable.OutputTokensDetails != nil {
			if bifrostResponse.Usage.CompletionTokensDetails == nil {
				bifrostResponse.Usage.CompletionTokensDetails = &schemas.ChatCompletionTokensDetails{}
			}
			bifrostResponse.Usage.CompletionTokensDetails.ReasoningTokens = billable.OutputTokensDetails.ThinkingTokens
		}
		bifrostResponse.Usage.TotalTokens = bifrostResponse.Usage.PromptTokens + bifrostResponse.Usage.CompletionTokens
		// Forward service tier from usage to response
		if billable.ServiceTier != nil {
			mapped := MapAnthropicServiceTierToBifrost(*billable.ServiceTier)
			bifrostResponse.ServiceTier = &mapped
		}
		// Forward the speed actually served (fast mode) — drives fast-mode billing.
		if billable.Speed != nil {
			bifrostResponse.Speed = billable.Speed
		}
		// Forward the inference geography served — drives the data-residency multiplier.
		if billable.InferenceGeo != nil {
			bifrostResponse.InferenceGeo = billable.InferenceGeo
		}
	}

	// Forward cache diagnostics (cache-diagnosis-2026-04-07) — top-level on the
	// message, not under usage.
	if response.Diagnostics != nil {
		bifrostResponse.Diagnostics = response.Diagnostics
	}

	return bifrostResponse
}

// ToAnthropicChatResponse converts a Bifrost response to Anthropic format
func ToAnthropicChatResponse(bifrostResp *schemas.BifrostChatResponse) *AnthropicMessageResponse {
	if bifrostResp == nil {
		return nil
	}

	anthropicResp := &AnthropicMessageResponse{
		ID:    bifrostResp.ID,
		Type:  "message",
		Role:  string(schemas.ChatMessageRoleAssistant),
		Model: bifrostResp.Model,
	}

	// Convert usage information
	if bifrostResp.Usage != nil {
		anthropicResp.Usage = &AnthropicUsage{
			InputTokens:  bifrostResp.Usage.PromptTokens,
			OutputTokens: bifrostResp.Usage.CompletionTokens,
		}

		// Cache read/write are now segregated via PromptTokensDetails. We map CachedReadTokens ->
		// CacheReadInputTokens and CachedWriteTokens -> CacheCreationInputTokens, subtracting each
		// from InputTokens so the non-cached input count is correct.
		if bifrostResp.Usage.PromptTokensDetails != nil && bifrostResp.Usage.PromptTokensDetails.CachedReadTokens > 0 {
			anthropicResp.Usage.CacheReadInputTokens = bifrostResp.Usage.PromptTokensDetails.CachedReadTokens
			anthropicResp.Usage.InputTokens = anthropicResp.Usage.InputTokens - bifrostResp.Usage.PromptTokensDetails.CachedReadTokens
		}
		if bifrostResp.Usage.PromptTokensDetails != nil && bifrostResp.Usage.PromptTokensDetails.CachedWriteTokens > 0 {
			anthropicResp.Usage.CacheCreationInputTokens = bifrostResp.Usage.PromptTokensDetails.CachedWriteTokens
			anthropicResp.Usage.InputTokens = anthropicResp.Usage.InputTokens - bifrostResp.Usage.PromptTokensDetails.CachedWriteTokens
		}
		if bifrostResp.Usage.PromptTokensDetails != nil && bifrostResp.Usage.PromptTokensDetails.CachedWriteTokenDetails != nil {
			anthropicResp.Usage.CacheCreation = AnthropicUsageCacheCreation{
				Ephemeral5mInputTokens: bifrostResp.Usage.PromptTokensDetails.CachedWriteTokenDetails.CachedWriteTokens5m,
				Ephemeral1hInputTokens: bifrostResp.Usage.PromptTokensDetails.CachedWriteTokenDetails.CachedWriteTokens1h,
			}
		}
		// Forward service tier
		if bifrostResp.ServiceTier != nil {
			mapped := MapBifrostServiceTierToAnthropicResponse(*bifrostResp.ServiceTier)
			anthropicResp.Usage.ServiceTier = &mapped
		}
		// Forward the speed actually served (fast mode)
		if bifrostResp.Speed != nil {
			anthropicResp.Usage.Speed = bifrostResp.Speed
		}
	}

	// Forward cache diagnostics (cache-diagnosis-2026-04-07) — top-level, not under usage.
	if bifrostResp.Diagnostics != nil {
		anthropicResp.Diagnostics = bifrostResp.Diagnostics
	}

	// Convert choices to content
	var content []AnthropicContentBlock
	if len(bifrostResp.Choices) > 0 {
		choice := bifrostResp.Choices[0] // Anthropic typically returns one choice

		stopSequence := choice.StopSequence
		if stopSequence == nil && choice.ChatNonStreamResponseChoice != nil {
			stopSequence = choice.StopString
		}
		if choice.FinishReason != nil {
			anthropicResp.StopReason, anthropicResp.StopSequence = anthropicStopReasonWithSequence(ConvertBifrostFinishReasonToAnthropic(*choice.FinishReason), stopSequence)
		}
		anthropicResp.StopDetails = stopDetailsToAnthropic(choice.StopDetails)

		// Add reasoning content
		if choice.ChatNonStreamResponseChoice != nil && choice.Message != nil && choice.Message.ChatAssistantMessage != nil && choice.Message.ChatAssistantMessage.ReasoningDetails != nil {
			for _, reasoningDetail := range choice.Message.ChatAssistantMessage.ReasoningDetails {
				if reasoningDetail.Type == schemas.BifrostReasoningDetailsTypeText && reasoningDetail.Text != nil &&
					((reasoningDetail.Text != nil && *reasoningDetail.Text != "") ||
						(reasoningDetail.Signature != nil && *reasoningDetail.Signature != "")) {
					content = append(content, AnthropicContentBlock{
						Type:      AnthropicContentBlockTypeThinking,
						Thinking:  reasoningDetail.Text,
						Signature: reasoningDetail.Signature,
					})
				}
			}
		}

		// Add text content
		if choice.ChatNonStreamResponseChoice != nil && choice.Message != nil && choice.Message.Content != nil && choice.Message.Content.ContentStr != nil && *choice.Message.Content.ContentStr != "" {
			content = append(content, AnthropicContentBlock{
				Type: AnthropicContentBlockTypeText,
				Text: choice.Message.Content.ContentStr,
			})
		} else if choice.ChatNonStreamResponseChoice != nil && choice.Message != nil && choice.Message.Content != nil && choice.Message.Content.ContentBlocks != nil {
			for _, block := range choice.Message.Content.ContentBlocks {
				if block.Text != nil {
					content = append(content, AnthropicContentBlock{
						Type: AnthropicContentBlockTypeText,
						Text: block.Text,
					})
				}
			}
		}

		// Add tool calls as tool_use content
		if choice.ChatNonStreamResponseChoice != nil && choice.Message != nil && choice.Message.ChatAssistantMessage != nil && choice.Message.ChatAssistantMessage.ToolCalls != nil {
			for _, toolCall := range choice.Message.ChatAssistantMessage.ToolCalls {
				// Parse arguments JSON string to raw message
				var inputRaw json.RawMessage
				if toolCall.Function.Arguments != "" {
					// Validate it's valid JSON, otherwise use empty object
					if json.Valid([]byte(toolCall.Function.Arguments)) {
						inputRaw = json.RawMessage(toolCall.Function.Arguments)
					} else {
						inputRaw = json.RawMessage("{}")
					}
				} else {
					inputRaw = json.RawMessage("{}")
				}

				content = append(content, AnthropicContentBlock{
					Type:  AnthropicContentBlockTypeToolUse,
					ID:    providerUtils.SanitizeAnthropicToolUseIDPtr(toolCall.ID),
					Name:  toolCall.Function.Name,
					Input: inputRaw,
				})
			}
		}
	}

	if content == nil {
		content = []AnthropicContentBlock{}
	}

	anthropicResp.Content = content
	return anthropicResp
}

// anthropicAnnotationKey identifies one url_citation annotation for
// deduplication: the same source cited twice for the same span is one entry.
type anthropicAnnotationKey struct {
	url        string
	start, end int
}

// appendAnthropicWebSearchAnnotations maps the web_search_result_location
// citations of one text block to OpenAI url_citation annotations and appends
// them to out. Anthropic cites a whole text block, so every annotation spans
// the block: [start, end) are byte offsets of that block in the chat content
// string, the same unit the Gemini provider passes through for its grounding
// segments. Other citation types (document char/page/block locations, search
// results) have no url_citation equivalent and are skipped. Identical
// (url, span) pairs already in seen are dropped.
func appendAnthropicWebSearchAnnotations(out []schemas.ChatAssistantMessageAnnotation, citations []AnthropicTextCitation, start, end int, seen map[anthropicAnnotationKey]struct{}) []schemas.ChatAssistantMessageAnnotation {
	for _, citation := range citations {
		if citation.Type != AnthropicCitationTypeWebSearchResultLocation || citation.URL == nil || *citation.URL == "" {
			continue
		}
		key := anthropicAnnotationKey{url: *citation.URL, start: start, end: end}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		annotation := schemas.ChatAssistantMessageAnnotation{
			Type: "url_citation",
			URLCitation: schemas.ChatAssistantMessageAnnotationCitation{
				StartIndex: start,
				EndIndex:   end,
				URL:        schemas.Ptr(*citation.URL),
			},
		}
		if citation.Title != nil {
			annotation.URLCitation.Title = *citation.Title
		}
		if citation.CitedText != "" {
			annotation.URLCitation.Text = schemas.Ptr(citation.CitedText)
		}
		out = append(out, annotation)
	}
	return out
}

// AnthropicStreamState tracks per-stream tool call index state.
type AnthropicStreamState struct {
	nextToolCallIndex         int
	contentBlockToToolCallIdx map[int]int
	// sawArgsDelta records, per content_block index, whether any non-empty
	// input_json_delta has been forwarded for that tool_use block. Anthropic
	// emits a spurious empty partial_json marker right after content_block_start;
	// suppressing it would leave tools with no input fields (struct{} schema)
	// with an empty accumulated arguments string. We track this so content_block_stop
	// can flush a synthetic "{}" delta when no real arguments arrived.
	sawArgsDelta map[int]bool
	// reasoningDetailIdxByBlock maps an anthropic content_block index to a
	// stable reasoning_details index. Thinking and redacted_thinking blocks
	// share one sequence, so mixed reasoning streams keep distinct detail
	// entries; the accumulator and replaying clients group reasoning deltas
	// by that index, and entries merged across blocks lose their type and
	// payload on replay.
	reasoningDetailIdxByBlock map[int]int
	nextReasoningDetailIdx    int
	// contentLen is the byte length of all content deltas forwarded so far,
	// i.e. the length of the accumulated chat content string. It locates text
	// blocks in that string for url_citation annotation spans.
	contentLen int
	// textBlockStart maps an open text content_block index to contentLen at
	// the moment the block started.
	textBlockStart map[int]int
	// pendingCitations buffers a text block's citations (from its
	// content_block_start and citations_delta events) until content_block_stop,
	// when the block's end offset is known.
	pendingCitations map[int][]AnthropicTextCitation
}

// NewAnthropicStreamState returns an initialised stream state for one streaming response.
func NewAnthropicStreamState() *AnthropicStreamState {
	return &AnthropicStreamState{
		contentBlockToToolCallIdx: make(map[int]int),
		sawArgsDelta:              make(map[int]bool),
		reasoningDetailIdxByBlock: make(map[int]int),
		textBlockStart:            make(map[int]int),
		pendingCitations:          make(map[int][]AnthropicTextCitation),
	}
}

// reasoningDetailIndex returns the stable reasoning_details index for an
// anthropic content block, allocating the next one on first use.
func (state *AnthropicStreamState) reasoningDetailIndex(blockIndex int) int {
	if idx, ok := state.reasoningDetailIdxByBlock[blockIndex]; ok {
		return idx
	}
	idx := state.nextReasoningDetailIdx
	state.reasoningDetailIdxByBlock[blockIndex] = idx
	state.nextReasoningDetailIdx++
	return idx
}

// ToBifrostChatCompletionStream converts an Anthropic stream event to a Bifrost Chat Completion Stream response
func (chunk *AnthropicStreamEvent) ToBifrostChatCompletionStream(ctx *schemas.BifrostContext, structuredOutputToolName string, state *AnthropicStreamState) (*schemas.BifrostChatResponse, *schemas.BifrostError, bool) {
	if state == nil {
		state = NewAnthropicStreamState()
	}
	if state.contentBlockToToolCallIdx == nil {
		state.contentBlockToToolCallIdx = make(map[int]int)
	}
	if state.sawArgsDelta == nil {
		state.sawArgsDelta = make(map[int]bool)
	}
	if state.textBlockStart == nil {
		state.textBlockStart = make(map[int]int)
	}
	if state.pendingCitations == nil {
		state.pendingCitations = make(map[int][]AnthropicTextCitation)
	}

	switch chunk.Type {
	case AnthropicStreamEventTypeMessageStart:
		if chunk.Message != nil && chunk.Message.Role != "" {
			role := chunk.Message.Role
			streamResponse := &schemas.BifrostChatResponse{
				Object: "chat.completion.chunk",
				Choices: []schemas.BifrostResponseChoice{
					{
						Index: 0,
						ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
							Delta: &schemas.ChatStreamResponseChoiceDelta{
								Role: &role,
							},
						},
					},
				},
			}
			// Cache diagnostics arrives on message_start (cache-diagnosis-2026-04-07).
			if chunk.Message.Diagnostics != nil {
				streamResponse.Diagnostics = chunk.Message.Diagnostics
			}
			return streamResponse, nil, false
		}
		return nil, nil, false

	case AnthropicStreamEventTypeMessageStop:
		return nil, nil, true

	case AnthropicStreamEventTypeContentBlockStart:
		if chunk.Index != nil && chunk.ContentBlock != nil {
			switch chunk.ContentBlock.Type {
			case AnthropicContentBlockTypeToolUse:
				// Check if this is the structured output tool - if so, skip emitting tool call metadata
				if structuredOutputToolName != "" && chunk.ContentBlock.Name != nil && *chunk.ContentBlock.Name == structuredOutputToolName {
					// Skip emitting tool call for structured output - it will be emitted as content later
					return nil, nil, false
				}

				// Assign the next sequential tool-call index
				toolCallIdx := state.nextToolCallIndex
				state.contentBlockToToolCallIdx[*chunk.Index] = toolCallIdx
				state.nextToolCallIndex++

				// Create streaming response with tool call metadata
				streamResponse := &schemas.BifrostChatResponse{
					Object: "chat.completion.chunk",
					Choices: []schemas.BifrostResponseChoice{
						{
							Index: 0,
							ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
								Delta: &schemas.ChatStreamResponseChoiceDelta{
									ToolCalls: []schemas.ChatAssistantMessageToolCall{
										{
											Index: uint16(toolCallIdx),
											Type:  schemas.Ptr(string(schemas.ChatToolTypeFunction)),
											ID:    chunk.ContentBlock.ID,
											Function: schemas.ChatAssistantMessageToolCallFunction{
												Name:      chunk.ContentBlock.Name,
												Arguments: "", // Empty arguments initially, will be filled by subsequent deltas
											},
										},
									},
								},
							},
						},
					},
				}

				return streamResponse, nil, false

			case AnthropicContentBlockTypeText:
				// Remember where this block starts in the content string so its
				// citations can be given a span on content_block_stop.
				state.textBlockStart[*chunk.Index] = state.contentLen
				if chunk.ContentBlock.Citations != nil && len(chunk.ContentBlock.Citations.TextCitations) > 0 {
					state.pendingCitations[*chunk.Index] = append(state.pendingCitations[*chunk.Index], chunk.ContentBlock.Citations.TextCitations...)
				}
				return nil, nil, false

			case AnthropicContentBlockTypeRedactedThinking:
				// Redacted thinking blocks arrive complete in content_block_start (no
				// deltas follow). Surface the encrypted payload as a reasoning.encrypted
				// detail so clients can replay it on the next turn; Anthropic rejects
				// tool-use follow-ups whose latest assistant message dropped it.
				if chunk.ContentBlock.Data == nil || *chunk.ContentBlock.Data == "" {
					return nil, nil, false
				}
				return &schemas.BifrostChatResponse{
					Object: "chat.completion.chunk",
					Choices: []schemas.BifrostResponseChoice{
						{
							Index: 0,
							ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
								Delta: &schemas.ChatStreamResponseChoiceDelta{
									ReasoningDetails: []schemas.ChatReasoningDetails{
										{
											Index: state.reasoningDetailIndex(*chunk.Index),
											Type:  schemas.BifrostReasoningDetailsTypeEncrypted,
											Data:  new(providerUtils.LabelClaudeRedactedData(*chunk.ContentBlock.Data)),
										},
									},
								},
							},
						},
					},
				}, nil, false

			default:
				return nil, nil, false
			}
		}

		return nil, nil, false

	case AnthropicStreamEventTypeContentBlockDelta:
		if chunk.Index != nil && chunk.Delta != nil {
			// Handle different delta types
			switch chunk.Delta.Type {
			case AnthropicStreamDeltaTypeText:
				if chunk.Delta.Text != nil && *chunk.Delta.Text != "" {
					state.contentLen += len(*chunk.Delta.Text)
					// Create streaming response for this delta
					streamResponse := &schemas.BifrostChatResponse{
						Object: "chat.completion.chunk",
						Choices: []schemas.BifrostResponseChoice{
							{
								Index: 0,
								ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
									Delta: &schemas.ChatStreamResponseChoiceDelta{
										Content: chunk.Delta.Text,
									},
								},
							},
						},
					}

					return streamResponse, nil, false
				}

			case AnthropicStreamDeltaTypeInputJSON:
				// Handle tool use streaming - accumulate partial JSON.
				if chunk.Delta.PartialJSON != nil {
					// Anthropic emits a spurious empty partial_json marker right
					// after a tool_use content_block_start. Suppress it: the
					// initial setup chunk already carries arguments:"" and
					// downstream OpenAI clients concatenate the deltas, so an
					// extra empty re-declaration trips strict parsers. Tools
					// with no input fields (struct{} schemas) get a single "{}"
					// flushed on content_block_stop (see below).
					if *chunk.Delta.PartialJSON == "" {
						return nil, nil, false
					}

					// Resolve which tool-call this delta belongs to via the content-block index.
					// Only tool_use blocks are registered. server_tool_use blocks
					// (web_search, code_execution, ...) also stream their input as
					// input_json_delta, but they run on Anthropic's side and are not
					// OpenAI tool calls; forwarding them would emit orphan tool_calls
					// deltas with no id or name.
					toolCallIdx, isToolBlock := state.contentBlockToToolCallIdx[*chunk.Index]
					if !isToolBlock {
						return nil, nil, false
					}
					state.sawArgsDelta[*chunk.Index] = true

					// Continuation chunks must omit function.type; only the initial
					// setup chunk declares it (strict OpenAI parsers reject re-declaration).
					streamResponse := &schemas.BifrostChatResponse{
						Object: "chat.completion.chunk",
						Choices: []schemas.BifrostResponseChoice{
							{
								Index: 0,
								ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
									Delta: &schemas.ChatStreamResponseChoiceDelta{
										ToolCalls: []schemas.ChatAssistantMessageToolCall{
											{
												Index: uint16(toolCallIdx),
												Function: schemas.ChatAssistantMessageToolCallFunction{
													Arguments: *chunk.Delta.PartialJSON,
												},
											},
										},
									},
								},
							},
						},
					}

					return streamResponse, nil, false
				}

			case AnthropicStreamDeltaTypeCitations:
				// Citations arrive inside a text block, usually before its text.
				// Buffer them; content_block_stop emits them once the block's
				// span in the content string is known.
				if chunk.Delta.Citation != nil {
					if _, ok := state.textBlockStart[*chunk.Index]; !ok {
						state.textBlockStart[*chunk.Index] = state.contentLen
					}
					state.pendingCitations[*chunk.Index] = append(state.pendingCitations[*chunk.Index], *chunk.Delta.Citation)
				}
				return nil, nil, false

			case AnthropicStreamDeltaTypeThinking:
				// Handle thinking content streaming
				if chunk.Delta.Thinking != nil && *chunk.Delta.Thinking != "" {
					thinkingText := *chunk.Delta.Thinking
					// Create streaming response for thinking delta
					streamResponse := &schemas.BifrostChatResponse{
						Object: "chat.completion.chunk",
						Choices: []schemas.BifrostResponseChoice{
							{
								Index: 0,
								ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
									Delta: &schemas.ChatStreamResponseChoiceDelta{
										Reasoning: schemas.Ptr(thinkingText),
										ReasoningDetails: []schemas.ChatReasoningDetails{
											{
												Index: state.reasoningDetailIndex(*chunk.Index),
												Type:  schemas.BifrostReasoningDetailsTypeText,
												Text:  schemas.Ptr(thinkingText),
											},
										},
									},
								},
							},
						},
					}

					return streamResponse, nil, false
				}

			case AnthropicStreamDeltaTypeSignature:
				if chunk.Delta.Signature != nil && *chunk.Delta.Signature != "" {
					// Create streaming response for signature delta
					streamResponse := &schemas.BifrostChatResponse{
						Object: "chat.completion.chunk",
						Choices: []schemas.BifrostResponseChoice{
							{
								Index: 0,
								ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
									Delta: &schemas.ChatStreamResponseChoiceDelta{
										ReasoningDetails: []schemas.ChatReasoningDetails{
											{
												Index:     state.reasoningDetailIndex(*chunk.Index),
												Type:      schemas.BifrostReasoningDetailsTypeText,
												Signature: chunk.Delta.Signature,
											},
										},
									},
								},
							},
						},
					}
					return streamResponse, nil, false
				}
			}
		}

	case AnthropicStreamEventTypeContentBlockStop:
		// If this closes a tool_use block whose arguments were never streamed
		// (i.e. the tool has no input fields — its JSON schema is `{}`), flush
		// a single synthetic arguments:"{}" delta so downstream OpenAI clients
		// can unmarshal the accumulated arguments as valid JSON. Without this,
		// the only chunk emitted for the block was the initial setup chunk
		// with arguments:"" — concatenation yields "" and json.Unmarshal fails
		// with "unexpected end of JSON input" on strict clients (genkit-go).
		if chunk.Index != nil {
			// A text block closes: emit its url_citation annotations, if any,
			// spanning the block's bytes in the content string.
			if blockStart, isTextBlock := state.textBlockStart[*chunk.Index]; isTextBlock {
				citations := state.pendingCitations[*chunk.Index]
				delete(state.textBlockStart, *chunk.Index)
				delete(state.pendingCitations, *chunk.Index)
				annotations := appendAnthropicWebSearchAnnotations(nil, citations, blockStart, state.contentLen, make(map[anthropicAnnotationKey]struct{}))
				if len(annotations) == 0 {
					return nil, nil, false
				}
				return &schemas.BifrostChatResponse{
					Object: "chat.completion.chunk",
					Choices: []schemas.BifrostResponseChoice{
						{
							Index: 0,
							ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
								Delta: &schemas.ChatStreamResponseChoiceDelta{
									Annotations: annotations,
								},
							},
						},
					},
				}, nil, false
			}

			toolCallIdx, isToolBlock := state.contentBlockToToolCallIdx[*chunk.Index]
			needsFlush := isToolBlock && !state.sawArgsDelta[*chunk.Index]
			delete(state.contentBlockToToolCallIdx, *chunk.Index)
			delete(state.sawArgsDelta, *chunk.Index)
			if needsFlush {
				return &schemas.BifrostChatResponse{
					Object: "chat.completion.chunk",
					Choices: []schemas.BifrostResponseChoice{
						{
							Index: 0,
							ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
								Delta: &schemas.ChatStreamResponseChoiceDelta{
									ToolCalls: []schemas.ChatAssistantMessageToolCall{
										{
											Index: uint16(toolCallIdx),
											Function: schemas.ChatAssistantMessageToolCallFunction{
												Arguments: "{}",
											},
										},
									},
								},
							},
						},
					},
				}, nil, false
			}
		}
		return nil, nil, false

	case AnthropicStreamEventTypeMessageDelta:
		return nil, nil, false

	case AnthropicStreamEventTypePing:
		// Ping events are just keepalive, no action needed
		return nil, nil, false

	case AnthropicStreamEventTypeError:
		if chunk.Error != nil {
			// Send error through channel before closing
			bifrostErr := &schemas.BifrostError{
				IsBifrostError: false,
				StatusCode:     schemas.Ptr(streamErrorStatus(chunk.Error.Type)),
				Error: &schemas.ErrorField{
					Type:    &chunk.Error.Type,
					Message: chunk.Error.Message,
				},
			}

			return nil, bifrostErr, true
		}
	}

	return nil, nil, false
}

// ToAnthropicChatStreamResponse converts a Bifrost streaming response to Anthropic SSE string format
func ToAnthropicChatStreamResponse(bifrostResp *schemas.BifrostChatResponse) string {
	if bifrostResp == nil {
		return ""
	}

	streamResp := &AnthropicStreamEvent{}

	// Handle different streaming event types based on the response content
	if len(bifrostResp.Choices) > 0 {
		choice := bifrostResp.Choices[0] // Anthropic typically returns one choice

		// Handle streaming responses
		if choice.ChatStreamResponseChoice != nil && choice.ChatStreamResponseChoice.Delta != nil {
			delta := choice.ChatStreamResponseChoice.Delta

			// Handle text content deltas
			if delta.Content != nil {
				streamResp.Type = "content_block_delta"
				streamResp.Index = &choice.Index
				streamResp.Delta = &AnthropicStreamDelta{
					Type: AnthropicStreamDeltaTypeText,
					Text: delta.Content,
				}
			} else if delta.Reasoning != nil {
				// Handle thinking content deltas
				streamResp.Type = "content_block_delta"
				streamResp.Index = &choice.Index
				streamResp.Delta = &AnthropicStreamDelta{
					Type:     AnthropicStreamDeltaTypeThinking,
					Thinking: delta.Reasoning,
				}
			} else if len(delta.ReasoningDetails) > 0 && delta.ReasoningDetails[0].Signature != nil && *delta.ReasoningDetails[0].Signature != "" {
				// Handle signature deltas
				streamResp.Type = "content_block_delta"
				streamResp.Index = &choice.Index
				streamResp.Delta = &AnthropicStreamDelta{
					Type:      AnthropicStreamDeltaTypeSignature,
					Signature: delta.ReasoningDetails[0].Signature,
				}
			} else if len(delta.ToolCalls) > 0 {
				// Handle tool call deltas
				toolCall := delta.ToolCalls[0] // Take first tool call

				if toolCall.Function.Name != nil && *toolCall.Function.Name != "" {
					// Tool use start event
					streamResp.Type = "content_block_start"
					streamResp.Index = &choice.Index
					streamResp.ContentBlock = &AnthropicContentBlock{
						Type: AnthropicContentBlockTypeToolUse,
						ID:   providerUtils.SanitizeAnthropicToolUseIDPtr(toolCall.ID),
						Name: toolCall.Function.Name,
					}
				} else if toolCall.Function.Arguments != "" {
					// Tool input delta
					streamResp.Type = "content_block_delta"
					streamResp.Index = &choice.Index
					streamResp.Delta = &AnthropicStreamDelta{
						Type:        AnthropicStreamDeltaTypeInputJSON,
						PartialJSON: &toolCall.Function.Arguments,
					}
				}
			} else if choice.FinishReason != nil && *choice.FinishReason != "" {
				// Handle finish reason - map back to Anthropic format
				stopReason, stopSequence := anthropicStopReasonWithSequence(ConvertBifrostFinishReasonToAnthropic(*choice.FinishReason), choice.StopSequence)
				streamResp.Type = "message_delta"
				streamResp.Delta = &AnthropicStreamDelta{
					Type:         "message_delta",
					StopReason:   &stopReason,
					StopSequence: stopSequence,
					StopDetails:  stopDetailsToAnthropic(choice.StopDetails),
				}
			}

		} else if choice.ChatNonStreamResponseChoice != nil {
			// Handle non-streaming response converted to streaming format
			streamResp.Type = "message_start"

			// Create message start event
			streamMessage := &AnthropicMessageResponse{
				ID:    bifrostResp.ID,
				Type:  "message",
				Role:  string(schemas.ChatMessageRoleAssistant),
				Model: bifrostResp.Model,
				// usage is required by strict Anthropic clients on message_start
				// (@ai-sdk/anthropic's schema marks usage.input_tokens non-optional), and
				// the real counts only land on the terminal message_delta — see the same
				// reasoning on the Responses converter in responses.go.
				Usage: &AnthropicUsage{},
			}

			// Convert content. Always an array, never null: the message_start schema
			// types content as a list, so a nil slice is rejected outright.
			content := []AnthropicContentBlock{}
			message := choice.ChatNonStreamResponseChoice.Message
			if message != nil {
				if message.Role != "" {
					streamMessage.Role = string(message.Role)
				}
				if message.Content != nil && message.Content.ContentStr != nil {
					content = append(content, AnthropicContentBlock{
						Type: AnthropicContentBlockTypeText,
						Text: message.Content.ContentStr,
					})
				}
			}

			streamMessage.Content = content
			// Cache diagnostics arrives on message_start (cache-diagnosis-2026-04-07).
			if bifrostResp.Diagnostics != nil {
				streamMessage.Diagnostics = bifrostResp.Diagnostics
			}
			streamResp.Message = streamMessage
		}
	}

	// Handle usage information
	if bifrostResp.Usage != nil {
		usage := &AnthropicUsage{
			InputTokens:  bifrostResp.Usage.PromptTokens,
			OutputTokens: bifrostResp.Usage.CompletionTokens,
		}
		// On message_start usage is nested under message.usage; only message_delta
		// carries it at the top level.
		if streamResp.Type == AnthropicStreamEventTypeMessageStart && streamResp.Message != nil {
			streamResp.Message.Usage = usage
		} else {
			if streamResp.Type == "" {
				streamResp.Type = "message_delta"
			}
			streamResp.Usage = usage
		}
	}

	// Set common fields
	if bifrostResp.ID != "" {
		streamResp.ID = &bifrostResp.ID
	}
	// message_start is the only Anthropic event carrying a message object; attaching a
	// stub one to a delta frame emits an object with empty id/type/role and null content
	// that strict clients reject.
	if bifrostResp.Model != "" && streamResp.Message != nil {
		streamResp.Message.Model = bifrostResp.Model
	}

	// Default to empty content_block_delta if no specific type was set
	if streamResp.Type == "" {
		streamResp.Type = "content_block_delta"
		streamResp.Index = schemas.Ptr(0)
		streamResp.Delta = &AnthropicStreamDelta{
			Type: AnthropicStreamDeltaTypeText,
			Text: schemas.Ptr(""),
		}
	}

	// Marshal to JSON and format as SSE
	jsonData, err := providerUtils.MarshalSorted(streamResp)
	if err != nil {
		return ""
	}

	// Format as Anthropic SSE
	return fmt.Sprintf("event: %s\ndata: %s\n\n", streamResp.Type, jsonData)
}

// ToAnthropicChatStreamError converts a BifrostError to Anthropic streaming error in SSE format
func ToAnthropicChatStreamError(bifrostErr *schemas.BifrostError) string {
	errorResp := ToAnthropicChatCompletionError(bifrostErr)
	if errorResp == nil {
		return ""
	}
	// Marshal to JSON
	jsonData, err := providerUtils.MarshalSorted(errorResp)
	if err != nil {
		return ""
	}
	// Format as Anthropic SSE error event
	return fmt.Sprintf("event: error\ndata: %s\n\n", jsonData)
}

// filterToolsByAllowed narrows a converted Anthropic tool list to the names a
// caller permitted through tool_choice.allowed_tools.
//
// Anthropic's tool_choice has no subset form (auto, any, tool, none), so the
// only place the restriction can be expressed is the declaration list itself:
// a tool that is not declared cannot be called. Callers that pass an empty
// allowed list are left alone rather than being stripped of every tool, since
// sending no declarations changes the request into one that cannot use tools
// at all - a larger change than the caller asked for.
func filterToolsByAllowed(tools []AnthropicTool, allowed []schemas.ChatToolChoiceAllowedToolsTool) []AnthropicTool {
	if len(tools) == 0 || len(allowed) == 0 {
		return tools
	}
	permitted := make(map[string]struct{}, len(allowed))
	for _, a := range allowed {
		if a.Function.Name != "" {
			permitted[a.Function.Name] = struct{}{}
		}
	}
	if len(permitted) == 0 {
		return tools
	}
	kept := make([]AnthropicTool, 0, len(tools))
	for _, t := range tools {
		// Server tools are never named in an OpenAI allowed_tools list, which
		// describes function tools only. Filtering them on a name they cannot
		// have would silently switch off a capability the caller enabled
		// elsewhere in the same request - a stated intent quietly discarded,
		// which is the harm this function exists to prevent.
		//
		// Two shapes carry a server tool, and testing only one of them is the
		// mistake to avoid here: web search, web fetch and the computer-use
		// family set Type, while an MCP toolset leaves Type nil and carries
		// everything in MCPToolset with an empty Name (see AnthropicTool, whose
		// own comment records this). Checking Type alone therefore matched an
		// MCP toolset's empty name against the allowlist and removed it.
		if t.Type != nil || t.MCPToolset != nil {
			kept = append(kept, t)
			continue
		}
		if _, ok := permitted[t.Name]; ok {
			kept = append(kept, t)
		}
	}
	// An empty result means the allowed list named only tools this request does
	// not declare. Returning the originals would forward every tool the caller
	// just excluded, which is the bug this function exists to prevent, so the
	// intersection is honoured literally: nothing may be called. The caller sees
	// a request with no tools rather than one that quietly ignored the list.
	return kept
}

// applyParallelToolUse carries an OpenAI-style parallel_tool_calls flag onto an
// Anthropic tool_choice. Anthropic expresses the same instruction as
// disable_parallel_tool_use, so the sense is inverted, and it only accepts the
// field when a tool may actually be called.
func applyParallelToolUse(toolChoice *AnthropicToolChoice, parallel *bool) {
	if toolChoice == nil || parallel == nil || *parallel {
		return
	}
	if toolChoice.Type == "none" {
		return
	}
	disable := true
	toolChoice.DisableParallelToolUse = &disable
}

// countFunctionTools reports how many declarations a model could be told to
// call by name. Server tools are excluded in both their shapes - Type set, or
// MCPToolset set with Type nil - because they survive an allowed_tools filter
// untouched. Counting either would hide the case where every nameable tool was
// excluded, and leave the tool choice at "any" over nothing callable.
func countFunctionTools(tools []AnthropicTool) int {
	n := 0
	for _, t := range tools {
		if t.Type == nil && t.MCPToolset == nil {
			n++
		}
	}
	return n
}
