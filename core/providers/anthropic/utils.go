package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"github.com/valyala/fasthttp"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// anthropicToolTypePrefixToFeature maps Anthropic server-tool type prefixes
// to the corresponding ProviderFeatureSupport flag. Mirrors the structure of
// betaHeaderPrefixToFeature (defined later in this file) so tool-type gating
// and beta-header gating share the same shape.
//
// Prefix-based so future version bumps (e.g. web_search_20261231) flow
// through without a code change. Exact-match types (currently just
// "mcp_toolset") are handled separately.
// The provider flag is the fallback; a datasheet row for this (provider, model)
// overrides it, except for web_search_ and code_execution_, where the host flag is an
// upper bound (hostServesWebSearch). computer_ has no datasheet field, so it stays
// provider-level.
var anthropicToolTypePrefixToFeature = map[string]func(ProviderFeatureSupport, schemas.ModelCaps) bool{
	// Host-bounded to match ValidateResponsesToolsForProvider — see hostServesWebSearch.
	"web_search_": func(f ProviderFeatureSupport, c schemas.ModelCaps) bool {
		return hostServesWebSearch(f, c)
	},
	"web_fetch_": func(f ProviderFeatureSupport, c schemas.ModelCaps) bool { return c.SupportsWebFetch(f.WebFetch) },
	"code_execution_": func(f ProviderFeatureSupport, c schemas.ModelCaps) bool {
		return hostServesCodeExecution(f, c)
	},
	"computer_": func(f ProviderFeatureSupport, c schemas.ModelCaps) bool { return f.ComputerUse },
	"bash_":     func(f ProviderFeatureSupport, c schemas.ModelCaps) bool { return c.SupportsBashTool(f.Bash) },
	"memory_":   func(f ProviderFeatureSupport, c schemas.ModelCaps) bool { return c.SupportsMemoryTool(f.Memory) },
	"text_editor_": func(f ProviderFeatureSupport, c schemas.ModelCaps) bool {
		return c.SupportsTextEditorTool(f.TextEditor)
	},
	"tool_search_tool_": func(f ProviderFeatureSupport, c schemas.ModelCaps) bool {
		return c.SupportsToolSearch(f.ToolSearch)
	},
	"advisor_": func(f ProviderFeatureSupport, c schemas.ModelCaps) bool { return c.SupportsAdvisorTool(f.AdvisorTool) },
}

// novaCarveOut reports whether a Nova system-tool flag applies to the model. Only Nova 2
// has nova_grounding / nova_code_interpreter; for Claude on Bedrock the same tools would
// reach InvokeModel as web_search_* / code_execution_*, which Bedrock rejects with 400.
func novaCarveOut(flag bool, caps schemas.ModelCaps) bool {
	return flag && schemas.IsNova2Model(caps.Model())
}

// hostServesWebSearch reports whether the web_search server tool may be sent to this host
// and model. Unlike the other server tools, the host flag (or the Nova 2 carve-out) is an
// upper bound, not a fallback: the datasheet marks Claude supports_web_search on hosts
// that do not serve the tool (Bedrock, Bedrock Mantle), and letting that record win sent
// web_search_20250305 to InvokeModel, which answers 400. A record can still narrow it.
func hostServesWebSearch(f ProviderFeatureSupport, caps schemas.ModelCaps) bool {
	host := f.WebSearch || novaCarveOut(f.WebSearchNova, caps)
	return host && caps.SupportsWebSearch(host)
}

// hostServesCodeExecution is hostServesWebSearch for the code_execution server tool.
func hostServesCodeExecution(f ProviderFeatureSupport, caps schemas.ModelCaps) bool {
	host := f.CodeExecution || novaCarveOut(f.CodeExecNova, caps)
	return host && caps.SupportsCodeExecution(host)
}

// ErrReasoningMaxTokensTooLow marks a reasoning/thinking configuration error caused by
// a client-supplied max_tokens too low for the resolved reasoning budget — a bad
// request, not an internal conversion failure. Wrapped (%w) at every reasoning-budget
// validation site in chat.go/responses.go so requestbuilder.go's newErr closures can
// distinguish it from genuine internal errors and return 400 instead of a bare 500.
var ErrReasoningMaxTokensTooLow = errors.New("max_tokens too low for reasoning/thinking configuration")

// isAnthropicServerToolSupported returns whether the given Anthropic server-tool
// type string is supported by the provider's ProviderFeatureSupport. Unknown
// types return true (forward-compat: let the provider reject if truly invalid
// rather than Bifrost dropping a tool Anthropic has just added).
func isAnthropicServerToolSupported(toolType string, features ProviderFeatureSupport, caps schemas.ModelCaps) bool {
	// Exact-match types first.
	if toolType == "mcp_toolset" {
		return caps.SupportsMCP(features.MCP)
	}
	// Prefix match for versioned types.
	for prefix, check := range anthropicToolTypePrefixToFeature {
		if strings.HasPrefix(toolType, prefix) {
			return check(features, caps)
		}
	}
	return true
}

// ValidateChatToolsForProvider is the chat-path mirror of
// ValidateToolsForProvider. It partitions []schemas.ChatTool into a keep-set
// (function/custom tools + server tools supported on the target provider)
// and a dropped-set (server-tool Type strings the provider doesn't support
// per ProviderFeatures).
//
// Does NOT mutate its input. Callers decide the policy (silent strip vs
// fail-fast). The Bedrock ChatCompletion path uses silent strip so the
// request still reaches the provider without the unsupported tool; the model
// responds with a prose completion instead of tool use.
//
// Unknown providers keep all tools (safe default for custom providers),
// matching ValidateToolsForProvider.
func ValidateChatToolsForProvider(tools []schemas.ChatTool, caps schemas.ModelCaps) (keep []schemas.ChatTool, dropped []string) {
	features, ok := ProviderFeatures[caps.Provider()]
	if !ok {
		return tools, nil
	}
	for _, tool := range tools {
		// Function/custom tools are universal — always keep.
		if tool.Function != nil || tool.Custom != nil {
			keep = append(keep, tool)
			continue
		}
		t := string(tool.Type)
		if isAnthropicServerToolSupported(t, features, caps) {
			keep = append(keep, tool)
		} else {
			dropped = append(dropped, t)
		}
	}
	return keep, dropped
}

// ProviderRequiresSyntheticStructuredOutput reports whether a provider's Anthropic Messages
// surface rejects native structured outputs (output_config.format) and must receive the schema as
// the synthetic bf_so_* tool instead. Single source of truth for the typed converters and for the
// raw-body passthrough guards, which have to agree: a body the converter would have rewritten must
// never reach the provider verbatim ("output_config.format: Extra inputs are not permitted").
func ProviderRequiresSyntheticStructuredOutput(provider schemas.ModelProvider) bool {
	return provider == schemas.Vertex || provider == schemas.BedrockMantle || provider == schemas.Azure
}

// ValidateResponsesToolsForProvider is the Responses-path mirror of
// ValidateChatToolsForProvider. It partitions []schemas.ResponsesTool into a
// keep-set (function/custom tools + server tools supported on the target
// provider) and a dropped-set (server-tool Type strings the provider doesn't
// support per ProviderFeatures).
//
// Does NOT mutate its input. Callers decide the policy (silent strip vs
// fail-fast). The Bedrock and anthropic-family Responses paths use silent strip
// so the request still reaches the provider without the unsupported tool — e.g.
// an `mcp` server tool that points back at Bifrost's own gateway is consumed by
// Bifrost (exposed to the model as function tools) and must not be forwarded to
// providers like Bedrock/Vertex whose Converse APIs have no remote-MCP connector.
//
// Unknown providers keep all tools (safe default for custom providers),
// matching ValidateToolsForProvider. The per-type gating mirrors
// ValidateToolsForProvider exactly — only the control flow differs (partition
// instead of erroring).
// SupportsToolSearch reports whether provider serves the Claude model with
// Anthropic's tool search, the same gate ValidateResponsesToolsForProvider applies
// to a tool_search tool.
func SupportsToolSearch(provider schemas.ModelProvider, model string) bool {
	features, ok := ProviderFeatures[provider]
	return ok && schemas.ResolveModelCaps(provider, model).SupportsToolSearch(features.ToolSearch)
}

func ValidateResponsesToolsForProvider(tools []schemas.ResponsesTool, caps schemas.ModelCaps) (keep []schemas.ResponsesTool, dropped []string) {
	features, ok := ProviderFeatures[caps.Provider()]
	if !ok {
		// Unknown provider — keep all tools (safe default for custom providers).
		return tools, nil
	}

	for _, tool := range tools {
		supported := true
		switch tool.Type {
		case schemas.ResponsesToolTypeWebSearch, schemas.ResponsesToolTypeWebSearchPreview:
			supported = hostServesWebSearch(features, caps)
		case schemas.ResponsesToolTypeWebFetch:
			supported = caps.SupportsWebFetch(features.WebFetch)
		case schemas.ResponsesToolTypeCodeInterpreter:
			supported = hostServesCodeExecution(features, caps)
		case schemas.ResponsesToolTypeComputerUsePreview:
			supported = features.ComputerUse
		case schemas.ResponsesToolTypeComputer:
			supported = features.ComputerUse &&
				(ComputerUseGeneration(caps) == ComputerUseGenToolset20260801 || AcceptsComputerToolset(caps))
		case schemas.ResponsesToolTypeMCP:
			supported = caps.SupportsMCP(features.MCP)
		case schemas.ResponsesToolTypeLocalShell:
			supported = caps.SupportsBashTool(features.Bash)
		case schemas.ResponsesToolTypeMemory:
			supported = caps.SupportsMemoryTool(features.Memory)
		case schemas.ResponsesToolTypeToolSearch:
			supported = caps.SupportsToolSearch(features.ToolSearch)
		case schemas.ResponsesToolTypeFileSearch:
			supported = features.FileSearch
		case schemas.ResponsesToolTypeImageGeneration:
			supported = features.ImageGeneration
		case schemas.ResponsesToolTypeAdvisor:
			supported = caps.SupportsAdvisorTool(features.AdvisorTool)
		}
		// ResponsesToolTypeFunction, ResponsesToolTypeCustom and unknown
		// (forward-compat) tool types match no case above, so supported stays
		// true (Go has no implicit fallthrough).
		if supported {
			keep = append(keep, tool)
		} else {
			dropped = append(dropped, string(tool.Type))
		}
	}
	return keep, dropped
}

var (
	// Maps provider-specific finish reasons to Bifrost format
	anthropicFinishReasonToBifrost = map[AnthropicStopReason]string{
		AnthropicStopReasonEndTurn:      "stop",
		AnthropicStopReasonMaxTokens:    "length",
		AnthropicStopReasonStopSequence: "stop",
		AnthropicStopReasonToolUse:      "tool_calls",
		AnthropicStopReasonCompaction:   "compaction",
	}

	// Maps Bifrost finish reasons to provider-specific format
	bifrostToAnthropicFinishReason = map[string]AnthropicStopReason{
		"stop":           AnthropicStopReasonEndTurn, // canonical default
		"length":         AnthropicStopReasonMaxTokens,
		"tool_calls":     AnthropicStopReasonToolUse,
		"compaction":     AnthropicStopReasonCompaction,
		"content_filter": AnthropicStopReasonRefusal,
		// Bedrock Converse guardrail block; Anthropic's value for a policy-blocked turn.
		"guardrail_intervened": AnthropicStopReasonRefusal,
	}
)

// supportsPerMessageOutputConfig reports whether output_config on a messages[] entry
// (per-message effort, beta mid-conversation-output-config-2026-07-01) may be forwarded.
// The datasheet's supports_mid_conversation_output_config wins when set: the record is
// keyed per (provider, model), so a model a surface starts serving can be enabled without
// a release. Without a record it falls back to the hardcoded gates:
// ProviderFeatures.MidConvOutputConfig and the documented models.
func supportsPerMessageOutputConfig(caps schemas.ModelCaps) bool {
	return caps.SupportsMidConvOutputConfig(
		ProviderFeatures[caps.Provider()].MidConvOutputConfig &&
			DefaultSupportsMidConversationOutputConfig(caps.Provider(), caps.Model()))
}

var (
	// outputConfigKeyToken is how the output_config key is spelled in raw JSON.
	outputConfigKeyToken = []byte(`"output_config"`)
	// cacheControlScopeKeyToken is how the cache_control.scope key is spelled in raw JSON.
	cacheControlScopeKeyToken = []byte(`"scope"`)
	// fallbackBlockTypeToken is how the server-side fallback block type value is spelled.
	fallbackBlockTypeToken = []byte(`"` + string(AnthropicContentBlockTypeFallback) + `"`)
	// toolAdditionTypeToken and toolRemovalTypeToken are the tail of the tool-change block type
	// values through the closing quote. They skip the leading "tool": a needle starting on '_'
	// scans ~2.7x faster than one starting on '"', which is on nearly every JSON byte pair.
	toolAdditionTypeToken = []byte(`_addition"`)
	toolRemovalTypeToken  = []byte(`_removal"`)
)

// mayCarryToolChangeBlocks is a conservative byte prefilter for tool_addition / tool_removal
// blocks, in a message's content or in a compaction block's tool_changes. A body with neither
// token has nothing to strip and skips the message walk; a body that matches by coincidence
// (any string ending in "_addition") just falls through to the walk. A type spelled with a
// unicode escape for the underscore is not matched and reaches the provider as sent.
func mayCarryToolChangeBlocks(jsonBody []byte) bool {
	return bytes.Contains(jsonBody, toolAdditionTypeToken) || bytes.Contains(jsonBody, toolRemovalTypeToken)
}

// mayCarryPerMessageOutputConfig is a conservative byte prefilter for messages[].output_config.
// A JSON key is written with unescaped quotes, and inside a string value those quotes are
// escaped, so the token only matches a key or a value that is exactly "output_config". When it
// occurs no more often than the top-level output_config accounts for, no message carries the
// field and the message walk is skipped; any other count falls through to the walk. A key
// spelled with escapes ("output\u005fconfig") is not matched and reaches the provider as sent.
func mayCarryPerMessageOutputConfig(jsonBody []byte) bool {
	switch bytes.Count(jsonBody, outputConfigKeyToken) {
	case 0:
		return false
	case 1:
		return !providerUtils.JSONFieldExists(jsonBody, "output_config")
	}
	return true
}

// isEffortOnlyRawSystemMessage reports whether msg is role:"system" with missing, "" or []
// content: the effort-only form, which carries nothing but its output_config.
func isEffortOnlyRawSystemMessage(msg gjson.Result) bool {
	if msg.Get("role").String() != string(AnthropicMessageRoleSystem) {
		return false
	}
	content := msg.Get("content")
	switch {
	case !content.Exists():
		return true
	case content.IsArray():
		empty := true
		content.ForEach(func(_, _ gjson.Result) bool {
			empty = false
			return false
		})
		return empty
	case content.Type == gjson.String:
		return content.String() == ""
	}
	return false
}

// isRawUserTurnWithNewInput reports whether a raw role:"user" message holds anything but
// tool_result blocks: the new input that starts a pending per-message effort change.
func isRawUserTurnWithNewInput(msg gjson.Result) bool {
	content := msg.Get("content")
	if content.Type == gjson.String {
		return content.String() != ""
	}
	newInput := false
	content.ForEach(func(_, block gjson.Result) bool {
		newInput = block.Get("type").String() != string(AnthropicContentBlockTypeToolResult)
		return !newInput
	})
	return newInput
}

// hoistedPerMessageEffort returns the top-level effort that replaces a per-message effort the
// target cannot carry, or "" when none is in effect, thinking is disabled or between_tools
// (where Anthropic rejects a per-message change), or the model takes no top-level effort. The
// level is snapped onto the model's ladder (Opus 4.6 has no xhigh), since the typed path sets
// it after stripUnsupportedAnthropicFields has normalized the rest of the request.
func hoistedPerMessageEffort(effort, thinkingType string, caps schemas.ModelCaps) string {
	if effort == "" || thinkingType == "disabled" || thinkingType == "between_tools" ||
		!caps.SupportsNativeEffort(DefaultSupportsNativeEffort(caps.Model())) {
		return ""
	}
	switch effort = MapBifrostEffortToAnthropic(effort); effort {
	case "low", "medium", "high", "xhigh", "max":
		if schemas.IsAnthropicModel(caps.Model()) {
			return caps.NormalizeReasoningEffort(effort, DefaultEffortControl(caps.Model()))
		}
		return effort
	}
	return ""
}

// stripUnsupportedAnthropicFields removes request-level and tool-level fields
// that the target Anthropic-family provider does not support, according to the
// ProviderFeatures map (types.go). Tool-type validation (fail-closed) is handled
// separately by ValidateToolsForProvider; this helper handles request-level
// fields (strip silently, since they're additive enhancements).
//
// nativeStructuredOutput is the key's structured-outputs opt-in (Vertex); see keepsStrictTools.
//
// Mutates req in place. Safe to call multiple times.
func stripUnsupportedAnthropicFields(req *AnthropicMessageRequest, provider schemas.ModelProvider, model string, nativeStructuredOutput bool) {
	if req == nil {
		return
	}
	features, ok := ProviderFeatures[provider]
	if !ok {
		// Unknown provider — safe default: don't strip anything.
		return
	}
	caps := schemas.ResolveModelCaps(provider, model)

	// Request-level fields gated by ProviderFeatures flags.
	if req.Container != nil {
		// Skills form (object with skills[]) is beta-gated; bare string id is universal.
		// Intent signal: non-empty skills = caller explicitly wants skills; empty
		// skills:[] = likely caller oversight we can silently correct.
		hasSkills := req.Container.ContainerObject != nil && len(req.Container.ContainerObject.Skills) > 0
		// Strip an explicit empty or non-empty skills array on Skills=false
		// providers. omitempty already handles this at serialize time for empty
		// arrays, but we clear it explicitly so hasSkills-based decisions below
		// and raw-path parity both stay correct.
		if !caps.SupportsSkills(features.Skills) && req.Container.ContainerObject != nil && req.Container.ContainerObject.Skills != nil {
			req.Container.ContainerObject.Skills = nil
		}
		switch {
		case hasSkills && !caps.SupportsSkills(features.Skills):
			// Caller wanted non-empty skills but provider doesn't support them.
			req.Container = nil
		case !hasSkills && !features.ContainerBasic:
			req.Container = nil
		}
	}
	if len(req.MCPServers) > 0 && !caps.SupportsMCP(features.MCP) {
		req.MCPServers = nil
	}
	// Speed is both provider-gated (FastMode flag) and model-gated
	// (per-provider model list in DefaultSupportsFastMode). Strip if either
	// gate fails — the upstream rejects speed:"fast" elsewhere with a 400.
	if req.Speed != nil && (!features.FastMode || !caps.SupportsFastMode(DefaultSupportsFastMode(provider, caps.Model()))) {
		req.Speed = nil
	}
	if req.OutputConfig != nil && req.OutputConfig.TaskBudget != nil && !caps.SupportsTaskBudgets(features.TaskBudgets) {
		req.OutputConfig.TaskBudget = nil
		// Clean up an empty OutputConfig so it doesn't serialize as {}
		if req.OutputConfig.Format == nil && req.OutputConfig.Effort == nil {
			req.OutputConfig = nil
		}
	}
	// Pre-adaptive Claude (Haiku 4.5, Sonnet 4.5, Opus 4.5) 400s on adaptive thinking; rewrite to extended thinking.
	// Runs before the effort strip below, which removes the effort the budget is derived from.
	if req.Thinking != nil && req.Thinking.Type == "adaptive" && schemas.IsAnthropicModel(caps.Model()) &&
		!caps.SupportsAdaptiveThinking(DefaultSupportsAdaptiveThinking(caps.Model())) {
		var effort *string
		if req.OutputConfig != nil {
			effort = req.OutputConfig.Effort
		}
		if budget, ok := fitThinkingBudget(req.Thinking.BudgetTokens, effort, req.MaxTokens); ok {
			req.Thinking.Type = "enabled"
			req.Thinking.BudgetTokens = &budget
		} else {
			req.Thinking = nil
		}
	}
	// output_config.effort — model-gated per
	// https://platform.claude.com/docs/en/build-with-claude/effort. Models
	// outside the supported set return: "This model does not support the
	// effort parameter."
	if req.OutputConfig != nil && req.OutputConfig.Effort != nil && !caps.SupportsNativeEffort(DefaultSupportsNativeEffort(caps.Model())) {
		req.OutputConfig.Effort = nil
		if req.OutputConfig.Format == nil && req.OutputConfig.TaskBudget == nil {
			req.OutputConfig = nil
		}
	}
	// A kept effort snaps onto the model's ladder (xhigh/max on Opus 4.5, xhigh on 4.6 400 otherwise).
	if req.OutputConfig != nil && req.OutputConfig.Effort != nil && schemas.IsAnthropicModel(caps.Model()) {
		req.OutputConfig.Effort = new(caps.NormalizeReasoningEffort(*req.OutputConfig.Effort, DefaultEffortControl(caps.Model())))
	}
	// thinking.type — model-gated. Adaptive-only models (Opus 4.7+, Sonnet 5+,
	// Fable/Mythos) removed extended thinking and reject the legacy shape with:
	//
	//	"thinking.type.enabled" is not supported for this model. Use
	//	"thinking.type.adaptive" and "output_config.effort" to control thinking behavior.
	//
	// The converted path already emits "adaptive" for these models (chat.go);
	// this is the passthrough equivalent, so a caller sending a native Anthropic
	// body does not 400. Rewrite rather than delete: Opus 4.7/4.8 default
	// thinking to Off, so dropping the field would silently turn thinking off
	// for a caller who explicitly asked for it.
	//
	// Source: https://platform.claude.com/docs/en/build-with-claude/thinking-troubleshooting
	//
	// budget_tokens is dropped for any request that ends up adaptive, not just
	// the ones rewritten here: it is the extended-thinking lever and is inert
	// under adaptive thinking (effort is the knob), but it still participates in
	// the cached prompt prefix, so leaving it on an already-adaptive request
	// would cache-miss against the rewritten one for the same conversation.
	if req.Thinking != nil && caps.AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(model)) {
		// Gated on RejectsEnabledThinking, not the enclosing predicate: Mythos
		// Preview supports extended thinking, so its "enabled" is forwarded as
		// the caller sent it rather than switched to adaptive behind their back.
		if req.Thinking.Type == "enabled" && RejectsEnabledThinking(caps) {
			req.Thinking.Type = "adaptive"
		}
		if req.Thinking.Type == "adaptive" {
			req.Thinking.BudgetTokens = nil
		}
	}
	// thinking.type:"disabled" — rejected on always-on models, and on Opus 5+
	// above effort "high". Rewritten to "adaptive" (what omitting the parameter
	// resolves to on these models) rather than deleted, so a sibling
	// thinking.display survives; Type has no omitempty, so a display-only block
	// would serialize as {"type":""}.
	// thinking.type:"between_tools" — downgraded to "disabled" on models that lack
	// it (e.g. a fallback off Sonnet 5.5); the check below then adjusts it further.
	if req.Thinking != nil && req.Thinking.Type == "between_tools" &&
		!caps.SupportsBetweenToolsThinking(DefaultSupportsBetweenToolsThinking(model)) {
		req.Thinking.Type = "disabled"
	}
	if req.Thinking != nil && req.Thinking.Type == "disabled" {
		var effort *string
		if req.OutputConfig != nil {
			effort = req.OutputConfig.Effort
		}
		if RejectsDisabledThinking(caps, effort) {
			req.Thinking.Type = "adaptive"
			req.Thinking.BudgetTokens = nil
		}
	}
	// thinking.display:"updates" is a beta value, taken per model. Where it is not taken it 400s like an
	// unknown value ("Input should be 'summarized', 'omitted'"), so it degrades to "omitted", the nearest one.
	if req.Thinking != nil && req.Thinking.Display != nil && *req.Thinking.Display == AnthropicThinkingDisplayUpdates &&
		!SupportsThinkingDisplayUpdates(caps) {
		req.Thinking.Display = new("omitted")
	}
	// Runs after every thinking.type rewrite above so a block_binding left on a mode that
	// cannot carry it (or on a host without the beta) is dropped instead of 400ing.
	if req.Thinking != nil && req.Thinking.BlockBinding != nil &&
		(!features.ThinkingBinding || !thinkingTypeTakesBlockBinding(req.Thinking.Type)) {
		req.Thinking.BlockBinding = nil
	}
	if req.InferenceGeo != nil && !caps.SupportsInferenceGeo(features.InferenceGeo) {
		req.InferenceGeo = nil
	}
	if req.ServiceTier != nil && !features.ServiceTier {
		req.ServiceTier = nil
	}
	// Cache diagnostics is Claude API only; elsewhere it 400s as an unknown field.
	if req.Diagnostics != nil && !features.Diagnostics {
		req.Diagnostics = nil
	}
	// Safeguards (Claude Code auto-mode classifier) is gated on the
	// (provider, model) pair: the provider must carry the feature at all, and
	// the pair must be one that accepts the field on the wire. Both halves are
	// datasheet-overridable via SupportsSafeguards, so enabling a surface that
	// starts accepting it is a catalog change. Fail-closed otherwise: a surface
	// that refuses the field 400s the caller's real request.
	if len(req.Safeguards) > 0 &&
		(!features.Safeguards || !caps.SupportsSafeguards(DefaultSupportsSafeguards(provider, caps.Model()))) {
		req.Safeguards = nil
	}
	// cache_control.scope — strip on providers without PromptCachingScope
	// support at every slot scope can live: top-level request, tools, system
	// blocks, and message content blocks. Vertex additionally uses the
	// marshal-time SetStripCacheControlScope mechanism (vertex/utils.go:104,
	// types.go MarshalJSON); after this strip runs, that marshal-time pass
	// becomes a safe no-op for Vertex (nothing left to strip).
	if !features.PromptCachingScope {
		// Top-level.
		if req.CacheControl != nil && req.CacheControl.Scope != nil {
			req.CacheControl.Scope = nil
			// If scope was the only meaningful field, drop the whole CacheControl
			// so we don't serialize an empty object.
			if req.CacheControl.TTL == nil && req.CacheControl.Type == "" {
				req.CacheControl = nil
			}
		}
		// Per-tool cache_control.scope.
		for i := range req.Tools {
			if req.Tools[i].CacheControl != nil && req.Tools[i].CacheControl.Scope != nil {
				req.Tools[i].CacheControl.Scope = nil
				// Drop the parent if scope was the only meaningful field.
				if req.Tools[i].CacheControl.TTL == nil && req.Tools[i].CacheControl.Type == "" {
					req.Tools[i].CacheControl = nil
				}
			}
		}
		// System block scopes.
		if req.System != nil {
			for i := range req.System.ContentBlocks {
				if req.System.ContentBlocks[i].CacheControl != nil && req.System.ContentBlocks[i].CacheControl.Scope != nil {
					req.System.ContentBlocks[i].CacheControl.Scope = nil
					if req.System.ContentBlocks[i].CacheControl.TTL == nil && req.System.ContentBlocks[i].CacheControl.Type == "" {
						req.System.ContentBlocks[i].CacheControl = nil
					}
				}
			}
		}
		// Message block scopes.
		for mi := range req.Messages {
			for ci := range req.Messages[mi].Content.ContentBlocks {
				cc := req.Messages[mi].Content.ContentBlocks[ci].CacheControl
				if cc != nil && cc.Scope != nil {
					cc.Scope = nil
					if cc.TTL == nil && cc.Type == "" {
						req.Messages[mi].Content.ContentBlocks[ci].CacheControl = nil
					}
				}
			}
		}
	}
	// A credit token is bound to the platform that minted it, so it is meaningless
	// (and rejected as an unknown field) on a provider without the feature.
	if !features.FallbackCredit {
		req.FallbackCreditToken = nil
	}
	// Server-side fallback boundary markers are Anthropic-only. Replaying history that
	// contains them onto a provider without the feature (e.g. a gateway fallback from
	// Anthropic to Vertex) would forward an unknown content block and 400. The marker
	// carries no user content, so dropping it is lossless for the conversation.
	if !features.ServerSideFallback {
		for mi := range req.Messages {
			blocks := req.Messages[mi].Content.ContentBlocks
			if len(blocks) == 0 {
				continue
			}
			kept := make([]AnthropicContentBlock, 0, len(blocks))
			for _, b := range blocks {
				if b.Type == AnthropicContentBlockTypeFallback {
					continue
				}
				kept = append(kept, b)
			}
			if len(kept) != len(blocks) {
				req.Messages[mi].Content.ContentBlocks = kept
			}
		}
	}
	if req.ContextManagement != nil {
		// Gate edits by their type — compaction vs context-editing flags.
		kept := make([]ContextManagementEdit, 0, len(req.ContextManagement.Edits))
		for _, edit := range req.ContextManagement.Edits {
			switch edit.Type {
			case ContextManagementEditTypeCompact:
				if caps.SupportsCompaction(features.Compaction) {
					kept = append(kept, edit)
				}
			case ContextManagementEditTypeClearToolUses, ContextManagementEditTypeClearThinking:
				if caps.SupportsContextEditing(features.ContextEditing) {
					kept = append(kept, edit)
				}
			default:
				// Unknown edit type — keep and let upstream reject.
				kept = append(kept, edit)
			}
		}
		if len(kept) == 0 {
			req.ContextManagement = nil
		} else {
			req.ContextManagement.Edits = kept
		}
	}

	// Tool-level flags — strip per-tool without dropping the tool itself.
	for i := range req.Tools {
		tool := &req.Tools[i]
		// defer_loading has its own beta (tool-search-tool-2025-10-19) as of
		// current docs — it's no longer part of the AdvancedToolUse bundle. Gate
		// on ToolSearch, not AdvancedToolUse (see AnthropicToolSearchBetaHeader).
		if tool.DeferLoading != nil && !caps.SupportsToolSearch(features.ToolSearch) {
			tool.DeferLoading = nil
		}
		if len(tool.AllowedCallers) > 0 && !caps.SupportsAdvancedToolUse(features.AdvancedToolUse) {
			tool.AllowedCallers = nil
		}
		// InputExamples has its own feature flag (InputExamples) because
		// Bedrock supports the tool-examples-2025-10-29 header standalone —
		// without the full advanced-tool-use-2025-11-20 bundle. On Anthropic
		// and Azure, the bundle flag (AdvancedToolUse) is also set, so either
		// gate would work there.
		if len(tool.InputExamples) > 0 && !caps.SupportsInputExamples(features.InputExamples) {
			tool.InputExamples = nil
		}
		if tool.EagerInputStreaming != nil && !caps.SupportsEagerInputStreaming(features.EagerInputStreaming) {
			tool.EagerInputStreaming = nil
		}
		if tool.Strict != nil && !keepsStrictTools(features, caps, nativeStructuredOutput) {
			tool.Strict = nil
		}
	}
}

// setRawServiceTier writes the attempt's service tier into a raw Messages body in Anthropic's form,
// so a key or alias tier also reaches client bytes sent as-is. A request with no tier, or a body
// already carrying that value, is returned unchanged; a host that takes no service_tier drops it
// afterwards in StripUnsupportedFieldsFromRawBody.
func setRawServiceTier(jsonBody []byte, tier *schemas.BifrostServiceTier) ([]byte, error) {
	if tier == nil {
		return jsonBody, nil
	}
	want := MapBifrostServiceTierToAnthropicRequest(*tier)
	if current := providerUtils.GetJSONField(jsonBody, "service_tier"); current.Exists() && current.String() == want {
		return jsonBody, nil
	}
	return providerUtils.SetJSONField(jsonBody, "service_tier", want)
}

// StripUnsupportedFieldsFromRawBody is the raw-JSON equivalent of
// StripUnsupportedAnthropicFields. It mutates the request body bytes using
// sjson/gjson (preserving key order for prompt caching) so the raw-body
// passthrough path has behavioural parity with the typed conversion path.
//
// Scope: every field the typed helper handles.
//   - top-level: speed (provider + model gated), container (.skills gated by
//     supports_skills, bare string by features.ContainerBasic), mcp_servers,
//     inference_geo, cache_control.scope, output_config.task_budget,
//     context_management.edits[] (gated per edit type).
//   - nested: tool.CacheControl.Scope, system block scopes, message block
//     scopes (all stripped when !features.PromptCachingScope).
//   - per-tool: defer_loading, allowed_callers (AdvancedToolUse bundle),
//     input_examples (narrow InputExamples flag), eager_input_streaming
//     (EagerInputStreaming), strict (keepsStrictTools).
//
// Unknown providers: safe default — no stripping (parity with the typed helper).
// Unknown edit types in context_management: left in place for the provider
// to reject (parity with the typed helper).
func StripUnsupportedFieldsFromRawBody(jsonBody []byte, provider schemas.ModelProvider, model string, nativeStructuredOutput bool) ([]byte, error) {
	if len(jsonBody) == 0 {
		return jsonBody, nil
	}
	features, ok := ProviderFeatures[provider]
	if !ok {
		return jsonBody, nil
	}

	// Fall back to body-embedded model when caller didn't pass one.
	if model == "" {
		if modelResult := providerUtils.GetJSONField(jsonBody, "model"); modelResult.Exists() {
			model = modelResult.String()
		}
	}
	caps := schemas.ResolveModelCaps(provider, model)

	var err error

	// diagnostics — undocumented Claude Code field; gated through the feature
	// map like every other field. Only Anthropic direct keeps it (fail-closed).
	if !features.Diagnostics && providerUtils.JSONFieldExists(jsonBody, "diagnostics") {
		jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "diagnostics")
		if err != nil {
			return nil, fmt.Errorf("strip raw diagnostics: %w", err)
		}
	}

	// safeguards — undocumented Claude Code auto-mode classifier field, gated on
	// the (provider, model) pair exactly as the typed path above: the provider
	// must carry the feature and the pair must accept the field on the wire,
	// both datasheet-overridable via SupportsSafeguards. Fail-closed otherwise.
	if (!features.Safeguards ||
		!caps.SupportsSafeguards(DefaultSupportsSafeguards(provider, caps.Model()))) &&
		providerUtils.JSONFieldExists(jsonBody, "safeguards") {
		jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "safeguards")
		if err != nil {
			return nil, fmt.Errorf("strip raw safeguards: %w", err)
		}
	}

	// speed — provider AND model gate
	if providerUtils.JSONFieldExists(jsonBody, "speed") {
		if !features.FastMode || !caps.SupportsFastMode(DefaultSupportsFastMode(provider, caps.Model())) {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "speed")
			if err != nil {
				return nil, fmt.Errorf("strip raw speed: %w", err)
			}
		}
	}

	// inference_geo
	if !caps.SupportsInferenceGeo(features.InferenceGeo) && providerUtils.JSONFieldExists(jsonBody, "inference_geo") {
		jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "inference_geo")
		if err != nil {
			return nil, fmt.Errorf("strip raw inference_geo: %w", err)
		}
	}

	// service_tier — Vertex uses HTTP headers instead of a request body field
	if !features.ServiceTier && providerUtils.JSONFieldExists(jsonBody, "service_tier") {
		jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "service_tier")
		if err != nil {
			return nil, fmt.Errorf("strip raw service_tier: %w", err)
		}
	}

	// fallback_credit_token — bound to the minting platform, so a provider without
	// the feature rejects it as an unknown field.
	if !features.FallbackCredit {
		var err error
		jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "fallback_credit_token")
		if err != nil {
			return nil, err
		}
	}

	// fallback content blocks — server-side fallback boundary markers replayed in
	// history. Anthropic-only; forwarding them to a provider without the feature
	// (e.g. a gateway fallback from Anthropic to Vertex) sends an unknown content
	// block. The marker carries no user content, so dropping it is lossless.
	// The byte prefilter keeps the common body (no fallback block) off the message walk.
	if !features.ServerSideFallback && bytes.Contains(jsonBody, fallbackBlockTypeToken) {
		if msgs := providerUtils.GetJSONField(jsonBody, "messages"); msgs.IsArray() {
			mi := -1
			msgs.ForEach(func(_, msg gjson.Result) bool {
				mi++
				content := msg.Get("content")
				if !content.IsArray() {
					return true
				}
				isFallback := func(block gjson.Result) bool {
					return block.Get("type").String() == string(AnthropicContentBlockTypeFallback)
				}
				dropped := false
				content.ForEach(func(_, block gjson.Result) bool {
					dropped = isFallback(block)
					return !dropped
				})
				if !dropped {
					return true
				}
				var kept []string
				content.ForEach(func(_, block gjson.Result) bool {
					if !isFallback(block) {
						kept = append(kept, block.Raw)
					}
					return true
				})
				// Message indices are stable (only content arrays are replaced). The walk reads
				// msgs, which holds the original bytes, so rewriting jsonBody mid-walk is safe.
				jsonBody, err = sjson.SetRawBytes(jsonBody, fmt.Sprintf("messages.%d.content", mi), []byte("["+strings.Join(kept, ",")+"]"))
				return err == nil
			})
			if err != nil {
				return nil, fmt.Errorf("strip raw fallback blocks: %w", err)
			}
		}
	}

	// messages[].output_config — per-message effort (beta mid-conversation-output-config).
	// Claude Code sends it on a text-bearing role:"system" message next to the top-level
	// output_config, and a pair without the feature rejects it with "messages.N.output_config:
	// Extra inputs are not permitted". Where per-message effort is unsupported it is removed; the message text
	// stays, and an effort-only system message (no content) is dropped whole rather than sent
	// empty. The effort in effect for the reply moves to the top-level output_config.effort,
	// or the reply would run at the request-level value the caller pinned for caching.
	//
	// The typed path's twin is hoistPerMessageEffort.
	if !supportsPerMessageOutputConfig(caps) && mayCarryPerMessageOutputConfig(jsonBody) {
		if msgs := providerUtils.GetJSONField(jsonBody, "messages"); msgs.IsArray() {
			type hit struct {
				index       int
				dropMessage bool
			}
			var hits []hit
			var effort schemas.PerMessageEffort
			mi := -1
			msgs.ForEach(func(_, msg gjson.Result) bool {
				mi++
				if msg.Get("output_config").Exists() {
					hits = append(hits, hit{index: mi, dropMessage: isEffortOnlyRawSystemMessage(msg)})
				}
				switch AnthropicMessageRole(msg.Get("role").String()) {
				case AnthropicMessageRoleSystem:
					if e := msg.Get("output_config.effort").String(); e != "" {
						effort.Change(e)
					}
				case AnthropicMessageRoleUser:
					if isRawUserTurnWithNewInput(msg) {
						effort.UserInput()
					} else {
						effort.OtherTurn()
					}
				default:
					effort.OtherTurn()
				}
				return true
			})
			// sjson has no wildcard delete, so each hit is deleted by index, last first:
			// dropping a whole message shifts every later index.
			for j := len(hits) - 1; j >= 0; j-- {
				path := fmt.Sprintf("messages.%d", hits[j].index)
				if !hits[j].dropMessage {
					path += ".output_config"
				}
				if jsonBody, err = providerUtils.DeleteJSONField(jsonBody, path); err != nil {
					return nil, fmt.Errorf("strip raw %s: %w", path, err)
				}
			}
			if hoisted := hoistedPerMessageEffort(effort.InEffect(), providerUtils.GetJSONField(jsonBody, "thinking.type").String(), caps); hoisted != "" {
				if jsonBody, err = providerUtils.SetJSONField(jsonBody, "output_config.effort", hoisted); err != nil {
					return nil, fmt.Errorf("hoist raw per-message effort: %w", err)
				}
			}
		}
	}

	// tool_addition / tool_removal blocks — mid-conversation tool changes (beta
	// mid-conversation-tool-changes). Claude Code sends them in role:"system" messages, and a
	// surface without the beta rejects the unknown content block. They are
	// removed, as is a replayed compaction block's tool_changes; the text next to them stays,
	// and a message left with no content is dropped whole rather than sent empty.
	//
	// The typed path needs no twin: inlineMidConversationSystem keeps only the text blocks.
	if !features.MidConvToolChanges && mayCarryToolChangeBlocks(jsonBody) {
		if msgs := providerUtils.GetJSONField(jsonBody, "messages"); msgs.IsArray() {
			type edit struct {
				index   int
				content []byte // rewritten content array; nil drops the message
			}
			var edits []edit
			mi := -1
			msgs.ForEach(func(_, msg gjson.Result) bool {
				mi++
				content := msg.Get("content")
				if !content.IsArray() {
					return true
				}
				changed := false
				var kept []string
				content.ForEach(func(_, block gjson.Result) bool {
					blockType := AnthropicContentBlockType(block.Get("type").String())
					if isToolChangeBlock(blockType) {
						changed = true
						return true
					}
					raw := block.Raw
					if blockType == AnthropicContentBlockTypeCompaction && block.Get("tool_changes").Exists() {
						var delErr error
						if raw, delErr = sjson.Delete(raw, "tool_changes"); delErr != nil {
							err = delErr
							return false
						}
						changed = true
					}
					kept = append(kept, raw)
					return true
				})
				if err != nil {
					return false
				}
				if changed {
					e := edit{index: mi}
					if len(kept) > 0 {
						e.content = []byte("[" + strings.Join(kept, ",") + "]")
					}
					edits = append(edits, e)
				}
				return true
			})
			if err != nil {
				return nil, fmt.Errorf("strip raw tool-change blocks: %w", err)
			}
			// Last first: dropping a whole message shifts every later index.
			for j := len(edits) - 1; j >= 0; j-- {
				if edits[j].content == nil {
					jsonBody, err = providerUtils.DeleteJSONField(jsonBody, fmt.Sprintf("messages.%d", edits[j].index))
				} else {
					jsonBody, err = sjson.SetRawBytes(jsonBody, fmt.Sprintf("messages.%d.content", edits[j].index), edits[j].content)
				}
				if err != nil {
					return nil, fmt.Errorf("strip raw tool-change blocks: %w", err)
				}
			}
		}
	}

	// mcp_servers
	if !caps.SupportsMCP(features.MCP) && providerUtils.JSONFieldExists(jsonBody, "mcp_servers") {
		jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "mcp_servers")
		if err != nil {
			return nil, fmt.Errorf("strip raw mcp_servers: %w", err)
		}
	}

	// container — two variants: bare string id (ContainerBasic), or object
	// {id, skills[]} where skills require Skills flag.
	// Distinguishes three states: no skills field (bare form), skills:[] (empty
	// array — caller oversight, silently strip), skills:[…] (non-empty — caller
	// explicitly wants skills). Mirrors the typed path's hybrid decision.
	if containerResult := providerUtils.GetJSONField(jsonBody, "container"); containerResult.Exists() {
		hasSkillsField, hasNonEmptySkills := false, false
		if containerResult.IsObject() {
			if skills := containerResult.Get("skills"); skills.Exists() {
				hasSkillsField = true
				if skills.IsArray() && len(skills.Array()) > 0 {
					hasNonEmptySkills = true
				}
			}
		}
		// Always strip the skills key on Skills=false providers — critical on
		// the raw path since bytes flow directly to the provider and an
		// explicit empty array would still be rejected as unknown field.
		if !caps.SupportsSkills(features.Skills) && hasSkillsField {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "container.skills")
			if err != nil {
				return nil, fmt.Errorf("strip raw container.skills: %w", err)
			}
		}
		drop := false
		switch {
		case hasNonEmptySkills:
			drop = !caps.SupportsSkills(features.Skills)
		default:
			drop = !features.ContainerBasic
		}
		if drop {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "container")
			if err != nil {
				return nil, fmt.Errorf("strip raw container: %w", err)
			}
		}
	}

	// output_config.task_budget
	if !caps.SupportsTaskBudgets(features.TaskBudgets) && providerUtils.JSONFieldExists(jsonBody, "output_config.task_budget") {
		jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "output_config.task_budget")
		if err != nil {
			return nil, fmt.Errorf("strip raw output_config.task_budget: %w", err)
		}
		// Drop an empty parent so we don't serialize output_config:{} (matches
		// typed-path behavior at lines 129-134).
		if oc := providerUtils.GetJSONField(jsonBody, "output_config"); oc.IsObject() && len(oc.Map()) == 0 {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "output_config")
			if err != nil {
				return nil, fmt.Errorf("strip raw output_config: %w", err)
			}
		}
	}

	// thinking.type:"adaptive" on pre-adaptive Claude — mirrors the typed path, before the effort strip below.
	if providerUtils.GetJSONField(jsonBody, "thinking.type").String() == "adaptive" && schemas.IsAnthropicModel(caps.Model()) &&
		!caps.SupportsAdaptiveThinking(DefaultSupportsAdaptiveThinking(caps.Model())) {
		var budget *int
		if b := providerUtils.GetJSONField(jsonBody, "thinking.budget_tokens"); b.Exists() {
			budget = new(int(b.Int()))
		}
		var effort *string
		if e := providerUtils.GetJSONField(jsonBody, "output_config.effort"); e.Exists() {
			effort = new(e.String())
		}
		maxTokens := providerUtils.GetMaxOutputTokensOrDefault(provider, caps.Model(), AnthropicDefaultMaxTokens)
		if m := providerUtils.GetJSONField(jsonBody, "max_tokens"); m.Exists() {
			maxTokens = int(m.Int())
		}
		if b, ok := fitThinkingBudget(budget, effort, maxTokens); ok {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "thinking.type", "enabled")
			if err != nil {
				return nil, fmt.Errorf("rewrite raw thinking.type to enabled: %w", err)
			}
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "thinking.budget_tokens", b)
			if err != nil {
				return nil, fmt.Errorf("set raw thinking.budget_tokens: %w", err)
			}
		} else {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "thinking")
			if err != nil {
				return nil, fmt.Errorf("strip raw thinking: %w", err)
			}
		}
	}

	// output_config.effort — model-gated per
	// https://platform.claude.com/docs/en/build-with-claude/effort.
	// Mirrors the typed path; same cleanup of an empty parent.
	if providerUtils.JSONFieldExists(jsonBody, "output_config.effort") &&
		!caps.SupportsNativeEffort(DefaultSupportsNativeEffort(caps.Model())) {
		jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "output_config.effort")
		if err != nil {
			return nil, fmt.Errorf("strip raw output_config.effort: %w", err)
		}
		if oc := providerUtils.GetJSONField(jsonBody, "output_config"); oc.IsObject() && len(oc.Map()) == 0 {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "output_config")
			if err != nil {
				return nil, fmt.Errorf("strip raw output_config: %w", err)
			}
		}
	}
	// A kept effort snaps onto the model's ladder — mirrors the typed path.
	if e := providerUtils.GetJSONField(jsonBody, "output_config.effort"); e.Exists() && schemas.IsAnthropicModel(caps.Model()) {
		if normalized := caps.NormalizeReasoningEffort(e.String(), DefaultEffortControl(caps.Model())); normalized != e.String() {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "output_config.effort", normalized)
			if err != nil {
				return nil, fmt.Errorf("normalize raw output_config.effort: %w", err)
			}
		}
	}

	// thinking.type — model-gated. Mirrors the typed path in
	// stripUnsupportedAnthropicFields; see there for why the legacy
	// {"type":"enabled","budget_tokens":N} shape is rewritten to "adaptive"
	// rather than deleted.
	if caps.AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(model)) {
		// See the typed path for why this is gated on RejectsEnabledThinking
		// rather than the enclosing predicate (Mythos Preview keeps "enabled").
		//
		// PreservesCallerRequestSurface models are exempt one step further: the
		// rewrite is driven by a family inference, and the caller is entitled to
		// the provider's own answer to the request they actually sent. Unlike
		// the typed strip, this helper is reached only with a body that already
		// IS a native Anthropic Messages request (the raw/passthrough path and
		// Vertex's publisher endpoint), so the model predicate alone is the same
		// scope the typed path gets from its ingress witness -- and the point of
		// exempting both together is that the raw and typed paths must agree
		// about what the caller asked for.
		if RejectsEnabledThinking(caps) && !PreservesCallerRequestSurface(model) &&
			providerUtils.GetJSONField(jsonBody, "thinking.type").String() == "enabled" {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "thinking.type", "adaptive")
			if err != nil {
				return nil, fmt.Errorf("rewrite raw thinking.type to adaptive: %w", err)
			}
		}
		// Covers both the request just rewritten above and one that arrived
		// adaptive already, so the same conversation serializes identically
		// either way; see the typed path for why the shapes must converge.
		if providerUtils.GetJSONField(jsonBody, "thinking.type").String() == "adaptive" &&
			providerUtils.JSONFieldExists(jsonBody, "thinking.budget_tokens") {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "thinking.budget_tokens")
			if err != nil {
				return nil, fmt.Errorf("strip raw thinking.budget_tokens: %w", err)
			}
		}
	}

	// thinking.type:"disabled" — mirrors the typed path in
	// stripUnsupportedAnthropicFields; see there for why it is rewritten to
	// "adaptive" rather than deleted.
	// thinking.type:"between_tools" — mirrors the typed path's downgrade.
	if providerUtils.GetJSONField(jsonBody, "thinking.type").String() == "between_tools" &&
		!caps.SupportsBetweenToolsThinking(DefaultSupportsBetweenToolsThinking(model)) {
		jsonBody, err = providerUtils.SetJSONField(jsonBody, "thinking.type", "disabled")
		if err != nil {
			return nil, fmt.Errorf("rewrite raw thinking.type to disabled: %w", err)
		}
	}
	if providerUtils.GetJSONField(jsonBody, "thinking.type").String() == "disabled" {
		var effort *string
		if e := providerUtils.GetJSONField(jsonBody, "output_config.effort"); e.Exists() {
			effort = new(e.String())
		}
		if RejectsDisabledThinking(caps, effort) {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "thinking.type", "adaptive")
			if err != nil {
				return nil, fmt.Errorf("rewrite raw thinking.type to adaptive: %w", err)
			}
			if providerUtils.JSONFieldExists(jsonBody, "thinking.budget_tokens") {
				jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "thinking.budget_tokens")
				if err != nil {
					return nil, fmt.Errorf("strip raw thinking.budget_tokens: %w", err)
				}
			}
		}
	}

	// thinking.display:"updates" — mirrors the typed path's downgrade.
	if !SupportsThinkingDisplayUpdates(caps) && providerUtils.GetJSONField(jsonBody, "thinking.display").String() == AnthropicThinkingDisplayUpdates {
		jsonBody, err = providerUtils.SetJSONField(jsonBody, "thinking.display", "omitted")
		if err != nil {
			return nil, fmt.Errorf("rewrite raw thinking.display to omitted: %w", err)
		}
	}

	// thinking.block_binding — mirrors the typed path. Placed here, after the
	// thinking.type rewrites above, so it sees the type that is actually sent.
	if providerUtils.JSONFieldExists(jsonBody, "thinking.block_binding") &&
		(!features.ThinkingBinding || !thinkingTypeTakesBlockBinding(providerUtils.GetJSONField(jsonBody, "thinking.type").String())) {
		jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "thinking.block_binding")
		if err != nil {
			return nil, fmt.Errorf("strip raw thinking.block_binding: %w", err)
		}
	}

	// top-level cache_control.scope
	if !features.PromptCachingScope && providerUtils.JSONFieldExists(jsonBody, "cache_control.scope") {
		jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "cache_control.scope")
		if err != nil {
			return nil, fmt.Errorf("strip raw cache_control.scope: %w", err)
		}
		// Drop an empty parent so we don't serialize cache_control:{} (matches
		// typed-path behavior at lines 147-153).
		if cc := providerUtils.GetJSONField(jsonBody, "cache_control"); cc.IsObject() && len(cc.Map()) == 0 {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "cache_control")
			if err != nil {
				return nil, fmt.Errorf("strip raw cache_control: %w", err)
			}
		}
	}

	// context_management — if the provider doesn't accept the field at all (e.g. Vertex),
	// drop it entirely. Otherwise gate per edit.type.
	if providerUtils.JSONFieldExists(jsonBody, "context_management") {
		if !features.ContextManagementField {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "context_management")
			if err != nil {
				return nil, fmt.Errorf("strip raw context_management: %w", err)
			}
		} else if editsResult := providerUtils.GetJSONField(jsonBody, "context_management.edits"); editsResult.Exists() && editsResult.IsArray() {
			edits := editsResult.Array()
			// Collect indices to drop (iterate forwards, delete in reverse).
			dropIndices := []int{}
			for i, edit := range edits {
				editType := edit.Get("type").String()
				keep := true
				switch editType {
				case string(ContextManagementEditTypeCompact):
					keep = caps.SupportsCompaction(features.Compaction)
				case string(ContextManagementEditTypeClearToolUses), string(ContextManagementEditTypeClearThinking):
					keep = caps.SupportsContextEditing(features.ContextEditing)
				}
				if !keep {
					dropIndices = append(dropIndices, i)
				}
			}
			if len(dropIndices) == len(edits) {
				// No edits to keep (either empty input or all unsupported) — drop the whole context_management.
				jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "context_management")
				if err != nil {
					return nil, fmt.Errorf("strip raw context_management: %w", err)
				}
			} else {
				for i := len(dropIndices) - 1; i >= 0; i-- {
					path := fmt.Sprintf("context_management.edits.%d", dropIndices[i])
					jsonBody, err = providerUtils.DeleteJSONField(jsonBody, path)
					if err != nil {
						return nil, fmt.Errorf("strip raw context_management.edits[%d]: %w", dropIndices[i], err)
					}
				}
			}
		}
	}

	// per-tool flags + nested scope
	if toolsResult := providerUtils.GetJSONField(jsonBody, "tools"); toolsResult.Exists() && toolsResult.IsArray() {
		for i := range toolsResult.Array() {
			base := fmt.Sprintf("tools.%d", i)
			// Server tools with a nested `model` field (e.g. advisor_20260301)
			// expect a bare Anthropic model id. Strip the prefix when
			// it's a known Bifrost provider; bare ids pass through unchanged.
			if modelResult := providerUtils.GetJSONField(jsonBody, base+".model"); modelResult.Exists() && modelResult.Type == gjson.String {
				if prefixProvider, bare := schemas.ParseModelString(modelResult.String(), ""); prefixProvider != "" {
					jsonBody, err = providerUtils.SetJSONField(jsonBody, base+".model", bare)
					if err != nil {
						return nil, fmt.Errorf("strip raw %s.model prefix: %w", base, err)
					}
				}
			}
			// defer_loading has its own beta (tool-search-tool-2025-10-19) as of
			// current docs — gate on ToolSearch, not AdvancedToolUse.
			if !caps.SupportsToolSearch(features.ToolSearch) {
				if providerUtils.JSONFieldExists(jsonBody, base+".defer_loading") {
					jsonBody, err = providerUtils.DeleteJSONField(jsonBody, base+".defer_loading")
					if err != nil {
						return nil, fmt.Errorf("strip raw %s.defer_loading: %w", base, err)
					}
				}
			}
			if !caps.SupportsAdvancedToolUse(features.AdvancedToolUse) {
				if providerUtils.JSONFieldExists(jsonBody, base+".allowed_callers") {
					jsonBody, err = providerUtils.DeleteJSONField(jsonBody, base+".allowed_callers")
					if err != nil {
						return nil, fmt.Errorf("strip raw %s.allowed_callers: %w", base, err)
					}
				}
			}
			if !caps.SupportsInputExamples(features.InputExamples) && providerUtils.JSONFieldExists(jsonBody, base+".input_examples") {
				jsonBody, err = providerUtils.DeleteJSONField(jsonBody, base+".input_examples")
				if err != nil {
					return nil, fmt.Errorf("strip raw %s.input_examples: %w", base, err)
				}
			}
			if !caps.SupportsEagerInputStreaming(features.EagerInputStreaming) && providerUtils.JSONFieldExists(jsonBody, base+".eager_input_streaming") {
				jsonBody, err = providerUtils.DeleteJSONField(jsonBody, base+".eager_input_streaming")
				if err != nil {
					return nil, fmt.Errorf("strip raw %s.eager_input_streaming: %w", base, err)
				}
			}
			if !keepsStrictTools(features, caps, nativeStructuredOutput) && providerUtils.JSONFieldExists(jsonBody, base+".strict") {
				jsonBody, err = providerUtils.DeleteJSONField(jsonBody, base+".strict")
				if err != nil {
					return nil, fmt.Errorf("strip raw %s.strict: %w", base, err)
				}
			}
			if !features.PromptCachingScope && providerUtils.JSONFieldExists(jsonBody, base+".cache_control.scope") {
				jsonBody, err = providerUtils.DeleteJSONField(jsonBody, base+".cache_control.scope")
				if err != nil {
					return nil, fmt.Errorf("strip raw %s.cache_control.scope: %w", base, err)
				}
				// Drop the parent if cache_control is now an empty object, so
				// we don't forward a malformed `cache_control: {}` marker.
				if ccResult := providerUtils.GetJSONField(jsonBody, base+".cache_control"); ccResult.Exists() && ccResult.IsObject() && len(ccResult.Map()) == 0 {
					jsonBody, err = providerUtils.DeleteJSONField(jsonBody, base+".cache_control")
					if err != nil {
						return nil, fmt.Errorf("strip raw %s.cache_control empty parent: %w", base, err)
					}
				}
			}
		}
	}

	// Nested scope on system blocks and on messages[].content[] blocks.
	//
	// Both rewrite each block's own JSON and write the enclosing array back once.
	// Addressing through the whole body (system.<i>.cache_control.scope) would
	// reserialise the entire request per block, making this O(blocks × body).
	// Pinned by TestStripUnsupportedFieldsFromRawBody_AllocationScaling.
	// The byte prefilter skips both walks when no "scope" key can be present; each walk
	// otherwise copies every block (and every message) just to look.
	if !features.PromptCachingScope && bytes.Contains(jsonBody, cacheControlScopeKeyToken) {
		if systemResult := providerUtils.GetJSONField(jsonBody, "system"); systemResult.Exists() && systemResult.IsArray() {
			blocks := systemResult.Array()
			rebuilt := make([][]byte, len(blocks))
			changed := false
			for i, block := range blocks {
				stripped, didStrip, stripErr := stripCacheControlScope([]byte(block.Raw))
				if stripErr != nil {
					return nil, fmt.Errorf("strip raw system[%d].cache_control.scope: %w", i, stripErr)
				}
				rebuilt[i] = stripped
				changed = changed || didStrip
			}
			if changed {
				jsonBody, err = providerUtils.SetRawJSONField(jsonBody, "system", rawJSONArrayOf(rebuilt))
				if err != nil {
					return nil, fmt.Errorf("strip raw system cache_control.scope: %w", err)
				}
			}
		}

		if messagesResult := providerUtils.GetJSONField(jsonBody, "messages"); messagesResult.Exists() && messagesResult.IsArray() &&
			messagesCarryCacheControlScope(messagesResult) {
			messages := messagesResult.Array()
			rebuiltMessages := make([][]byte, len(messages))
			anyMessageChanged := false
			for mi, msg := range messages {
				rebuiltMessages[mi] = []byte(msg.Raw)
				contentResult := msg.Get("content")
				if !contentResult.Exists() || !contentResult.IsArray() {
					continue
				}
				blocks := contentResult.Array()
				rebuiltBlocks := make([][]byte, len(blocks))
				messageChanged := false
				for ci, block := range blocks {
					stripped, didStrip, stripErr := stripCacheControlScope([]byte(block.Raw))
					if stripErr != nil {
						return nil, fmt.Errorf("strip raw messages[%d].content[%d].cache_control.scope: %w", mi, ci, stripErr)
					}
					rebuiltBlocks[ci] = stripped
					messageChanged = messageChanged || didStrip
				}
				if messageChanged {
					rebuiltMessages[mi], err = providerUtils.SetRawJSONField(rebuiltMessages[mi], "content", rawJSONArrayOf(rebuiltBlocks))
					if err != nil {
						return nil, fmt.Errorf("strip raw messages[%d].content cache_control.scope: %w", mi, err)
					}
					anyMessageChanged = true
				}
			}
			if anyMessageChanged {
				jsonBody, err = providerUtils.SetRawJSONField(jsonBody, "messages", rawJSONArrayOf(rebuiltMessages))
				if err != nil {
					return nil, fmt.Errorf("strip raw messages cache_control.scope: %w", err)
				}
			}
		}
	}

	return jsonBody, nil
}

// messagesCarryCacheControlScope reports whether any message content block carries
// cache_control.scope, so the copying rebuild runs only when it will change something.
func messagesCarryCacheControlScope(messages gjson.Result) bool {
	found := false
	messages.ForEach(func(_, msg gjson.Result) bool {
		content := msg.Get("content")
		if !content.IsArray() {
			return true
		}
		content.ForEach(func(_, block gjson.Result) bool {
			found = block.Get("cache_control.scope").Exists()
			return !found
		})
		return !found
	})
	return found
}

// stripCacheControlScope removes cache_control.scope from one content block's JSON,
// dropping cache_control entirely when that leaves it empty. The bool reports whether
// anything was removed, so callers can skip writing an unchanged array back.
func stripCacheControlScope(block []byte) ([]byte, bool, error) {
	if !providerUtils.JSONFieldExists(block, "cache_control.scope") {
		return block, false, nil
	}
	out, err := providerUtils.DeleteJSONField(block, "cache_control.scope")
	if err != nil {
		return nil, false, err
	}
	if cc := providerUtils.GetJSONField(out, "cache_control"); cc.Exists() && cc.IsObject() && len(cc.Map()) == 0 {
		out, err = providerUtils.DeleteJSONField(out, "cache_control")
		if err != nil {
			return nil, false, err
		}
	}
	return out, true, nil
}

// IsOpus47Plus returns true if the model is Claude Opus 4.7 or later (currently 4.7, 4.8, and 5) where:
//   - Extended thinking (budget_tokens) is removed — only adaptive thinking is supported.
//   - temperature, top_p, and top_k are not supported (setting them returns a 400).
//
// Opus 5 shares Opus 4.8's request surface, so it is matched here via IsOpus5Plus.
func IsOpus47Plus(model string) bool {
	model = strings.ToLower(model)
	if !strings.Contains(model, "opus") {
		return false
	}
	return strings.Contains(model, "4-7") || strings.Contains(model, "4.7") ||
		strings.Contains(model, "4-8") || strings.Contains(model, "4.8") ||
		IsOpus5Plus(model)
}

// IsOpus5Plus returns true for Claude Opus 5 (and later Opus 5.x). Opus 5 is a
// drop-in for Opus 4.8's request surface: extended thinking (budget_tokens) is
// removed, temperature/top_p/top_k are rejected with a 400, and it supports
// adaptive thinking, the effort knob, fast mode, and mid-conversation system
// messages. Matching "opus-5" excludes "opus-4-5" and matches
// Bedrock/Vertex/date-suffixed forms.
func IsOpus5Plus(model string) bool {
	return strings.Contains(strings.ToLower(model), "opus-5")
}

// IsSonnet5Plus returns true for Claude Sonnet 5 (and later Sonnet 5.x). Sonnet 5
// is a drop-in for Sonnet 4.6 but adopts the Opus 4.7+ request surface: extended
// thinking (budget_tokens) is removed and temperature/top_p/top_k are rejected
// with a 400 — adaptive thinking is the only thinking-on mode. Matching "sonnet-5"
// excludes "sonnet-4-5" and matches Bedrock/Vertex/date-suffixed forms.
//
// Source: https://platform.claude.com/docs/en/about-claude/models/whats-new-sonnet-5
func IsSonnet5Plus(model string) bool {
	return strings.Contains(strings.ToLower(model), "sonnet-5")
}

// IsSonnet55Plus returns true for Claude Sonnet 5.5, matching the
// Bedrock/Vertex/date-suffixed forms.
func IsSonnet55Plus(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "sonnet-5-5") || strings.Contains(m, "sonnet-5.5")
}

// IsHaiku5Plus returns true for Claude Haiku 5.5 (and later Haiku 5.x). It shares
// the Sonnet 5+ request surface: extended thinking (budget_tokens) is removed,
// non-default temperature/top_p/top_k are rejected with a 400, and depth is set
// with output_config.effort (all five levels, default "medium"). Unlike Sonnet
// 5.5 it still accepts thinking:{type:"disabled"}, at effort "high" or below.
// Matching "haiku-5" excludes "haiku-4-5" and "3-5-haiku" and matches
// Bedrock/Vertex/date-suffixed forms.
//
// Sources:
//   - https://platform.claude.com/docs/en/build-with-claude/thinking ("Configuring thinking" table)
//   - https://platform.claude.com/docs/en/build-with-claude/effort
func IsHaiku5Plus(model string) bool {
	return strings.Contains(strings.ToLower(model), "haiku-5")
}

// isHaiku55 returns true for Claude Haiku 5.5, dashed or dotted.
func isHaiku55(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "haiku") && (strings.Contains(m, "5-5") || strings.Contains(m, "5.5"))
}

// IsFableFamily returns true for Claude Fable / Mythos models (Fable 5,
// Mythos 5, Mythos Preview). These share Opus 4.7+'s request surface
// (adaptive-only thinking, temperature/top_p/top_k removed) AND additionally
// reject thinking:{type:"disabled"} — adaptive thinking is always on and must
// not be explicitly disabled. The thinking param should be omitted entirely
// rather than sent as disabled.
//
// Sources:
//   - https://platform.claude.com/docs/en/build-with-claude/effort
//     ("Claude Fable 5 and Claude Mythos 5 use adaptive thinking, which is
//     always on ... thinking: {type: "disabled"} is rejected.")
//   - https://platform.claude.com/docs/en/build-with-claude/fast-mode
//     (Fable is kept separate from IsOpus47Plus, which gates the Claude API
//     fast-mode fallback; per-host Fable support comes from DefaultSupportsFastMode
//     and the datasheet's supports_speed).
func IsFableFamily(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "fable") || strings.Contains(m, "mythos")
}

// DefaultStripsUserTurnTrailingWhitespace is the name-based fallback for
// ModelCaps.StripsUserTurnTrailingWhitespace: the Claude 5 generation. Measured live on Haiku 5.5,
// Opus 5.5 and (from customer traffic) Fable 5.1; Haiku 4.5 and Sonnet 4.6 keep the whitespace, so
// trimming there makes a block stop matching its own history on the next turn. A model this does
// not recognise is not trimmed, which is the behaviour before the trim existed.
func DefaultStripsUserTurnTrailingWhitespace(model string) bool {
	return IsFableFamily(model) || IsOpus5Plus(model) || IsSonnet5Plus(model) || IsHaiku5Plus(model)
}

// IsMythosPreview returns true for Claude Mythos Preview, the one member of the
// Fable/Mythos family that still supports extended thinking
// (thinking:{type:"enabled",budget_tokens:N}) alongside adaptive. Fable 5 and
// Mythos 5 reject "enabled" with a 400; Mythos Preview accepts it and rejects
// only "disabled".
//
// Source: https://platform.claude.com/docs/en/build-with-claude/thinking-troubleshooting
// ("Configurations each model rejects": Claude Mythos Preview | Adaptive,
// extended | Always on | rejected: "disabled".)
func IsMythosPreview(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "mythos") && strings.Contains(m, "preview")
}

// RejectsEnabledThinking reports whether the model 400s on
// thinking:{type:"enabled"}:
//
//	"thinking.type.enabled" is not supported for this model. Use
//	"thinking.type.adaptive" and "output_config.effort" to control thinking behavior.
//
// This is intentionally narrower than DefaultAdaptiveOnlyThinking, which also
// gates the temperature/top_p/top_k strip (chat.go:296-320). Mythos Preview
// belongs in that broader set but accepts "enabled", so only the thinking gate
// carves it out - nothing documents it accepting the sampling parameters.
//
// Source: https://platform.claude.com/docs/en/build-with-claude/thinking-troubleshooting
func RejectsEnabledThinking(caps schemas.ModelCaps) bool {
	model := caps.Model()
	return caps.AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(model)) && !IsMythosPreview(model)
}

// RejectsDisabledThinking reports whether the model 400s on
// thinking:{type:"disabled"} at the given effort:
//
//	"thinking.type.disabled" is not supported for this model. Thinking defaults
//	to adaptive mode when not specified; use "thinking.type.enabled" with
//	"budget_tokens" for extended thinking.
//
// Fable 5, Mythos 5, Mythos Preview and Opus 5.5 are always-on and reject it
// outright. Opus 5 and Haiku 5.5 accept it only at effort "high" or below -
// pairing it with "xhigh" or "max" is rejected, and that is enforced per request,
// which is why effort has to be passed in rather than inferred from the model
// alone. Opus 4.7/4.8 and Sonnet 5 accept "disabled" at any effort.
//
// The unconditional half reads caps.CanDisableReasoning so the datasheet's
// supports_reasoning_disable drives this passthrough gate and the converter's
// (chat.go, responses.go) from one value; the effort carve-out stays per
// request. effort is nil when the caller did not set output_config.effort; the
// default sits below "xhigh", so "disabled" is accepted.
//
// Source: https://platform.claude.com/docs/en/build-with-claude/thinking-troubleshooting
func RejectsDisabledThinking(caps schemas.ModelCaps, effort *string) bool {
	model := caps.Model()
	if !caps.CanDisableReasoning(DefaultCanDisableReasoning(model)) {
		return true
	}
	if (IsOpus5Plus(model) || IsHaiku5Plus(model)) && effort != nil {
		switch strings.ToLower(*effort) {
		case "xhigh", "max":
			return true
		}
	}
	return false
}

// DefaultSupportsFastMode reports whether speed:"fast" is accepted for a
// (provider, model) pair when the datasheet has no supports_fast_mode value.
// The model lists differ per host, so the provider decides which one applies:
//   - Vertex: Claude Fable 5.2 only (cite: V-fast). Google serves fast mode on the
//     latest version of a family plus a 30-day window for the retiring one; a
//     later model is carried by the datasheet rather than this fallback.
//   - Everywhere else: the Claude API research preview on Opus 4.6 and Opus 4.7+
//     (which covers 4.8 and 5). Every other model rejects it with a 400.
func DefaultSupportsFastMode(provider schemas.ModelProvider, model string) bool {
	if provider == schemas.Vertex {
		return isFable52(model)
	}
	if IsOpus47Plus(model) {
		return true
	}
	m := strings.ToLower(model)
	return strings.Contains(m, "opus") &&
		(strings.Contains(m, "4-6") || strings.Contains(m, "4.6"))
}

// isFable52 matches Claude Fable 5.2 in its plain, dotted, Vertex "@date" and
// date-suffixed forms.
func isFable52(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "fable") && (strings.Contains(m, "5-2") || strings.Contains(m, "5.2"))
}

// SupportsNativeSafeguards checks the serving surface and its model capability.
func SupportsNativeSafeguards(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string) bool {
	model = schemas.ResolveCanonicalModel(ctx, model)
	base := schemas.ResolveBaseProvider(ctx, provider)
	return ProviderFeatures[base].Safeguards && schemas.ResolveModelCaps(provider, model).SupportsSafeguards(DefaultSupportsSafeguards(base, model))
}

// DefaultSupportsSafeguards is the name-detection fallback for the Claude Code
// auto-mode server-side classifier (`safeguards` request field), gated on the
// (provider, model) pair. It answers "would this pair accept the field on the
// wire"; the datasheet's supports_safeguards boolean overrides it per pair, so
// enabling a surface later is a catalog change rather than a code change.
//
// Claude API direct accepts it on the models that support auto mode: Sonnet 5,
// Opus 4.7 or later (covering 4.8 and 5), Haiku 5.5, and the Fable family.
//
// Claude cloud surfaces require dangerous-tool-use-2026-09-03 alongside the
// field. The shared request builder injects that beta after capability filtering.
//
// Sources:
//   - https://code.claude.com/docs/en/auto-mode-classifier-billing
//   - https://code.claude.com/docs/en/permission-modes#enable-auto-mode-on-bedrock-agent-platform-or-foundry
func DefaultSupportsSafeguards(provider schemas.ModelProvider, model string) bool {
	switch provider {
	case schemas.Anthropic, schemas.Bedrock, schemas.BedrockMantle, schemas.Vertex, schemas.Azure:
	default:
		return false
	}
	return IsSonnet5Plus(model) || IsOpus47Plus(model) || IsHaiku5Plus(model) || IsFableFamily(model)
}

// DefaultEagerInputStreaming reports whether Bifrost opts custom tools into
// fine-grained tool streaming (eager_input_streaming) when the caller left the
// flag unset. Without it, Claude on Bedrock and Vertex emits tool input one
// complete JSON value at a time, so a long argument (a Write call's content)
// arrives as a single burst after minutes of silence and clients with an idle
// watchdog abort. Claude Code sets the flag itself only when it talks to
// Bedrock or Vertex directly; pointed at a gateway it sends nothing, so the
// gateway has to supply it. The model gate mirrors Claude Code's own catalog:
// every Claude model on Vertex; Sonnet 4.6, Sonnet 5+, Opus 4.7+ and the Fable
// family on Bedrock. Anthropic direct streams tool input incrementally without
// the flag and is left alone.
func DefaultEagerInputStreaming(provider schemas.ModelProvider, model string) bool {
	switch provider {
	case schemas.Vertex:
		return schemas.IsAnthropicModel(strings.ToLower(model))
	case schemas.Bedrock:
		m := strings.ToLower(model)
		isSonnet46 := strings.Contains(m, "sonnet") && (strings.Contains(m, "4-6") || strings.Contains(m, "4.6"))
		return isSonnet46 || IsSonnet5Plus(m) || IsOpus47Plus(m) || IsFableFamily(m)
	default:
		return false
	}
}

// ShouldDefaultEagerInputStreaming combines the provider feature, the model
// datasheet override and the name-based default for DefaultEagerInputStreaming.
func ShouldDefaultEagerInputStreaming(provider schemas.ModelProvider, model string) bool {
	features, ok := ProviderFeatures[provider]
	if !ok || !features.EagerInputStreaming {
		return false
	}
	caps := schemas.ResolveModelCaps(provider, model)
	if !caps.SupportsEagerInputStreaming(true) {
		return false
	}
	return DefaultEagerInputStreaming(provider, caps.Model())
}

// isAnthropicCustomTool reports whether a typed tool is a client-defined
// function tool, the only kind eager_input_streaming applies to.
func isAnthropicCustomTool(tool *AnthropicTool) bool {
	if tool.MCPToolset != nil || tool.Name == "" {
		return false
	}
	return tool.Type == nil || *tool.Type == AnthropicToolTypeCustom
}

// applyDefaultEagerInputStreaming sets eager_input_streaming on every custom
// tool that leaves it unset, when DefaultEagerInputStreaming holds for the
// pair. An explicit false from the caller is kept. Run it before
// AddMissingBetaHeadersToContext so the fine-grained-tool-streaming beta is
// derived from the flag.
func applyDefaultEagerInputStreaming(req *AnthropicMessageRequest, provider schemas.ModelProvider, model string) {
	if req == nil || len(req.Tools) == 0 || !ShouldDefaultEagerInputStreaming(provider, model) {
		return
	}
	for i := range req.Tools {
		tool := &req.Tools[i]
		if tool.EagerInputStreaming == nil && isAnthropicCustomTool(tool) {
			tool.EagerInputStreaming = schemas.Ptr(true)
		}
	}
}

// ApplyDefaultEagerInputStreamingToRawBody is the raw-body counterpart of
// applyDefaultEagerInputStreaming, used when the client's request body is
// forwarded verbatim (Claude Code passthrough).
func ApplyDefaultEagerInputStreamingToRawBody(jsonBody []byte, provider schemas.ModelProvider, model string) ([]byte, error) {
	toolsResult := providerUtils.GetJSONField(jsonBody, "tools")
	if !toolsResult.Exists() || !toolsResult.IsArray() || !ShouldDefaultEagerInputStreaming(provider, model) {
		return jsonBody, nil
	}
	// Patch each tool element on its own and write tools back once. Setting
	// tools.N.eager_input_streaming per tool would reserialise the entire
	// request body every time, making this O(tools × body).
	// Pinned by TestApplyDefaultEagerInputStreamingToRawBody_AllocationScaling.
	tools := toolsResult.Array()
	parts := make([][]byte, len(tools))
	changed := false
	for i, tool := range tools {
		parts[i] = []byte(tool.Raw)
		if tool.Get("eager_input_streaming").Exists() || tool.Get("name").String() == "" {
			continue
		}
		if toolType := tool.Get("type"); toolType.Exists() && toolType.String() != string(AnthropicToolTypeCustom) {
			continue
		}
		updated, err := providerUtils.SetJSONField(parts[i], "eager_input_streaming", true)
		if err != nil {
			return nil, fmt.Errorf("set raw tools.%d.eager_input_streaming: %w", i, err)
		}
		parts[i] = updated
		changed = true
	}
	if !changed {
		return jsonBody, nil
	}
	jsonBody, err := providerUtils.SetRawJSONField(jsonBody, "tools", rawJSONArrayOf(parts))
	if err != nil {
		return nil, fmt.Errorf("set raw tools eager_input_streaming: %w", err)
	}
	return jsonBody, nil
}

// DefaultSupportsAdaptiveThinking: thinking.type "adaptive" is accepted on Opus
// 4.6, Sonnet 4.6, Sonnet 5+, Haiku 5+, Opus 4.7+ and the Fable/Mythos family.
func DefaultSupportsAdaptiveThinking(model string) bool {
	if IsOpus47Plus(model) || IsSonnet5Plus(model) || IsHaiku5Plus(model) || IsFableFamily(model) {
		return true
	}
	m := strings.ToLower(model)
	if !strings.Contains(m, "4-6") && !strings.Contains(m, "4.6") {
		return false
	}
	return strings.Contains(m, "opus") || strings.Contains(m, "sonnet")
}

// DefaultEffortControl: the output_config.effort ladder per family, for rows that publish none.
// Opus 4.5 takes low/medium/high, Opus/Sonnet 4.6 add max, Opus 4.7+/Sonnet 5+/Haiku 5+/Fable add xhigh.
func DefaultEffortControl(model string) *schemas.EffortControl {
	levels := []string{schemas.ReasoningEffortLow, schemas.ReasoningEffortMedium, schemas.ReasoningEffortHigh}
	switch {
	case IsOpus47Plus(model) || IsSonnet5Plus(model) || IsHaiku5Plus(model) || IsFableFamily(model):
		levels = append(levels, schemas.ReasoningEffortXHigh, schemas.ReasoningEffortMax)
	case DefaultSupportsAdaptiveThinking(model):
		levels = append(levels, schemas.ReasoningEffortMax)
	}
	return &schemas.EffortControl{Levels: levels}
}

// fitThinkingBudget returns an enabled-thinking budget_tokens valid under maxTokens:
// the caller's budget if it fits [1024, maxTokens), else one from effort (default "high"); false when maxTokens leaves no room.
func fitThinkingBudget(budget *int, effort *string, maxTokens int) (int, bool) {
	if budget != nil && *budget >= MinimumReasoningMaxTokens && *budget < maxTokens {
		return *budget, true
	}
	if maxTokens <= MinimumReasoningMaxTokens {
		return 0, false
	}
	level := "high"
	if effort != nil {
		level = MapBifrostEffortToAnthropic(*effort)
	}
	b, err := providerUtils.GetBudgetTokensFromReasoningEffort(level, MinimumReasoningMaxTokens, maxTokens)
	return b, err == nil
}

// fitRawThinkingBudget refits an enabled thinking budget that a just-clamped max_tokens no longer covers.
func fitRawThinkingBudget(jsonBody []byte, maxTokens int) ([]byte, error) {
	if providerUtils.GetJSONField(jsonBody, "thinking.type").String() != "enabled" {
		return jsonBody, nil
	}
	b := providerUtils.GetJSONField(jsonBody, "thinking.budget_tokens")
	if !b.Exists() || b.Int() < int64(maxTokens) {
		return jsonBody, nil
	}
	var effort *string
	if e := providerUtils.GetJSONField(jsonBody, "output_config.effort"); e.Exists() {
		effort = new(e.String())
	}
	fitted, ok := fitThinkingBudget(nil, effort, maxTokens)
	if !ok {
		// The lowered max_tokens leaves no room for any budget, so there is no
		// valid "enabled" object to send. Leaving the caller's budget in place
		// forwards one the provider rejects -- and this is reached only when the
		// clamp above actually LOWERED max_tokens, so the invalid pair is ours,
		// not the caller's. Dropping thinking is what the typed restore does and
		// what stripUnsupportedAnthropicFields does for the pre-adaptive family.
		return providerUtils.DeleteJSONField(jsonBody, "thinking")
	}
	return providerUtils.SetJSONField(jsonBody, "thinking.budget_tokens", fitted)
}

// DefaultAdaptiveOnlyThinking: models where budget_tokens thinking is removed
// and temperature/top_p/top_k are rejected — adaptive is the only thinking mode.
func DefaultAdaptiveOnlyThinking(model string) bool {
	return IsOpus47Plus(model) || IsSonnet5Plus(model) || IsHaiku5Plus(model) || IsFableFamily(model)
}

// DefaultCanDisableReasoning: the Fable/Mythos family, Opus 5.5 and Sonnet 5.5
// reject thinking:{type:"disabled"} — adaptive thinking is always on, so the
// param must be omitted entirely rather than sent as disabled.
func DefaultCanDisableReasoning(model string) bool {
	return !IsFableFamily(model) && !schemas.IsOpus55Plus(model) && !IsSonnet55Plus(model)
}

// DefaultSupportsThinkingDisplayUpdates: the adaptive-only generation takes thinking.display:"updates"
// with its beta on every surface that ships it, and is where it does anything (only those models
// write progress updates). Bedrock rejects it on Opus 4.6 and the 4.5 generation even with the beta,
// and on the models that write no updates it returns what "omitted" does. Haiku 5.5 writes no
// progress updates, so it keeps the downgrade to "omitted": that is the response "updates" would
// return, and it avoids sending a beta value Haiku 5.5 is not documented to accept.
func DefaultSupportsThinkingDisplayUpdates(model string) bool {
	return DefaultAdaptiveOnlyThinking(model) && !IsHaiku5Plus(model)
}

// SupportsThinkingDisplayUpdates reports whether thinking.display:"updates" may be sent for the
// (provider, model) pair. The datasheet's supports_thinking_display_updates wins when set, so a
// model or surface can be enabled without a release; without a row it needs the surface to ship
// the beta (ProviderFeatures.ThinkingDisplayUpdates) and a model that takes it.
func SupportsThinkingDisplayUpdates(caps schemas.ModelCaps) bool {
	return caps.SupportsThinkingDisplayUpdates(
		ProviderFeatures[caps.Provider()].ThinkingDisplayUpdates &&
			DefaultSupportsThinkingDisplayUpdates(caps.Model()))
}

// thinkingTypeTakesBlockBinding reports whether thinking.block_binding is valid on a
// thinking mode: it governs signed thinking blocks, so it is a 400 with thinking off
// ("disabled", "between_tools") and meaningless without a type.
func thinkingTypeTakesBlockBinding(thinkingType string) bool {
	return thinkingType == "adaptive" || thinkingType == "enabled"
}

// AnthropicPrefixMismatchDropBlock is the thinking.block_binding.prefix_mismatch_behavior
// value that drops a thinking block whose prefix changed instead of rejecting the request.
const AnthropicPrefixMismatchDropBlock = "drop_block"

// ThinkingDropBlockRetry reports whether core is resending this request after a thinking
// block was refused as "bound to a different conversation".
func ThinkingDropBlockRetry(ctx *schemas.BifrostContext) bool {
	if ctx == nil {
		return false
	}
	retry, _ := ctx.Value(schemas.BifrostContextKeyThinkingDropBlockRetry).(bool)
	return retry
}

// applyDropBlockRetry gives the retry after a "bound to a different conversation" 400 the
// "drop_block" binding, so the host drops only the bad block and the turn answers. It applies
// on a thinking mode that takes the binding and a host that takes its beta, and never replaces
// a caller's own setting. A model that thinks with no thinking object (Fable, Mythos) gets the
// adaptive default it already ran, since the binding is refused without thinking.type. The
// first attempt is left as the caller sent it, and records whether that retry could change it.
func applyDropBlockRetry(ctx *schemas.BifrostContext, req *AnthropicMessageRequest, provider schemas.ModelProvider) {
	if req == nil || !ProviderFeatures[provider].ThinkingBinding {
		return
	}
	noBindingSlot := req.Thinking != nil && !thinkingTypeTakesBlockBinding(req.Thinking.Type)
	if !ThinkingDropBlockRetry(ctx) {
		MarkThinkingDropBlockNoop(ctx, noBindingSlot)
		return
	}
	if noBindingSlot || (req.Thinking != nil && req.Thinking.BlockBinding != nil) {
		return
	}
	if req.Thinking == nil {
		req.Thinking = &AnthropicThinking{Type: "adaptive"}
	}
	req.Thinking.BlockBinding = &AnthropicThinkingBlockBinding{PrefixMismatchBehavior: new(AnthropicPrefixMismatchDropBlock)}
}

// applyRawDropBlockRetry is applyDropBlockRetry for a raw request body.
func applyRawDropBlockRetry(ctx *schemas.BifrostContext, jsonBody []byte, provider schemas.ModelProvider) ([]byte, error) {
	if !ThinkingDropBlockRetry(ctx) || !ProviderFeatures[provider].ThinkingBinding {
		return jsonBody, nil
	}
	if !providerUtils.JSONFieldExists(jsonBody, "thinking") {
		return providerUtils.SetRawJSONField(jsonBody, "thinking", []byte(`{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"`+AnthropicPrefixMismatchDropBlock+`"}}`))
	}
	if providerUtils.JSONFieldExists(jsonBody, "thinking.block_binding") ||
		!thinkingTypeTakesBlockBinding(providerUtils.GetJSONField(jsonBody, "thinking.type").String()) {
		return jsonBody, nil
	}
	return providerUtils.SetJSONField(jsonBody, "thinking.block_binding.prefix_mismatch_behavior", AnthropicPrefixMismatchDropBlock)
}

// MarkThinkingDropBlockNoop records, on a request's first attempt, whether its thinking config
// takes no block_binding (disabled, between_tools), so core answers a binding 400 without a
// drop_block retry that would resend the body unchanged. Only that rare case writes; a mark an
// earlier attempt left (a fallback with another thinking config) is cleared.
func MarkThinkingDropBlockNoop(ctx *schemas.BifrostContext, noop bool) {
	if ctx == nil {
		return
	}
	if noop {
		ctx.SetValue(schemas.BifrostContextKeyThinkingDropBlockNoop, true)
	} else if marked, _ := ctx.Value(schemas.BifrostContextKeyThinkingDropBlockNoop).(bool); marked {
		ctx.ClearValue(schemas.BifrostContextKeyThinkingDropBlockNoop)
	}
}

// ThinkingDropBlockRetryNoop reports whether a drop_block retry would resend the request
// unchanged because the thinking.type it sent takes no binding (disabled, between_tools). A typed
// builder marks that on the first attempt. A raw passthrough body is judged here, once its
// binding 400 lands, by replaying the raw strip the builder ran on it: the strip can change the
// type (disabled is sent as adaptive on a model that rejects it), and replaying it on the error
// path keeps a full scan of the body off every request.
func ThinkingDropBlockRetryNoop(ctx *schemas.BifrostContext, rawBody []byte, provider schemas.ModelProvider, model string) bool {
	if ctx == nil {
		return false
	}
	if noop, _ := ctx.Value(schemas.BifrostContextKeyThinkingDropBlockNoop).(bool); noop {
		return true
	}
	if useRaw, _ := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); !useRaw || len(rawBody) == 0 {
		return false
	}
	sent, err := StripUnsupportedFieldsFromRawBody(rawBody, provider, schemas.ResolveCanonicalModel(ctx, model), false)
	if err != nil {
		return false
	}
	thinking := providerUtils.GetJSONField(sent, "thinking")
	return thinking.Exists() && !thinkingTypeTakesBlockBinding(thinking.Get("type").String())
}

// CallerSetThinkingBlockBinding reports whether the caller set thinking.block_binding itself:
// as the neutral reasoning.block_binding, on a native Anthropic Messages body, in a raw
// passthrough body, or in a "thinking" extra param.
func CallerSetThinkingBlockBinding(ctx *schemas.BifrostContext, rawBody []byte, neutral *schemas.ReasoningBlockBinding, extraThinking interface{}) bool {
	if neutral != nil || NativeThinkingBlockBinding(ctx) != nil {
		return true
	}
	if len(rawBody) > 0 && providerUtils.JSONFieldExists(rawBody, "thinking.block_binding") {
		return true
	}
	thinking, ok := decodeThinkingExtraParam(extraThinking)
	return ok && thinking.BlockBinding != nil
}

// DefaultSupportsBetweenToolsThinking: Sonnet 5.5 accepts thinking:{type:"between_tools"}
// as its lowest setting (it rejects "disabled").
//
// Source: https://platform.claude.com/docs/en/build-with-claude/thinking
func DefaultSupportsBetweenToolsThinking(model string) bool {
	return IsSonnet55Plus(model)
}

// PreservesCallerRequestSurface reports whether this provider forwards the
// caller's reasoning and sampling surface verbatim instead of rewriting it into
// the shape a model-family substring predicate infers.
//
// The family predicates above are inferences from published request surfaces,
// and where they fire the converter substitutes a different configuration than
// the caller sent: AdaptiveOnlyThinking rewrites
// thinking:{"type":"enabled",budget_tokens:N} to adaptive and discards the
// budget, and drops temperature / top_p / top_k outright. For a model whose
// surface this build has not characterised, an inference is not a good enough
// reason to answer a different request: the caller's own values are forwarded
// and the PROVIDER's typed answer is what the caller sees. That is also what
// the raw/passthrough path already does for all three sampling parameters, so
// preserving them removes a divergence where one client got a silent 200 and
// another got the provider's 400 for the same body.
//
// Deliberately narrow: Sonnet 5.5 only, so every older model keeps the existing
// behaviour byte for byte. This predicate answers only the model question;
// narrowing to a NATIVE Anthropic Messages request is the caller's job, and
// both callers do it -- the typed egress requires a recorded
// anthropicNativeRequestSurface, and StripUnsupportedFieldsFromRawBody is only
// ever reached with a body that already is one. So an OpenAI-shaped inbound
// dialect routed to this same model is unaffected either way.
func PreservesCallerRequestSurface(model string) bool {
	return IsSonnet55Plus(model)
}

// BetweenToolsThinking returns the thinking config for a requested
// thinking:{type:"between_tools"}: itself where the model accepts it, else the
// nearest setting ("disabled" where accepted at this effort, or nil to omit) so
// fallbacks to older models keep working.
func BetweenToolsThinking(caps schemas.ModelCaps, effort *string) *AnthropicThinking {
	if caps.SupportsBetweenToolsThinking(DefaultSupportsBetweenToolsThinking(caps.Model())) {
		return &AnthropicThinking{Type: "between_tools"}
	}
	if !RejectsDisabledThinking(caps, effort) {
		return &AnthropicThinking{Type: "disabled"}
	}
	return nil
}

// SupportsNativeEffort reports whether the model takes output_config.effort as
// its reasoning surface WITHOUT adaptive thinking — it accepts the effort
// parameter but predates adaptive thinking (Opus 4.5). Reached only in the
// reasoning ladder after SupportsAdaptiveThinking, distinguishing the
// effort+budget_tokens path from the plain budget_tokens path.
//
// Derived from the two override-aware helpers, so it stays datasheet-driven
// (supports_native_effort AND supports_adaptive_thinking) with no field of its
// own: "accepts effort" minus "supports adaptive".
func SupportsNativeEffort(caps schemas.ModelCaps) bool {
	return caps.SupportsNativeEffort(DefaultSupportsNativeEffort(caps.Model())) && !caps.SupportsAdaptiveThinking(DefaultSupportsAdaptiveThinking(caps.Model()))
}

// SupportsEffortParameter returns true if the model accepts the
// output_config.effort parameter. Supported models: Claude Fable 5,
// Claude Mythos 5, Claude Mythos Preview, Opus 5, Opus 4.8, Opus 4.7, Opus 4.6,
// Sonnet 5, Sonnet 4.6, Haiku 5.5, and Opus 4.5. All other models reject effort with a 400:
//
//	"This model does not support the effort parameter."
//
// This is intentionally separate from SupportsAdaptiveThinking: a model can
// support the effort knob without supporting adaptive thinking (Opus 4.5),
// and adaptive thinking is a distinct surface (thinking.type:"adaptive")
// from effort. Future models may shift either flag independently.
//
// Override-aware: prefers the datasheet's supports_native_effort boolean when
// set. Falls back to substring detection on the bare model name.
//
// Source: https://platform.claude.com/docs/en/build-with-claude/effort
func DefaultSupportsNativeEffort(model string) bool {
	m := strings.ToLower(model)
	if IsFableFamily(m) || IsSonnet5Plus(m) || IsOpus5Plus(m) || IsHaiku5Plus(m) {
		return true
	}
	if strings.Contains(m, "haiku") {
		return false
	}
	if strings.Contains(m, "opus") {
		return strings.Contains(m, "4-5") || strings.Contains(m, "4.5") ||
			strings.Contains(m, "4-6") || strings.Contains(m, "4.6") ||
			strings.Contains(m, "4-7") || strings.Contains(m, "4.7") ||
			strings.Contains(m, "4-8") || strings.Contains(m, "4.8")
	}
	if strings.Contains(m, "sonnet") {
		return strings.Contains(m, "4-6") || strings.Contains(m, "4.6")
	}
	return false
}

// DefaultSupportsNativeStructuredOutput is the name-based fallback for
// ModelCaps.SupportsNativeStructuredOutput: Claude 4.5 and later, the models Vertex serves
// output_config.format for.
//
// Source: https://docs.cloud.google.com/gemini/platform/models/partner-models/claude/structured-outputs
func DefaultSupportsNativeStructuredOutput(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "4-5") || strings.Contains(m, "4.5") || strings.Contains(m, "4-6") || strings.Contains(m, "4.6") ||
		IsOpus47Plus(m) || IsSonnet5Plus(m) || IsHaiku5Plus(m) || IsFableFamily(m)
}

// keepsStrictTools reports whether a tool's strict flag reaches the provider: always on hosts that
// serve structured outputs, and on a key that opts in to them (Vertex) for the models that take them.
// Vertex serves strict tool use under the same structured_outputs partner feature as
// output_config.format, which an organization policy denies by default, hence the opt-in.
func keepsStrictTools(features ProviderFeatureSupport, caps schemas.ModelCaps, nativeStructuredOutput bool) bool {
	return features.StructuredOutputs ||
		(nativeStructuredOutput && caps.SupportsNativeStructuredOutput(DefaultSupportsNativeStructuredOutput(caps.Model())))
}

// useNativeStructuredOutput reports whether an opted-in request can carry its schema as
// output_config.format: the model supports it and core is not re-sending after a schema rejection.
// The converters then check the messages they built with nativeStructuredOutputAccepted.
func useNativeStructuredOutput(ctx *schemas.BifrostContext, caps schemas.ModelCaps, model string) bool {
	return ctx.Value(schemas.BifrostContextKeyStructuredOutputGrammarRetry) != schemas.StructuredOutputForceTool &&
		caps.SupportsNativeStructuredOutput(DefaultSupportsNativeStructuredOutput(model))
}

// nativeStructuredOutputAccepted reports whether Claude accepts output_config.format beside the
// converted messages: it rejects an assistant prefill and a message block that enables citations.
// A cited document inside a tool result is accepted, so nested blocks are not checked.
func nativeStructuredOutputAccepted(messages []AnthropicMessage) bool {
	if n := len(messages); n > 0 && messages[n-1].Role == AnthropicMessageRoleAssistant {
		return false
	}
	for i := range messages {
		blocks := messages[i].Content.ContentBlocks
		for j := range blocks {
			if c := blocks[j].Citations; c != nil && c.Config != nil && c.Config.Enabled != nil && *c.Config.Enabled {
				return false
			}
		}
	}
	return true
}

// appendToSystemContent merges newContent into existing.
// If existing is nil the new content is returned as-is (preserving ContentStr
// vs ContentBlocks wire format). When both sides are non-empty both are
// normalised to ContentBlocks and concatenated.
func appendToSystemContent(existing *AnthropicContent, newContent AnthropicContent) *AnthropicContent {
	newEmpty := (newContent.ContentStr == nil || *newContent.ContentStr == "") && len(newContent.ContentBlocks) == 0
	if newEmpty {
		return existing
	}
	if existing == nil {
		return &AnthropicContent{ContentStr: newContent.ContentStr, ContentBlocks: newContent.ContentBlocks}
	}
	toBlocks := func(c AnthropicContent) []AnthropicContentBlock {
		if c.ContentStr != nil && *c.ContentStr != "" {
			return []AnthropicContentBlock{{Type: AnthropicContentBlockTypeText, Text: c.ContentStr}}
		}
		return c.ContentBlocks
	}
	merged := append(toBlocks(*existing), toBlocks(newContent)...)
	if len(merged) == 0 {
		return existing
	}
	return &AnthropicContent{ContentBlocks: merged}
}

// AnthropicMaxCacheBreakpoints is the number of blocks carrying cache_control that the Anthropic
// Messages API accepts in one request. Exceeding it is a hard rejection, not a degradation:
// verified live on the Anthropic API and on Vertex, both returning
// "A maximum of 4 blocks with cache_control may be provided. Found 5."
const AnthropicMaxCacheBreakpoints = 4

// clampAnthropicCacheBreakpoints clears the EARLIEST cache_control markers when a request carries
// more than the API accepts, and returns how many it cleared.
//
// Which end to drop matters. Caching is cumulative up to each breakpoint, so a marker later in
// render order (tools -> system -> messages) anchors a strictly longer prefix. Dropping the
// earliest costs an intermediate checkpoint; dropping the latest would surrender the longest
// cached prefix — the failure inlineMidConversationSystem exists to prevent.
//
// Traversal mirrors MarshalJSON's stripCacheControlScope walk (top-level, tools, system, message
// content blocks) so the two stay consistent. Like that walk, it does not descend into nested
// tool_result content; a breakpoint there is counted by the API but not by this function, so the
// clamp is conservative rather than exhaustive.
func clampAnthropicCacheBreakpoints(req *AnthropicMessageRequest) int {
	if req == nil {
		return 0
	}

	// Pointers to every marker, in render order, so clearing the leading excess is a slice walk.
	var refs []**schemas.CacheControl
	for i := range req.Tools {
		if req.Tools[i].CacheControl != nil {
			refs = append(refs, &req.Tools[i].CacheControl)
		}
	}
	if req.System != nil {
		for i := range req.System.ContentBlocks {
			if req.System.ContentBlocks[i].CacheControl != nil {
				refs = append(refs, &req.System.ContentBlocks[i].CacheControl)
			}
		}
	}
	for i := range req.Messages {
		blocks := req.Messages[i].Content.ContentBlocks
		for j := range blocks {
			if blocks[j].CacheControl != nil {
				refs = append(refs, &blocks[j].CacheControl)
			}
		}
	}
	// The top-level marker auto-places on the last cacheable block, making it effectively the
	// final breakpoint — ordered last so it is the one most likely to survive a clamp.
	if req.CacheControl != nil {
		refs = append(refs, &req.CacheControl)
	}

	excess := len(refs) - AnthropicMaxCacheBreakpoints
	if excess <= 0 {
		return 0
	}
	for i := 0; i < excess; i++ {
		*refs[i] = nil
	}
	return excess
}

// inlineMidConversationSystem renders a mid-conversation system message as a user turn wrapped in
// the <system-reminder> envelope, preserving each block's cache_control.
//
// This is the fallback for a mid-conversation system message the provider+model cannot carry as
// role:"system" — either because the model predates the feature (SupportsMidConversationSystem)
// or because the platform doesn't expose it at all (Bedrock, Vertex, and Foundry do not). The
// alternative, folding the content into the top-level `system` block, is what this replaces: the
// system block renders ahead of every message, so growing it mid-conversation invalidates the
// cached prefix behind it and pins the cacheable region at the system/tools floor. Measured
// across the provider harness, that collapse costs half the prompt on an otherwise warm
// conversation — the same economics as dropping the breakpoint outright.
//
// Inlining keeps the anchor inside `messages`, where it extends the cached prefix instead of
// invalidating it, and matches both the documented Anthropic fallback for unsupported models and
// the Bedrock converter's existing behavior (convertBifrostSystemReminderToBedrockUserMessage).
// The trade is that a user turn is not the operator channel a role:"system" turn is — the model
// can no longer distinguish it from user text. The content originates from the caller's own
// system role, so nothing attacker-controlled is laundered by this, but instruction adherence is
// weaker than a native mid-conversation system message would be. Callers whose model does support
// the native form never reach here.
//
// Returns nil when the content yields no text, so the caller skips the append.
func inlineMidConversationSystem(content *AnthropicContent) *AnthropicMessage {
	if content == nil {
		return nil
	}

	// No trailing newline: a cached block ending in whitespace stops matching once the content
	// after it in the same turn changes (Claude Code drops its trailing reminder on the next turn).
	wrap := func(text string) string {
		return "<system-reminder>\n" + text + "\n</system-reminder>"
	}

	var blocks []AnthropicContentBlock
	if content.ContentStr != nil && *content.ContentStr != "" {
		// The string form has nowhere to hang a per-block cache_control, so no breakpoint was
		// sent and none may be invented HERE — that would burn a cache checkpoint (max 4) the
		// caller never asked for.
		//
		// Breakpoints are synthesized in exactly one place, and it is not this one: the
		// opt-in injector at core/providers/utils/promptcache.go, gated on the provider's
		// prompt_cache config. Conversion paths like this one never synthesize a marker, so a
		// request either carries the caller's intent or the operator's, never a third thing
		// invented mid-translation. Note that "never synthesizes" is the guarantee, not
		// "never drops": the loop below deliberately drops intermediate markers, for the
		// reasons stated there. Adding is what changes the caller's cost profile behind their
		// back; dropping a redundant marker does not.
		blocks = append(blocks, AnthropicContentBlock{
			Type: AnthropicContentBlockTypeText,
			Text: schemas.Ptr(wrap(*content.ContentStr)),
		})
	}
	// Only the LAST breakpoint in the message is kept, matching the Bedrock converter: an earlier
	// marker in the same message closes over nothing the last one does not, and still consumes one
	// of the four checkpoints the API allows per request. It stays on the block the caller marked.
	// Text after it is not part of the checkpoint, and Claude Code drops such a trailing reminder on
	// the next turn, so moving the marker onto it writes a prefix no later request matches.
	var lastCacheControl *schemas.CacheControl
	marked := -1
	for _, block := range content.ContentBlocks {
		if block.Text == nil || *block.Text == "" {
			continue
		}
		blocks = append(blocks, AnthropicContentBlock{
			Type: AnthropicContentBlockTypeText,
			Text: schemas.Ptr(wrap(*block.Text)),
		})
		if block.CacheControl != nil {
			lastCacheControl, marked = block.CacheControl, len(blocks)-1
		}
	}

	if len(blocks) == 0 {
		return nil
	}
	if marked >= 0 {
		blocks[marked].CacheControl = lastCacheControl
	}

	return &AnthropicMessage{
		Role:    AnthropicMessageRoleUser,
		Content: AnthropicContent{ContentBlocks: blocks},
	}
}

// trimUserTurnTail strips trailing whitespace from the text that ends a user turn, called before an
// inlined reminder joins that turn on a model that strips it at the end of a turn
// (ModelCaps.StripsUserTurnTrailingWhitespace). Applied whether or not the block carries the
// breakpoint: it gives the block the bytes the model sees when it ends its turn, so they match
// whether a later request keeps the reminder after it, drops it, or moves the breakpoint on.
func trimUserTurnTail(msgs []AnthropicMessage) {
	n := len(msgs)
	if n == 0 || msgs[n-1].Role != AnthropicMessageRoleUser {
		return
	}
	content := &msgs[n-1].Content
	tail := &content.ContentStr
	if *tail == nil {
		k := len(content.ContentBlocks) - 1
		if k < 0 || content.ContentBlocks[k].Type != AnthropicContentBlockTypeText {
			return
		}
		tail = &content.ContentBlocks[k].Text
	}
	// The pointer is replaced, not written through: it can alias the caller's request.
	if *tail != nil {
		if trimmed := strings.TrimRight(**tail, " \n\r\t"); trimmed != "" && len(trimmed) < len(**tail) {
			*tail = new(trimmed)
		}
	}
}

// SupportsMidConversationSystem returns true if the provider+model combination
// supports role:"system" entries inside the messages array (mid-conversation
// system messages). Anthropic API: Opus 4.8+, Sonnet 5.5 (not Sonnet 5), Haiku 5.5
// and Fable/Mythos. Vertex, Bedrock InvokeModel, Mantle and Azure: Claude 5 Opus,
// Sonnet 5.5, Haiku 5.5 and Fable. Fallback only; the datasheet's
// supports_native_mid_conversation_system wins when set (midConversationSystemSupported).
//
// Source: https://platform.claude.com/docs/en/build-with-claude/mid-conversation-system-messages
func DefaultSupportsMidConversationSystem(provider schemas.ModelProvider, model string) bool {
	m := strings.ToLower(model)
	switch provider {
	case schemas.Anthropic:
		if IsFableFamily(m) || IsOpus5Plus(m) || IsSonnet55Plus(m) || IsHaiku5Plus(m) {
			return true
		}
		return strings.Contains(m, "opus") &&
			(strings.Contains(m, "4-8") || strings.Contains(m, "4.8"))
	case schemas.Vertex, schemas.Bedrock, schemas.BedrockMantle, schemas.Azure:
		return IsOpus5Plus(m) || IsSonnet55Plus(m) || IsHaiku5Plus(m) ||
			(IsFableFamily(m) && !strings.Contains(m, "mythos"))
	}
	return false
}

// midConversationSystemSupported resolves whether a mid-conversation system message may be
// emitted as role:"system": the datasheet's supports_native_mid_conversation_system, then
// DefaultSupportsMidConversationSystem. The older key is not read here: gateways without
// enforceMidConversationSystemPlacement (core <= v1.15.2) read it and flip a tail reminder
// between native and wrapped across turns, so it is held false for them; they ignore this key.
func midConversationSystemSupported(caps schemas.ModelCaps) bool {
	return caps.SupportsNativeMidConversationSystem(DefaultSupportsMidConversationSystem(caps.Provider(), caps.Model()))
}

// DefaultSupportsMidConversationOutputConfig reports whether the provider+model pair
// accepts output_config.effort on a role:"system" message inside messages (per-message
// effort, beta mid-conversation-output-config-2026-07-01), per the docs' availability table:
// the Claude API, Vertex and Foundry on Claude Fable 5.1 / 5.2, Mythos 5.1 / 5.2, Opus 5 and
// 5.5, Sonnet 5.5 and Haiku 5.5; Bedrock Mantle on Fable 5.1, Mythos 5.1 and Opus 5.5; Bedrock
// InvokeModel on Fable 5.1 / 5.2, Mythos 5.2 and Opus 5.5. Other pairs return 400 ("requires a
// model that supports per-turn effort", or "Extra inputs are not permitted" on Bedrock), so
// callers drop the override when this is false and run the reply at the effort in effect.
//
// Source: https://platform.claude.com/docs/en/build-with-claude/effort-per-message
func DefaultSupportsMidConversationOutputConfig(provider schemas.ModelProvider, model string) bool {
	m := strings.ToLower(model)
	switch provider {
	case schemas.Anthropic, schemas.Vertex, schemas.Azure:
		return schemas.IsFable51(m) || isFableOrMythos52(m) || IsOpus5Plus(m) || IsSonnet55Plus(m) || IsHaiku5Plus(m)
	case schemas.BedrockMantle:
		return schemas.IsFable51(m) || schemas.IsOpus55Plus(m)
	case schemas.Bedrock:
		return (schemas.IsFable51(m) && !strings.Contains(m, "mythos")) || isFableOrMythos52(m) || schemas.IsOpus55Plus(m)
	}
	return false
}

// isFableOrMythos52 matches Claude Fable 5.2 and Claude Mythos 5.2.
func isFableOrMythos52(model string) bool {
	m := strings.ToLower(model)
	return (strings.Contains(m, "fable") || strings.Contains(m, "mythos")) &&
		(strings.Contains(m, "5-2") || strings.Contains(m, "5.2"))
}

// SupportsFastMode reports fast-mode support for a single (provider, model)
// pair. Callers gating on several capabilities should resolve a
// schemas.ModelCaps once and use its SupportsFastMode method instead.
// Logical server-tool names used as ModelCapabilities.ServerTools keys.
const (
	ServerToolComputerUse = "computer_use"
	ServerToolTextEditor  = "text_editor"
	ServerToolWebSearch   = "web_search"
	ServerToolWebFetch    = "web_fetch"
)

// Computer-use tool generations.
//   - "20260801" — the client toolset, the only form Opus 5.5 and Haiku 5.5 accept on the Claude API
//   - "20251124" — Opus 4.8, Opus 4.7, Opus 4.6, Sonnet 5, Sonnet 4.6, Opus 4.5
//   - "20250124" — everything else (Sonnet 4.5, Haiku 4.5, Opus 4.1, Sonnet 4, Opus 4, Sonnet 3.7)
//
// The bash tool is generation-invariant (always bash_20250124). The toolset
// generation has no text_editor member, so TextEditorGeneration never returns it.
const (
	ComputerUseGenToolset20260801 = "20260801"
	ComputerUseGen20251124        = "20251124"
	ComputerUseGen20250124        = "20250124"
)

// ComputerUseGeneration returns the tool-version generation a Claude model
// uses for computer-use / text-editor tools. This drives:
//   - Which beta header to inject (computer-use-2025-11-24 vs 2025-01-24).
//   - Which computer_*/text_editor_* type the upstream API will accept.
//   - Which `name` literal Anthropic's Pydantic validator demands for text_editor.
//
// Prefers the datasheet's server_tools["computer_use"], which names the exact
// tool type, falling back to substring detection.
//
// The fallback only moves a model to the toolset when the dated tools are
// actually rejected, which today is Opus 5.5 and Haiku 5.5 and only on the
// surfaces that dropped them (the Claude API and Google Cloud; AWS and Foundry
// still serve computer_20251124). Haiku 5.5 takes computer_20250124 on no
// surface. Opus 4.8 through Fable 5.1 accept both forms, so they stay on
// computer_20251124 and a row moves them when their surface is ready.
func ComputerUseGeneration(caps schemas.ModelCaps) string {
	if computerUse, ok := caps.ServerTool(ServerToolComputerUse); ok {
		switch computerUse {
		case string(AnthropicToolTypeComputerToolset20260801):
			return ComputerUseGenToolset20260801
		case string(AnthropicToolTypeComputer20251124):
			return ComputerUseGen20251124
		default:
			return ComputerUseGen20250124
		}
	}
	m := strings.ToLower(caps.Model())
	if (schemas.IsOpus55Plus(m) || isHaiku55(m)) && toolsetOnlyComputerUseProvider(caps.Provider()) {
		return ComputerUseGenToolset20260801
	}
	// Opus 4.7+, Sonnet 5+, Haiku 5.5 and the Fable/Mythos family use the new generation.
	if IsOpus47Plus(m) || IsSonnet5Plus(m) || IsFableFamily(m) || isHaiku55(m) {
		return ComputerUseGen20251124
	}
	// Opus 4.6 / Sonnet 4.6 / Opus 4.5 also use the new generation.
	if strings.Contains(m, "opus") {
		if strings.Contains(m, "4-5") || strings.Contains(m, "4.5") ||
			strings.Contains(m, "4-6") || strings.Contains(m, "4.6") {
			return ComputerUseGen20251124
		}
	}
	if strings.Contains(m, "sonnet") {
		if strings.Contains(m, "4-6") || strings.Contains(m, "4.6") {
			return ComputerUseGen20251124
		}
	}
	return ComputerUseGen20250124
}

// toolsetOnlyComputerUseProvider reports whether a surface has dropped the dated
// computer_* tools in favour of the toolset. AWS and Microsoft Foundry still
// serve computer_20251124 on the same models, so the split is per surface rather
// than per model.
//
// Source: https://platform.claude.com/docs/en/agents-and-tools/tool-use/computer-use-tool
func toolsetOnlyComputerUseProvider(provider schemas.ModelProvider) bool {
	return provider == schemas.Anthropic || provider == schemas.Vertex
}

// AcceptsComputerToolset reports whether the (provider, model) pair takes a
// computer_toolset_20260801 entry on the wire. Wider than ComputerUseGeneration,
// which answers what to *convert* to: every model here except Opus 5.5 and Haiku 5.5
// also accepts the dated computer_* tools, so a caller that already sent the toolset
// must have it forwarded rather than converted into a form it never asked for.
//
// Override-aware: the datasheet's supports_computer_toolset decides when set, so
// a model gaining the toolset is a catalog change. The provider gate stays in
// code because only the Claude API, Google Cloud and Bedrock serve the toolset.
func AcceptsComputerToolset(caps schemas.ModelCaps) bool {
	if !toolsetOnlyComputerUseProvider(caps.Provider()) && caps.Provider() != schemas.Bedrock {
		return false
	}
	return caps.SupportsComputerToolset(DefaultSupportsComputerToolset(caps.Model()))
}

// DefaultSupportsComputerToolset is the name-based fallback for
// ModelCaps.SupportsComputerToolset, listing the models the computer-use docs
// publish for the toolset: the Fable/Mythos family, Opus 5.5, Haiku 5.5, Opus 5,
// Sonnet 5 and Opus 4.8. Opus 4.7 and older take the dated tool only. A model
// released later gets the toolset from its datasheet row.
//
// Source: https://platform.claude.com/docs/en/agents-and-tools/tool-use/computer-use-tool
func DefaultSupportsComputerToolset(model string) bool {
	m := strings.ToLower(model)
	if IsFableFamily(m) || schemas.IsOpus55Plus(m) || IsOpus5Plus(m) || IsSonnet5Plus(m) || isHaiku55(m) {
		return true
	}
	return strings.Contains(m, "opus") &&
		(strings.Contains(m, "4-8") || strings.Contains(m, "4.8"))
}

// isClientToolset reports whether a tool is a computer_toolset_20260801 or
// browser_toolset_20260801 entry.
func isClientToolset(tool *AnthropicTool) bool {
	if tool == nil || tool.Type == nil {
		return false
	}
	return *tool.Type == AnthropicToolTypeComputerToolset20260801 || *tool.Type == AnthropicToolTypeBrowserToolset20260801
}

// TextEditorGeneration returns the text_editor tool-version generation for a model.
// Differs from ComputerUseGeneration because Anthropic's per-tool support matrix
// is not always uniform - e.g., sonnet-4-5 supports old-gen computer_20250124 but
// requires new-gen text_editor_20250728+.
//
// Models requiring new-gen text_editor:
//   - Opus 4.7+ (matches IsOpus47Plus)
//   - Sonnet 5+ (matches IsSonnet5Plus)
//   - Opus 4.5 / 4.6
//   - Sonnet 4.5 / 4.6 (sonnet-4-5 differs from ComputerUseGeneration which keeps it old-gen)
//
// Prefers the datasheet's server_tools["text_editor"] ("text_editor_20250728" →
// new gen, older versions → old gen), falling back to substring detection.
func TextEditorGeneration(caps schemas.ModelCaps) string {
	if textEditor, ok := caps.ServerTool(ServerToolTextEditor); ok {
		if textEditor == string(AnthropicToolTypeTextEditor20250728) {
			return ComputerUseGen20251124
		}
		return ComputerUseGen20250124
	}
	m := strings.ToLower(caps.Model())
	if IsOpus47Plus(m) || IsSonnet5Plus(m) || IsFableFamily(m) {
		return ComputerUseGen20251124
	}
	if strings.Contains(m, "opus") {
		if strings.Contains(m, "4-5") || strings.Contains(m, "4.5") ||
			strings.Contains(m, "4-6") || strings.Contains(m, "4.6") {
			return ComputerUseGen20251124
		}
	}
	if strings.Contains(m, "sonnet") {
		if strings.Contains(m, "4-5") || strings.Contains(m, "4.5") ||
			strings.Contains(m, "4-6") || strings.Contains(m, "4.6") {
			return ComputerUseGen20251124
		}
	}
	return ComputerUseGen20250124
}

// NormalizedToolSpec returns the canonical {type, name} pair Anthropic's API
// expects for a server tool, given the model's computer-use generation.
// baseTool is the family name with no version suffix: "computer", "text_editor", or "bash".
// Returns ("", "") if baseTool is unknown.
func NormalizedToolSpec(generation, baseTool string) (toolType, toolName string) {
	switch baseTool {
	case "computer":
		switch generation {
		case ComputerUseGenToolset20260801:
			// Toolsets take no name — the member names are fixed by the type.
			return string(AnthropicToolTypeComputerToolset20260801), ""
		case ComputerUseGen20251124:
			return string(AnthropicToolTypeComputer20251124), "computer"
		}
		return string(AnthropicToolTypeComputer20250124), "computer"
	case "bash":
		// bash_20250124 is generation-invariant per Anthropic's docs.
		return string(AnthropicToolTypeBash20250124), "bash"
	case "text_editor":
		if generation == ComputerUseGen20251124 {
			return string(AnthropicToolTypeTextEditor20250728), "str_replace_based_edit_tool"
		}
		return string(AnthropicToolTypeTextEditor20250124), "str_replace_editor"
	}
	return "", ""
}

// computerUseBaseTool extracts the family name from a versioned tool type.
// Returns "" for tool types that are not part of the computer-use family.
//
// Examples:
//
//	computer_20251124       -> "computer"
//	text_editor_20250728    -> "text_editor"
//	bash_20250124           -> "bash"
//	web_search_20250305     -> ""
func computerUseBaseTool(toolType string) string {
	switch {
	case strings.HasPrefix(toolType, "computer_"):
		return "computer"
	case strings.HasPrefix(toolType, "text_editor_"):
		return "text_editor"
	case strings.HasPrefix(toolType, "bash_"):
		return "bash"
	}
	return ""
}

// MapBifrostEffortToAnthropic maps a Bifrost effort level to an Anthropic effort level.
// Anthropic supports "low", "medium", "high", "max"; Bifrost also has "minimal" which maps to "low".
func MapBifrostEffortToAnthropic(effort string) string {
	switch effort {
	case "minimal":
		return "low"
	case "adaptive":
		// "Don't pass `adaptive` as an `effort` value: `adaptive` is a thinking mode,
		// not an effort level." An inbound dialect that puts it in reasoning.effort
		// must not have it forwarded into output_config.effort, where Anthropic would
		// reject it. "high" is the safe landing: the docs state that setting effort to
		// "high" behaves exactly like omitting the parameter, so the thinking mode the
		// caller was reaching for is left to the thinking parameter to express.
		return "high"
	}
	return effort
}

// setEffortOnOutputConfig merges the effort value into the request's OutputConfig,
// preserving any existing Format field (used for structured outputs).
func setEffortOnOutputConfig(req *AnthropicMessageRequest, effort string) {
	if req.OutputConfig == nil {
		req.OutputConfig = &AnthropicOutputConfig{}
	}
	req.OutputConfig.Effort = &effort
}

// anthropicMessageBetaSignals holds the only two things the beta-header gating reads out
// of the (potentially very large) messages array. Keeping them in one struct lets the raw
// JSON path compute them with a gjson scan instead of materialising every message, and
// means a future messages-derived signal has exactly one place to be added for both paths.
type anthropicMessageBetaSignals struct {
	// --- derived from messages[].content[] ---

	// scopedCacheControl: some content block carries cache_control.scope.
	scopedCacheControl bool
	// fileSource: some content block has a source of type "file" (Files API).
	fileSource bool
	// midConversationToolChanges: some block is a tool_addition / tool_removal (mid-conversation tool changes).
	midConversationToolChanges bool
	// inlineToolDefinition: some tool_addition (or compaction tool_changes entry) defines its tool by value.
	inlineToolDefinition bool
	// inlineMCPToolset: some by-value definition is an mcp_toolset (needs the MCP client beta).
	inlineMCPToolset bool
	// inlineDefinitions: every tool defined by value, so it gets the same per-tool betas as tools[].
	inlineDefinitions []*AnthropicTool

	// --- derived from messages[] themselves ---

	// midConversationOutputConfig: some message carries output_config.effort (per-message effort).
	midConversationOutputConfig bool
}

// The scans never stop early: every tool defined by value has to be collected, because each
// one may need beta headers of its own (a strict tool, a deferred tool, an mcp_toolset).

// noteToolChangeBlock records the tool-change signals a decoded block carries: a
// tool_addition / tool_removal block itself (or a compaction tool_changes entry, which has
// the same shape and the same beta needs on replay), and every tool defined by value.
func (s *anthropicMessageBetaSignals) noteToolChangeBlock(block *AnthropicContentBlock) {
	if isToolChangeBlock(block.Type) {
		s.midConversationToolChanges = true
		if block.Tool != nil {
			s.noteToolChangeTarget(block.Tool)
		}
	}
	for i := range block.ToolChanges {
		change := &block.ToolChanges[i]
		if isToolChangeBlock(change.Type) {
			s.midConversationToolChanges = true
		}
		if change.Tool != nil {
			s.noteToolChangeTarget(change.Tool)
		}
	}
}

// noteToolChangeTarget records a by-value definition on one tool_addition target.
func (s *anthropicMessageBetaSignals) noteToolChangeTarget(target *AnthropicToolChangeTarget) {
	if target.Type != AnthropicToolChangeTargetTypeToolDefinition {
		return
	}
	s.inlineToolDefinition = true
	if target.Definition == nil {
		return
	}
	if target.Definition.MCPToolset != nil {
		s.inlineMCPToolset = true
	}
	s.inlineDefinitions = append(s.inlineDefinitions, target.Definition)
}

// noteRawToolChangeBlock is noteToolChangeBlock over the raw JSON block.
func (s *anthropicMessageBetaSignals) noteRawToolChangeBlock(block gjson.Result) {
	if isToolChangeBlock(AnthropicContentBlockType(block.Get("type").String())) {
		s.midConversationToolChanges = true
		s.noteRawToolChangeTarget(block.Get("tool"))
	}
	if changes := block.Get("tool_changes"); changes.IsArray() {
		changes.ForEach(func(_, change gjson.Result) bool {
			if isToolChangeBlock(AnthropicContentBlockType(change.Get("type").String())) {
				s.midConversationToolChanges = true
			}
			s.noteRawToolChangeTarget(change.Get("tool"))
			return true
		})
	}
}

// noteRawToolChangeTarget is noteToolChangeTarget over the raw `tool` object. The definition
// is the one sub-object worth decoding: it is a single tools[] entry, not conversation bulk.
func (s *anthropicMessageBetaSignals) noteRawToolChangeTarget(target gjson.Result) {
	if target.Get("type").String() != AnthropicToolChangeTargetTypeToolDefinition {
		return
	}
	s.inlineToolDefinition = true
	definition := target.Get("definition")
	if !definition.IsObject() {
		return
	}
	var tool AnthropicTool
	if err := schemas.Unmarshal([]byte(definition.Raw), &tool); err != nil {
		return
	}
	if tool.MCPToolset != nil {
		s.inlineMCPToolset = true
	}
	s.inlineDefinitions = append(s.inlineDefinitions, &tool)
}

// scanMessagesForBetaSignals derives the signals from decoded messages.
func scanMessagesForBetaSignals(messages []AnthropicMessage) anthropicMessageBetaSignals {
	var signals anthropicMessageBetaSignals
	for _, message := range messages {
		if message.OutputConfig != nil && message.OutputConfig.Effort != nil {
			signals.midConversationOutputConfig = true
		}
		if message.Content.ContentBlocks == nil {
			continue
		}
		for i := range message.Content.ContentBlocks {
			block := &message.Content.ContentBlocks[i]
			if block.CacheControl != nil && block.CacheControl.Scope != nil {
				signals.scopedCacheControl = true
			}
			if block.Source != nil && block.Source.SourceObj != nil && block.Source.SourceObj.Type == "file" {
				signals.fileSource = true
			}
			signals.noteToolChangeBlock(block)
		}
	}
	return signals
}

// scanRawMessagesForBetaSignals derives the same signals straight from the raw request
// body. gjson walks the bytes without building an object graph, so a multi-megabyte
// conversation costs a scan rather than a full decode plus the structs to hold it.
func scanRawMessagesForBetaSignals(jsonBody []byte) anthropicMessageBetaSignals {
	var signals anthropicMessageBetaSignals
	messages := providerUtils.GetJSONField(jsonBody, "messages")
	if !messages.Exists() || !messages.IsArray() {
		return signals
	}
	// ForEach walks the array in place; Array() would materialise every element first.
	messages.ForEach(func(_, message gjson.Result) bool {
		// A message-level sibling of content, so it is read before the content gate below:
		// the effort-only form carries an empty content array and a string-content system
		// message may carry it too. Type-checked for the same present-but-null reason as
		// cache_control.scope.
		if effort := message.Get("output_config.effort"); effort.Type == gjson.String {
			signals.midConversationOutputConfig = true
		}
		content := message.Get("content")
		if !content.Exists() || !content.IsArray() {
			return true
		}
		content.ForEach(func(_, block gjson.Result) bool {
			// Exists() is `Type != Null || len(Raw) != 0`, so a present-but-null scope
			// reports true while typed decoding leaves the *string nil. Check the type
			// too, otherwise an explicit `"scope": null` injects a prompt-caching-scope
			// beta header the typed path never would.
			if scope := block.Get("cache_control.scope"); scope.Exists() && scope.Type != gjson.Null {
				signals.scopedCacheControl = true
			}
			if block.Get("source.type").String() == "file" {
				signals.fileSource = true
			}
			signals.noteRawToolChangeBlock(block)
			return true
		})
		return true
	})
	return signals
}

// betaProbeDroppedFields are the arrays AddMissingBetaHeadersToContextFromRawBody always
// removes from the body before decoding it, because they are the bulk of the probe's cost.
//
// Their contents reach the gating only as anthropicMessageBetaSignals. That makes this the
// contract addMissingBetaHeadersToContext must honour: it may read any other field of the
// decoded request, but never req.Messages, which is nil on the raw path.
// TestBetaGatingNeverReadsDroppedFields enforces it against the source, so the rule cannot
// be broken by someone who has not read this comment.
//
// tools is NOT in this list. Tools are kept and decoded; only the two fields that carry
// their bulk are stripped — see betaProbeStrippedToolFields.
var betaProbeDroppedFields = []string{"messages"}

// betaProbeStrippedToolFields are the tool fields removed before the probe decode.
//
// This is deliberately the inverse of listing the fields the gating needs. Such a list is
// fail-OPEN: a beta header added later, gated on a field nobody added to it, is silently
// lost on the passthrough path. Measured, not assumed — that exact divergence is what
// TestRawPathWithCallerBetaHeadersMatchesTypedPath caught when tools were dropped wholesale.
//
// Listing what the gating provably never reads is fail-SAFE instead: a new tool field is
// kept by default, decoded, and derived from, so a forgotten entry costs memory rather
// than correctness. These two carry essentially all of a tools array's weight (a coding
// client's input_schema blocks run to tens of kilobytes each) while no beta header depends
// on either. TestBetaGatingNeverReadsStrippedToolFields enforces that.
var betaProbeStrippedToolFields = []string{"input_schema", "description"}

// AddMissingBetaHeadersToContextFromRawBody is the raw-body equivalent of
// AddMissingBetaHeadersToContext, for passthrough requests whose body is already JSON.
//
// It exists to avoid decoding the entire request into an AnthropicMessageRequest purely
// to read a handful of feature flags. That probe decode was holding ~526 MB live in
// production, because the messages array (the bulk of an agentic conversation) expands
// several-fold into structs that are read once and thrown away. Here the messages array
// is dropped before decoding and its two relevant signals come from a gjson scan, so the
// decode only ever sees the small top-level fields.
func AddMissingBetaHeadersToContextFromRawBody(ctx *schemas.BifrostContext, jsonBody []byte, provider schemas.ModelProvider) error {
	// messages is always dropped: scanRawMessagesForBetaSignals covers everything the
	// gating reads from it.
	trimmed := jsonBody
	for _, field := range betaProbeDroppedFields {
		updated, err := providerUtils.DeleteJSONField(trimmed, field)
		if err != nil {
			return err
		}
		trimmed = updated
	}

	// Tools are kept so every gated field still reaches the decode; only their bulk is
	// removed. Rebuilt in one pass rather than addressed per tool, since each whole-body
	// sjson write would reserialise the request.
	if tools := providerUtils.GetJSONField(trimmed, "tools"); tools.Exists() && tools.IsArray() {
		var slimmed [][]byte
		changed := false
		for _, tool := range tools.Array() {
			raw := []byte(tool.Raw)
			for _, field := range betaProbeStrippedToolFields {
				if !providerUtils.JSONFieldExists(raw, field) {
					continue
				}
				updated, err := providerUtils.DeleteJSONField(raw, field)
				if err != nil {
					return err
				}
				raw, changed = updated, true
			}
			slimmed = append(slimmed, raw)
		}
		if changed {
			updated, err := providerUtils.SetRawJSONField(trimmed, "tools", rawJSONArrayOf(slimmed))
			if err != nil {
				return err
			}
			trimmed = updated
		}
	}
	var req AnthropicMessageRequest
	if err := schemas.Unmarshal(trimmed, &req); err != nil {
		return err
	}
	return addMissingBetaHeadersToContext(ctx, &req, provider, scanRawMessagesForBetaSignals(jsonBody))
}

// AddMissingBetaHeadersToContext analyzes the Anthropic request and adds missing beta headers to the context.
// The provider parameter controls which headers are included — unsupported headers for the given provider are skipped.
func AddMissingBetaHeadersToContext(ctx *schemas.BifrostContext, req *AnthropicMessageRequest, provider schemas.ModelProvider) error {
	return addMissingBetaHeadersToContext(ctx, req, provider, scanMessagesForBetaSignals(req.Messages))
}

// appendAnthropicToolBetaHeaders adds the beta headers one tool definition requires: dated
// tool types, strict, defer_loading, input_examples, allowed_callers, eager_input_streaming
// and a scoped cache_control. It runs over every tools[] entry and over every tool defined
// by value inside a tool_addition block or a compaction tool_changes entry, so an inline
// definition gets exactly the headers its tools[] twin would.
func appendAnthropicToolBetaHeaders(headers []string, tool *AnthropicTool, caps schemas.ModelCaps, features ProviderFeatureSupport, hasProvider bool, hasCachingScope *bool) []string {
	if tool == nil {
		return headers
	}
	// Check for version-specific beta headers based on tool type
	if tool.Type != nil {
		switch *tool.Type {
		case AnthropicToolTypeComputer20251124:
			if !hasProvider || features.ComputerUse {
				headers = appendUniqueHeader(headers, AnthropicComputerUseBetaHeader20251124)
			}
		case AnthropicToolTypeComputer20250124:
			if !hasProvider || features.ComputerUse {
				headers = appendUniqueHeader(headers, AnthropicComputerUseBetaHeader20250124)
			}
		case AnthropicToolTypeAdvisor20260301:
			if !hasProvider || caps.SupportsAdvisorTool(features.AdvisorTool) {
				headers = appendUniqueHeader(headers, AnthropicAdvisorBetaHeader)
			}
		}
	}
	// Check for strict (structured-outputs)
	if tool.Strict != nil && *tool.Strict {
		if !hasProvider || features.StructuredOutputs {
			headers = appendUniqueHeader(headers, AnthropicStructuredOutputsBetaHeader)
		}
	}
	// defer_loading has its own beta (tool-search-tool-2025-10-19) as of
	// current docs — it's no longer part of the AdvancedToolUse bundle.
	// allowed_callers is still bundle-only.
	if tool.DeferLoading != nil && *tool.DeferLoading {
		if !hasProvider || (caps.SupportsToolSearch(features.ToolSearch) && !features.ToolSearchHeaderless) {
			headers = appendUniqueHeader(headers, AnthropicToolSearchBetaHeader)
		}
	}
	if len(tool.InputExamples) > 0 {
		if !hasProvider || caps.SupportsAdvancedToolUse(features.AdvancedToolUse) {
			// Bundle header covers input_examples transitively.
			headers = appendUniqueHeader(headers, AnthropicAdvancedToolUseBetaHeader)
		} else if caps.SupportsInputExamples(features.InputExamples) {
			// Narrow standalone header (e.g. Bedrock).
			headers = appendUniqueHeader(headers, AnthropicToolExamplesBetaHeader)
		}
	}
	if len(tool.AllowedCallers) > 0 {
		if !hasProvider || caps.SupportsAdvancedToolUse(features.AdvancedToolUse) {
			headers = appendUniqueHeader(headers, AnthropicAdvancedToolUseBetaHeader)
		}
	}
	// input_examples has both bundle coverage AND a standalone header.
	// Prefer the bundle header when the provider accepts the bundle
	// (covers input_examples transitively); fall back to the narrow
	// standalone header (Bedrock) when only InputExamples is set.
	if len(tool.InputExamples) > 0 {
		if !hasProvider || caps.SupportsAdvancedToolUse(features.AdvancedToolUse) {
			headers = appendUniqueHeader(headers, AnthropicAdvancedToolUseBetaHeader)
		} else if caps.SupportsInputExamples(features.InputExamples) {
			headers = appendUniqueHeader(headers, AnthropicToolExamplesBetaHeader)
		}
	}
	// Check for fine-grained tool streaming (eager_input_streaming).
	// Beta fine-grained-tool-streaming-2025-05-14 — required for
	// input_json_delta streaming on custom tools.
	if tool.EagerInputStreaming != nil && *tool.EagerInputStreaming {
		if !hasProvider || caps.SupportsEagerInputStreaming(features.EagerInputStreaming) {
			headers = appendUniqueHeader(headers, AnthropicEagerInputStreamingBetaHeader)
		}
	}
	// Check for cache control with scope
	if !*hasCachingScope && tool.CacheControl != nil && tool.CacheControl.Scope != nil {
		if !hasProvider || features.PromptCachingScope {
			headers = appendUniqueHeader(headers, AnthropicPromptCachingScopeBetaHeader)
			*hasCachingScope = true
		}
	}
	return headers
}

// addMissingBetaHeadersToContext holds the gating itself. It never touches req.Messages —
// the caller supplies those signals — so the typed and raw-body entry points above stay
// in lockstep by construction.
func addMissingBetaHeadersToContext(ctx *schemas.BifrostContext, req *AnthropicMessageRequest, provider schemas.ModelProvider, signals anthropicMessageBetaSignals) error {
	features, hasProvider := ProviderFeatures[provider]
	caps := schemas.ResolveModelCaps(provider, schemas.ResolveCanonicalModel(ctx, req.Model))
	headers := []string{}
	if len(req.Safeguards) > 0 && (!hasProvider || (features.Safeguards && caps.SupportsSafeguards(DefaultSupportsSafeguards(provider, caps.Model())))) {
		headers = appendUniqueHeader(headers, AnthropicDangerousToolUseBetaHeader)
		// The body going upstream carries safeguards; the log row records it.
		ctx.SetValue(schemas.BifrostContextKeySafeguardsSent, true)
	}
	hasCachingScope := false
	besideToolset := false
	for i := range req.Tools {
		headers = appendAnthropicToolBetaHeaders(headers, &req.Tools[i], caps, features, hasProvider, &hasCachingScope)
		besideToolset = besideToolset || isClientToolset(&req.Tools[i])
	}
	// Tools defined by value inside messages (tool_addition blocks, compaction tool_changes)
	// arrive through the signals, never through req.Messages, which the raw path drops.
	for _, tool := range signals.inlineDefinitions {
		headers = appendAnthropicToolBetaHeaders(headers, tool, caps, features, hasProvider, &hasCachingScope)
		besideToolset = besideToolset || isClientToolset(tool)
	}
	// "The header cannot be combined with a computer use or browser use toolset
	// entry: the API rejects a request that sends both, so remove the header and set
	// eager_input_streaming on the user-defined tools that need it." So the flag
	// stays on the tools and no beta is derived from it.
	//
	// Source: https://platform.claude.com/docs/en/agents-and-tools/tool-use/fine-grained-tool-streaming
	if besideToolset {
		headers = slices.DeleteFunc(headers, func(h string) bool { return h == AnthropicEagerInputStreamingBetaHeader })
	}
	// Check for cache control with scope at the top level of the request
	// (mirrors the tool/system/message checks below).
	if !hasCachingScope && req.CacheControl != nil && req.CacheControl.Scope != nil {
		if !hasProvider || features.PromptCachingScope {
			headers = appendUniqueHeader(headers, AnthropicPromptCachingScopeBetaHeader)
			hasCachingScope = true
		}
	}
	// Check for compaction
	if req.ContextManagement != nil {
		for _, edit := range req.ContextManagement.Edits {
			if edit.Type == ContextManagementEditTypeCompact {
				if !hasProvider || caps.SupportsCompaction(features.Compaction) {
					headers = appendUniqueHeader(headers, AnthropicCompactionBetaHeader)
				}
			}
			if edit.Type == ContextManagementEditTypeClearToolUses || edit.Type == ContextManagementEditTypeClearThinking {
				if !hasProvider || caps.SupportsContextEditing(features.ContextEditing) {
					headers = appendUniqueHeader(headers, AnthropicContextManagementBetaHeader)
				}
			}
		}
	}
	// Check for MCP servers. One mcp-client-* date only: an mcp_toolset defined by value
	// needs the inline-tools-era date, which also covers mcp_servers, so it replaces the
	// regular one instead of being sent alongside it.
	if len(req.MCPServers) > 0 || signals.inlineMCPToolset {
		if !hasProvider || caps.SupportsMCP(features.MCP) {
			mcpBeta := AnthropicMCPClientBetaHeader
			if signals.inlineMCPToolset {
				mcpBeta = AnthropicMCPClientInlineToolsBetaHeader
			}
			headers = appendUniqueHeader(headers, mcpBeta)
		}
	}
	// Check for interleaved thinking (required for older Claude 4 models with thinking enabled)
	if req.Thinking != nil && req.Thinking.Type == "enabled" {
		if !hasProvider || caps.SupportsInterleavedThinking(features.InterleavedThinking) {
			headers = appendUniqueHeader(headers, AnthropicInterleavedThinkingBetaHeader)
		}
	}
	// thinking.display:"updates" needs its beta; the value means nothing with thinking off.
	if req.Thinking != nil && (req.Thinking.Type == "adaptive" || req.Thinking.Type == "enabled") &&
		req.Thinking.Display != nil && *req.Thinking.Display == AnthropicThinkingDisplayUpdates {
		if !hasProvider || SupportsThinkingDisplayUpdates(caps) {
			headers = appendUniqueHeader(headers, AnthropicThinkingDisplayUpdatesBetaHeader)
		}
	}
	// thinking.block_binding is a 400 without its beta, and SDK clients on the neutral
	// routes cannot set anthropic-beta themselves.
	if req.Thinking != nil && req.Thinking.BlockBinding != nil && thinkingTypeTakesBlockBinding(req.Thinking.Type) {
		if !hasProvider || features.ThinkingBinding {
			headers = appendUniqueHeader(headers, AnthropicThinkingBindingControlsBetaHeader)
		}
	}
	// Check for fast mode. Only add the beta header when both the provider
	// supports fast mode AND the model does (DefaultSupportsFastMode); otherwise
	// sending the header guarantees a 400. Headerless hosts (Vertex) take the
	// speed field alone.
	if req.Speed != nil && !features.FastModeHeaderless {
		if (!hasProvider || features.FastMode) && caps.SupportsFastMode(DefaultSupportsFastMode(provider, caps.Model())) {
			headers = appendUniqueHeader(headers, AnthropicFastModeBetaHeader)
		}
	}
	// A fallback entry can override speed for its own attempt, so a fast-mode request
	// can carry no top-level speed at all. Gate on the entry's own model — that is the
	// one that would run fast — and take it verbatim rather than alias-resolving it,
	// since it names an Anthropic model directly, not a Bifrost alias.
	if (!hasProvider || features.FastMode) && !features.FastModeHeaderless {
		for _, fb := range req.nativeFallbacks() {
			if fb.Speed != nil && schemas.ResolveModelCaps(provider, fb.Model).SupportsFastMode(DefaultSupportsFastMode(provider, fb.Model)) {
				headers = appendUniqueHeader(headers, AnthropicFastModeBetaHeader)
				break
			}
		}
	}
	// Check for task budget
	if req.OutputConfig != nil && req.OutputConfig.TaskBudget != nil {
		if !hasProvider || caps.SupportsTaskBudgets(features.TaskBudgets) {
			headers = appendUniqueHeader(headers, AnthropicTaskBudgetsBetaHeader)
		}
	}
	// Check for output format (structured outputs)
	if req.OutputFormat != nil {
		if !hasProvider || features.StructuredOutputs {
			headers = appendUniqueHeader(headers, AnthropicStructuredOutputsBetaHeader)
		}
	}
	// Check for cache diagnostics (diagnostics opt-in present)
	if req.Diagnostics != nil {
		if !hasProvider || features.Diagnostics {
			headers = appendUniqueHeader(headers, AnthropicCacheDiagnosisBetaHeader)
		}
	}
	// Check for native server-side fallback ("fallbacks" object entries)
	if len(req.nativeFallbacks()) > 0 {
		if !hasProvider || features.ServerSideFallback {
			headers = appendUniqueHeader(headers, AnthropicServerSideFallbackBetaHeader)
		}
	}
	// Default fallback routing (fallbacks:"default", Opus 5) needs the superset header.
	if req.fallbacksDefaultRouting() {
		if !hasProvider || features.ServerSideFallback {
			headers = appendUniqueHeader(headers, AnthropicServerSideFallbackDefaultBetaHeader)
		}
	}
	// Check for fallback credit redemption (fallback_credit_token present). The
	// same date is used on every provider, Bedrock/Mantle included.
	if req.FallbackCreditToken != nil {
		if !hasProvider || features.FallbackCredit {
			headers = appendUniqueHeader(headers, AnthropicFallbackCreditBetaHeader)
		}
	}
	// Check for cache control with scope in system message (only if not already found)
	if !hasCachingScope && req.System != nil && req.System.ContentBlocks != nil {
		for _, block := range req.System.ContentBlocks {
			if block.CacheControl != nil && block.CacheControl.Scope != nil {
				if !hasProvider || features.PromptCachingScope {
					headers = appendUniqueHeader(headers, AnthropicPromptCachingScopeBetaHeader)
					hasCachingScope = true
				}
				break
			}
		}
	}
	// Check for cache control with scope in messages (only if not already found).
	// Sourced from signals so this works identically for a decoded request and for a
	// raw JSON body; see anthropicMessageBetaSignals.
	// Last of the cache-control scope checks, so nothing reads hasCachingScope after
	// this: setting it here would be an ineffectual assignment (caught by ineffassign
	// under `make lint`). A new check added below this one has to reinstate the write.
	if !hasCachingScope && signals.scopedCacheControl {
		if !hasProvider || features.PromptCachingScope {
			headers = appendUniqueHeader(headers, AnthropicPromptCachingScopeBetaHeader)
		}
	}
	// Check for file_id references (document/image blocks with a "file"
	// source), which require the Files API beta header.
	if signals.fileSource {
		if !hasProvider || caps.SupportsFilesAPI(features.FilesAPI) {
			headers = appendUniqueHeader(headers, AnthropicFilesAPIBetaHeader)
		}
	}
	// Per-message effort: output_config.effort on a role:"system" message inside messages
	// (the Pi / mid-conversation effort override). Sourced from signals so the raw-body path
	// derives it identically. Model support is enforced at conversion time, where an
	// unsupported model has the override dropped before it can reach here.
	if signals.midConversationOutputConfig {
		if !hasProvider || supportsPerMessageOutputConfig(caps) {
			headers = appendUniqueHeader(headers, AnthropicMidConversationOutputConfigBetaHeader)
		}
	}
	// Mid-conversation tool changes: tool_addition / tool_removal blocks on a role:"system"
	// message need the beta, and a by-value tool_definition additionally needs inline-tools
	// (which also covers the by-reference blocks). Both gate on the same provider feature;
	// the model gate is enforced upstream (unsupported models 400 on the block itself).
	if signals.midConversationToolChanges {
		if !hasProvider || features.MidConvToolChanges {
			headers = appendUniqueHeader(headers, AnthropicMidConversationToolChangesBetaHeader)
		}
	}
	if signals.inlineToolDefinition {
		if !hasProvider || features.MidConvToolChanges {
			headers = appendUniqueHeader(headers, AnthropicInlineToolsBetaHeader)
		}
	}
	if len(headers) == 0 {
		return nil
	}
	var extraHeaders map[string][]string
	if ctx.Value(schemas.BifrostContextKeyExtraHeaders) == nil {
		extraHeaders = map[string][]string{}
	} else {
		if ctxExtraHeaders, ok := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string); ok {
			extraHeaders = ctxExtraHeaders
		}
	}
	existing := extraHeaders[AnthropicBetaHeader]
	// Passthrough wins: skip auto-injected headers when a same-prefix header already exists
	// from passthrough. This prevents conflicting versions (e.g. mcp-client-2025-04-04 +
	// mcp-client-2025-11-20) in the same request. On the OAuth path the caller's own
	// anthropic-beta lives in the passthrough key rather than here, so check both — otherwise
	// this sees nothing, injects its own version, and MergeBetaHeaders (which dedups by exact
	// token, not by prefix) forwards both.
	claimed := existing
	if passthrough, ok := ctx.Value(schemas.BifrostContextKeyPassthroughHeaders).(map[string][]string); ok {
		for k, vals := range passthrough {
			if strings.EqualFold(k, AnthropicBetaHeader) {
				claimed = append(append(make([]string, 0, len(claimed)+len(vals)), claimed...), vals...)
			}
		}
	}
	for _, h := range headers {
		if !betaHeaderPrefixExists(claimed, h) {
			existing = append(existing, h)
		}
	}
	extraHeaders[AnthropicBetaHeader] = existing
	ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, extraHeaders)
	return nil
}

// betaHeaderPrefixKnown maps known beta header prefixes for prefix-aware dedup.
var betaHeaderPrefixKnown = []string{
	AnthropicDangerousToolUseBetaHeaderPrefix,
	AnthropicAutoModeClassifierBetaHeaderPrefix,
	"computer-use-",
	AnthropicStructuredOutputsBetaHeaderPrefix,
	AnthropicMCPClientBetaHeaderPrefix,
	AnthropicPromptCachingScopeBetaHeaderPrefix,
	"compact-",
	"context-management-",
	"files-api-",
	AnthropicAdvancedToolUseBetaHeaderPrefix,
	AnthropicToolSearchBetaHeaderPrefix,
	AnthropicToolExamplesBetaHeaderPrefix,
	AnthropicInterleavedThinkingBetaHeaderPrefix,
	AnthropicSkillsBetaHeaderPrefix,
	AnthropicContext1MBetaHeaderPrefix,
	AnthropicFastModeBetaHeaderPrefix,
	AnthropicRedactThinkingBetaHeaderPrefix,
	AnthropicTaskBudgetsBetaHeaderPrefix,
	AnthropicEagerInputStreamingBetaHeaderPrefix,
	AnthropicAdvisorBetaHeaderPrefix,
	AnthropicCacheDiagnosisBetaHeaderPrefix,
	AnthropicServerSideFallbackBetaHeaderPrefix,
	AnthropicFallbackCreditBetaHeaderPrefix,
	AnthropicMidConversationToolChangesBetaHeaderPrefix,
	AnthropicMidConversationOutputConfigBetaHeaderPrefix,
	AnthropicInlineToolsBetaHeaderPrefix,
	AnthropicThinkingDisplayUpdatesBetaHeaderPrefix,
	AnthropicThinkingBindingControlsBetaHeaderPrefix,
}

// stripBifrostFallbacksFromBody removes Bifrost cross-provider fallback entries
// (JSON strings) from the request-level "fallbacks" array, which Anthropic does
// not understand. Anthropic native server-side fallback entries (JSON objects)
// are kept only when the target provider supports the feature; on providers that
// don't (Bedrock incl. bedrock-mantle, Vertex, Azure) they are stripped
// fail-closed, since AddMissingBetaHeadersToContext withholds the required beta
// header there and forwarding the field alone 400s with
// "fallbacks: Extra inputs are not permitted". The field is deleted entirely
// when no entries remain.
func stripBifrostFallbacksFromBody(jsonBody []byte, provider schemas.ModelProvider) ([]byte, error) {
	fb := gjson.GetBytes(jsonBody, "fallbacks")
	if !fb.Exists() {
		return jsonBody, nil
	}
	if !fb.IsArray() {
		// Non-array "fallbacks": the string form (currently "default", Opus 5 default
		// fallback routing) is kept on providers that support server-side fallback and
		// stripped fail-closed elsewhere — mirroring the native-object gating below.
		// Any other scalar shape is dropped (upstream would reject it).
		if fb.Type == gjson.String {
			features, known := ProviderFeatures[provider]
			if !known || features.ServerSideFallback {
				return jsonBody, nil
			}
		}
		return sjson.DeleteBytes(jsonBody, "fallbacks")
	}
	// Unknown/custom providers keep native entries, mirroring the
	// "!hasProvider || feature" gating in AddMissingBetaHeadersToContext.
	features, known := ProviderFeatures[provider]
	keepNative := !known || features.ServerSideFallback
	var native [][]byte
	if keepNative {
		for _, el := range fb.Array() {
			if el.IsObject() {
				native = append(native, []byte(el.Raw))
			}
		}
	}
	if len(native) == 0 {
		return sjson.DeleteBytes(jsonBody, "fallbacks")
	}
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, n := range native {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(n)
	}
	buf.WriteByte(']')
	return sjson.SetRawBytes(jsonBody, "fallbacks", buf.Bytes())
}

// betaHeaderPrefixExists checks if any header in existing shares a known prefix with newHeader.
// Returns true if a same-prefix header is already present (passthrough wins).
// Handles comma-separated values within a single header string (per HTTP spec).
func betaHeaderPrefixExists(existing []string, newHeader string) bool {
	// Find which known prefix the new header belongs to
	var matchedPrefix string
	for _, prefix := range betaHeaderPrefixKnown {
		if strings.HasPrefix(newHeader, prefix) {
			matchedPrefix = prefix
			break
		}
	}
	match := func(candidate string) bool {
		if matchedPrefix == "" {
			return candidate == newHeader
		}
		return strings.HasPrefix(candidate, matchedPrefix)
	}
	for _, headerValue := range existing {
		for _, candidate := range strings.Split(headerValue, ",") {
			candidate = strings.TrimSpace(candidate)
			if candidate == "" {
				continue
			}
			if match(candidate) {
				return true
			}
		}
	}
	return false
}

// ToolVersionRemap defines a mapping from an unsupported tool version to a supported one.
type ToolVersionRemap struct {
	From string
	To   string
}

// providerToolVersionRemaps defines version downgrades per provider.
// When a raw request contains a tool type not supported by the target provider,
// it gets remapped to the supported version.
var providerToolVersionRemaps = map[schemas.ModelProvider][]ToolVersionRemap{
	schemas.Vertex: {
		// Vertex only supports basic web search, not dynamic filtering
		{From: string(AnthropicToolTypeWebSearch20260209), To: string(AnthropicToolTypeWebSearch20250305)},
		// Vertex AI's Anthropic surface lags Anthropic-direct on computer-use tool versions
		// — computer_20251124 not yet accepted. Downgrade to the GA tag (name is the same
		// "computer" for both, so no name rewrite needed).
		{From: string(AnthropicToolTypeComputer20251124), To: string(AnthropicToolTypeComputer20250124)},
		// Vertex does not support web fetch at all — no remap, these should error
		// Vertex does not support code execution — no remap, these should error
	},
	// Bedrock does not support web search, web fetch, or code execution at all — no remaps
	// Anthropic and Azure support all versions — no remaps needed
}

// unsupportedRawToolTypes lists tool type prefixes that should be rejected per provider
// when found in raw request bodies (no remap possible, the feature itself is unsupported).
var unsupportedRawToolTypes = map[schemas.ModelProvider][]string{
	schemas.Vertex: {
		"web_fetch_",     // No web fetch support on Vertex
		"code_execution", // No code execution on Vertex
		"advisor_",       // Advisor tool is Anthropic API only
	},
	schemas.Bedrock: {
		"web_search_",    // No web search on Bedrock
		"web_fetch_",     // No web fetch on Bedrock
		"code_execution", // No code execution on Bedrock
		"advisor_",       // Advisor tool is Anthropic API only
	},
	schemas.Azure: {
		"advisor_", // Advisor tool is Anthropic API only (Azure supports all other tools)
	},
}

// doesWebSearchOrFetchAutoInjectCodeExecution reports whether the given web search/fetch tool type
// automatically injects a code-execution beta header. Newer tool versions (2026-02-09 and later)
// require it; older ones do not. Defaults to true for unrecognized types to preserve backward compatibility.
func doesWebSearchOrFetchAutoInjectCodeExecution(toolType string) bool {
	switch toolType {
	case string(AnthropicToolTypeWebSearch20250305):
		return false
	case string(AnthropicToolTypeWebSearch20260209):
		return true
	case string(AnthropicToolTypeWebFetch20260309):
		return true
	case string(AnthropicToolTypeWebFetch20260318):
		return true
	case string(AnthropicToolTypeWebFetch20250910):
		return false
	case string(AnthropicToolTypeWebFetch20260209):
		return true
	}

	// Keeping it for backward compatibility as this always used to be true
	return true
}

// resolveAnthropicProgrammaticCaller decides what OpenAI's "programmatic" caller becomes for this request.
func resolveAnthropicProgrammaticCaller(declaredVersion string, hasCodeExecutionTool bool) (caller string, emitVersion string) {
	switch AnthropicToolType(declaredVersion) {
	case AnthropicToolTypeCodeExecution, AnthropicToolTypeCodeExecution20260120, AnthropicToolTypeCodeExecution20260521:
		return declaredVersion, ""
	case AnthropicToolTypeCodeExecution20250522:
		// Legacy Python-only: allowed_callers rejects it, and naming any other version
		// makes the auto-injected code_execution tool collide with the declared one.
		return "", ""
	}
	if hasCodeExecutionTool {
		if declaredVersion != "" {
			return declaredVersion, ""
		}
		// A version-less code_interpreter (the OpenAI shape) would default to
		// code_execution_20250825, which has no programmatic tool calling — emit
		// 20260120 instead so the caller restriction is reachable.
		return string(AnthropicToolTypeCodeExecution20260120), string(AnthropicToolTypeCodeExecution20260120)
	}
	// No code execution tool declared: Anthropic auto-injects the version named here.
	return string(AnthropicToolTypeCodeExecution20260120), ""
}

// anthropicAllowedCallers rewrites OpenAI's "programmatic" caller into Anthropic's
// versioned vocabulary, dropping it when the request's code execution version has no
// caller value. Anthropic's own values pass through untouched.
func anthropicAllowedCallers(callers []string, programmaticCaller string) []string {
	if len(callers) == 0 {
		return callers
	}
	mapped := make([]string, 0, len(callers))
	seen := make(map[string]bool, len(callers))
	for _, caller := range callers {
		if caller == schemas.ResponsesToolCallerProgrammatic {
			if programmaticCaller == "" {
				continue
			}
			caller = programmaticCaller
		}
		if seen[caller] {
			continue
		}
		seen[caller] = true
		mapped = append(mapped, caller)
	}
	if len(mapped) == 0 {
		return nil
	}
	return mapped
}

// declaredChatCodeExecutionVersion is declaredCodeExecutionVersion for the Chat
// shape, where the code execution tool carries its version in Type.
func declaredChatCodeExecutionVersion(tools []schemas.ChatTool) (string, bool) {
	for _, tool := range tools {
		if strings.HasPrefix(string(tool.Type), string(AnthropicToolNameCodeExecution)+"_") {
			return string(tool.Type), true
		}
	}
	return "", false
}

// hasProgrammaticCaller reports whether any caller list asks for OpenAI's
// "programmatic" context, which is the only value needing translation.
func hasProgrammaticCaller(callers []string) bool {
	for _, caller := range callers {
		if caller == schemas.ResponsesToolCallerProgrammatic {
			return true
		}
	}
	return false
}

// StripEmptyThinkingBlocks removes unsigned thinking content blocks, which
// Anthropic would reject. An empty signature means the block came from a
// non-Anthropic upstream (OpenAI never emits signatures; Anthropic always does),
// so it is unsafe to replay to Anthropic. keepUnsigned keeps unsigned blocks that
// carry thinking text, for upstreams that never sign their own thinking (vLLM,
// SGLang); unsigned blocks with empty thinking are always stripped.
//
// Signed blocks are kept even with empty thinking: thinking.display "omitted"
// (the default on Opus 4.7+ and Claude 5.x) returns "thinking": "" with the
// reasoning only in the signature, and Anthropic expects those blocks replayed
// unchanged. The "thinking" field must be a JSON string. Missing fields (such
// as with a Gemini thought signature) and non-string values are stripped.
//
// The predicate must stay scoped to "thinking" blocks: "redacted_thinking"
// blocks carry only an encrypted "data" payload (no thinking or signature
// fields) and must be replayed to Anthropic untouched.
// Deleting blocks one at a time is quadratic: sjson reserialises the entire request
// body on every DeleteJSONField call, so stripping N blocks from an S-byte body costs
// N*S. Long agentic conversations carry hundreds of unsigned thinking blocks in a
// multi-megabyte body, which made this the single largest allocator in the gateway
// (23.7% of all bytes allocated, measured in production). Instead: scan once, then
// rewrite each affected message once and the messages array once.
// Pinned by TestStripEmptyThinkingBlocks_AllocationScaling.
func StripEmptyThinkingBlocks(jsonBody []byte, keepUnsigned bool) ([]byte, error) {
	messagesResult := providerUtils.GetJSONField(jsonBody, "messages")
	if !messagesResult.Exists() || !messagesResult.IsArray() {
		return jsonBody, nil
	}
	messages := messagesResult.Array()

	// Pass 1: find the messages that need rewriting and the blocks each one keeps.
	// Requests with nothing to strip are the common case and return the original
	// bytes untouched, so they never pay for a copy.
	keptByMessage := make(map[int][]gjson.Result)
	for mi, msg := range messages {
		contentResult := msg.Get("content")
		if !contentResult.Exists() || !contentResult.IsArray() {
			continue
		}
		blocks := contentResult.Array()
		stripped := false
		kept := make([]gjson.Result, 0, len(blocks))
		for _, block := range blocks {
			if block.Get("type").String() == "thinking" {
				thinking := block.Get("thinking")
				if thinking.Type != gjson.String ||
					(block.Get("signature").String() == "" && (thinking.Str == "" || !keepUnsigned)) {
					stripped = true
					continue
				}
			}
			kept = append(kept, block)
		}
		if stripped {
			keptByMessage[mi] = kept
		}
	}
	if len(keptByMessage) == 0 {
		return jsonBody, nil
	}

	// Pass 2: rebuild the messages array once. Untouched messages are copied verbatim
	// from their raw slice, so field order (and therefore prompt-cache byte stability)
	// is preserved exactly as the per-block delete preserved it.
	var rebuilt bytes.Buffer
	rebuilt.Grow(len(jsonBody))
	rebuilt.WriteByte('[')
	for mi, msg := range messages {
		if mi > 0 {
			rebuilt.WriteByte(',')
		}
		kept, needsRewrite := keptByMessage[mi]
		if !needsRewrite {
			rebuilt.WriteString(msg.Raw)
			continue
		}
		rewritten, err := providerUtils.SetRawJSONField([]byte(msg.Raw), "content", rawJSONArray(kept))
		if err != nil {
			return nil, fmt.Errorf("failed to strip empty thinking blocks from messages.%d: %w", mi, err)
		}
		rebuilt.Write(rewritten)
	}
	rebuilt.WriteByte(']')

	jsonBody, err := providerUtils.SetRawJSONField(jsonBody, "messages", rebuilt.Bytes())
	if err != nil {
		return nil, fmt.Errorf("failed to strip empty thinking blocks: %w", err)
	}
	return jsonBody, nil
}

// rawJSONArray concatenates the raw JSON of each result into a single array, without
// reparsing or re-encoding any of them.
func rawJSONArray(results []gjson.Result) []byte {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, r := range results {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString(r.Raw)
	}
	buf.WriteByte(']')
	return buf.Bytes()
}

// rawJSONArrayOf is rawJSONArray for values that have already been edited, so they
// are held as bytes rather than as gjson results pointing into the original body.
func rawJSONArrayOf(parts [][]byte) []byte {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, p := range parts {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(p)
	}
	buf.WriteByte(']')
	return buf.Bytes()
}

// StripAutoInjectableTools removes code_execution tools from the raw JSON body's tools array
// when web_search or web_fetch tools are also present. The Anthropic API auto-injects
// code_execution when web_search_20260209 or web_fetch_20260209 is included in the request,
// and returns an error if code_execution is also explicitly included.
// This function strips code_execution only in that case to prevent the
// "Auto-injecting tools would conflict" error.
func StripAutoInjectableTools(jsonBody []byte) ([]byte, error) {
	toolsResult := providerUtils.GetJSONField(jsonBody, "tools")
	if !toolsResult.Exists() || !toolsResult.IsArray() {
		return jsonBody, nil
	}

	tools := toolsResult.Array()
	if len(tools) == 0 {
		return jsonBody, nil
	}

	// Check if web_search or web_fetch is present — only then does Anthropic
	// auto-inject code_execution, causing a conflict if it's also explicit.
	hasWebSearchOrFetchWithAutoInjectableCodeExecution := false
	for _, tool := range tools {
		toolType := tool.Get("type").String()
		if strings.HasPrefix(toolType, "web_search_") || strings.HasPrefix(toolType, "web_fetch_") {
			hasWebSearchOrFetchWithAutoInjectableCodeExecution = doesWebSearchOrFetchAutoInjectCodeExecution(toolType)
			break
		}
	}

	if !hasWebSearchOrFetchWithAutoInjectableCodeExecution {
		return jsonBody, nil
	}

	// Collect indices of code_execution tools to strip
	var indicesToStrip []int
	for i, tool := range tools {
		toolType := tool.Get("type").String()
		if strings.HasPrefix(toolType, "code_execution") {
			indicesToStrip = append(indicesToStrip, i)
		}
	}

	if len(indicesToStrip) == 0 {
		return jsonBody, nil
	}

	// If all tools would be stripped, remove the tools key entirely
	if len(indicesToStrip) == len(tools) {
		return providerUtils.DeleteJSONField(jsonBody, "tools")
	}

	// Rebuild the tools array in one pass. Deleting index by index would call
	// sjson once per stripped tool, and each of those reserialises the entire
	// request body, making this O(tools × body).
	// Pinned by TestStripAutoInjectableTools_AllocationScaling.
	strip := make(map[int]bool, len(indicesToStrip))
	for _, i := range indicesToStrip {
		strip[i] = true
	}
	kept := make([]gjson.Result, 0, len(tools)-len(indicesToStrip))
	for i, tool := range tools {
		if !strip[i] {
			kept = append(kept, tool)
		}
	}

	jsonBody, err := providerUtils.SetRawJSONField(jsonBody, "tools", rawJSONArray(kept))
	if err != nil {
		return nil, fmt.Errorf("failed to strip auto-injectable tools: %w", err)
	}
	return jsonBody, nil
}

// RemapRawToolVersionsForProvider inspects tools in a raw JSON body and remaps
// unsupported tool versions to supported ones for the target provider, and
// normalizes computer-use / text-editor / bash tool {type, name} pairs to match
// the model's required generation. Returns an error if a tool type is
// fundamentally unsupported (no remap possible).
//
// model is the request's "model" field; it drives ComputerUseGeneration so that
// (e.g.) a request pairing claude-sonnet-4-6 with text_editor_20250124 gets
// rewritten to text_editor_20250728 + str_replace_based_edit_tool before
// hitting Anthropic's strict Pydantic validator.
func RemapRawToolVersionsForProvider(jsonBody []byte, provider schemas.ModelProvider, model string) ([]byte, error) {
	toolsResult := providerUtils.GetJSONField(jsonBody, "tools")
	if !toolsResult.Exists() || !toolsResult.IsArray() {
		return jsonBody, nil
	}

	// Fall back to body-embedded model when caller didn't pass one. Mirrors
	// the same fallback in StripUnsupportedFieldsFromRawBody so both helpers
	// pick the same generation when invoked without an explicit model.
	if model == "" {
		if modelResult := providerUtils.GetJSONField(jsonBody, "model"); modelResult.Exists() {
			model = modelResult.String()
		}
	}

	var err error
	tools := toolsResult.Array()

	// Check for unsupported types first
	if prefixes, ok := unsupportedRawToolTypes[provider]; ok {
		for _, tool := range tools {
			toolType := tool.Get("type").String()
			for _, prefix := range prefixes {
				if strings.HasPrefix(toolType, prefix) {
					return nil, fmt.Errorf("tool type '%s' is not supported by provider '%s'", toolType, provider)
				}
			}
		}
	}

	// Normalize computer-use / text-editor / bash tools to the canonical
	// (type, name) pair for the model's generation. Runs before
	// providerToolVersionRemaps so downgrades still work for non-Anthropic
	// providers that share the schema.
	caps := schemas.ResolveModelCaps(provider, model)
	computerGeneration := ComputerUseGeneration(caps)
	textEditorGeneration := TextEditorGeneration(caps)
	// Edits are applied to each tool's own JSON and the array is written back once.
	// Writing tools.<i>.type through the whole body would reserialise the entire
	// request per tool, making this O(tools × body).
	// Pinned by TestRemapRawToolVersionsForProvider_AllocationScaling.
	normalized := make([][]byte, len(tools))
	dropped := make([]bool, len(tools))
	anyNormalized := false
	for i, tool := range tools {
		normalized[i] = []byte(tool.Raw)
		toolType := tool.Get("type").String()
		baseTool := computerUseBaseTool(toolType)
		if baseTool == "" {
			continue
		}
		generation := computerGeneration
		if baseTool == "text_editor" {
			generation = textEditorGeneration
		}
		wantType, wantName := NormalizedToolSpec(generation, baseTool)
		if wantType == "" {
			continue
		}
		// The caller already sent a form this pair accepts, so leave it alone.
		// Normalizing it into the generation's dated tool would strip the toolset
		// the model supports and lose its member-call shape.
		if toolType == string(AnthropicToolTypeComputerToolset20260801) && AcceptsComputerToolset(caps) {
			continue
		}
		// A dated computer tool validates display_*_px as >= 1 and requires a name;
		// a toolset entry has neither, by design. Rewriting its type would emit an
		// entry the API rejects outright, so drop it the way any unsupported tool is
		// dropped. Scoped to the computer family: text_editor and bash carry no
		// geometry and are valid without it.
		if baseTool == "computer" && wantName != "" {
			width := providerUtils.GetJSONField(normalized[i], "display_width_px")
			height := providerUtils.GetJSONField(normalized[i], "display_height_px")
			if !width.Exists() || !height.Exists() || width.Int() <= 0 || height.Int() <= 0 {
				dropped[i] = true
				anyNormalized = true
				continue
			}
		}
		if toolType != wantType {
			normalized[i], err = providerUtils.SetJSONField(normalized[i], "type", wantType)
			if err != nil {
				return nil, fmt.Errorf("failed to normalize tool type: %w", err)
			}
			anyNormalized = true
		}
		if wantName == "" {
			// Toolset form: name and the display_* geometry are rejected outright,
			// so a dated entry being upgraded has to shed them.
			for _, field := range []string{"name", "display_width_px", "display_height_px", "display_number", "enable_zoom"} {
				if !providerUtils.JSONFieldExists(normalized[i], field) {
					continue
				}
				normalized[i], err = providerUtils.DeleteJSONField(normalized[i], field)
				if err != nil {
					return nil, fmt.Errorf("failed to strip %s for toolset: %w", field, err)
				}
				anyNormalized = true
			}
			continue
		}
		// Only set name if the tool has one (custom tools use input_schema; computer-use family always has a name).
		if existingName := tool.Get("name").String(); existingName != "" && existingName != wantName {
			normalized[i], err = providerUtils.SetJSONField(normalized[i], "name", wantName)
			if err != nil {
				return nil, fmt.Errorf("failed to normalize tool name: %w", err)
			}
			anyNormalized = true
		}
	}
	if anyNormalized {
		kept := normalized[:0:0]
		for i, tool := range normalized {
			if !dropped[i] {
				kept = append(kept, tool)
			}
		}
		jsonBody, err = providerUtils.SetRawJSONField(jsonBody, "tools", rawJSONArrayOf(kept))
		if err != nil {
			return nil, fmt.Errorf("failed to normalize tool versions: %w", err)
		}
	}

	// Apply provider-specific version remaps (e.g. web_search downgrades for non-Anthropic providers)
	remaps, ok := providerToolVersionRemaps[provider]
	if !ok {
		return jsonBody, nil
	}

	// Re-fetch tools array since the normalization above may have rewritten it.
	// Same single-write treatment: edit each tool's own JSON, then one array write.
	tools = providerUtils.GetJSONField(jsonBody, "tools").Array()
	remapped := make([][]byte, len(tools))
	anyRemapped := false
	for i, tool := range tools {
		remapped[i] = []byte(tool.Raw)
		toolType := tool.Get("type").String()
		for _, remap := range remaps {
			if toolType == remap.From {
				remapped[i], err = providerUtils.SetJSONField(remapped[i], "type", remap.To)
				if err != nil {
					return nil, fmt.Errorf("failed to remap tool type: %w", err)
				}
				anyRemapped = true
				break
			}
		}
	}
	if anyRemapped {
		jsonBody, err = providerUtils.SetRawJSONField(jsonBody, "tools", rawJSONArrayOf(remapped))
		if err != nil {
			return nil, fmt.Errorf("failed to remap tool versions: %w", err)
		}
	}

	return jsonBody, nil
}

// betaHeaderPrefixToFeature maps each known beta header prefix to a function that checks
// whether the feature is supported by the provider's default feature set.
var betaHeaderPrefixToFeature = map[string]func(ProviderFeatureSupport) bool{
	AnthropicDangerousToolUseBetaHeaderPrefix:   func(f ProviderFeatureSupport) bool { return f.Safeguards },
	AnthropicAutoModeClassifierBetaHeaderPrefix: func(f ProviderFeatureSupport) bool { return f.Safeguards },
	"computer-use-": func(f ProviderFeatureSupport) bool { return f.ComputerUse },
	AnthropicStructuredOutputsBetaHeaderPrefix:  func(f ProviderFeatureSupport) bool { return f.StructuredOutputs },
	AnthropicMCPClientBetaHeaderPrefix:          func(f ProviderFeatureSupport) bool { return f.MCP },
	AnthropicPromptCachingScopeBetaHeaderPrefix: func(f ProviderFeatureSupport) bool { return f.PromptCachingScope },
	"compact-":                                   func(f ProviderFeatureSupport) bool { return f.Compaction },
	"context-management-":                        func(f ProviderFeatureSupport) bool { return f.ContextEditing },
	"files-api-":                                 func(f ProviderFeatureSupport) bool { return f.FilesAPI },
	AnthropicAdvancedToolUseBetaHeaderPrefix:     func(f ProviderFeatureSupport) bool { return f.AdvancedToolUse },
	AnthropicToolSearchBetaHeaderPrefix:          func(f ProviderFeatureSupport) bool { return f.ToolSearch && !f.ToolSearchHeaderless },
	AnthropicToolExamplesBetaHeaderPrefix:        func(f ProviderFeatureSupport) bool { return f.InputExamples },
	AnthropicInterleavedThinkingBetaHeaderPrefix: func(f ProviderFeatureSupport) bool { return f.InterleavedThinking },
	AnthropicSkillsBetaHeaderPrefix:              func(f ProviderFeatureSupport) bool { return f.Skills },
	AnthropicContext1MBetaHeaderPrefix:           func(f ProviderFeatureSupport) bool { return f.Context1M },
	AnthropicFastModeBetaHeaderPrefix:            func(f ProviderFeatureSupport) bool { return f.FastMode && !f.FastModeHeaderless },
	AnthropicRedactThinkingBetaHeaderPrefix:      func(f ProviderFeatureSupport) bool { return f.RedactThinking },
	AnthropicTaskBudgetsBetaHeaderPrefix:         func(f ProviderFeatureSupport) bool { return f.TaskBudgets },
	AnthropicEagerInputStreamingBetaHeaderPrefix: func(f ProviderFeatureSupport) bool { return f.EagerInputStreaming },
	AnthropicAdvisorBetaHeaderPrefix:             func(f ProviderFeatureSupport) bool { return f.AdvisorTool },
	AnthropicCacheDiagnosisBetaHeaderPrefix:      func(f ProviderFeatureSupport) bool { return f.Diagnostics },
	AnthropicServerSideFallbackBetaHeaderPrefix:  func(f ProviderFeatureSupport) bool { return f.ServerSideFallback },
	AnthropicFallbackCreditBetaHeaderPrefix:      func(f ProviderFeatureSupport) bool { return f.FallbackCredit },
	// Long key kept in its own group so gofmt doesn't realign the block above.
	AnthropicMidConversationToolChangesBetaHeaderPrefix:  func(f ProviderFeatureSupport) bool { return f.MidConvToolChanges },
	AnthropicMidConversationOutputConfigBetaHeaderPrefix: func(f ProviderFeatureSupport) bool { return f.MidConvOutputConfig },
	AnthropicInlineToolsBetaHeaderPrefix:                 func(f ProviderFeatureSupport) bool { return f.MidConvToolChanges },
	AnthropicThinkingDisplayUpdatesBetaHeaderPrefix:      func(f ProviderFeatureSupport) bool { return f.ThinkingDisplayUpdates },
	AnthropicThinkingBindingControlsBetaHeaderPrefix:     func(f ProviderFeatureSupport) bool { return f.ThinkingBinding },
}

// MergeBetaHeaders collects anthropic-beta values from provider ExtraHeaders and
// per-request context headers, deduplicating them.
func MergeBetaHeaders(ctx context.Context, providerExtraHeaders map[string]schemas.SecretVar) []string {
	seen := make(map[string]bool)
	var all []string
	add := func(v string) {
		for part := range strings.SplitSeq(v, ",") {
			if t := strings.TrimSpace(part); t != "" && !seen[t] {
				seen[t] = true
				all = append(all, t)
			}
		}
	}
	for k, v := range providerExtraHeaders {
		if strings.EqualFold(k, AnthropicBetaHeader) && v.GetValue() != "" {
			add(v.GetValue())
		}
	}

	for _, key := range []schemas.BifrostContextKey{
		schemas.BifrostContextKeyExtraHeaders,
		schemas.BifrostContextKeyPassthroughHeaders,
	} {
		ctxHeaders, ok := ctx.Value(key).(map[string][]string)
		if !ok {
			continue
		}
		for k, vals := range ctxHeaders {
			if !strings.EqualFold(k, AnthropicBetaHeader) {
				continue
			}
			for _, v := range vals {
				add(v)
			}
		}
	}
	return all
}

// clampToModelOutputCeiling lowers maxTokens to the target model's max_output_tokens: the datasheet row, else the static Claude table.
func clampToModelOutputCeiling(caps schemas.ModelCaps, maxTokens int) int {
	if ceiling := caps.MaxOutputTokens(providerUtils.KnownClaudeMaxOutputTokens(caps.Model())); ceiling > 0 && maxTokens > ceiling {
		return ceiling
	}
	return maxTokens
}

// FilterBetaHeadersForProvider validates that all beta headers are supported by the given provider.
// Returns an error if a known beta header is not supported by the provider.
// Unknown headers are forwarded only to Anthropic; for other providers they are silently dropped.
// If overrides is non-nil, its entries (keyed by prefix) take precedence over the hardcoded defaults.
func FilterBetaHeadersForProvider(headers []string, provider schemas.ModelProvider, overrides ...map[string]bool) []string {
	features, hasProvider := ProviderFeatures[provider]
	if !hasProvider {
		// Unknown provider — allow all headers (safe default for custom providers)
		return headers
	}

	var overrideMap map[string]bool
	if len(overrides) > 0 {
		overrideMap = overrides[0]
	}

	filtered := make([]string, 0, len(headers))
	for _, h := range headers {
		for token := range strings.SplitSeq(h, ",") {
			token = strings.TrimSpace(token)

			if token == "" {
				continue
			}

			// Find which known prefix this token matches
			var matchedPrefix string
			for _, prefix := range betaHeaderPrefixKnown {
				if strings.HasPrefix(token, prefix) {
					matchedPrefix = prefix
					break
				}
			}

			if matchedPrefix == "" {
				// Check if any custom override prefix matches this unknown header
				if overrideMap != nil {
					matched := false
					for prefix, allowed := range overrideMap {
						if strings.HasPrefix(token, prefix) {
							if allowed {
								filtered = append(filtered, token)
							}
							// If not allowed, silently drop — custom overrides are user preferences,
							// not hard incompatibilities that should break the request.
							matched = true
							break
						}
					}
					if matched {
						continue
					}
				}
				// No override match — forward only to Anthropic API for forward compatibility.
				// Non-Anthropic providers reject unrecognized headers, so drop unknown ones.
				if provider == schemas.Anthropic {
					filtered = append(filtered, token)
				}
				continue
			}

			// Check override first, then fall back to hardcoded feature support
			supported := false
			if overrideMap != nil {
				if override, hasOverride := overrideMap[matchedPrefix]; hasOverride {
					supported = override
				} else if featureCheck, ok := betaHeaderPrefixToFeature[matchedPrefix]; ok {
					supported = featureCheck(features)
				}
			} else if featureCheck, ok := betaHeaderPrefixToFeature[matchedPrefix]; ok {
				supported = featureCheck(features)
			}

			if !supported {
				continue
			}
			filtered = append(filtered, token)
		}
	}
	return filtered
}

// appendUniqueHeader adds a header to the slice if not already present
func appendUniqueHeader(slice []string, item string) []string {
	if slices.Contains(slice, item) {
		return slice
	}
	return append(slice, item)
}

// appendBetaHeader appends a beta header to the request, preserving any existing beta headers
func appendBetaHeader(req *fasthttp.Request, betaHeader string) {
	existing := string(req.Header.Peek(AnthropicBetaHeader))
	if existing == "" {
		req.Header.Set(AnthropicBetaHeader, betaHeader)
		return
	}
	// Check if header already present
	for _, h := range strings.Split(existing, ",") {
		if strings.TrimSpace(h) == betaHeader {
			return
		}
	}
	req.Header.Set(AnthropicBetaHeader, existing+","+betaHeader)
}

// convertChatResponseFormatToTool converts a response_format config to an Anthropic tool for structured output
// This is used when the provider is Vertex, which doesn't support native structured outputs
func convertChatResponseFormatToTool(ctx *schemas.BifrostContext, params *schemas.ChatParameters) *AnthropicTool {
	if params == nil || params.ResponseFormat == nil {
		return nil
	}

	// ResponseFormat is stored as interface{}, need to parse it
	rf, ok := schemas.ParseChatResponseFormat(params.ResponseFormat)
	if !ok || rf.Type != "json_schema" || !rf.HasJSONSchema() {
		return nil
	}

	// Extract name and schema
	toolName, ok := rf.Name()
	if !ok || toolName == "" {
		toolName = "json_response"
	}

	schemaOrdered, ok := rf.SchemaMap()
	if !ok {
		return nil
	}
	schemaObj := schemaOrdered.ToMap() // shallow: nested OrderedMap values keep their order

	// Extract description from schema if available
	description := "Returns structured JSON output"
	if desc, ok := schemaObj["description"].(string); ok && desc != "" {
		description = desc
	}

	// Set bifrost context key structured output tool name
	toolName = fmt.Sprintf("bf_so_%s", toolName)
	ctx.SetValue(schemas.BifrostContextKeyStructuredOutputToolName, toolName)

	// Create the Anthropic tool
	normalizedSchema := normalizeSchemaForAnthropic(schemaObj)
	schemaParams := convertMapToToolFunctionParameters(normalizedSchema)

	return &AnthropicTool{
		Name:        toolName,
		Description: schemas.Ptr(description),
		InputSchema: schemaParams,
	}
}

// responsesInputHasCitations reports whether any input file block enables citations.
func responsesInputHasCitations(input []schemas.ResponsesMessage) bool {
	for _, message := range input {
		if message.Content == nil {
			continue
		}
		for _, block := range message.Content.ContentBlocks {
			if block.Type == schemas.ResponsesInputMessageContentBlockTypeFile &&
				block.Citations != nil &&
				block.Citations.Enabled != nil &&
				*block.Citations.Enabled {
				return true
			}
		}
	}
	return false
}

// convertResponsesTextFormatToTool converts a text config to an Anthropic tool for structured output
// This is used when the provider is Vertex, which doesn't support native structured outputs
func convertResponsesTextFormatToTool(ctx *schemas.BifrostContext, textConfig *schemas.ResponsesTextConfig) (*AnthropicTool, error) {
	if textConfig == nil || textConfig.Format == nil {
		return nil, nil
	}

	format := textConfig.Format
	if format.Type != "json_schema" {
		return nil, nil
	}

	if format.JSONSchema == nil {
		return nil, nil // Schema is required for tooling
	}

	var schemaParams *schemas.ToolFunctionParameters
	composite, acceptAll, err := format.JSONSchema.CompositeSchema()
	if err != nil {
		return nil, err
	}
	switch {
	case composite != nil:
		// Wrapped composite schema: normalize and convert it, mirroring the
		// chat-path synthetic tool conversion.
		schemaParams = convertMapToToolFunctionParameters(normalizeSchemaForAnthropic(composite.ToMap()))
	case acceptAll:
		// Boolean schema `true` accepts any value. Tool input_schema must be a
		// JSON Schema object, so the widest representable form is an
		// unconstrained object.
		schemaParams = &schemas.ToolFunctionParameters{Type: "object"}
	default:
		schemaParams = convertJSONSchemaToToolParameters(format.JSONSchema)
	}

	toolName := "json_response"
	if format.Name != nil && strings.TrimSpace(*format.Name) != "" {
		toolName = strings.TrimSpace(*format.Name)
	}

	description := "Returns structured JSON output"
	if format.JSONSchema.Description != nil {
		description = *format.JSONSchema.Description
	}

	toolName = fmt.Sprintf("bf_so_%s", toolName)
	ctx.SetValue(schemas.BifrostContextKeyStructuredOutputToolName, toolName)

	return &AnthropicTool{
		Name:        toolName,
		Description: schemas.Ptr(description),
		InputSchema: schemaParams,
	}, nil
}

// convertJSONSchemaToToolParameters directly converts ResponsesTextConfigFormatJSONSchema to ToolFunctionParameters
func convertJSONSchemaToToolParameters(schema *schemas.ResponsesTextConfigFormatJSONSchema) *schemas.ToolFunctionParameters {
	if schema == nil {
		return nil
	}

	// Default type to "object" if not specified
	schemaType := "object"
	if schema.Type != nil {
		schemaType = *schema.Type
	}

	params := &schemas.ToolFunctionParameters{
		Type:                 schemaType,
		Description:          schema.Description,
		Required:             schema.Required,
		Enum:                 schema.Enum,
		Ref:                  schema.Ref,
		MinItems:             schema.MinItems,
		MaxItems:             schema.MaxItems,
		Format:               schema.Format,
		Pattern:              schema.Pattern,
		MinLength:            schema.MinLength,
		MaxLength:            schema.MaxLength,
		Minimum:              schema.Minimum,
		Maximum:              schema.Maximum,
		Title:                schema.Title,
		Default:              schema.Default,
		Nullable:             schema.Nullable,
		AdditionalProperties: schema.AdditionalProperties,
	}

	// Convert map[string]any to OrderedMap for Properties
	if schema.Properties != nil {
		if orderedMap, ok := schemas.SafeExtractOrderedMap(*schema.Properties); ok {
			params.Properties = orderedMap
		}
	}

	// Convert map[string]any to OrderedMap for Defs
	if schema.Defs != nil {
		if orderedMap, ok := schemas.SafeExtractOrderedMap(*schema.Defs); ok {
			params.Defs = orderedMap
		}
	}

	// Convert map[string]any to OrderedMap for Definitions
	if schema.Definitions != nil {
		if orderedMap, ok := schemas.SafeExtractOrderedMap(*schema.Definitions); ok {
			params.Definitions = orderedMap
		}
	}

	// Convert map[string]any to OrderedMap for Items
	if schema.Items != nil {
		if orderedMap, ok := schemas.SafeExtractOrderedMap(*schema.Items); ok {
			params.Items = orderedMap
		}
	}

	// Convert []map[string]any to []OrderedMap for composition fields
	if len(schema.AnyOf) > 0 {
		params.AnyOf = make([]schemas.OrderedMap, 0, len(schema.AnyOf))
		for _, item := range schema.AnyOf {
			if orderedMap, ok := schemas.SafeExtractOrderedMap(item); ok {
				params.AnyOf = append(params.AnyOf, *orderedMap)
			}
		}
	}

	if len(schema.OneOf) > 0 {
		params.OneOf = make([]schemas.OrderedMap, 0, len(schema.OneOf))
		for _, item := range schema.OneOf {
			if orderedMap, ok := schemas.SafeExtractOrderedMap(item); ok {
				params.OneOf = append(params.OneOf, *orderedMap)
			}
		}
	}

	if len(schema.AllOf) > 0 {
		params.AllOf = make([]schemas.OrderedMap, 0, len(schema.AllOf))
		for _, item := range schema.AllOf {
			if orderedMap, ok := schemas.SafeExtractOrderedMap(item); ok {
				params.AllOf = append(params.AllOf, *orderedMap)
			}
		}
	}

	return params
}

// convertMapToToolFunctionParameters converts a map to ToolFunctionParameters
func convertMapToToolFunctionParameters(m map[string]interface{}) *schemas.ToolFunctionParameters {
	params := &schemas.ToolFunctionParameters{}

	if typeVal, ok := m["type"].(string); ok {
		params.Type = typeVal
	}
	if desc, ok := m["description"].(string); ok {
		params.Description = &desc
	}
	if props, ok := schemas.SafeExtractOrderedMap(m["properties"]); ok {
		params.Properties = props
	}
	if req, ok := m["required"].([]interface{}); ok {
		required := make([]string, 0, len(req))
		for _, r := range req {
			if str, ok := r.(string); ok {
				required = append(required, str)
			}
		}
		params.Required = required
	}
	if addProps, ok := m["additionalProperties"]; ok {
		if addPropsBool, ok := addProps.(bool); ok {
			params.AdditionalProperties = &schemas.AdditionalPropertiesStruct{
				AdditionalPropertiesBool: &addPropsBool,
			}
		} else if addPropsMap, ok := schemas.SafeExtractOrderedMap(addProps); ok {
			params.AdditionalProperties = &schemas.AdditionalPropertiesStruct{
				AdditionalPropertiesMap: addPropsMap,
			}
		}
	}
	if defs, ok := schemas.SafeExtractOrderedMap(m["$defs"]); ok {
		params.Defs = defs
	}
	if definitions, ok := schemas.SafeExtractOrderedMap(m["definitions"]); ok {
		params.Definitions = definitions
	}
	if ref, ok := m["$ref"].(string); ok {
		params.Ref = &ref
	}
	if items, ok := schemas.SafeExtractOrderedMap(m["items"]); ok {
		params.Items = items
	}
	if minItems, ok := anthropicExtractInt64(m["minItems"]); ok {
		params.MinItems = schemas.Ptr(minItems)
	}
	if maxItems, ok := anthropicExtractInt64(m["maxItems"]); ok {
		params.MaxItems = schemas.Ptr(maxItems)
	}
	if anyOf, ok := m["anyOf"].([]interface{}); ok {
		anyOfMaps := make([]schemas.OrderedMap, 0, len(anyOf))
		for _, item := range anyOf {
			if orderedMap, ok := schemas.SafeExtractOrderedMap(item); ok {
				anyOfMaps = append(anyOfMaps, *orderedMap)
			}
		}
		if len(anyOfMaps) > 0 {
			params.AnyOf = anyOfMaps
		}
	}
	if oneOf, ok := m["oneOf"].([]interface{}); ok {
		oneOfMaps := make([]schemas.OrderedMap, 0, len(oneOf))
		for _, item := range oneOf {
			if orderedMap, ok := schemas.SafeExtractOrderedMap(item); ok {
				oneOfMaps = append(oneOfMaps, *orderedMap)
			}
		}
		if len(oneOfMaps) > 0 {
			params.OneOf = oneOfMaps
		}
	}
	if allOf, ok := m["allOf"].([]interface{}); ok {
		allOfMaps := make([]schemas.OrderedMap, 0, len(allOf))
		for _, item := range allOf {
			if orderedMap, ok := schemas.SafeExtractOrderedMap(item); ok {
				allOfMaps = append(allOfMaps, *orderedMap)
			}
		}
		if len(allOfMaps) > 0 {
			params.AllOf = allOfMaps
		}
	}
	if format, ok := m["format"].(string); ok {
		params.Format = &format
	}
	if pattern, ok := m["pattern"].(string); ok {
		params.Pattern = &pattern
	}
	if minLength, ok := anthropicExtractInt64(m["minLength"]); ok {
		params.MinLength = schemas.Ptr(minLength)
	}
	if maxLength, ok := anthropicExtractInt64(m["maxLength"]); ok {
		params.MaxLength = schemas.Ptr(maxLength)
	}
	if minimum, ok := anthropicExtractFloat64(m["minimum"]); ok {
		params.Minimum = &minimum
	}
	if maximum, ok := anthropicExtractFloat64(m["maximum"]); ok {
		params.Maximum = &maximum
	}
	if title, ok := m["title"].(string); ok {
		params.Title = &title
	}
	if enumVal, ok := m["enum"]; ok {
		switch e := enumVal.(type) {
		case []interface{}:
			enumStrs := make([]string, 0, len(e))
			for _, v := range e {
				if s, ok := v.(string); ok {
					enumStrs = append(enumStrs, s)
				}
			}
			if len(enumStrs) > 0 {
				params.Enum = enumStrs
			}
		case []string:
			if len(e) > 0 {
				params.Enum = e
			}
		}
	}
	if def, ok := m["default"]; ok {
		params.Default = def
	}
	if nullable, ok := m["nullable"].(bool); ok {
		params.Nullable = &nullable
	}

	if params.Type == "" {
		params.Type = "object"
	}

	return params
}

// ConvertAnthropicFinishReasonToBifrost converts provider finish reasons to Bifrost format
// MapAnthropicRequestServiceTierToBifrost maps Anthropic request service_tier values back to Bifrost/OpenAI values.
// Anthropic request values: "auto" or "standard_only".
func MapAnthropicRequestServiceTierToBifrost(tier string) schemas.BifrostServiceTier {
	switch tier {
	case "standard_only":
		return schemas.BifrostServiceTierDefault
	case "auto":
		return schemas.BifrostServiceTierAuto
	default:
		return schemas.BifrostServiceTierAuto
	}
}

// MapBifrostServiceTierToAnthropicRequest maps OpenAI-compatible service_tier request values to Anthropic's two allowed values.
// Anthropic only supports "auto" (use priority if available) or "standard_only" (always standard).
func MapBifrostServiceTierToAnthropicRequest(tier schemas.BifrostServiceTier) string {
	switch tier {
	case schemas.BifrostServiceTierAuto, schemas.BifrostServiceTierPriority:
		return "auto"
	case schemas.BifrostServiceTierDefault, schemas.BifrostServiceTierFlex:
		return "standard_only"
	default:
		return "auto"
	}
}

// MapAnthropicServiceTierToBifrost maps Anthropic response service_tier values to OpenAI-compatible Bifrost values.
// Anthropic response values: "standard", "priority", "batch".
func MapAnthropicServiceTierToBifrost(tier string) schemas.BifrostServiceTier {
	switch tier {
	case "standard":
		return schemas.BifrostServiceTierDefault
	case "priority":
		return schemas.BifrostServiceTierPriority
	default:
		return schemas.BifrostServiceTier(tier)
	}
}

// MapBifrostServiceTierToAnthropicResponse maps Bifrost/OpenAI response service_tier values back to Anthropic wire format.
// Used when re-encoding a Bifrost response into Anthropic format.
func MapBifrostServiceTierToAnthropicResponse(tier schemas.BifrostServiceTier) string {
	switch tier {
	case schemas.BifrostServiceTierDefault:
		return "standard"
	case schemas.BifrostServiceTierPriority:
		return "priority"
	case schemas.BifrostServiceTierAuto, schemas.BifrostServiceTierFlex:
		return "standard"
	default:
		return string(tier)
	}
}

func ConvertAnthropicFinishReasonToBifrost(providerReason AnthropicStopReason) string {
	if bifrostReason, ok := anthropicFinishReasonToBifrost[providerReason]; ok {
		return bifrostReason
	}
	return string(providerReason)
}

// ConvertBifrostFinishReasonToAnthropic converts Bifrost finish reasons to provider format.
// The result is always a stop_reason Anthropic defines (or empty for an unset reason).
// A policy block (content_filter, Bedrock's guardrail_intervened) is refusal, so a client
// on /anthropic/v1/messages, which has no guardrail header, can still tell it apart from a
// finished turn. Any other reason with no Anthropic equivalent, such as Bedrock's
// malformed_model_output, becomes end_turn instead of leaking to the client.
func ConvertBifrostFinishReasonToAnthropic(bifrostReason string) AnthropicStopReason {
	if providerReason, ok := bifrostToAnthropicFinishReason[bifrostReason]; ok {
		return providerReason
	}
	switch reason := AnthropicStopReason(bifrostReason); reason {
	case "", AnthropicStopReasonEndTurn, AnthropicStopReasonMaxTokens, AnthropicStopReasonStopSequence,
		AnthropicStopReasonToolUse, AnthropicStopReasonPauseTurn, AnthropicStopReasonRefusal,
		AnthropicStopReasonModelContextWindowExceeded, AnthropicStopReasonCompaction:
		return reason
	}
	return AnthropicStopReasonEndTurn
}

// anthropicStopReasonWithSequence restores Anthropic's stop_sequence stop reason, which
// Bifrost folds into "stop". Only a matched sequence reported by an Anthropic upstream
// upgrades end_turn; without one (e.g. an OpenAI-style "stop") end_turn is kept.
func anthropicStopReasonWithSequence(reason AnthropicStopReason, stopSequence *string) (AnthropicStopReason, *string) {
	if reason == AnthropicStopReasonEndTurn && stopSequence != nil {
		return AnthropicStopReasonStopSequence, stopSequence
	}
	return reason, nil
}

// anthropicResponsesStatus derives the Responses status and incomplete_details from a
// stop reason already converted by ConvertAnthropicFinishReasonToBifrost. refusal is a
// content-filter stop and model_context_window_exceeded a truncation; reasons with no
// Responses equivalent (pause_turn, compaction) leave the status unset.
func anthropicResponsesStatus(stopReason *string) (*string, *schemas.ResponsesResponseIncompleteDetails) {
	if stopReason == nil {
		return nil, nil
	}
	reason := *stopReason
	switch AnthropicStopReason(reason) {
	case AnthropicStopReasonRefusal:
		reason = "content_filter"
	case AnthropicStopReasonModelContextWindowExceeded:
		reason = string(schemas.BifrostFinishReasonLength)
	}
	status, details, mapped := schemas.ResponsesStatusFromFinishReason(reason)
	if !mapped {
		return nil, nil
	}
	return &status, details
}

// AnthropicStopReasonFromIncompleteDetails maps a Responses incomplete reason to the
// Anthropic stop_reason, for terminal events that carry no explicit stop reason.
func AnthropicStopReasonFromIncompleteDetails(details *schemas.ResponsesResponseIncompleteDetails) AnthropicStopReason {
	if details == nil {
		return ""
	}
	switch details.Reason {
	case schemas.ResponsesResponseIncompleteReasonMaxOutputTokens:
		return AnthropicStopReasonMaxTokens
	case schemas.ResponsesResponseIncompleteReasonContentFilter:
		return AnthropicStopReasonRefusal
	}
	return ""
}

// ConvertToAnthropicImageBlock converts a Bifrost image block to Anthropic format
// Uses the same pattern as the original buildAnthropicImageSourceMap function
func ConvertToAnthropicImageBlock(block schemas.ChatContentBlock) AnthropicContentBlock {
	imageBlock := AnthropicContentBlock{
		Type:         AnthropicContentBlockTypeImage,
		CacheControl: block.CacheControl,
		Source:       &AnthropicBlockSource{SourceObj: &AnthropicSource{}},
	}

	if block.ImageURLStruct == nil {
		return imageBlock
	}

	// Use the centralized utility functions from schemas package
	sanitizedURL, err := schemas.SanitizeImageURL(block.ImageURLStruct.URL)
	if err != nil {
		// Best-effort: treat as a regular URL without sanitization
		imageBlock.Source.SourceObj.Type = "url"
		imageBlock.Source.SourceObj.URL = &block.ImageURLStruct.URL
		return imageBlock
	}
	urlTypeInfo := schemas.ExtractURLTypeInfo(sanitizedURL)

	formattedImgContent := &AnthropicImageContent{
		Type: urlTypeInfo.Type,
	}

	if urlTypeInfo.MediaType != nil {
		formattedImgContent.MediaType = *urlTypeInfo.MediaType
	}

	if urlTypeInfo.DataURLWithoutPrefix != nil {
		formattedImgContent.URL = *urlTypeInfo.DataURLWithoutPrefix
	} else {
		formattedImgContent.URL = sanitizedURL
	}

	// Convert to Anthropic source format
	if formattedImgContent.Type == schemas.ImageContentTypeURL {
		imageBlock.Source.SourceObj.Type = "url"
		imageBlock.Source.SourceObj.URL = &formattedImgContent.URL
	} else {
		if formattedImgContent.MediaType != "" {
			imageBlock.Source.SourceObj.MediaType = &formattedImgContent.MediaType
		}
		imageBlock.Source.SourceObj.Type = "base64"
		// Use the base64 data without the data URL prefix
		if urlTypeInfo.DataURLWithoutPrefix != nil {
			imageBlock.Source.SourceObj.Data = urlTypeInfo.DataURLWithoutPrefix
		} else {
			imageBlock.Source.SourceObj.Data = &formattedImgContent.URL
		}
	}

	return imageBlock
}

// isPlainTextFileType reports whether a Bifrost file type names a plain-text document.
func isPlainTextFileType(fileType *string) bool {
	return fileType != nil && (*fileType == "text/plain" || *fileType == "txt")
}

// ConvertToAnthropicDocumentBlock converts a Bifrost file block to Anthropic document format
func ConvertToAnthropicDocumentBlock(block schemas.ChatContentBlock) AnthropicContentBlock {
	documentBlock := AnthropicContentBlock{
		Type:         AnthropicContentBlockTypeDocument,
		CacheControl: block.CacheControl,
		Source:       &AnthropicBlockSource{SourceObj: &AnthropicSource{}},
	}

	if block.Citations != nil {
		documentBlock.Citations = &AnthropicCitations{Config: block.Citations}
	}

	if block.File == nil {
		return documentBlock
	}

	file := block.File

	// Set title if provided
	if file.Filename != nil {
		documentBlock.Title = file.Filename
	}

	// file_content wins over file_id, file_data and file_url: an Anthropic document has exactly one
	// source and this converter has no error path. Bedrock rejects the same mix with a 400.
	if len(file.FileContent) > 0 {
		documentBlock.Source.SourceObj = &AnthropicSource{Type: "content", Content: file.FileContent}
		return documentBlock
	}

	// Handle uploaded file references from OpenAI-compatible file blocks.
	if file.FileID != nil && *file.FileID != "" {
		documentBlock.Source.SourceObj.Type = "file"
		documentBlock.Source.SourceObj.FileID = file.FileID
		return documentBlock
	}

	// Handle file URL
	if file.FileURL != nil && *file.FileURL != "" {
		documentBlock.Source.SourceObj.Type = "url"
		documentBlock.Source.SourceObj.URL = file.FileURL
		return documentBlock
	}

	// An empty plain-text document is valid on Anthropic's wire; keep it as a text source.
	if file.FileData != nil && *file.FileData == "" && isPlainTextFileType(file.FileType) {
		documentBlock.Source.SourceObj.Type = "text"
		documentBlock.Source.SourceObj.MediaType = schemas.Ptr("text/plain")
		documentBlock.Source.SourceObj.Data = schemas.Ptr("")
		return documentBlock
	}

	// Handle file_data (base64 encoded data)
	if file.FileData != nil && *file.FileData != "" {
		fileData := *file.FileData

		if source := inlineTextDataURL(fileData); source != nil {
			documentBlock.Source.SourceObj = source
			return documentBlock
		}

		// Check if it's plain text based on file type
		if !strings.HasPrefix(fileData, "data:") && file.FileType != nil && (*file.FileType == "text/plain" || *file.FileType == "txt") {
			documentBlock.Source.SourceObj.Type = "text"
			documentBlock.Source.SourceObj.MediaType = schemas.Ptr("text/plain")
			documentBlock.Source.SourceObj.Data = &fileData
			return documentBlock
		}

		if strings.HasPrefix(fileData, "data:") {
			urlTypeInfo := schemas.ExtractURLTypeInfo(fileData)

			if urlTypeInfo.DataURLWithoutPrefix != nil {
				// It's a data URL, extract the base64 content
				documentBlock.Source.SourceObj.Type = "base64"
				documentBlock.Source.SourceObj.Data = urlTypeInfo.DataURLWithoutPrefix

				// Set media type from data URL or file type
				if urlTypeInfo.MediaType != nil {
					documentBlock.Source.SourceObj.MediaType = urlTypeInfo.MediaType
				} else if file.FileType != nil {
					documentBlock.Source.SourceObj.MediaType = file.FileType
				}
				return documentBlock
			}
		}

		// Default to base64 for binary files
		documentBlock.Source.SourceObj.Type = "base64"
		documentBlock.Source.SourceObj.Data = &fileData

		// Set media type
		if file.FileType != nil {
			documentBlock.Source.SourceObj.MediaType = file.FileType
		} else {
			// Default to PDF if not specified
			mediaType := "application/pdf"
			documentBlock.Source.SourceObj.MediaType = &mediaType
		}
		return documentBlock
	}

	return documentBlock
}

// ConvertResponsesFileBlockToAnthropic converts a Responses file block directly to Anthropic document format
func ConvertResponsesFileBlockToAnthropic(fileBlock *schemas.ResponsesInputMessageContentBlockFile, fileID *string, cacheControl *schemas.CacheControl, citations *schemas.Citations) AnthropicContentBlock {
	documentBlock := AnthropicContentBlock{
		Type:         AnthropicContentBlockTypeDocument,
		CacheControl: cacheControl,
		Source:       &AnthropicBlockSource{SourceObj: &AnthropicSource{}},
	}

	if citations != nil {
		documentBlock.Citations = &AnthropicCitations{Config: citations}
	}

	// Set title if provided
	if fileBlock != nil && fileBlock.Filename != nil {
		documentBlock.Title = fileBlock.Filename
	}

	// file_content takes precedence over the other sources, as in ConvertToAnthropicDocumentBlock.
	if fileBlock != nil && len(fileBlock.FileContent) > 0 {
		documentBlock.Source.SourceObj = &AnthropicSource{Type: "content", Content: fileBlock.FileContent}
		return documentBlock
	}

	// Handle file_id reference
	if fileID != nil && *fileID != "" {
		documentBlock.Source.SourceObj.Type = "file"
		documentBlock.Source.SourceObj.FileID = fileID
		return documentBlock
	}

	if fileBlock == nil {
		return documentBlock
	}

	// Handle file_data (base64 encoded data or plain text)
	if fileBlock.FileData != nil && *fileBlock.FileData != "" {
		fileData := *fileBlock.FileData

		if source := inlineTextDataURL(fileData); source != nil {
			documentBlock.Source.SourceObj = source
			return documentBlock
		}

		// Check if it's plain text based on file type
		if !strings.HasPrefix(fileData, "data:") && fileBlock.FileType != nil && (*fileBlock.FileType == "text/plain" || *fileBlock.FileType == "txt") {
			documentBlock.Source.SourceObj.Type = "text"
			documentBlock.Source.SourceObj.Data = &fileData
			documentBlock.Source.SourceObj.MediaType = schemas.Ptr("text/plain")
			return documentBlock
		}

		// Check if it's a data URL (e.g., "data:application/pdf;base64,...")
		if strings.HasPrefix(fileData, "data:") {
			urlTypeInfo := schemas.ExtractURLTypeInfo(fileData)

			if urlTypeInfo.DataURLWithoutPrefix != nil {
				// It's a data URL, extract the base64 content
				documentBlock.Source.SourceObj.Type = "base64"
				documentBlock.Source.SourceObj.Data = urlTypeInfo.DataURLWithoutPrefix

				// Set media type from data URL or file type
				if urlTypeInfo.MediaType != nil {
					documentBlock.Source.SourceObj.MediaType = urlTypeInfo.MediaType
				} else if fileBlock.FileType != nil {
					documentBlock.Source.SourceObj.MediaType = fileBlock.FileType
				}
				return documentBlock
			}
		}

		// Default to base64 for binary files (raw base64 without prefix)
		documentBlock.Source.SourceObj.Type = "base64"
		documentBlock.Source.SourceObj.Data = &fileData

		// Set media type
		if fileBlock.FileType != nil {
			documentBlock.Source.SourceObj.MediaType = fileBlock.FileType
		} else {
			// Default to PDF if not specified
			mediaType := "application/pdf"
			documentBlock.Source.SourceObj.MediaType = &mediaType
		}
		return documentBlock
	}

	// Handle file URL
	if fileBlock.FileURL != nil && *fileBlock.FileURL != "" {
		documentBlock.Source.SourceObj.Type = "url"
		documentBlock.Source.SourceObj.URL = fileBlock.FileURL
		return documentBlock
	}

	// An empty plain-text document is valid on Anthropic's wire; keep it as a text source.
	if fileBlock.FileData != nil && *fileBlock.FileData == "" && isPlainTextFileType(fileBlock.FileType) {
		documentBlock.Source.SourceObj.Type = "text"
		documentBlock.Source.SourceObj.MediaType = schemas.Ptr("text/plain")
		documentBlock.Source.SourceObj.Data = schemas.Ptr("")
		return documentBlock
	}

	return documentBlock
}

func (block AnthropicContentBlock) ToBifrostContentImageBlock() schemas.ChatContentBlock {
	return schemas.ChatContentBlock{
		Type: schemas.ChatContentBlockTypeImage,
		ImageURLStruct: &schemas.ChatInputImage{
			URL: getImageURLFromBlock(block),
		},
	}
}

func getImageURLFromBlock(block AnthropicContentBlock) string {
	// Image blocks always carry object-form sources (never string form).
	if block.Source == nil || block.Source.SourceObj == nil {
		return ""
	}
	src := block.Source.SourceObj

	// Handle base64 data - convert to data URL
	if src.Data != nil {
		mime := "image/png"
		if src.MediaType != nil && *src.MediaType != "" {
			mime = *src.MediaType
		}
		return "data:" + mime + ";base64," + *src.Data
	}

	// Handle regular URLs
	if src.URL != nil {
		return *src.URL
	}

	return ""
}

// parseJSONInput returns a json.RawMessage that preserves the original key ordering
// of the JSON input. This is critical for prompt caching, which relies on exact
// byte-for-byte matching of the request prefix sent to providers.
func parseJSONInput(jsonStr string) json.RawMessage {
	if jsonStr == "" || jsonStr == "{}" {
		return json.RawMessage("{}")
	}

	// Compact removes insignificant whitespace while preserving key order.
	compacted := compactJSONBytes([]byte(jsonStr))
	if compacted != nil {
		return json.RawMessage(compacted)
	}

	// Invalid JSON as raw bytes fails the request marshal with a 500.
	// Replay {} like the chat converter and the other providers do.
	return json.RawMessage("{}")
}

// compactJSONBytes compacts JSON bytes, removing insignificant whitespace while
// preserving key ordering. Returns nil if the input is not valid JSON.
func compactJSONBytes(data []byte) []byte {
	var buf bytes.Buffer
	if err := json.Compact(&buf, data); err != nil {
		return nil
	}
	return buf.Bytes()
}

// typeSpecificSchemaKeywords lists, per JSON Schema type, the keywords that
// only apply to values of that type. When a type list such as
// ["array", "null"] is split into anyOf branches, these keywords move into the
// branch of their type: Anthropic refuses them beside anyOf ("For 'anyOf',
// 'items' is not supported"). Keywords that apply to any type (description,
// title, default, examples, ...) stay on the parent node.
var typeSpecificSchemaKeywords = map[string][]string{
	"array": {
		"items", "prefixItems", "additionalItems", "unevaluatedItems",
		"contains", "minContains", "maxContains",
		"minItems", "maxItems", "uniqueItems",
	},
	"object": {
		"properties", "required", "additionalProperties", "patternProperties",
		"unevaluatedProperties", "propertyNames",
		"minProperties", "maxProperties",
		"dependentRequired", "dependentSchemas",
	},
	"string": {
		"minLength", "maxLength", "pattern", "format",
		"contentEncoding", "contentMediaType", "contentSchema",
	},
	"number":  numericSchemaKeywords,
	"integer": numericSchemaKeywords,
}

var numericSchemaKeywords = []string{
	"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf",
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

// filterEnumValuesByType filters enum values to only include those matching the specified JSON schema type.
// This ensures that when we split multi-type fields into anyOf branches, each branch only contains
// enum values compatible with its declared type.
func filterEnumValuesByType(enumValues []interface{}, schemaType string) []interface{} {
	if len(enumValues) == 0 {
		return nil
	}

	filtered := make([]interface{}, 0, len(enumValues))
	for _, val := range enumValues {
		// Determine the actual type of the enum value
		var actualType string
		switch val.(type) {
		case string:
			actualType = "string"
		case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
			actualType = "integer"
		case float32, float64:
			// Check if it's actually an integer value in float form
			if fv, ok := val.(float64); ok && fv == float64(int64(fv)) {
				actualType = "integer"
			} else {
				actualType = "number"
			}
		case bool:
			actualType = "boolean"
		case nil:
			actualType = "null"
		default:
			// For other types (objects, arrays), include them in all branches
			filtered = append(filtered, val)
			continue
		}

		// Include the value if its type matches the schema type
		// Also handle "number" type which includes both integers and floats
		if actualType == schemaType || (schemaType == "number" && actualType == "integer") {
			filtered = append(filtered, val)
		}
	}

	return filtered
}

// NormalizeSchemaForAnthropic is the exported entry point for normalizeSchemaForAnthropic,
// used by providers (e.g. Bedrock) that share Anthropic's schema validation rules.
func NormalizeSchemaForAnthropic(schema map[string]interface{}) map[string]interface{} {
	return normalizeSchemaForAnthropic(schema)
}

// sjsonEscapeKey escapes characters that have special meaning in sjson path
// syntax. Necessary for property names that include such characters; for the
// common JSON Schema case (alphanumeric + underscore + $ + -) this is a no-op.
func sjsonEscapeKey(k string) string {
	if !strings.ContainsAny(k, `.*?#\`) {
		return k
	}
	var b strings.Builder
	b.Grow(len(k) + 2)
	for _, r := range k {
		switch r {
		case '.', '*', '?', '#', '\\':
			b.WriteRune('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// filterEnumValuesByTypeRaw is the gjson equivalent of filterEnumValuesByType.
// Object/array enum values pass through to all branches (matches the map
// version's default-case behavior).
func filterEnumValuesByTypeRaw(values []gjson.Result, schemaType string) []gjson.Result {
	if len(values) == 0 {
		return nil
	}
	out := make([]gjson.Result, 0, len(values))
	for _, v := range values {
		var actual string
		switch v.Type {
		case gjson.String:
			actual = "string"
		case gjson.Number:
			f := v.Float()
			if f == float64(int64(f)) {
				actual = "integer"
			} else {
				actual = "number"
			}
		case gjson.True, gjson.False:
			actual = "boolean"
		case gjson.Null:
			actual = "null"
		case gjson.JSON:
			out = append(out, v)
			continue
		default:
			continue
		}
		if actual == schemaType || (schemaType == "number" && actual == "integer") {
			out = append(out, v)
		}
	}
	return out
}

// typeKeywordsIntoOwnAnyOfRaw is the gjson equivalent of
// typeKeywordsIntoOwnAnyOf.
func typeKeywordsIntoOwnAnyOfRaw(node []byte, ownAnyOf gjson.Result, enumValues []gjson.Result) (branches []byte, moved []string, ok bool) {
	branches = []byte("[]")
	for i, item := range ownAnyOf.Array() {
		var branchTypes []string
		switch typeVal := item.Get("type"); {
		case typeVal.Type == gjson.String:
			branchTypes = []string{typeVal.String()}
		case typeVal.IsArray():
			for _, t := range typeVal.Array() {
				if t.Type == gjson.String {
					branchTypes = append(branchTypes, t.String())
				}
			}
		}
		if len(branchTypes) == 0 {
			return nil, nil, false
		}

		branch := []byte(item.Raw)
		for _, t := range branchTypes {
			for _, keyword := range typeSpecificSchemaKeywords[t] {
				v := gjson.GetBytes(node, keyword)
				if !v.Exists() {
					continue
				}
				moved = append(moved, keyword)
				if !item.Get(keyword).Exists() {
					branch, _ = sjson.SetRawBytes(branch, keyword, []byte(v.Raw))
				}
			}
		}
		if len(enumValues) > 0 && !item.Get("enum").Exists() {
			branchEnum := enumValues
			if len(branchTypes) == 1 {
				branchEnum = nil
				if branchTypes[0] != "null" {
					branchEnum = filterEnumValuesByTypeRaw(enumValues, branchTypes[0])
				}
			}
			if len(branchEnum) > 0 {
				enumOut := []byte("[]")
				for j, v := range branchEnum {
					enumOut, _ = sjson.SetRawBytes(enumOut, fmt.Sprintf("%d", j), []byte(v.Raw))
				}
				branch, _ = sjson.SetRawBytes(branch, "enum", enumOut)
			}
		}
		branches, _ = sjson.SetRawBytes(branches, fmt.Sprintf("%d", i), branch)
	}
	return branches, moved, true
}

// NormalizeSchemaForAnthropicRaw is the json.RawMessage equivalent of
// NormalizeSchemaForAnthropic. Operates on raw JSON bytes throughout via
// sjson/gjson; produces functionally identical output to the map-based
// version. Use this when the caller already has the schema as raw bytes
// and wants to avoid a map round-trip.
func NormalizeSchemaForAnthropicRaw(schema json.RawMessage) json.RawMessage {
	if len(schema) == 0 {
		return schema
	}
	if !gjson.ParseBytes(schema).IsObject() {
		return schema
	}

	body := append([]byte(nil), schema...)

	if typeVal := gjson.GetBytes(body, "type"); typeVal.IsArray() {
		var types []string
		for _, t := range typeVal.Array() {
			types = append(types, t.String())
		}
		nonNullTypes := make([]string, 0, len(types))
		for _, t := range types {
			if t != "null" {
				nonNullTypes = append(nonNullTypes, t)
			}
		}

		switch {
		case len(nonNullTypes) == 0:
			body, _ = sjson.SetBytes(body, "type", "null")
		case len(nonNullTypes) == 1 && len(types) == 1:
			body, _ = sjson.SetBytes(body, "type", nonNullTypes[0])
		default:
			body, _ = sjson.DeleteBytes(body, "type")

			enumVal := gjson.GetBytes(body, "enum")
			hasEnum := enumVal.Exists() && enumVal.IsArray()
			var enumArr []gjson.Result
			if hasEnum {
				enumArr = enumVal.Array()
			}

			// A node that already has an anyOf keeps it in place of the
			// branches built below. Its type-specific keywords and enum go
			// into that anyOf's branches when each of them declares a type;
			// otherwise the keywords stay on the node.
			if ownAnyOf := gjson.GetBytes(body, "anyOf"); ownAnyOf.IsArray() {
				if branches, moved, ok := typeKeywordsIntoOwnAnyOfRaw(body, ownAnyOf, enumArr); ok {
					body, _ = sjson.SetRawBytes(body, "anyOf", branches)
					for _, keyword := range moved {
						body, _ = sjson.DeleteBytes(body, keyword)
					}
				}
				body, _ = sjson.DeleteBytes(body, "enum")
				break
			}

			anyOf := []byte("[]")
			i := 0
			var moved []string
			for _, t := range nonNullTypes {
				branch := []byte(`{}`)
				branch, _ = sjson.SetBytes(branch, "type", t)
				// Type-specific keywords (items, properties, minLength, ...)
				// move into their type's branch; the anyOf pass below
				// normalizes the branch, nested schemas included.
				for _, keyword := range typeSpecificSchemaKeywords[t] {
					if v := gjson.GetBytes(body, keyword); v.Exists() {
						branch, _ = sjson.SetRawBytes(branch, keyword, []byte(v.Raw))
						moved = append(moved, keyword)
					}
				}
				if hasEnum {
					filtered := filterEnumValuesByTypeRaw(enumArr, t)
					if len(filtered) > 0 {
						enumOut := []byte("[]")
						for j, v := range filtered {
							enumOut, _ = sjson.SetRawBytes(enumOut, fmt.Sprintf("%d", j), []byte(v.Raw))
						}
						branch, _ = sjson.SetRawBytes(branch, "enum", enumOut)
					}
				}
				anyOf, _ = sjson.SetRawBytes(anyOf, fmt.Sprintf("%d", i), branch)
				i++
			}
			if len(nonNullTypes) < len(types) {
				nullBranch, _ := sjson.SetBytes([]byte(`{}`), "type", "null")
				anyOf, _ = sjson.SetRawBytes(anyOf, fmt.Sprintf("%d", i), nullBranch)
			}
			body, _ = sjson.SetRawBytes(body, "anyOf", anyOf)
			body, _ = sjson.DeleteBytes(body, "enum")
			for _, keyword := range moved {
				body, _ = sjson.DeleteBytes(body, keyword)
			}
		}
	}

	for _, key := range []string{"properties", "definitions", "$defs"} {
		val := gjson.GetBytes(body, key)
		if !val.IsObject() {
			continue
		}
		newObj := []byte("{}")
		val.ForEach(func(k, v gjson.Result) bool {
			child := []byte(v.Raw)
			if v.IsObject() {
				child = NormalizeSchemaForAnthropicRaw(child)
			}
			newObj, _ = sjson.SetRawBytes(newObj, sjsonEscapeKey(k.String()), child)
			return true
		})
		body, _ = sjson.SetRawBytes(body, sjsonEscapeKey(key), newObj)
	}

	if items := gjson.GetBytes(body, "items"); items.IsObject() {
		body, _ = sjson.SetRawBytes(body, "items", NormalizeSchemaForAnthropicRaw([]byte(items.Raw)))
	}

	for _, key := range []string{"anyOf", "oneOf", "allOf"} {
		arr := gjson.GetBytes(body, key)
		if !arr.IsArray() {
			continue
		}
		newArr := []byte("[]")
		for i, item := range arr.Array() {
			child := []byte(item.Raw)
			if item.IsObject() {
				child = NormalizeSchemaForAnthropicRaw(child)
			}
			newArr, _ = sjson.SetRawBytes(newArr, fmt.Sprintf("%d", i), child)
		}
		body, _ = sjson.SetRawBytes(body, key, newArr)
	}

	return body
}

// normalizeSchemaForAnthropic recursively normalizes a JSON schema to be compatible with Anthropic's API.
// This handles cases where:
// 1. type is an array like ["string", "null"] - converted to single type
// 2. type is an array with multiple types like ["string", "integer"] - converted to anyOf
// 3. Enums with nullable types need special handling
func normalizeSchemaForAnthropic(schema map[string]interface{}) map[string]interface{} {
	if schema == nil {
		return nil
	}

	normalized := make(map[string]interface{})
	for k, v := range schema {
		normalized[k] = v
	}

	// ownAnyOf holds the node's own anyOf branches once its type-specific
	// keywords have gone into them (see the type list split below).
	var ownAnyOf interface{}

	// Handle type field if it's an array (e.g., ["string", "null"] or ["string", "integer"])
	if typeVal, exists := normalized["type"]; exists {
		types := extractTypesFromValue(typeVal)
		if len(types) > 0 {
			nonNullTypes := make([]string, 0, len(types))
			for _, t := range types {
				if t != "null" {
					nonNullTypes = append(nonNullTypes, t)
				}
			}

			if len(nonNullTypes) == 0 {
				// Only null type
				normalized["type"] = "null"
			} else if len(nonNullTypes) == 1 && len(types) == 1 {
				// Single type, no null (e.g., ["string"])
				// Just use the single type
				normalized["type"] = nonNullTypes[0]
			} else {
				// Multiple types OR single type with null
				// Convert to anyOf structure for correctness
				// Examples: ["string", "null"], ["string", "integer"], ["string", "integer", "null"]
				delete(normalized, "type")

				// Type-specific keywords (items, properties, minLength, ...)
				// move into their type's branch. A node that already has an
				// anyOf keeps it in place of the branches built here (see the
				// composition step below). Its type-specific keywords and enum
				// go into that anyOf's branches when each of them declares a
				// type; otherwise the keywords stay on the node.
				hasOwnAnyOf := false
				switch schema["anyOf"].(type) {
				case []interface{}, []schemas.OrderedMap:
					hasOwnAnyOf = true
					if branches, moved, ok := typeKeywordsIntoOwnAnyOf(normalized, schema["anyOf"]); ok {
						ownAnyOf = branches
						for _, keyword := range moved {
							delete(normalized, keyword)
						}
					}
				}
				moveTypeKeywords := !hasOwnAnyOf

				// Build anyOf with each non-null type
				anyOfSchemas := make([]interface{}, 0, len(types))
				for _, t := range nonNullTypes {
					typeSchema := map[string]interface{}{"type": t}
					if moveTypeKeywords {
						for _, keyword := range typeSpecificSchemaKeywords[t] {
							if v, ok := normalized[keyword]; ok {
								typeSchema[keyword] = v
							}
						}
						if len(typeSchema) > 1 {
							typeSchema = normalizeSchemaForAnthropic(typeSchema)
						}
					}

					// If there's an enum, filter enum values by type for each anyOf branch
					if enumVal, hasEnum := normalized["enum"]; hasEnum {
						// Convert enum to []interface{} if it's []string or other slice type
						var enumArray []interface{}
						switch e := enumVal.(type) {
						case []interface{}:
							enumArray = e
						case []string:
							enumArray = make([]interface{}, len(e))
							for i, v := range e {
								enumArray[i] = v
							}
						default:
							// If enum is not a slice, skip filtering
							typeSchema["enum"] = enumVal
							anyOfSchemas = append(anyOfSchemas, typeSchema)
							continue
						}

						filteredEnum := filterEnumValuesByType(enumArray, t)
						if len(filteredEnum) > 0 {
							typeSchema["enum"] = filteredEnum
						}
					}

					anyOfSchemas = append(anyOfSchemas, typeSchema)
				}

				// If original had null, add it to anyOf
				if len(nonNullTypes) < len(types) {
					anyOfSchemas = append(anyOfSchemas, map[string]interface{}{"type": "null"})
				}

				normalized["anyOf"] = anyOfSchemas

				// Remove enum from top level since it's now in anyOf branches
				delete(normalized, "enum")

				// Remove the keywords copied into the branches above
				if moveTypeKeywords {
					for _, t := range nonNullTypes {
						for _, keyword := range typeSpecificSchemaKeywords[t] {
							delete(normalized, keyword)
						}
					}
				}
			}
		}
	}

	// Recursively normalize properties. Read from normalized, not schema: a
	// type list split above may have moved properties into an anyOf branch.
	switch properties := normalized["properties"].(type) {
	case map[string]interface{}:
		newProps := make(map[string]interface{})
		for key, prop := range properties {
			newProps[key] = normalizeSchemaValueForAnthropic(prop)
		}
		normalized["properties"] = newProps
	case *schemas.OrderedMap:
		newProps := schemas.NewOrderedMapWithCapacity(properties.Len())
		properties.Range(func(key string, prop interface{}) bool {
			newProps.Set(key, normalizeSchemaValueForAnthropic(prop))
			return true
		})
		normalized["properties"] = newProps
	case schemas.OrderedMap:
		newProps := schemas.NewOrderedMapWithCapacity(properties.Len())
		properties.Range(func(key string, prop interface{}) bool {
			newProps.Set(key, normalizeSchemaValueForAnthropic(prop))
			return true
		})
		normalized["properties"] = newProps
	}

	// Recursively normalize items (for arrays), unless the split above moved
	// them into an anyOf branch.
	switch items := normalized["items"].(type) {
	case map[string]interface{}, *schemas.OrderedMap, schemas.OrderedMap:
		normalized["items"] = normalizeSchemaValueForAnthropic(items)
	}

	// Recursively normalize composition fields (anyOf, oneOf, allOf), which may
	// be []interface{} (JSON-decoded) or []schemas.OrderedMap (typed struct fields).
	for _, key := range []string{"anyOf", "oneOf", "allOf"} {
		value := schema[key]
		if key == "anyOf" && ownAnyOf != nil {
			value = ownAnyOf
		}
		switch value.(type) {
		case []interface{}, []schemas.OrderedMap:
			normalized[key] = normalizeSchemaValueForAnthropic(value)
		}
	}

	// Recursively normalize definitions/defs
	switch definitions := schema["definitions"].(type) {
	case map[string]interface{}:
		newDefs := make(map[string]interface{})
		for key, def := range definitions {
			newDefs[key] = normalizeSchemaValueForAnthropic(def)
		}
		normalized["definitions"] = newDefs
	case *schemas.OrderedMap:
		newDefs := schemas.NewOrderedMapWithCapacity(definitions.Len())
		definitions.Range(func(key string, def interface{}) bool {
			newDefs.Set(key, normalizeSchemaValueForAnthropic(def))
			return true
		})
		normalized["definitions"] = newDefs
	case schemas.OrderedMap:
		newDefs := schemas.NewOrderedMapWithCapacity(definitions.Len())
		definitions.Range(func(key string, def interface{}) bool {
			newDefs.Set(key, normalizeSchemaValueForAnthropic(def))
			return true
		})
		normalized["definitions"] = newDefs
	}

	switch defs := schema["$defs"].(type) {
	case map[string]interface{}:
		newDefs := make(map[string]interface{})
		for key, def := range defs {
			newDefs[key] = normalizeSchemaValueForAnthropic(def)
		}
		normalized["$defs"] = newDefs
	case *schemas.OrderedMap:
		newDefs := schemas.NewOrderedMapWithCapacity(defs.Len())
		defs.Range(func(key string, def interface{}) bool {
			newDefs.Set(key, normalizeSchemaValueForAnthropic(def))
			return true
		})
		normalized["$defs"] = newDefs
	case schemas.OrderedMap:
		newDefs := schemas.NewOrderedMapWithCapacity(defs.Len())
		defs.Range(func(key string, def interface{}) bool {
			newDefs.Set(key, normalizeSchemaValueForAnthropic(def))
			return true
		})
		normalized["$defs"] = newDefs
	}

	return normalized
}

// typeKeywordsIntoOwnAnyOf serves a node that has both a type list and its own
// anyOf. It returns a copy of the anyOf branches in which each branch has taken
// the node's type-specific keywords for the type(s) it declares, and the names
// of the keywords that moved. A branch that already sets a keyword keeps its
// own value. The node's enum is handed out the same way: a single-type branch
// takes the values of its type, as a split branch does (a null branch takes
// none), and a type-list branch takes them all, to be filtered when that
// branch is split. ok is false when a branch declares no type: nothing moves
// then, so no branch loses a keyword.
func typeKeywordsIntoOwnAnyOf(node map[string]interface{}, ownAnyOf interface{}) (branches interface{}, moved []string, ok bool) {
	var enumValues []interface{}
	switch e := node["enum"].(type) {
	case []interface{}:
		enumValues = e
	case []string:
		enumValues = make([]interface{}, len(e))
		for i, v := range e {
			enumValues[i] = v
		}
	}

	withKeywords := func(branch interface{}) (interface{}, bool) {
		typeVal, _ := schemaNodeGet(branch, "type")
		branchTypes := extractTypesFromValue(typeVal)
		if len(branchTypes) == 0 {
			return nil, false
		}
		var pairs []schemas.Pair
		for _, t := range branchTypes {
			for _, keyword := range typeSpecificSchemaKeywords[t] {
				v, onNode := node[keyword]
				if !onNode {
					continue
				}
				moved = append(moved, keyword)
				if _, onBranch := schemaNodeGet(branch, keyword); !onBranch {
					pairs = append(pairs, schemas.KV(keyword, v))
				}
			}
		}
		if _, onBranch := schemaNodeGet(branch, "enum"); len(enumValues) > 0 && !onBranch {
			branchEnum := enumValues
			if len(branchTypes) == 1 {
				branchEnum = nil
				if branchTypes[0] != "null" {
					branchEnum = filterEnumValuesByType(enumValues, branchTypes[0])
				}
			}
			if len(branchEnum) > 0 {
				pairs = append(pairs, schemas.KV("enum", branchEnum))
			}
		}
		return schemaNodeWith(branch, pairs), true
	}

	switch list := ownAnyOf.(type) {
	case []interface{}:
		out := make([]interface{}, len(list))
		for i, branch := range list {
			if out[i], ok = withKeywords(branch); !ok {
				return nil, nil, false
			}
		}
		return out, moved, true
	case []schemas.OrderedMap:
		out := make([]schemas.OrderedMap, len(list))
		for i := range list {
			branch, ok := withKeywords(list[i])
			if !ok {
				return nil, nil, false
			}
			out[i] = branch.(schemas.OrderedMap)
		}
		return out, moved, true
	}
	return nil, nil, false
}

// schemaNodeGet reads a key of a schema node held as a plain or ordered map.
func schemaNodeGet(node interface{}, key string) (interface{}, bool) {
	switch n := node.(type) {
	case map[string]interface{}:
		v, ok := n[key]
		return v, ok
	case *schemas.OrderedMap:
		return n.Get(key)
	case schemas.OrderedMap:
		return n.Get(key)
	}
	return nil, false
}

// schemaNodeWith returns a copy of a schema node with the pairs set on it,
// in the node's own map kind. The node itself is not changed.
func schemaNodeWith(node interface{}, pairs []schemas.Pair) interface{} {
	if len(pairs) == 0 {
		return node
	}
	switch n := node.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(n)+len(pairs))
		for k, v := range n {
			out[k] = v
		}
		for _, p := range pairs {
			out[p.Key] = p.Value
		}
		return out
	case *schemas.OrderedMap:
		out := n.Clone()
		for _, p := range pairs {
			out.Set(p.Key, p.Value)
		}
		return out
	case schemas.OrderedMap:
		out := n.Clone()
		for _, p := range pairs {
			out.Set(p.Key, p.Value)
		}
		return *out
	}
	return node
}

// normalizeSchemaValueForAnthropic applies normalizeSchemaForAnthropic to a schema
// value that may be a plain map or an order-preserving OrderedMap; other values
// pass through unchanged.
func normalizeSchemaValueForAnthropic(v interface{}) interface{} {
	switch tv := v.(type) {
	case []interface{}:
		out := make([]interface{}, len(tv))
		for i, item := range tv {
			out[i] = normalizeSchemaValueForAnthropic(item)
		}
		return out
	case []schemas.OrderedMap:
		out := make([]schemas.OrderedMap, len(tv))
		for i := range tv {
			if normalized := normalizeOrderedSchemaForAnthropic(&tv[i]); normalized != nil {
				out[i] = *normalized
			} else {
				out[i] = tv[i]
			}
		}
		return out
	case map[string]interface{}:
		return normalizeSchemaForAnthropic(tv)
	case *schemas.OrderedMap:
		return normalizeOrderedSchemaForAnthropic(tv)
	case schemas.OrderedMap:
		if normalized := normalizeOrderedSchemaForAnthropic(&tv); normalized != nil {
			return *normalized
		}
		return tv
	}
	return v
}

// normalizeOrderedSchemaForAnthropic runs normalizeSchemaForAnthropic over an
// OrderedMap schema while preserving the original key order. Keys added by
// normalization (e.g. anyOf replacing a union type) are appended after the
// original keys in sorted order for determinism.
func normalizeOrderedSchemaForAnthropic(om *schemas.OrderedMap) *schemas.OrderedMap {
	if om == nil {
		return nil
	}
	normalized := normalizeSchemaForAnthropic(om.ToMap())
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

// convertChatResponseFormatToAnthropicOutputFormat converts OpenAI Chat Completions response_format
// to Anthropic's output_format structure.
//
// OpenAI Chat Completions format:
//
//	{
//	  "type": "json_schema",
//	  "json_schema": {
//	    "name": "MySchema",
//	    "schema": {...},
//	    "strict": true
//	  }
//	}
//
// Anthropic's expected format (per https://docs.claude.com/en/docs/build-with-claude/structured-outputs):
//
//	{
//	  "type": "json_schema",
//	  "name": "MySchema",
//	  "schema": {...},
//	  "strict": true
//	}
func convertChatResponseFormatToAnthropicOutputFormat(responseFormat *interface{}) json.RawMessage {
	if responseFormat == nil {
		return nil
	}

	rf, ok := schemas.ParseChatResponseFormat(responseFormat)
	if !ok || rf.Type != "json_schema" || !rf.HasJSONSchema() {
		return nil
	}

	// Build the flattened Anthropic-compatible output_format structure
	// Note: name, description, and strict are NOT included as they are not permitted
	// in Anthropic's GA structured outputs API (output_config.format)
	outputFormat := map[string]interface{}{
		"type": rf.Type,
	}

	// Normalize the schema to handle type arrays like ["string", "null"]. The raw
	// normalizer edits the client's bytes in place with sjson, so a schema that
	// needs no normalization reaches Anthropic exactly as it was sent.
	if schema := rf.RawSchema(); len(schema) > 0 {
		outputFormat["schema"] = NormalizeSchemaForAnthropicRaw(schema)
	}

	result, err := providerUtils.MarshalSorted(outputFormat)
	if err != nil {
		return nil
	}
	return json.RawMessage(result)
}

// convertResponsesTextConfigToAnthropicOutputFormat converts OpenAI Responses API text config
// to Anthropic's output_format structure.
//
// OpenAI Responses API format:
//
//	{
//	  "text": {
//	    "format": {
//	      "type": "json_schema",
//	      "schema": {...}
//	    }
//	  }
//	}
//
// Anthropic's expected format (per https://docs.claude.com/en/docs/build-with-claude/structured-outputs):
//
//	{
//	  "type": "json_schema",
//	  "schema": {...}
//	}
func convertResponsesTextConfigToAnthropicOutputFormat(textConfig *schemas.ResponsesTextConfig) json.RawMessage {
	if textConfig == nil || textConfig.Format == nil {
		return nil
	}

	format := textConfig.Format
	// Anthropic currently only supports json_schema type
	if format.Type != "json_schema" {
		return nil
	}

	// Build the Anthropic-compatible output_format structure
	outputFormat := map[string]interface{}{
		"type": format.Type,
	}

	if format.JSONSchema != nil {
		// Convert the schema structure
		schema := map[string]interface{}{}

		if format.JSONSchema.Type != nil {
			schema["type"] = *format.JSONSchema.Type
		}

		if format.JSONSchema.Properties != nil {
			schema["properties"] = *format.JSONSchema.Properties
		}

		if len(format.JSONSchema.Required) > 0 {
			schema["required"] = format.JSONSchema.Required
		}

		if format.JSONSchema.Defs != nil {
			schema["$defs"] = *format.JSONSchema.Defs
		}

		if format.JSONSchema.Definitions != nil {
			schema["definitions"] = *format.JSONSchema.Definitions
		}

		if format.JSONSchema.Type != nil && *format.JSONSchema.Type == "object" {
			schema["additionalProperties"] = false
		} else if format.JSONSchema.AdditionalProperties != nil {
			schema["additionalProperties"] = *format.JSONSchema.AdditionalProperties
		}

		// Normalize the schema to handle type arrays like ["string", "null"]
		normalizedSchema := normalizeSchemaForAnthropic(schema)
		outputFormat["schema"] = normalizedSchema
	}

	result, err := providerUtils.MarshalSorted(outputFormat)
	if err != nil {
		return nil
	}
	return json.RawMessage(result)
}

// convertAnthropicOutputFormatToResponsesTextConfig converts Anthropic's output_format structure
// to OpenAI Responses API text config.
//
// Anthropic format:
//
//	{
//	  "type": "json_schema",
//	  "schema": {...},
//	}
//
// OpenAI Responses API format:
//
//	{
//	  "text": {
//	    "format": {
//	      "type": "json_schema",
//	      "json_schema": {...},
//	      "name": "...",
//	      "strict": true
//	    }
//	  }
//	}
func convertAnthropicOutputFormatToResponsesTextConfig(outputFormat json.RawMessage) *schemas.ResponsesTextConfig {
	if outputFormat == nil {
		return nil
	}

	// Unmarshal into an OrderedMap so nested schema objects keep the client's
	// key order (a plain map would lose it before it can be preserved).
	var formatOrdered schemas.OrderedMap
	if err := sonic.Unmarshal(outputFormat, &formatOrdered); err != nil {
		return nil
	}
	formatMap := formatOrdered.ToMap() // shallow: nested values stay ordered

	// Extract type
	formatType, ok := formatMap["type"].(string)
	if !ok || formatType != "json_schema" {
		return nil
	}

	format := &schemas.ResponsesTextConfigFormat{
		Type: formatType,
	}

	// Extract name if present
	if name, ok := formatMap["name"].(string); ok && strings.TrimSpace(name) != "" {
		format.Name = schemas.Ptr(strings.TrimSpace(name))
	} else {
		format.Name = schemas.Ptr("output_format")
	}

	// Extract schema if present (an *OrderedMap after the ordered decode)
	if schemaOrdered, ok := schemas.SafeExtractOrderedMap(formatMap["schema"]); ok {
		schemaMap := schemaOrdered.ToMap() // shallow: nested values stay ordered
		jsonSchema := &schemas.ResponsesTextConfigFormatJSONSchema{}

		if schemaType, ok := schemaMap["type"].(string); ok {
			jsonSchema.Type = &schemaType
		}

		if properties, ok := schemas.SafeExtractOrderedMap(schemaMap["properties"]); ok {
			jsonSchema.Properties = properties
		}

		if required, ok := schemaMap["required"].([]interface{}); ok {
			requiredStrs := make([]string, 0, len(required))
			for _, r := range required {
				if rStr, ok := r.(string); ok {
					requiredStrs = append(requiredStrs, rStr)
				}
			}
			if len(requiredStrs) > 0 {
				jsonSchema.Required = requiredStrs
			}
		}

		if additionalProps, ok := schemaMap["additionalProperties"].(bool); ok {
			jsonSchema.AdditionalProperties = &schemas.AdditionalPropertiesStruct{
				AdditionalPropertiesBool: &additionalProps,
			}
		}

		if additionalProps, ok := schemas.SafeExtractOrderedMap(schemaMap["additionalProperties"]); ok {
			jsonSchema.AdditionalProperties = &schemas.AdditionalPropertiesStruct{
				AdditionalPropertiesMap: additionalProps,
			}
		}

		// Extract description
		if description, ok := schemaMap["description"].(string); ok {
			jsonSchema.Description = &description
		}

		// Extract $defs (JSON Schema draft 2019-09+)
		if defs, ok := schemas.SafeExtractOrderedMap(schemaMap["$defs"]); ok {
			jsonSchema.Defs = defs
		}

		// Extract definitions (legacy JSON Schema draft-07)
		if definitions, ok := schemas.SafeExtractOrderedMap(schemaMap["definitions"]); ok {
			jsonSchema.Definitions = definitions
		}

		// Extract $ref
		if ref, ok := schemaMap["$ref"].(string); ok {
			jsonSchema.Ref = &ref
		}

		// Extract items (array element schema)
		if items, ok := schemas.SafeExtractOrderedMap(schemaMap["items"]); ok {
			jsonSchema.Items = items
		}

		// Extract minItems
		if minItems, ok := anthropicExtractInt64(schemaMap["minItems"]); ok {
			jsonSchema.MinItems = &minItems
		}

		// Extract maxItems
		if maxItems, ok := anthropicExtractInt64(schemaMap["maxItems"]); ok {
			jsonSchema.MaxItems = &maxItems
		}

		// Extract anyOf
		if anyOf, ok := schemaMap["anyOf"].([]interface{}); ok {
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
		if oneOf, ok := schemaMap["oneOf"].([]interface{}); ok {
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
		if allOf, ok := schemaMap["allOf"].([]interface{}); ok {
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
		if formatVal, ok := schemaMap["format"].(string); ok {
			jsonSchema.Format = &formatVal
		}

		// Extract pattern
		if pattern, ok := schemaMap["pattern"].(string); ok {
			jsonSchema.Pattern = &pattern
		}

		// Extract minLength
		if minLength, ok := anthropicExtractInt64(schemaMap["minLength"]); ok {
			jsonSchema.MinLength = &minLength
		}

		// Extract maxLength
		if maxLength, ok := anthropicExtractInt64(schemaMap["maxLength"]); ok {
			jsonSchema.MaxLength = &maxLength
		}

		// Extract minimum
		if minimum, ok := anthropicExtractFloat64(schemaMap["minimum"]); ok {
			jsonSchema.Minimum = &minimum
		}

		// Extract maximum
		if maximum, ok := anthropicExtractFloat64(schemaMap["maximum"]); ok {
			jsonSchema.Maximum = &maximum
		}

		// Extract title
		if title, ok := schemaMap["title"].(string); ok {
			jsonSchema.Title = &title
		}

		// Extract default
		if defaultVal, exists := schemaMap["default"]; exists {
			jsonSchema.Default = defaultVal
		}

		// Extract nullable
		if nullable, ok := schemaMap["nullable"].(bool); ok {
			jsonSchema.Nullable = &nullable
		}

		// Extract enum
		if enum, ok := schemaMap["enum"].([]interface{}); ok {
			enumStrs := make([]string, 0, len(enum))
			for _, e := range enum {
				if str, ok := e.(string); ok {
					enumStrs = append(enumStrs, str)
				}
			}
			if len(enumStrs) > 0 {
				jsonSchema.Enum = enumStrs
			}
		} else if enumStrs, ok := schemaMap["enum"].([]string); ok && len(enumStrs) > 0 {
			jsonSchema.Enum = enumStrs
		}

		format.JSONSchema = jsonSchema
	}

	return &schemas.ResponsesTextConfig{
		Format: format,
	}
}

// sanitizeWebSearchArguments sanitizes WebSearch tool arguments by removing conflicting domain filters.
// Anthropic only allows one of allowed_domains or blocked_domains, not both.
// This function handles empty and non-empty arrays:
// - If one array is empty, delete that one
// - If both arrays are filled, delete blocked_domains
// - If both arrays are empty, delete blocked_domains
func sanitizeWebSearchArguments(argumentsJSON string) string {
	var toolArgs map[string]interface{}
	if err := sonic.Unmarshal([]byte(argumentsJSON), &toolArgs); err != nil {
		return argumentsJSON // Return original if parse fails
	}

	allowedVal, hasAllowed := toolArgs["allowed_domains"]
	blockedVal, hasBlocked := toolArgs["blocked_domains"]

	// Only process if both fields exist
	if hasAllowed && hasBlocked {
		// Helper function to check if array is empty
		isEmptyArray := func(val interface{}) bool {
			if arr, ok := val.([]interface{}); ok {
				return len(arr) == 0
			}
			return false
		}

		allowedEmpty := isEmptyArray(allowedVal)
		blockedEmpty := isEmptyArray(blockedVal)

		var shouldDelete string
		if allowedEmpty && !blockedEmpty {
			// Delete allowed_domains if it's empty and blocked is not
			shouldDelete = "allowed_domains"
		} else if blockedEmpty && !allowedEmpty {
			// Delete blocked_domains if it's empty and allowed is not
			shouldDelete = "blocked_domains"
		} else {
			// Both are filled or both are empty: delete blocked_domains
			shouldDelete = "blocked_domains"
		}

		delete(toolArgs, shouldDelete)

		// Re-marshal the sanitized arguments
		if sanitizedBytes, err := providerUtils.MarshalSorted(toolArgs); err == nil {
			return string(sanitizedBytes)
		}
	}

	return argumentsJSON
}

// anthropicServerToolUseIDPrefix starts every id Anthropic gives a server_tool_use block.
const anthropicServerToolUseIDPrefix = "srvtoolu_"

// isWebSearchPendingCall reports whether a web_search_call is a search Anthropic has not
// run yet (deferred beside a client tool, or a paused turn): it is replayed as a bare
// server_tool_use.
func isWebSearchPendingCall(msg *schemas.ResponsesMessage) bool {
	return msg.Status != nil && *msg.Status == "in_progress"
}

// isWebSearchResultOnlyCall reports whether a web_search_call carries only the result of a
// search whose server_tool_use was sent in an earlier assistant message. Anthropic returns
// a deferred search's web_search_tool_result at the start of the next assistant message;
// newWebSearchResultOnlyCall represents it as a finished web_search_call with the same id
// and no query. An Anthropic server_tool_use always has a query (its input requires one),
// so a finished Anthropic search (srvtoolu_ id) with none can only be a result. Other
// providers' calls (OpenAI ws_ ids) may legitimately omit the query and are never
// result-only: they keep the server_tool_use plus result rebuild.
func isWebSearchResultOnlyCall(msg *schemas.ResponsesMessage) bool {
	if msg == nil || msg.Type == nil || *msg.Type != schemas.ResponsesMessageTypeWebSearchCall ||
		msg.ID == nil || !strings.HasPrefix(*msg.ID, anthropicServerToolUseIDPrefix) ||
		msg.Status == nil || isWebSearchPendingCall(msg) ||
		msg.ResponsesToolMessage == nil || msg.ResponsesToolMessage.Action == nil {
		return false
	}
	action := msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction
	return action != nil && action.Type == "search" &&
		(action.Query == nil || *action.Query == "") && len(action.Queries) == 0
}

// newWebSearchResultOnlyCall builds the web_search_call for a web_search_tool_result whose
// server_tool_use is not in the same message (see isWebSearchResultOnlyCall).
func newWebSearchResultOnlyCall(toolUseID string, resultBlock AnthropicContentBlock, includeExtendedFields bool) schemas.ResponsesMessage {
	action := &schemas.ResponsesWebSearchToolCallAction{Type: "search"}
	if resultBlock.Content != nil && len(resultBlock.Content.ContentBlocks) > 0 {
		action.Sources = extractWebSearchSources(resultBlock.Content.ContentBlocks, includeExtendedFields)
	}
	toolMsg := &schemas.ResponsesToolMessage{
		Action: &schemas.ResponsesToolMessageActionStruct{ResponsesWebSearchToolCallAction: action},
	}
	if resultBlock.Caller != nil {
		toolMsg.Caller = &schemas.ResponsesToolCaller{Type: string(resultBlock.Caller.Type), ToolID: resultBlock.Caller.ToolID}
	}
	return schemas.ResponsesMessage{
		ID:                   schemas.Ptr(toolUseID),
		Type:                 schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
		Status:               schemas.Ptr("completed"),
		ResponsesToolMessage: toolMsg,
	}
}

// attachWebSearchSourcesToCall finds a web_search_call by tool_use_id and attaches sources to it.
// It searches backwards through bifrostMessages to find the matching call and updates its action,
// and reports whether it found one.
func attachWebSearchSourcesToCall(bifrostMessages []schemas.ResponsesMessage, toolUseID string, resultBlock AnthropicContentBlock, includeExtendedFields bool) bool {
	// Search backwards to find matching web_search_call
	for i := len(bifrostMessages) - 1; i >= 0; i-- {
		msg := &bifrostMessages[i]
		if msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeWebSearchCall &&
			msg.ID != nil &&
			*msg.ID == toolUseID {

			if msg.ResponsesToolMessage == nil {
				msg.ResponsesToolMessage = &schemas.ResponsesToolMessage{}
			}

			// The result is here, so the search is no longer pending. Written in place:
			// the status was allocated for this item when its server_tool_use was converted.
			if msg.Status != nil && *msg.Status == "in_progress" {
				*msg.Status = "completed"
			}

			// Found the matching web_search_call, add sources
			if resultBlock.Content != nil && len(resultBlock.Content.ContentBlocks) > 0 {
				sources := extractWebSearchSources(resultBlock.Content.ContentBlocks, includeExtendedFields)

				// Initialize action if needed
				if msg.ResponsesToolMessage.Action == nil {
					msg.ResponsesToolMessage.Action = &schemas.ResponsesToolMessageActionStruct{}
				}
				if msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction == nil {
					msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction = &schemas.ResponsesWebSearchToolCallAction{
						Type: "search",
					}
				}
				msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction.Sources = sources
			}
			return true
		}
	}
	return false
}

// attachToolSearchReferencesToCall finds the tool_search_call emitted for this
// server_tool_use id and attaches the discovered tool names. Mirrors
// attachWebSearchSourcesToCall: the call item and its result block arrive as two
// separate content blocks, matched on server_tool_use.id == result.tool_use_id.
func attachToolSearchReferencesToCall(bifrostMessages []schemas.ResponsesMessage, toolUseID string, resultBlock AnthropicContentBlock) {
	for i := len(bifrostMessages) - 1; i >= 0; i-- {
		msg := &bifrostMessages[i]
		if msg.Type == nil || *msg.Type != schemas.ResponsesMessageTypeToolSearchCall ||
			msg.ID == nil || *msg.ID != toolUseID {
			continue
		}
		var refs []string
		for _, ref := range resultBlock.DiscoveredToolReferences() {
			if ref.ToolName != nil {
				refs = append(refs, *ref.ToolName)
			} else if ref.Name != nil {
				refs = append(refs, *ref.Name)
			}
		}
		if msg.ResponsesToolMessage == nil {
			msg.ResponsesToolMessage = &schemas.ResponsesToolMessage{}
		}
		msg.ResponsesToolMessage.ResponsesToolSearchCall = &schemas.ResponsesToolSearchCall{ToolReferences: refs}
		return
	}
}

// extractWebSearchSources extracts search sources from Anthropic content blocks.
// When includeExtendedFields is true, it includes EncryptedContent, PageAge, and Title fields.
func extractWebSearchSources(contentBlocks []AnthropicContentBlock, includeExtendedFields bool) []schemas.ResponsesWebSearchToolCallActionSearchSource {
	sources := make([]schemas.ResponsesWebSearchToolCallActionSearchSource, 0, len(contentBlocks))

	for _, result := range contentBlocks {
		if result.Type == AnthropicContentBlockTypeWebSearchResult && result.URL != nil {
			source := schemas.ResponsesWebSearchToolCallActionSearchSource{
				Type: "url",
				URL:  *result.URL,
			}

			if includeExtendedFields {
				source.EncryptedContent = result.EncryptedContent
				source.PageAge = result.PageAge

				if result.Title != nil {
					source.Title = result.Title
				} else {
					source.Title = schemas.Ptr(*result.URL)
				}
			}

			sources = append(sources, source)
		}
	}

	return sources
}

// anthropicExtractInt64 extracts an int64 from various numeric types
func anthropicExtractInt64(v interface{}) (int64, bool) {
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

// anthropicExtractFloat64 extracts a float64 from various numeric types
func anthropicExtractFloat64(v interface{}) (float64, bool) {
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

// IsClaudeCodeMaxMode checks if the request is a Claude Code max mode request.
// In the max mode - we don't need to forward the key
func IsClaudeCodeMaxMode(ctx *schemas.BifrostContext) bool {
	userAgent, _ := ctx.Value(schemas.BifrostContextKeyUserAgent).(string)
	skipKeySelection, _ := ctx.Value(schemas.BifrostContextKeySkipKeySelection).(bool)
	return schemas.ClaudeCLI.Matches(userAgent) && skipKeySelection
}

// IsClaudeCodeRequest checks if the request is a Claude Code request.
func IsClaudeCodeRequest(ctx *schemas.BifrostContext) bool {
	if userAgent, ok := ctx.Value(schemas.BifrostContextKeyUserAgent).(string); ok {
		return schemas.ClaudeCLI.Matches(userAgent)
	}
	return false
}

// ResolveUseAnthropicEndpoints reports whether the request should be routed through Anthropic-compatible endpoints
func ResolveUseAnthropicEndpoints(ctx *schemas.BifrostContext, key schemas.Key) bool {
	if ra := schemas.GetResolvedAlias(ctx); ra != nil && ra.Config != nil && ra.Config.UseAnthropicEndpoints != nil {
		return *ra.Config.UseAnthropicEndpoints
	}
	return key.UseAnthropicEndpoints != nil && *key.UseAnthropicEndpoints
}
