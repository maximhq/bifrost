package openai

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// ToBifrostResponsesRequest converts an OpenAI responses request to Bifrost format
func (resp *OpenAIResponsesRequest) ToBifrostResponsesRequest(ctx *schemas.BifrostContext) *schemas.BifrostResponsesRequest {
	if resp == nil {
		return nil
	}

	provider, model := schemas.ParseModelString(resp.Model, "")

	input := resp.Input.OpenAIResponsesRequestInputArray
	if len(input) == 0 {
		input = []schemas.ResponsesMessage{
			{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: resp.Input.OpenAIResponsesRequestInputStr},
			},
		}
	}

	return &schemas.BifrostResponsesRequest{
		Provider:  provider,
		Model:     model,
		Input:     input,
		Params:    &resp.ResponsesParameters,
		Fallbacks: schemas.ParseFallbacks(resp.Fallbacks),
	}
}

// ResponsesFeatureSupport describes which OpenAI Responses wire extensions an
// OpenAI-compatible backend accepts. Providers absent from ProviderFeatures keep
// everything (safe default for custom providers), matching the Anthropic matrix.
type ResponsesFeatureSupport struct {
	// AdditionalToolsItem reports whether the backend accepts codex
	// `additional_tools` input items; when false their tools are hoisted into
	// the top-level tools param instead.
	AdditionalToolsItem bool
	// ContextManagement reports whether the backend accepts the context_management
	// Responses body field.
	ContextManagement bool
	// WebSearchContentTypes reports whether the backend accepts search_content_types
	// on web_search tools.
	WebSearchContentTypes bool
	// ConfigurationUpdateItem reports whether the backend accepts
	// `configuration_update` input items; when false they are dropped.
	ConfigurationUpdateItem bool
	// EmptyToolDescription reports whether the backend accepts an empty (or
	// whitespace-only) `description` string on tools carried by
	// additional_tools items; when false those descriptions are replaced with
	// a deterministic fallback before forwarding.
	EmptyToolDescription bool
}

// ProviderFeatures maps each OpenAI-compatible provider to its supported
// Responses wire extensions. Only providers with a known deviation are listed.
var ProviderFeatures = map[schemas.ModelProvider]ResponsesFeatureSupport{
	schemas.OpenAI: {AdditionalToolsItem: true, ContextManagement: true, WebSearchContentTypes: true, ConfigurationUpdateItem: true, EmptyToolDescription: true},
	// Bedrock Mantle validates `input` against the standard union and rejects
	// additional_tools with "Invalid 'input': value did not match any expected
	// variant", but accepts the same tools at the top level. It also rejects
	// context_management outright as an unknown parameter, and configuration_update
	// items with "The 'configuration_update' item type is not supported with this model."
	schemas.Bedrock:       {AdditionalToolsItem: false, ContextManagement: false, EmptyToolDescription: true},
	schemas.BedrockMantle: {AdditionalToolsItem: false, ContextManagement: false, EmptyToolDescription: true},
	// Azure keeps additional_tools items but validates tool descriptions with
	// a minimum length of 1 ("Invalid 'input[0].tools[0].description': empty
	// string."), which rejects the empty description Codex CLI 0.147.0 emits.
	schemas.Azure: {AdditionalToolsItem: true, ContextManagement: true, WebSearchContentTypes: true, ConfigurationUpdateItem: true, EmptyToolDescription: false},
}

// reservedToolNamespaces is the hardcoded fallback for the namespace-tool names a
// provider keeps for its own server-side tools, used when the datasheet row for the
// (base provider, model) publishes no reserved_tool_namespaces. Bedrock rejects a
// user-defined namespace with one of these names outright on both the
// bedrock-mantle and bedrock-runtime Responses endpoints: "Invalid Value:
// 'tools.namespace'. User-defined namespace 'web' collides with an existing tool
// namespace." (HTTP 400). Codex registers a client-side "web" namespace (web.run)
// whenever it believes it is talking to OpenAI, which is the case when Bifrost is
// configured through openai_base_url. Live-verified against openai.gpt-5.6-luna on
// 2026-09-09.
var reservedToolNamespaces = map[schemas.ModelProvider][]string{
	schemas.Bedrock:       {"web", "image_gen", "browser", "python"},
	schemas.BedrockMantle: {"web", "image_gen", "browser", "python"},
}

// resolveReservedToolNamespaces returns the reserved-name set for one attempt:
// the datasheet row for (toolProvider, capModel) when it publishes one, else the
// hardcoded fallback. toolProvider is the BASE provider, so a custom provider
// wrapping Mantle reads the bedrock_mantle row and the bedrock_mantle fallback.
func resolveReservedToolNamespaces(toolProvider schemas.ModelProvider, capModel string) map[string]bool {
	names := schemas.ResolveModelCaps(toolProvider, capModel).ReservedToolNamespaces(reservedToolNamespaces[toolProvider])
	if len(names) == 0 {
		return nil
	}
	reserved := make(map[string]bool, len(names))
	for _, name := range names {
		if name != "" {
			reserved[name] = true
		}
	}
	return reserved
}

// dropReservedNamespaceTools returns a copy of tools without the namespace tools
// the provider reserves. A dropped "web" namespace is Codex's client-side web.run
// tool, which only executes against OpenAI's search endpoint anyway. When
// substituteWebSearch is set (bedrock-mantle, which hosts web search) and the
// caller sent no web_search tool, the hosted tool is appended with
// external_web_access=false, matching what Codex sends to non-OpenAI providers and
// what AWS documents for Codex on Mantle
// (https://docs.aws.amazon.com/bedrock/latest/userguide/web-search.html).
func dropReservedNamespaceTools(tools []schemas.ResponsesTool, reserved map[string]bool, substituteWebSearch bool) []schemas.ResponsesTool {
	out := make([]schemas.ResponsesTool, 0, len(tools)+1)
	droppedWeb, hasWebSearch := false, false
	for _, tool := range tools {
		if tool.Type == schemas.ResponsesToolTypeWebSearch {
			hasWebSearch = true
		}
		if tool.Type == schemas.ResponsesToolTypeNamespace && tool.Name != nil && reserved[*tool.Name] {
			if *tool.Name == "web" {
				droppedWeb = true
			}
			continue
		}
		out = append(out, tool)
	}
	if substituteWebSearch && droppedWeb && !hasWebSearch {
		out = append(out, schemas.ResponsesTool{
			Type:                   schemas.ResponsesToolTypeWebSearch,
			ResponsesToolWebSearch: &schemas.ResponsesToolWebSearch{ExternalWebAccess: new(false)},
		})
	}
	return out
}

// supportsAdditionalToolsItem reports whether provider accepts codex
// additional_tools input items. Unlisted providers are assumed to.
func supportsAdditionalToolsItem(provider schemas.ModelProvider) bool {
	features, ok := ProviderFeatures[provider]
	if !ok {
		return true
	}
	return features.AdditionalToolsItem
}

// supportsEmptyToolDescription reports whether provider accepts empty tool
// description strings inside additional_tools items. Unlisted providers are
// assumed to.
func supportsEmptyToolDescription(provider schemas.ModelProvider) bool {
	features, ok := ProviderFeatures[provider]
	if !ok {
		return true
	}
	return features.EmptyToolDescription
}

// toolDescriptionFallback builds the deterministic description used in place
// of an empty one. Namespace tools describe the tools they group; anything
// else falls back to its name.
func toolDescriptionFallback(toolType, name string) string {
	if toolType == "namespace" && name != "" {
		return "Tools in the " + name + " namespace"
	}
	if name != "" {
		return "The " + name + " tool"
	}
	return "No description provided"
}

// fillEmptyToolDescriptions rewrites every tools[] entry under base (recursing
// into nested namespace tools[].tools[]) whose `description` is present but
// empty or whitespace-only, leaving all other bytes untouched. Descriptions
// that are absent stay absent: strict upstreams reject the empty string, not
// the missing key.
func fillEmptyToolDescriptions(raw []byte, base string) ([]byte, bool) {
	changed := false
	tools := gjson.GetBytes(raw, base)
	if !tools.IsArray() {
		return raw, false
	}
	for i := range tools.Array() {
		entry := base + "." + strconv.Itoa(i)
		if desc := gjson.GetBytes(raw, entry+".description"); desc.Type == gjson.String && strings.TrimSpace(desc.String()) == "" {
			fallback := toolDescriptionFallback(
				gjson.GetBytes(raw, entry+".type").String(),
				gjson.GetBytes(raw, entry+".name").String(),
			)
			if updated, err := sjson.SetBytes(raw, entry+".description", fallback); err == nil {
				raw = updated
				changed = true
			}
		}
		if nested, nestedChanged := fillEmptyToolDescriptions(raw, entry+".tools"); nestedChanged {
			raw = nested
			changed = true
		}
	}
	return raw, changed
}

// normalizeAdditionalToolsDescriptions returns message with empty tool
// descriptions replaced (see fillEmptyToolDescriptions). The item is preserved
// as raw bytes, so it is re-marshalled (which emits those bytes verbatim),
// rewritten, and decoded again to re-preserve the corrected bytes. On any
// error the original message is returned unchanged.
func normalizeAdditionalToolsDescriptions(message schemas.ResponsesMessage) schemas.ResponsesMessage {
	raw, err := json.Marshal(message)
	if err != nil {
		return message
	}
	rewritten, changed := fillEmptyToolDescriptions(raw, "tools")
	if !changed {
		return message
	}
	var normalized schemas.ResponsesMessage
	if err := schemas.Unmarshal(rewritten, &normalized); err != nil {
		return message
	}
	return normalized
}

// supportsConfigurationUpdateItem reports whether provider accepts OpenAI's
// `configuration_update` input item. The base provider is consulted so a custom
// provider wrapping Bedrock drops the item too; unlisted providers keep it.
func supportsConfigurationUpdateItem(ctx *schemas.BifrostContext, provider schemas.ModelProvider) bool {
	features, ok := ProviderFeatures[schemas.ResolveBaseProvider(ctx, provider)]
	if !ok {
		return true
	}
	return features.ConfigurationUpdateItem
}

// supportsWebSearchContentTypes reports whether a model accepts
// search_content_types on web_search tools. The datasheet overrides the
// provider default; unlisted providers are assumed to support it.
func supportsWebSearchContentTypes(caps schemas.ModelCaps, provider schemas.ModelProvider) bool {
	features, ok := ProviderFeatures[provider]
	if !ok {
		return !caps.FieldUnsupported(schemas.FieldSearchContentTypes, false)
	}
	return !caps.FieldUnsupported(schemas.FieldSearchContentTypes, !features.WebSearchContentTypes)
}

// hoistAdditionalTools decodes the tools carried by a codex additional_tools item.
// The entries are ResponsesTool-shaped but live in the item's preserved raw bytes,
// so they are decoded here rather than read off the typed message.
func hoistAdditionalTools(message schemas.ResponsesMessage) []schemas.ResponsesTool {
	if len(message.AdditionalTools) == 0 {
		return nil
	}
	var tools []schemas.ResponsesTool
	if err := schemas.Unmarshal(message.AdditionalTools, &tools); err != nil {
		return nil
	}
	return tools
}

// normalizeAsyncTools keeps OpenAI's async marker only where the API accepts it:
// on function/custom tool definitions for models that support async tool calling.
// Namespace children are normalized recursively. Every modified node is copied so
// conversion never mutates the caller-owned request.
func normalizeAsyncTools(tools []schemas.ResponsesTool, supported bool) []schemas.ResponsesTool {
	if len(tools) == 0 {
		return tools
	}

	normalized := make([]schemas.ResponsesTool, len(tools))
	for i, tool := range tools {
		if !supported || (tool.Type != schemas.ResponsesToolTypeFunction && tool.Type != schemas.ResponsesToolTypeCustom) {
			tool.Async = nil
		}
		if tool.ResponsesToolNamespace != nil && len(tool.ResponsesToolNamespace.Tools) > 0 {
			namespaceCopy := *tool.ResponsesToolNamespace
			namespaceCopy.Tools = normalizeAsyncTools(tool.ResponsesToolNamespace.Tools, supported)
			tool.ResponsesToolNamespace = &namespaceCopy
		}
		normalized[i] = tool
	}
	return normalized
}

// normalizeAsyncCallItems applies the same capability gate to replayed calls.
// OpenAI defines async only on function_call and custom_tool_call items.
func normalizeAsyncCallItems(messages []schemas.ResponsesMessage, supported bool) []schemas.ResponsesMessage {
	for i := range messages {
		message := &messages[i]
		if message.ResponsesToolMessage == nil || message.ResponsesToolMessage.Async == nil {
			continue
		}
		allowedType := message.Type != nil &&
			(*message.Type == schemas.ResponsesMessageTypeFunctionCall ||
				*message.Type == schemas.ResponsesMessageTypeCustomToolCall)
		if supported && allowedType {
			continue
		}

		toolMessageCopy := *message.ResponsesToolMessage
		toolMessageCopy.Async = nil
		message.ResponsesToolMessage = &toolMessageCopy
	}
	return messages
}

// PromptCacheBreakpointModeExplicit is the only mode a prompt_cache_breakpoint
// accepts. OpenAI defined the field for gpt-5.6+; OpenRouter reuses it as the
// Responses-shaped spelling of an Anthropic cache breakpoint.
const PromptCacheBreakpointModeExplicit = "explicit"

// maxResponsesCacheBreakpoints mirrors the ceiling the Anthropic Messages API
// enforces on blocks carrying cache_control. Exceeding it is a hard rejection
// rather than a degradation ("A maximum of 4 blocks with cache_control may be
// provided. Found 5."), and it binds here because OpenRouter converts every
// prompt_cache_breakpoint it receives back into an Anthropic breakpoint before
// dispatching to Claude. Kept local rather than imported from the anthropic
// provider so this package takes on no provider-to-provider dependency; see
// AnthropicMaxCacheBreakpoints in core/providers/anthropic/utils.go for the
// live verification behind the number.
const maxResponsesCacheBreakpoints = 4

// maxImplicitModeCacheBreakpoints is the marker ceiling on the OpenAI family when the
// request runs in the default implicit mode: "an implicit breakpoint uses one of the
// four cache write slots to leave three usable explicit cache write slots"
// (https://developers.openai.com/api/docs/guides/prompt-caching).
const maxImplicitModeCacheBreakpoints = 3

// promptCacheBreakpointCeiling returns how many breakpoints translation may leave on a
// request. Only the OpenAI family has an implicit breakpoint to make room for, and only
// when the caller has not switched it off with mode=explicit.
func promptCacheBreakpointCeiling(ctx *schemas.BifrostContext, openAIFamily bool, options *schemas.PromptCacheOptions, extraParams map[string]interface{}) int {
	if !openAIFamily || effectivePromptCacheMode(ctx, options, extraParams) == PromptCacheBreakpointModeExplicit {
		return maxResponsesCacheBreakpoints
	}
	return maxImplicitModeCacheBreakpoints
}

// effectivePromptCacheMode returns the prompt_cache_options.mode the provider will see.
// With passthrough on, ExtraParams is merged into the serialized body after the typed
// fields (providerUtils.CheckContextAndGetRequestBody), so a mode there overrides the
// typed one. The Anthropic ingress carries a caller's prompt_cache_options only that way.
func effectivePromptCacheMode(ctx *schemas.BifrostContext, options *schemas.PromptCacheOptions, extraParams map[string]interface{}) string {
	if ctx != nil && ctx.Value(schemas.BifrostContextKeyPassthroughExtraParams) == true {
		switch v := extraParams["prompt_cache_options"].(type) {
		case map[string]interface{}:
			if mode, ok := v["mode"].(string); ok {
				return mode
			}
		case *schemas.PromptCacheOptions:
			if v != nil && v.Mode != nil {
				return *v.Mode
			}
		case schemas.PromptCacheOptions:
			if v.Mode != nil {
				return *v.Mode
			}
		}
	}
	if options != nil && options.Mode != nil {
		return *options.Mode
	}
	return ""
}

// responsesUsesPromptCacheBreakpoints reports whether this provider and model take
// caching intent as prompt_cache_breakpoint on a content block rather than as
// Anthropic-style per-block cache_control.
//
// Two unrelated families landed on the same field. OpenRouter does not expose
// per-block cache_control through /v1/responses and converts a breakpoint back into
// an Anthropic one (#6290). OpenAI defined the field for gpt-5.6 and later; Azure and Bedrock Mantle serve the same models
// through the same wire format, so they inherit it (#6180). Bedrock is listed for the
// same reason: its OpenAI-compatible surfaces on both hosts speak that wire format, and
// a request there reports the bedrock key rather than bedrock_mantle.
//
// Everything else either accepts cache_control directly or caches implicitly, and for
// those the serializer's existing strip is the correct behaviour.
func responsesUsesPromptCacheBreakpoints(caps schemas.ModelCaps, provider schemas.ModelProvider, model string) bool {
	switch provider {
	case schemas.OpenRouter:
		return caps.SupportsPromptCacheBreakpoints(
			schemas.IsAnthropicModel(model) || schemas.ModelSupportsPromptCacheBreakpoint(model),
		)
	case schemas.OpenAI, schemas.Azure, schemas.BedrockMantle, schemas.Bedrock:
		return caps.SupportsPromptCacheBreakpoint(schemas.ModelSupportsPromptCacheBreakpoint(model))
	case schemas.Vertex:
		// Google Cloud rejects prompt_cache_breakpoint, so only the datasheet turns it on.
		return caps.SupportsPromptCacheBreakpoint(false)
	default:
		return false
	}
}

// responsesToolOutputBlocks returns the block-form output of a function_call_output
// item, or nil when the item is not one or its output is a bare string.
func responsesToolOutputBlocks(msg *schemas.ResponsesMessage) []schemas.ResponsesMessageContentBlock {
	if msg.ResponsesToolMessage == nil || msg.ResponsesToolMessage.Output == nil {
		return nil
	}
	return msg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks
}

// isMarkableResponsesInputBlock reports whether a message content block has a
// documented home for prompt_cache_breakpoint. input_text is documented by both
// OpenAI and OpenRouter; input_image and input_file only by OpenAI.
func isMarkableResponsesInputBlock(b schemas.ResponsesMessageContentBlock, openAIFamily bool) bool {
	switch b.Type {
	case schemas.ResponsesInputMessageContentBlockTypeText:
		return b.Text != nil
	case schemas.ResponsesInputMessageContentBlockTypeImage, schemas.ResponsesInputMessageContentBlockTypeFile:
		return openAIFamily
	case schemas.ResponsesInputMessageContentBlockTypeAudio:
		// OpenAI documents a breakpoint on the flat input_audio item only.
		return openAIFamily && b.HasFlatAudio()
	}
	return false
}

// isMarkableResponsesToolOutputBlock is the function_call_output counterpart:
// OpenAI documents text, image and file parts there. The Anthropic converter
// tags a tool_result text block as output_text on assistant turns, so that
// spelling counts as text too.
func isMarkableResponsesToolOutputBlock(b schemas.ResponsesMessageContentBlock) bool {
	if b.Type == schemas.ResponsesOutputMessageContentTypeText {
		return b.Text != nil
	}
	return isMarkableResponsesInputBlock(b, true)
}

// responsesIsOpenAIFamilyBreakpointTarget reports whether the target is the OpenAI half
// of the breakpoint gate (gpt-5.6 and later on OpenAI, Azure, Bedrock and Bedrock
// Mantle). Those targets accept breakpoints on image, file and function_call_output
// parts, and run an implicit breakpoint alongside explicit ones.
//
// Bifrost never sets prompt_cache_options.mode=explicit on its own. Implicit mode, the
// default, honours explicit breakpoints and also looks back over up to 20 earlier
// message endings; explicit-only mode checks only the breakpoints in the current
// request. An agent loop whose marker moves forward every turn (Claude Code marks its
// newest tool_result) would then never read back the previous turn's entry and would
// rewrite the whole conversation at the 1.25x write rate every turn. A caller that
// wants explicit-only caching sends prompt_cache_options itself, and it passes through.
func responsesIsOpenAIFamilyBreakpointTarget(caps schemas.ModelCaps, provider schemas.ModelProvider, model string) bool {
	switch provider {
	case schemas.OpenAI, schemas.Azure, schemas.BedrockMantle, schemas.Bedrock:
		return caps.SupportsPromptCacheBreakpoint(schemas.ModelSupportsPromptCacheBreakpoint(model))
	case schemas.Vertex:
		// Google Cloud rejects prompt_cache_breakpoint, so only the datasheet turns it on.
		return caps.SupportsPromptCacheBreakpoint(false)
	default:
		return false
	}
}

// applyResponsesCacheBreakpoints rewrites Anthropic-style per-block cache_control
// markers into the prompt_cache_breakpoint representation the target actually accepts.
//
// OpenRouter does not expose per-block cache_control through /v1/responses. The
// documented equivalent is prompt_cache_breakpoint on an individual input_text
// block, which OpenRouter converts back into a default Anthropic breakpoint when
// the request routes to Claude:
// https://openrouter.ai/docs/features/prompt-caching#anthropic-claude
//
// The gpt-5.6 family reaches the same field from the other direction: OpenAI defined
// prompt_cache_breakpoint natively, and callers arriving through an Anthropic-shaped
// surface (or through breakpoint injection, which writes the neutral marker) express
// the same intent as cache_control. Translating here means one implementation serves
// both, and callers do not have to know which dialect their target speaks.
//
// Without this, OpenAIResponsesRequestInput.MarshalJSON deletes the marker and
// puts nothing in its place, so Claude prompt caching never activates on the
// Responses path (#6290). The Chat path needs no equivalent: OpenRouter accepts
// cache_control verbatim there, so OpenAIChatRequest.MarshalJSON simply keeps it
// behind its keepCacheControl branch (#4203).
//
// Two deliberate limits, both forced by the wire format rather than chosen:
//
//   - Only input_text blocks are marked. The OpenRouter doc places the
//     breakpoint on a text content block and names input_text as its Responses
//     spelling. Marking output_text would be an unverified capability claim, and
//     a rejected field costs more than the miss it would fix.
//   - Tool definitions are not marked. schemas.ResponsesTool has no
//     PromptCacheBreakpoint field and neither target documents a tool-level
//     Responses breakpoint.
//   - input_image and input_file blocks, and function_call_output items, are
//     marked only when openAIFamily is set, which the caller derives from the
//     OpenAI half of the gate. OpenAI's Responses reference accepts
//     prompt_cache_breakpoint on input_text, input_image and input_file parts,
//     both in a message and inside a function_call_output; OpenRouter documents
//     only input_text. The tool-output case is the turn Claude Code produces
//     after every tool call: its marker sits on the tool_result, which the
//     Anthropic converter carries as message-level CacheControl (string body) or
//     as a marker on an output block. A bare string body is promoted to a single
//     input_text block so the marker has somewhere to live, and
//     isFunctionCallOutputBlocksFlattenable then declines to collapse it back
//     into a string.
//
// A cache_control marker's TTL is not carried across. prompt_cache_breakpoint.ttl
// accepts only "30m" or "12h", and neither matches cache_control's 5m / "1h"
// (https://platform.claude.com/docs/en/build-with-claude/prompt-caching): turning "1h"
// into "12h" would double the write price behind the caller's back. A client wanting
// 12h sends prompt_cache_breakpoint.ttl itself; it passes through on OpenAI, Azure
// and OpenRouter, and is dropped for Bedrock Mantle, which rejects it.
//
// messages is this function's own slice, but each element's Content pointer and
// the block array beneath it still alias bifrostReq.Input, which plugins and the
// fallback chain reuse. Both are copied before a marker is written.
func applyResponsesCacheBreakpoints(messages []schemas.ResponsesMessage, openAIFamily bool, ceiling int) {
	// Locate every markable block in render order, and count the breakpoints the
	// caller already set, before anything is copied. A toolOutput ref addresses a
	// function_call_output item: block is the index into its output blocks, or -1
	// when the output is a bare string that must be promoted first.
	type blockRef struct {
		msg, block int
		toolOutput bool
	}
	var refs []blockRef
	existing := 0
	// "ephemeral" is the only cache type Anthropic defines, and nothing upstream
	// of here validates it. Converting an empty or unknown type would manufacture
	// a valid breakpoint out of a malformed marker and spend clamp budget on it,
	// so require the documented value.
	isEphemeral := func(cc *schemas.CacheControl) bool {
		return cc != nil && cc.Type == schemas.CacheControlTypeEphemeral
	}
	for i := range messages {
		if messages[i].Content != nil {
			for j, block := range messages[i].Content.ContentBlocks {
				if block.PromptCacheBreakpoint != nil {
					existing++
					continue
				}
				if !isEphemeral(block.CacheControl) || !isMarkableResponsesInputBlock(block, openAIFamily) {
					continue
				}
				refs = append(refs, blockRef{msg: i, block: j})
			}
		}
		if messages[i].Type == nil || *messages[i].Type != schemas.ResponsesMessageTypeFunctionCallOutput ||
			messages[i].ResponsesToolMessage == nil || messages[i].ResponsesToolMessage.Output == nil {
			continue
		}
		output := messages[i].ResponsesToolMessage.Output
		if blocks := output.ResponsesFunctionToolCallOutputBlocks; blocks != nil {
			// A marker already on a block counts against the budget whether or
			// not this target may mark tool outputs.
			marked := -1
			for j, block := range blocks {
				if block.PromptCacheBreakpoint != nil {
					existing++
					continue
				}
				if openAIFamily && isEphemeral(block.CacheControl) && isMarkableResponsesToolOutputBlock(block) {
					marked = j
				}
			}
			if marked < 0 && openAIFamily && isEphemeral(messages[i].CacheControl) {
				// Message-level marker with a block body: mark the last markable
				// block, which is the end of the item and so the end of the cached prefix.
				for j := len(blocks) - 1; j >= 0; j-- {
					if isMarkableResponsesToolOutputBlock(blocks[j]) && blocks[j].PromptCacheBreakpoint == nil {
						marked = j
						break
					}
				}
			}
			if marked >= 0 {
				refs = append(refs, blockRef{msg: i, block: marked, toolOutput: true})
			}
		} else if openAIFamily && output.ResponsesToolCallOutputStr != nil && isEphemeral(messages[i].CacheControl) {
			refs = append(refs, blockRef{msg: i, block: -1, toolOutput: true})
		}
	}
	if len(refs) == 0 {
		return
	}

	// Spend only the budget the caller's own breakpoints leave behind. A caller
	// who sets more than the ceiling by hand owns that request and its upstream
	// error; Bifrost declines to manufacture one on top.
	budget := ceiling - existing
	if budget <= 0 {
		return
	}
	// Caching is cumulative up to each breakpoint, so a marker later in render
	// order anchors a strictly longer prefix. When over budget, drop the
	// EARLIEST markers and keep the longest cached prefix, matching the
	// trade-off clampAnthropicCacheBreakpoints makes for the direct path.
	if len(refs) > budget {
		refs = refs[len(refs)-budget:]
	}

	breakpoint := func() *schemas.PromptCacheBreakpoint {
		return &schemas.PromptCacheBreakpoint{Mode: schemas.Ptr(PromptCacheBreakpointModeExplicit)}
	}
	copiedContent := make(map[int]bool, len(refs))
	for _, ref := range refs {
		if ref.toolOutput {
			// Copy the tool message, its output struct and the block slice: all
			// three still alias bifrostReq.Input. A message with one ref here never
			// also has a content ref, so no second copy map is needed.
			toolMsgCopy := *messages[ref.msg].ResponsesToolMessage
			outputCopy := *toolMsgCopy.Output
			if ref.block < 0 {
				text := *outputCopy.ResponsesToolCallOutputStr
				outputCopy.ResponsesToolCallOutputStr = nil
				outputCopy.ResponsesFunctionToolCallOutputBlocks = []schemas.ResponsesMessageContentBlock{{
					Type:                  schemas.ResponsesInputMessageContentBlockTypeText,
					Text:                  &text,
					PromptCacheBreakpoint: breakpoint(),
				}}
			} else {
				blocks := outputCopy.ResponsesFunctionToolCallOutputBlocks
				outputCopy.ResponsesFunctionToolCallOutputBlocks = append(
					make([]schemas.ResponsesMessageContentBlock, 0, len(blocks)), blocks...)
				outputCopy.ResponsesFunctionToolCallOutputBlocks[ref.block].PromptCacheBreakpoint = breakpoint()
			}
			toolMsgCopy.Output = &outputCopy
			messages[ref.msg].ResponsesToolMessage = &toolMsgCopy
			continue
		}
		if !copiedContent[ref.msg] {
			contentCopy := *messages[ref.msg].Content
			contentCopy.ContentBlocks = append(
				make([]schemas.ResponsesMessageContentBlock, 0, len(messages[ref.msg].Content.ContentBlocks)),
				messages[ref.msg].Content.ContentBlocks...,
			)
			messages[ref.msg].Content = &contentCopy
			copiedContent[ref.msg] = true
		}
		messages[ref.msg].Content.ContentBlocks[ref.block].PromptCacheBreakpoint = breakpoint()
	}
}

// stripResponsesCacheBreakpoints drops breakpoint ttl, or with ttlOnly false the whole breakpoint,
// in place on messages, copying any content or tool output it touches, since those still alias
// bifrostReq.Input.
func stripResponsesCacheBreakpoints(messages []schemas.ResponsesMessage, ttlOnly bool) {
	marked := func(b schemas.ResponsesMessageContentBlock) bool {
		return b.PromptCacheBreakpoint != nil && (!ttlOnly || b.PromptCacheBreakpoint.TTL != nil)
	}
	strip := func(blocks []schemas.ResponsesMessageContentBlock) []schemas.ResponsesMessageContentBlock {
		if !slices.ContainsFunc(blocks, marked) {
			return nil
		}
		out := append([]schemas.ResponsesMessageContentBlock(nil), blocks...)
		for j := range out {
			if !marked(out[j]) {
				continue
			}
			if !ttlOnly {
				out[j].PromptCacheBreakpoint = nil
				continue
			}
			bp := *out[j].PromptCacheBreakpoint
			bp.TTL = nil
			out[j].PromptCacheBreakpoint = &bp
		}
		return out
	}
	for i := range messages {
		if c := messages[i].Content; c != nil {
			if blocks := strip(c.ContentBlocks); blocks != nil {
				contentCopy := *c
				contentCopy.ContentBlocks = blocks
				messages[i].Content = &contentCopy
			}
		}
		if tm := messages[i].ResponsesToolMessage; tm != nil && tm.Output != nil {
			if blocks := strip(tm.Output.ResponsesFunctionToolCallOutputBlocks); blocks != nil {
				outputCopy := *tm.Output
				outputCopy.ResponsesFunctionToolCallOutputBlocks = blocks
				toolMsgCopy := *tm
				toolMsgCopy.Output = &outputCopy
				messages[i].ResponsesToolMessage = &toolMsgCopy
			}
		}
	}
}

// ToOpenAIResponsesRequest converts a Bifrost responses request to OpenAI format
// bareTextContentBlockType is the Anthropic/Gemini spelling of a text content block.
// OpenAI's Responses input only knows input_text / output_text, so the converter
// retags it by role.
const bareTextContentBlockType schemas.ResponsesMessageContentBlockType = "text"

// isNativeWebSearchCall reports whether message is a web_search_call that OpenAI itself
// produced: its id has OpenAI's "ws_" prefix and its status is one OpenAI defines.
// "ws_<n>" is excluded because Gemini synthesizes it for ID-less search calls
// (convertGeminiCandidatesToResponsesOutput, generateItemID), and OpenAI rejects an id
// it never issued.
func isNativeWebSearchCall(message schemas.ResponsesMessage) bool {
	if message.Type == nil || *message.Type != schemas.ResponsesMessageTypeWebSearchCall ||
		message.ID == nil {
		return false
	}
	suffix, ok := strings.CutPrefix(*message.ID, "ws_")
	if !ok || suffix == "" || strings.Trim(suffix, "0123456789") == "" {
		return false
	}
	return isWebSearchCallStatus(message.Status)
}

// isWebSearchCallStatus reports whether status is a value OpenAI accepts on a web_search_call input item.
func isWebSearchCallStatus(status *string) bool {
	if status == nil {
		return false
	}
	switch *status {
	case "in_progress", "searching", "completed", "failed", "incomplete":
		return true
	}
	return false
}

// checkResponsesInputMedia rejects, as an invalid request, input content the target model is
// known not to accept, so the caller gets a 400 naming the model (and fallbacks still run)
// instead of an upstream error or the model answering without the media. Known means the
// datasheet row says no or, with no row, the name fallback says no: flat audio is refused on
// OpenAI and Azure models other than gpt-6.3-astra and passes elsewhere, and a video reference
// is refused wherever the video_read tool would be dropped. Requests
// without such content only pay for the scan of their input blocks.
func checkResponsesInputMedia(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRequest) error {
	if req == nil {
		return nil
	}
	media := scanResponsesInputMedia(req.Input)
	if media == 0 {
		return nil
	}
	capModel := schemas.ResolveCanonicalModel(ctx, req.Model)
	baseProvider := schemas.ResolveBaseProvider(ctx, req.Provider)
	caps := schemas.ResolveModelCaps(baseProvider, capModel)
	fallback := defaultSupportsAstraInput(baseProvider, capModel)
	if media&inputMediaFlatAudio != 0 && !caps.SupportsResponsesAudioInput(fallback) {
		return utils.InvalidParamErrorf("invalid_value", "input", "model %q does not accept input_audio with audio_url or file_id on the Responses API; route the request to a model that does", req.Model)
	}
	// A reference is only read by the video_read tool, so it follows the tool's gate, not the input one.
	if media&inputMediaVideoReference != 0 && !caps.SupportsVideoRead(defaultSupportsAstraFeature(baseProvider, capModel)) {
		return utils.InvalidParamErrorf("invalid_value", "tools", "model %q does not accept input_video_reference; video_read needs a model that supports it", req.Model)
	}
	return nil
}

// inputMedia flags the gated content kinds scanResponsesInputMedia found.
type inputMedia uint8

const (
	inputMediaFlatAudio inputMedia = 1 << iota
	inputMediaVideoReference
)

// defaultSupportsAstraFeature is the name-based fallback for the tools and parameters
// gpt-6.3-astra introduced (video_read, persistent reasoning and its clock tool): with no
// datasheet row, only that model on OpenAI and Azure takes them, and they are dropped elsewhere.
func defaultSupportsAstraFeature(provider schemas.ModelProvider, model string) bool {
	return (provider == schemas.OpenAI || provider == schemas.Azure) && schemas.IsGPT63AstraModel(model)
}

// defaultSupportsAstraInput is the name-based fallback for content gpt-6.3-astra introduced:
// on OpenAI and Azure only that model takes it; elsewhere Bifrost does not know, so it passes.
func defaultSupportsAstraInput(provider schemas.ModelProvider, model string) bool {
	switch provider {
	case schemas.OpenAI, schemas.Azure:
		return schemas.IsGPT63AstraModel(model)
	}
	return true
}

// scanResponsesInputMedia reports which gated content kinds the messages and tool outputs in
// input carry: a flat input_audio block (see ResponsesMessageContentBlock.HasFlatAudio) or an
// input_video_reference.
func scanResponsesInputMedia(input []schemas.ResponsesMessage) inputMedia {
	var found inputMedia
	for i := range input {
		if input[i].Content != nil {
			found |= scanResponsesBlocksMedia(input[i].Content.ContentBlocks)
		}
		found |= scanResponsesBlocksMedia(responsesToolOutputBlocks(&input[i]))
	}
	return found
}

func scanResponsesBlocksMedia(blocks []schemas.ResponsesMessageContentBlock) inputMedia {
	var found inputMedia
	for j := range blocks {
		if blocks[j].Type == schemas.ResponsesInputMessageContentBlockTypeVideoReference {
			found |= inputMediaVideoReference
		} else if blocks[j].HasFlatAudio() {
			found |= inputMediaFlatAudio
		}
	}
	return found
}

func ToOpenAIResponsesRequest(ctx *schemas.BifrostContext, bifrostReq *schemas.BifrostResponsesRequest) *OpenAIResponsesRequest {
	if bifrostReq == nil || bifrostReq.Input == nil {
		return nil
	}
	// Anthropic's per-message effort has no OpenAI equivalent: the effort-only items are
	// dropped and the effort in effect becomes reasoning.effort.
	bifrostReq = bifrostReq.HoistPerMessageEffort()

	// Canonical model for capability gating only.
	capModel := schemas.ResolveCanonicalModel(ctx, bifrostReq.Model)
	baseProvider := schemas.ResolveBaseProvider(ctx, bifrostReq.Provider)
	caps := schemas.ResolveModelCaps(baseProvider, capModel)

	var messages []schemas.ResponsesMessage
	// OpenAI models (except for gpt-oss) do not support reasoning content blocks, so we need to convert them to summaries, if there are any
	// OpenAI also doesn't support compaction content blocks, so we need to convert them to text blocks,
	// nor Anthropic's server-side fallback boundary markers, which are dropped outright.
	messages = make([]schemas.ResponsesMessage, 0, len(bifrostReq.Input))
	// Tools lifted out of codex additional_tools items for providers that reject them.
	var hoistedTools []schemas.ResponsesTool
	developerAsSystem := !caps.SupportsDeveloperRole(true)
	keepAdditionalTools := supportsAdditionalToolsItem(bifrostReq.Provider)
	fillDescriptions := !supportsEmptyToolDescription(bifrostReq.Provider)
	keepsReasoningItemIDs := baseProvider == schemas.BedrockMantle || baseProvider == schemas.Bedrock
	joinsReasoningBlocks := baseProvider == schemas.VLLM
	keepConfigurationUpdate := supportsConfigurationUpdateItem(ctx, bifrostReq.Provider)
	persistentReasoning := caps.SupportsPersistentReasoning(defaultSupportsAstraFeature(baseProvider, capModel))
	droppedExperimental := false
	replayAssistantTextAsInput := isMantleGPTOSSResponses(ctx, bifrostReq.Provider, capModel)
	// Like Codex, send encrypted_function_args to OpenAI only; custom providers are not assumed to be OpenAI.
	keepEncryptedFunctionArgs := bifrostReq.Provider == schemas.OpenAI
	replayComputerActions := bifrostReq.Params != nil && slices.ContainsFunc(bifrostReq.Params.Tools, func(t schemas.ResponsesTool) bool {
		return t.Type == schemas.ResponsesToolTypeComputer
	})
	signedSearches := schemas.SignedToolSearchCalls(bifrostReq.Input)
	for _, message := range bifrostReq.Input {
		if message.Type != nil && *message.Type == schemas.ResponsesMessageTypeAdditionalTools {
			if !keepAdditionalTools {
				hoistedTools = append(hoistedTools, hoistAdditionalTools(message)...)
				continue
			}
			if fillDescriptions {
				message = normalizeAdditionalToolsDescriptions(message)
			}
		}
		if message.Type != nil && *message.Type == schemas.ResponsesMessageTypeConfigurationUpdate {
			// A configuration update cannot switch on persistent reasoning the request itself loses.
			// This runs before the provider-wide skip so a dropped item still reports it.
			if !persistentReasoning {
				stripped, changed, keep := message.WithoutReasoningExperimental()
				if changed {
					droppedExperimental = true
					if !keep {
						continue
					}
					message = stripped
				}
			}
			if !keepConfigurationUpdate {
				continue
			}
		}
		// Role is swapped for a new pointer, so the caller's message keeps "developer".
		if developerAsSystem && (message.Type == nil || *message.Type == schemas.ResponsesMessageTypeMessage) &&
			message.Role != nil && *message.Role == schemas.ResponsesInputMessageRoleDeveloper {
			message.Role = new(schemas.ResponsesInputMessageRoleSystem)
		}
		// First, check if message has compaction/fallback content blocks and rewrite them
		if message.Content != nil && len(message.Content.ContentBlocks) > 0 {
			needsRewrite := false
			for _, block := range message.Content.ContentBlocks {
				if block.Type == schemas.ResponsesOutputMessageContentTypeCompaction ||
					block.Type == schemas.ResponsesOutputMessageContentTypeFallback ||
					block.Type == schemas.ResponsesInputMessageContentBlockTypeToolAddition ||
					block.Type == schemas.ResponsesInputMessageContentBlockTypeToolRemoval {
					needsRewrite = true
					break
				}
			}

			if needsRewrite {
				// Create a new message with converted content blocks
				newMessage := message
				newContentBlocks := make([]schemas.ResponsesMessageContentBlock, 0, len(message.Content.ContentBlocks))

				for _, block := range message.Content.ContentBlocks {
					switch block.Type {
					case schemas.ResponsesOutputMessageContentTypeCompaction:
						// Convert compaction block to text block
						if block.ResponsesOutputMessageContentCompaction != nil && block.ResponsesOutputMessageContentCompaction.Summary != "" {
							newContentBlocks = append(newContentBlocks, schemas.ResponsesMessageContentBlock{
								Type: schemas.ResponsesOutputMessageContentTypeText,
								Text: schemas.Ptr(block.ResponsesOutputMessageContentCompaction.Summary),
							})
						}
						// If summary is empty, skip the block entirely
					case schemas.ResponsesOutputMessageContentTypeFallback:
						// Anthropic-only server-side fallback boundary marker. Unlike
						// compaction it carries no user content (only from/to model
						// names), so drop it rather than rendering it as text.
					case schemas.ResponsesInputMessageContentBlockTypeToolAddition,
						schemas.ResponsesInputMessageContentBlockTypeToolRemoval:
						// Anthropic-only mid-conversation tool change; OpenAI has no
						// per-turn tool-set edit and rejects unknown block types.
					default:
						// Keep every other block as-is
						newContentBlocks = append(newContentBlocks, block)
					}
				}

				// Only update if we have blocks remaining after conversion
				if len(newContentBlocks) > 0 {
					newMessage.Content = &schemas.ResponsesMessageContent{
						ContentBlocks: newContentBlocks,
					}
					message = newMessage
				} else {
					// Nothing survived (empty-summary compaction and/or fallback markers)
					continue
				}
			}
		}

		// A bare "text" content block (the Anthropic/Gemini spelling) is not an OpenAI
		// content part: OpenAI rejects it with "Invalid value: 'text'". Retag by role,
		// output_text on assistant history and input_text elsewhere, before the later
		// passes that key on those canonical types. Clone the blocks first; the caller's
		// input (shared with fallback providers) stays untouched.
		if message.Content != nil && (message.Type == nil || *message.Type == schemas.ResponsesMessageTypeMessage) {
			for _, b := range message.Content.ContentBlocks {
				if b.Type != bareTextContentBlockType {
					continue
				}
				target := schemas.ResponsesInputMessageContentBlockTypeText
				if message.Role != nil && *message.Role == schemas.ResponsesInputMessageRoleAssistant {
					target = schemas.ResponsesOutputMessageContentTypeText
				}
				contentCopy := *message.Content
				contentCopy.ContentBlocks = slices.Clone(message.Content.ContentBlocks)
				for i := range contentCopy.ContentBlocks {
					if contentCopy.ContentBlocks[i].Type == bareTextContentBlockType {
						contentCopy.ContentBlocks[i].Type = target
					}
				}
				message.Content = &contentCopy
				break
			}
		}

		// OpenAI's Responses schema requires "detail" on input_image items, and strict
		// downstream validators (e.g. vLLM importing the official OpenAI types) reject
		// requests without it. Blocks converted from non-OpenAI surfaces (Anthropic,
		// Gemini, Cohere, chat bridge) never carry one, so default missing values to "auto".
		message = defaultImageDetail(message)

		if replayComputerActions {
			message = computerCallActionAsActions(message)
		}

		if replayAssistantTextAsInput {
			message = assistantOutputTextAsInputText(message)
		}

		// Strip provider reasoning signatures (e.g. Gemini thoughtSignatures smuggled into
		// call_id as "<baseID>_ts_<sig>") from tool call IDs, but only when the id exceeds
		// OpenAI's limit — shorter IDs are left intact so distinct upstream IDs are preserved.
		// Deterministic, so a call and its output still match. Clone first — the
		// ResponsesToolMessage pointer is shared with the caller's input.
		var searchID *string // a tool search item's id as its pair holds it, before it is shortened
		if message.ResponsesToolMessage != nil {
			searchID = message.ResponsesToolMessage.CallID
		}
		if message.ResponsesToolMessage != nil && message.ResponsesToolMessage.CallID != nil &&
			len(*message.ResponsesToolMessage.CallID) > MaxToolCallIDLength {
			if stripped := utils.StripThoughtSignature(*message.ResponsesToolMessage.CallID); stripped != *message.ResponsesToolMessage.CallID {
				toolMsgCopy := *message.ResponsesToolMessage
				toolMsgCopy.CallID = &stripped
				message.ResponsesToolMessage = &toolMsgCopy
			}
		}

		// Older Claude streams minted long IDs for inline assistant messages.
		// OpenAI can replay the history from its content alone.
		if (baseProvider == schemas.OpenAI || baseProvider == schemas.Azure) &&
			message.ID != nil && len(*message.ID) > MaxToolCallIDLength &&
			(message.Type == nil || *message.Type == schemas.ResponsesMessageTypeMessage) &&
			message.Role != nil && *message.Role == schemas.ResponsesInputMessageRoleAssistant && message.Content != nil {
			message.ID = nil
		}

		// OpenAI requires an input function_call item's id to begin with "fc". Foreign
		// histories (e.g. Gemini streaming reuses the "<id>_ts_<sig>" call id as the item
		// id) trip this even through a fallback. The id is optional on input, so drop it;
		// call_id is left intact so the function_call_output still pairs with its call.
		// message is a value copy, so the caller's input is untouched.
		if message.Type != nil && *message.Type == schemas.ResponsesMessageTypeFunctionCall &&
			message.ID != nil && *message.ID != "" && !strings.HasPrefix(*message.ID, "fc") {
			message.ID = nil
		}
		// A custom_tool_call id must begin with "ctc".
		if message.Type != nil && *message.Type == schemas.ResponsesMessageTypeCustomToolCall &&
			message.ID != nil && *message.ID != "" && !strings.HasPrefix(*message.ID, "ctc") {
			message.ID = nil
		}

		// OpenAI accepts role only on message input items.
		if (message.Type != nil && *message.Type != schemas.ResponsesMessageTypeMessage) ||
			(message.Type == nil && message.ResponsesReasoning != nil) {
			message.Role = nil
		}

		// Gemini streaming sets status on all item types, but OpenAI rejects status on input.
		// Strip it except where replay requires it. message is a value copy, so the caller's input is
		// untouched.
		switch {
		case message.Type != nil && (*message.Type == schemas.ResponsesMessageTypeApplyPatchCall ||
			*message.Type == schemas.ResponsesMessageTypeApplyPatchCallOutput):
			// OpenAI requires status here, and it carries whether the patch failed.
		case message.Type != nil && *message.Type == schemas.ResponsesMessageTypeFunctionCallOutput &&
			message.Status != nil && *message.Status == "incomplete":
			// "incomplete" on a function_call_output is the only marker a failed tool
			// result has left on this surface: the chat path strips is_error on the
			// OpenAI wire, and `error` on an input item is rejected outright. Dropping
			// it too would make a failed tool call indistinguishable from a successful
			// one. Only this value is kept; any other status is still stripped.
		case isNativeWebSearchCall(message):
			// A web_search_call that keeps its native "ws_" id is OpenAI's own item, where
			// id and status are both required on replay ("Missing required parameter:
			// input[N].status" otherwise). Foreign ids and statuses (Gemini) are still stripped.
		case message.Type != nil && *message.Type == schemas.ResponsesMessageTypeWebSearchCall &&
			message.ID == nil && isWebSearchCallStatus(message.Status):
			// A replayed web_search_call without an id still needs a valid status.
		case message.Type != nil && *message.Type == schemas.ResponsesMessageTypeMessage &&
			message.Role != nil && *message.Role == schemas.ResponsesInputMessageRoleAssistant &&
			message.ID != nil && *message.ID != "" && message.Status != nil &&
			(*message.Status == "completed" || *message.Status == "in_progress" || *message.Status == "incomplete"):
			// An assistant message that keeps its id is a ResponseOutputMessageParam, where
			// id and status are both required. Dropping only the status leaves an item that
			// matches neither input shape, and strict validators reject it.
		default:
			message.Status = nil
		}

		// Gemini streaming generates non-standard IDs for reasoning items (msg_<id>_reasoning_N,
		// reasoning_N) and function_call_output items (func_resp_<id>). OpenAI rejects these.
		// Drop them; the call_id and output pairing are unaffected. message is a value copy.
		// But preserve native OpenAI reasoning IDs (rs_ prefix) which are needed for replay.
		// Mantle (bedrock_mantle, and bedrock's Mantle route) requires an id on a replayed
		// reasoning item and accepts any value, including the msg_ ids it mints itself;
		// bedrock-runtime's OpenAI surface accepts any id too.
		if message.Type != nil && (*message.Type == schemas.ResponsesMessageTypeReasoning ||
			*message.Type == schemas.ResponsesMessageTypeFunctionCallOutput ||
			*message.Type == schemas.ResponsesMessageTypeWebSearchCall) &&
			message.ID != nil && *message.ID != "" &&
			!(*message.Type == schemas.ResponsesMessageTypeReasoning &&
				(strings.HasPrefix(*message.ID, "rs_") || keepsReasoningItemIDs)) &&
			!isNativeWebSearchCall(message) {
			message.ID = nil
		}

		// Preserve the name on unsolicited outputs: OpenAI requires it when there is
		// no call_id. Keep stripping Gemini's redundant name on paired outputs for
		// compatibility with backends that reject it. message is a value copy.
		if message.Type != nil && *message.Type == schemas.ResponsesMessageTypeFunctionCallOutput &&
			message.ResponsesToolMessage != nil && message.ResponsesToolMessage.Name != nil &&
			message.ResponsesToolMessage.CallID != nil && *message.ResponsesToolMessage.CallID != "" {
			// Clone to avoid mutating the caller's input
			toolMsgCopy := *message.ResponsesToolMessage
			toolMsgCopy.Name = nil
			message.ResponsesToolMessage = &toolMsgCopy
		}

		// Strip signatures (e.g., Gemini thoughtSignature) from content blocks.
		// OpenAI does not accept this field on input. Only mutate if a signature exists;
		// copy message.Content and clone the ContentBlocks slice before clearing to preserve
		// the caller's data and avoid data races with fallback providers.
		if message.Content != nil {
			for _, b := range message.Content.ContentBlocks {
				if b.Signature == nil {
					continue
				}
				// Signature found; copy content and blocks before clearing
				contentCopy := *message.Content
				contentCopy.ContentBlocks = slices.Clone(message.Content.ContentBlocks)
				for i := range contentCopy.ContentBlocks {
					contentCopy.ContentBlocks[i].Signature = nil
				}
				message.Content = &contentCopy
				break
			}
		}

		// OpenAI's web_search_call input item carries only id, status and action. The
		// Gemini-shaped history also sets call_id and name, which OpenAI rejects with
		// "Unknown parameter: input[N].call_id". Clone before clearing.
		if message.Type != nil && *message.Type == schemas.ResponsesMessageTypeWebSearchCall &&
			message.ResponsesToolMessage != nil &&
			(message.ResponsesToolMessage.CallID != nil || message.ResponsesToolMessage.Name != nil) {
			toolMsgCopy := *message.ResponsesToolMessage
			toolMsgCopy.CallID = nil
			toolMsgCopy.Name = nil
			message.ResponsesToolMessage = &toolMsgCopy
		}

		// Clone before clearing: the ResponsesToolMessage pointer is shared with the caller's input.
		if !keepEncryptedFunctionArgs && message.ResponsesToolMessage != nil && message.ResponsesToolMessage.EncryptedFunctionArgs != nil {
			toolMsgCopy := *message.ResponsesToolMessage
			toolMsgCopy.EncryptedFunctionArgs = nil
			message.ResponsesToolMessage = &toolMsgCopy
		}

		// arguments is a required string on function_call items. Gemini streaming emits
		// "" for argument-less calls and foreign histories may omit the field; OpenAI
		// rejects both with "Missing required parameter: input[N].arguments", so send the
		// empty object. Clone before setting.
		if message.Type != nil && *message.Type == schemas.ResponsesMessageTypeFunctionCall &&
			(message.ResponsesToolMessage == nil || message.ResponsesToolMessage.Arguments == nil ||
				*message.ResponsesToolMessage.Arguments == "") {
			var toolMsgCopy schemas.ResponsesToolMessage
			if message.ResponsesToolMessage != nil {
				toolMsgCopy = *message.ResponsesToolMessage
			}
			toolMsgCopy.Arguments = schemas.Ptr("{}")
			message.ResponsesToolMessage = &toolMsgCopy
		}

		// summary is a required array on reasoning items. A reasoning item that arrives
		// without one (a foreign shape the schema could not map) must still carry
		// "summary": [] - OpenAI accepts that and rejects the item without the field;
		// a nil slice would marshal as null. Clone before setting.
		if message.Type != nil && *message.Type == schemas.ResponsesMessageTypeReasoning {
			if message.ResponsesReasoning == nil {
				message.ResponsesReasoning = &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}
			} else if message.ResponsesReasoning.Summary == nil {
				reasoningCopy := *message.ResponsesReasoning
				reasoningCopy.Summary = []schemas.ResponsesReasoningSummary{}
				message.ResponsesReasoning = &reasoningCopy
			}
		}

		// Codex replays assistant message items with summary:null and encrypted_content, which
		// decode into the embedded ResponsesReasoning. The content is the turn itself: keep it.
		// Drop the token for every model: OpenAI never mints encrypted_content on a message item
		// and rejects any it receives, and the fail-soft retry would then also strip the genuine
		// reasoning items' tokens. Separate reasoning items are handled below, unchanged.
		if message.Type != nil && (*message.Type == schemas.ResponsesMessageTypeToolSearchCall || *message.Type == schemas.ResponsesMessageTypeToolSearchOutput) {
			// A tool search item's encrypted_content is Google's signature, which only Google reads.
			stripped, signed := message.WithoutEncryptedContent()
			message = stripped
			message.ResponsesReasoning = nil
			if !signed && searchID != nil {
				_, signed = signedSearches[*searchID]
			}
			if signed && !message.IsClientToolSearchItem() {
				// A signed pair is Google's, which pairs a call and its output by call_id; OpenAI's hosted
				// items have none, so both are rebuilt with the other providers' (replayTypedToolSearchCalls).
				message = message.WithoutPreservedBytes()
			}
			messages = append(messages, message)
		} else if message.ResponsesReasoning != nil && len(message.ResponsesReasoning.Summary) == 0 &&
			message.Type != nil && *message.Type == schemas.ResponsesMessageTypeMessage {
			message.ResponsesReasoning = nil
			messages = append(messages, message)
		} else if message.ResponsesReasoning != nil {
			usesContentBlocks := caps.SupportsReasoningContentBlocks(defaultSupportsReasoningContentBlocks(baseProvider, capModel))
			isReasoning := caps.SupportsReasoning(IsOpenAIReasoningModel(capModel))

			// Models that read reasoning from summary[] have nothing to gain from a
			// reasoning-only message carrying content blocks alone, so skip it.
			// For non-reasoning models (e.g., gpt-4o), also skip when EncryptedContent is present since
			// these models don't produce encrypted reasoning — any encrypted content is cross-provider
			// (e.g., Gemini ThoughtSignatures) and cannot be decrypted by OpenAI.
			if len(message.ResponsesReasoning.Summary) == 0 &&
				message.Content != nil &&
				len(message.Content.ContentBlocks) > 0 &&
				!usesContentBlocks &&
				(message.ResponsesReasoning.EncryptedContent == nil || !isReasoning) {
				continue
			}

			// Models that read reasoning from content blocks need the summaries rewritten as blocks
			if len(message.ResponsesReasoning.Summary) > 0 && usesContentBlocks &&
				(message.Content == nil || len(message.Content.ContentBlocks) == 0) {
				var newMessage schemas.ResponsesMessage
				newMessage.ID = message.ID
				newMessage.Type = message.Type
				newMessage.Status = message.Status
				newMessage.Role = message.Role

				// Convert summaries to content blocks
				contentBlocks := make([]schemas.ResponsesMessageContentBlock, 0, len(message.ResponsesReasoning.Summary))
				for _, summary := range message.ResponsesReasoning.Summary {
					contentBlocks = append(contentBlocks, schemas.ResponsesMessageContentBlock{
						Type: schemas.ResponsesOutputMessageContentTypeReasoning,
						Text: schemas.Ptr(summary.Text),
					})
				}
				if joinsReasoningBlocks {
					contentBlocks = joinReasoningBlocks(contentBlocks)
				}
				newMessage.Content = &schemas.ResponsesMessageContent{
					ContentBlocks: contentBlocks,
				}
				newMessage.ResponsesReasoning = &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}
				messages = append(messages, newMessage)
			} else {
				// Clone the embedded pointer to avoid mutating the original input
				reasoningCopy := *message.ResponsesReasoning
				message.ResponsesReasoning = &reasoningCopy
				// Strip cross-provider encrypted content that non-reasoning models cannot decrypt.
				// Reasoning models (o1/o3/o4/GPT-5) may use EncryptedContent for multi-turn state.
				// Compaction items always carry encrypted_content and must never be stripped.
				isCompactionMessage := message.Type != nil && *message.Type == schemas.ResponsesMessageTypeCompaction
				if !isReasoning && !isCompactionMessage {
					message.ResponsesReasoning.EncryptedContent = nil
				}
				// Only gpt-oss carries its reasoning in reasoning_text content blocks. Every
				// other OpenAI/Azure reasoning model keeps its retained state in summary +
				// encrypted_content and caps reasoning.content at zero entries, rejecting a
				// populated array with "Invalid 'input[N].content': array too long. Expected
				// an array with maximum length 0". Replayed items reach us with content anyway:
				// Anthropic thinking blocks translate into reasoning_text blocks (with Anthropic
				// signatures attached), and the response path can round-trip content as a string.
				// message is a value copy, so reassign its Content pointer without mutating the
				// caller's input.
				if message.Content != nil {
					switch {
					case !usesContentBlocks:
						// Summary and encrypted_content already carry everything OpenAI will accept.
						message.Content = nil
					case message.Content.ContentStr != nil:
						// OpenAI types reasoning.content as an array of reasoning_text blocks, so a
						// string value is rejected ("expected an array ... got a string"): drop empty
						// strings, promote non-empty ones to a block.
						if text := *message.Content.ContentStr; text == "" {
							message.Content = nil
						} else {
							message.Content = &schemas.ResponsesMessageContent{
								ContentBlocks: []schemas.ResponsesMessageContentBlock{{
									Type: schemas.ResponsesOutputMessageContentTypeReasoning,
									Text: schemas.Ptr(text),
								}},
							}
						}
					case len(message.Content.ContentBlocks) == 0:
						message.Content = nil
					case joinsReasoningBlocks && len(message.Content.ContentBlocks) > 1:
						message.Content = &schemas.ResponsesMessageContent{ContentBlocks: joinReasoningBlocks(message.Content.ContentBlocks)}
					}
				}
				messages = append(messages, message)
			}
		} else if message.ResponsesToolMessage != nil {
			message.ResponsesToolMessage = openAIComputerToolMessage(message.ResponsesToolMessage)
			messages = append(messages, message)
		} else {
			messages = append(messages, message)
		}
	}
	if !caps.SupportsMidConversationSystem(true) {
		messages = inlineResponsesMidConversationSystem(messages)
	}
	// Targets that speak prompt_cache_breakpoint need the caching intent translated
	// out of cache_control, which their serializer would otherwise strip.
	// Match on the BASE provider, not the key the request arrived under. A custom
	// provider reports its own name ("my-openai"), which no case in either predicate
	// knows, so gating on the unresolved key sends every such request down the default
	// branch: the caller's cache_control is stripped by the serializer with nothing put
	// in its place, and the caller's breakpoint silently vanishes. The injector resolves the same way in
	// core/bifrost.go, and providers/utils does too; this call site was the odd one out.
	cachePromptProvider := schemas.ResolveBaseProvider(ctx, bifrostReq.Provider)
	if responsesUsesPromptCacheBreakpoints(caps, cachePromptProvider, capModel) {
		// Only the OpenAI family documents a breakpoint on image/file blocks and on
		// function_call_output content.
		openAIFamily := responsesIsOpenAIFamilyBreakpointTarget(caps, cachePromptProvider, capModel)
		var callerCacheOptions *schemas.PromptCacheOptions
		var extraParams map[string]interface{}
		if bifrostReq.Params != nil {
			callerCacheOptions = bifrostReq.Params.PromptCacheOptions
			extraParams = bifrostReq.Params.ExtraParams
		}
		applyResponsesCacheBreakpoints(messages, openAIFamily, promptCacheBreakpointCeiling(ctx, openAIFamily, callerCacheOptions, extraParams))
	}
	// Bedrock Mantle rejects prompt_cache_breakpoint.ttl on every model (no 12h there).
	if cachePromptProvider == schemas.BedrockMantle || cachePromptProvider == schemas.Bedrock {
		stripResponsesCacheBreakpoints(messages, true)
	}
	// Google Cloud rejects prompt_cache_breakpoint until the datasheet turns it on, so a caller's own is dropped too.
	if cachePromptProvider == schemas.Vertex && !responsesUsesPromptCacheBreakpoints(caps, cachePromptProvider, capModel) {
		stripResponsesCacheBreakpoints(messages, false)
	}

	// Updating params
	params := bifrostReq.Params
	asyncToolsSupported := caps.SupportsAsyncTools(defaultSupportsAsyncTools(capModel))
	messages = normalizeAsyncCallItems(messages, asyncToolsSupported)
	// Create the responses request with properly mapped parameters
	req := &OpenAIResponsesRequest{
		Model:    bifrostReq.Model,
		Provider: bifrostReq.Provider,
		Input: OpenAIResponsesRequestInput{
			OpenAIResponsesRequestInputArray: messages,
		},
	}
	// Vertex returns meta/muse-* but its /publishers/meta/ endpoint rejects
	// the redundant publisher in the request body. Keep the caller's ID intact.
	if baseProvider == schemas.Vertex && strings.HasPrefix(req.Model, "meta/muse-") {
		req.Model = strings.TrimPrefix(req.Model, "meta/")
	}

	if params != nil {
		req.ResponsesParameters = *params
		// prompt_cache_options is a gpt-5.6+ model field, valid on any host serving one except
		// Google Cloud, which rejects it until the datasheet says otherwise.
		if !caps.SupportsPromptCacheBreakpoint(schemas.ModelSupportsPromptCacheBreakpoint(capModel) && cachePromptProvider != schemas.Vertex) ||
			caps.FieldUnsupported(schemas.FieldPromptCacheOptions, false) {
			req.PromptCacheOptions = nil
		}
		// Bedrock Mantle accepts only "30m" for prompt_cache_options.ttl
		if opts := req.PromptCacheOptions; opts != nil && opts.TTL != nil && *opts.TTL != "30m" &&
			(cachePromptProvider == schemas.BedrockMantle || cachePromptProvider == schemas.Bedrock) {
			optsCopy := *opts
			optsCopy.TTL = nil
			req.PromptCacheOptions = &optsCopy
		}
		// OpenRouter Responses accepts prompt_cache_options only with mode "explicit" and 400s
		// on anything else; implicit caching is its default without the object, so drop it.
		if opts := req.PromptCacheOptions; opts != nil && (opts.Mode == nil || *opts.Mode != "explicit") &&
			cachePromptProvider == schemas.OpenRouter {
			req.PromptCacheOptions = nil
		}
		if req.BackgroundOptions != nil && caps.FieldUnsupported(schemas.FieldBackgroundOptions, false) {
			req.BackgroundOptions = nil
		}
		req.ServiceTier = serviceTierForModel(caps, req.ServiceTier)
		if req.ResponsesParameters.MaxOutputTokens != nil && *req.ResponsesParameters.MaxOutputTokens < MinMaxCompletionTokens {
			req.ResponsesParameters.MaxOutputTokens = schemas.Ptr(MinMaxCompletionTokens)
		}
		// Drop user field if it exceeds OpenAI's 64 character limit
		req.ResponsesParameters.User = SanitizeUserField(req.ResponsesParameters.User)
		// Fable 5.1+ rejects forced tool use outright. Drop the choice so the model
		// answers under the default "auto" rather than the provider returning a 400.
		if req.ResponsesParameters.ToolChoice.IsForced() &&
			!caps.SupportsForcedToolChoice(schemas.DefaultSupportsForcedToolChoice(capModel)) {
			req.ResponsesParameters.ToolChoice = nil
		}
		// The Anthropic integration emits the provider-generic forced tool choice "any".
		// OpenAI accepts only "none", "auto" and "required" as string tool choices and
		// rejects "any" with HTTP 400, so map it to "required" on a copy of the choice
		// without mutating the caller's parameters. Destinations that accept "any"
		// natively keep it.
		if tc := req.ResponsesParameters.ToolChoice; tc != nil && tc.ResponsesToolChoiceStr != nil &&
			*tc.ResponsesToolChoiceStr == string(schemas.ResponsesToolChoiceTypeAny) &&
			!caps.ToolChoiceAnySupported(toolChoiceAnySupported(bifrostReq.Provider, capModel)) {
			req.ResponsesParameters.ToolChoice = &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStr: schemas.Ptr(string(schemas.ResponsesToolChoiceTypeRequired)),
			}
		}

		// Handle reasoning parameter: OpenAI uses effort-based reasoning
		// Priority: effort (native) > max_tokens (estimated)
		if req.ResponsesParameters.Reasoning != nil {
			// Clone the Reasoning pointer to avoid mutating the original params
			reasoningCopy := *req.ResponsesParameters.Reasoning
			req.ResponsesParameters.Reasoning = &reasoningCopy
			if req.ResponsesParameters.Reasoning.Effort != nil {
				// Native field is provided, use it (and clear max_tokens)
				effort := *req.ResponsesParameters.Reasoning.Effort
				req.ResponsesParameters.Reasoning.Effort = schemas.Ptr(normalizeReasoningEffort(req.Provider, caps, effort))
				// Clear max_tokens since OpenAI doesn't use it
				req.ResponsesParameters.Reasoning.MaxTokens = nil
			} else if req.ResponsesParameters.Reasoning.MaxTokens != nil && req.ResponsesParameters.Reasoning.Experimental != nil && persistentReasoning {
				// OpenAI rejects an effort beside persistent reasoning, so the budget is not turned into one.
				req.ResponsesParameters.Reasoning.MaxTokens = nil
			} else if req.ResponsesParameters.Reasoning.MaxTokens != nil {
				// Estimate effort from max_tokens
				maxTokens := *req.ResponsesParameters.Reasoning.MaxTokens
				maxOutputTokens := utils.GetMaxOutputTokensOrDefault(req.Provider, capModel, DefaultCompletionMaxTokens)
				if req.ResponsesParameters.MaxOutputTokens != nil {
					maxOutputTokens = *req.ResponsesParameters.MaxOutputTokens
				}
				effort := utils.GetReasoningEffortFromBudgetTokens(maxTokens, MinReasoningMaxTokens, maxOutputTokens)
				req.ResponsesParameters.Reasoning.Effort = schemas.Ptr(effort)
				// Clear max_tokens since OpenAI doesn't use it
				req.ResponsesParameters.Reasoning.MaxTokens = nil
			}
			// A model that always reasons rejects "none"; "minimal" normalizes to its lowest level.
			if e := req.ResponsesParameters.Reasoning.Effort; e != nil && *e == schemas.ReasoningEffortNone &&
				!caps.CanDisableReasoning(defaultCanDisableReasoning(capModel)) {
				req.ResponsesParameters.Reasoning.Effort = schemas.Ptr(caps.NormalizeReasoningEffort(schemas.ReasoningEffortMinimal, defaultEffortControl(req.Provider, capModel)))
			}

			// Persistent reasoning goes only where it is known to run; the drop is reported below.
			if req.ResponsesParameters.Reasoning.Experimental != nil && !persistentReasoning {
				req.ResponsesParameters.Reasoning.Experimental = nil
				droppedExperimental = true
			}

			// summary:"none" is Anthropic-specific (maps to display:"omitted"); strip it for OpenAI.
			if req.ResponsesParameters.Reasoning.Summary != nil && *req.ResponsesParameters.Reasoning.Summary == "none" {
				req.ResponsesParameters.Reasoning.Summary = nil
			}

			// reasoning.context is gated per value: every OpenAI reasoning model takes
			// "auto"/"current_turn", but "all_turns" is a hard 400 before gpt-5.4
			// ("Unsupported value: 'all_turns' is not supported with the 'gpt-5-pro'
			// model"). Drop a value the model does not list so the request runs under
			// its own default instead of failing; the datasheet row
			// supported_reasoning_contexts overrides the name default. Other
			// OpenAI-compatible upstreams are left alone.
			// Match on the base provider: a custom provider built on OpenAI or Azure
			// reports its own key ("my-openai"), so gating on the unresolved key
			// would let an unsupported value through to the upstream 400.
			contextProvider := schemas.ResolveBaseProvider(ctx, bifrostReq.Provider)
			if c := req.ResponsesParameters.Reasoning.Context; c != nil &&
				(contextProvider == schemas.OpenAI || contextProvider == schemas.Azure || contextProvider == schemas.Vertex) &&
				!slices.Contains(caps.SupportedReasoningContexts(defaultReasoningContexts(capModel)), *c) {
				req.ResponsesParameters.Reasoning.Context = nil
			}

			// Bedrock's OpenAI-compatible surfaces accept only "auto". They answer
			// "concise" and "detailed" with a 400 ("Unsupported parameter:
			// 'reasoning.summary' is not supported with the ... model") even though the
			// schema advertises all three, on both bedrock-runtime and bedrock-mantle.
			// The Anthropic converter pins "detailed" for every Claude Code request, so
			// without this each such session fails on its first message. Narrow to a
			// summary the target can serve rather than dropping it: the caller asked to
			// see reasoning, and "auto" is the only way to say yes here.
			if summary := req.ResponsesParameters.Reasoning.Summary; summary != nil && *summary != "auto" {
				switch schemas.ResolveBaseProvider(ctx, bifrostReq.Provider) {
				case schemas.Bedrock, schemas.BedrockMantle:
					req.ResponsesParameters.Reasoning.Summary = schemas.Ptr("auto")
				}
			}

			// Handle xAI-specific parameter filtering
			// Strip reasoning_effort only for the models known to reject it; current-generation
			// models (grok-4.5, grok-4.6, grok-4.20-*) accept it.
			if bifrostReq.Provider == schemas.XAI &&
				caps.FieldUnsupported(schemas.FieldReasoningEffort,
					schemas.IsGrokReasoningModel(capModel) && !schemas.SupportsGrokReasoningEffort(capModel)) {
				req.ResponsesParameters.Reasoning.Effort = nil
			}

			// Baseten's /v1/responses takes reasoning.effort minimal through high only,
			// though its chat route takes none through max.
			if bifrostReq.Provider == schemas.Baseten {
				req.ResponsesParameters.Reasoning.Effort = clampBasetenResponsesEffort(req.ResponsesParameters.Reasoning.Effort)
			}

			// Handle OpenAI-specific parameter filtering
			// Only o1/o3 series models support reasoning.effort
			// Regular models like gpt-4o, gpt-4, gpt-3.5-turbo don't support it
			if (bifrostReq.Provider == schemas.OpenAI || bifrostReq.Provider == schemas.Azure) && !caps.SupportsReasoning(IsOpenAIReasoningModel(capModel)) {
				// Clear reasoning for non-reasoning OpenAI models to avoid API errors
				req.ResponsesParameters.Reasoning = nil
			}
		}

		effort := ""
		if req.ResponsesParameters.Reasoning != nil &&
			req.ResponsesParameters.Reasoning.Effort != nil {
			effort = *req.ResponsesParameters.Reasoning.Effort
		}
		if samplingParamUnsupported(caps, schemas.FieldTopP, capModel, effort) {
			req.ResponsesParameters.TopP = nil
		}
		// Only OpenAI hosts gate these; third-party gpt-oss hosts accept them.
		base := schemas.ResolveBaseProvider(ctx, bifrostReq.Provider)
		if base == schemas.OpenAI || base == schemas.Azure || ((base == schemas.BedrockMantle || base == schemas.Bedrock || base == schemas.Vertex) && !isGPTOSS(capModel)) {
			if samplingParamUnsupported(caps, schemas.FieldTemperature, capModel, effort) {
				req.ResponsesParameters.Temperature = nil
			}
			if samplingParamUnsupported(caps, schemas.FieldTopLogprobs, capModel, effort) {
				req.ResponsesParameters.TopLogProbs = nil
			}
			if samplingParamUnsupported(caps, schemas.FieldLogprobs, capModel, effort) &&
				slices.Contains(req.ResponsesParameters.Include, schemas.ResponsesIncludeOutputTextLogProbs) {
				// Clone: Include shares its backing array with bifrostReq.Params.
				req.ResponsesParameters.Include = slices.DeleteFunc(slices.Clone(req.ResponsesParameters.Include), func(s string) bool {
					return s == schemas.ResponsesIncludeOutputTextLogProbs
				})
			}
		}
		if base == schemas.OpenAI || base == schemas.Azure {
			// Codex asks for encrypted reasoning on every request; models that do not
			// reason reject it ("Encrypted content is not supported with this model").
			if !caps.SupportsReasoning(IsOpenAIReasoningModel(capModel)) &&
				slices.Contains(req.ResponsesParameters.Include, "reasoning.encrypted_content") {
				req.ResponsesParameters.Include = slices.DeleteFunc(slices.Clone(req.ResponsesParameters.Include), func(s string) bool {
					return s == "reasoning.encrypted_content"
				})
			}
		}
	}

	// Append tools hoisted out of additional_tools items. Runs after the params
	// assignment above, which would otherwise clobber Tools, and before the
	// normalization below so hoisted function tools get the same treatment.
	if len(hoistedTools) > 0 {
		req.Tools = append(append(make([]schemas.ResponsesTool, 0, len(req.Tools)+len(hoistedTools)), req.Tools...), hoistedTools...)
	}

	// Drop namespace tools the provider reserves; they are a hard 400. Runs after
	// the hoist so additional_tools namespaces get the same treatment, and before
	// filterUnsupportedTools so a substituted web_search goes through its copy path.
	// Match on the base provider: a custom provider built on bedrock reports its own
	// key, which neither the datasheet nor the fallback map knows, so the reserved
	// namespace would reach AWS.
	toolProvider := schemas.ResolveBaseProvider(ctx, bifrostReq.Provider)
	if reserved := resolveReservedToolNamespaces(toolProvider, capModel); len(reserved) > 0 && len(req.Tools) > 0 {
		substitute := toolProvider == schemas.BedrockMantle && caps.SupportsWebSearch(true)
		req.Tools = dropReservedNamespaceTools(req.Tools, reserved, substitute)
	}

	// Normalize function tool parameters for deterministic JSON serialization, and
	// default a nil strict to false — OpenAI resolves null to false anyway, while
	// strict-pydantic upstreams (e.g. sglang) reject the explicit null outright.
	// We must copy the Tools slice since it shares the backing array with bifrostReq.Params.Tools.
	if len(req.Tools) > 0 {
		flattenRoot := !caps.SupportsRootSchemaComposition(schemas.ModelSupportsRootSchemaComposition(capModel))
		normalizedTools := normalizeAsyncTools(req.Tools, asyncToolsSupported)
		for i, tool := range normalizedTools {
			if tool.Type == schemas.ResponsesToolTypeFunction &&
				tool.ResponsesToolFunction != nil {
				funcCopy := *tool.ResponsesToolFunction
				if funcCopy.Parameters != nil {
					funcCopy.Parameters = schemas.FlattenRootCompositionIf(funcCopy.Parameters, flattenRoot).Normalized()
				}
				if funcCopy.Strict == nil {
					funcCopy.Strict = new(false)
				}
				normalizedTools[i].ResponsesToolFunction = &funcCopy
			}
		}
		req.Tools = normalizedTools
	}

	// Filter out tools that the OpenAI-compatible target doesn't support.
	toolCaps := schemas.ResolveModelCaps(toolProvider, capModel)
	for _, toolType := range req.filterUnsupportedTools(supportsWebSearchContentTypes(toolCaps, toolProvider), toolProvider, toolCaps) {
		schemas.AppendToContextList(ctx, schemas.BifrostContextKeyDroppedUnsupportedTools, toolType)
	}
	req.provisionToolSearch(toolCaps.SupportsToolSearch(defaultSupportsToolSearch(toolProvider, capModel)))

	if bifrostReq.Params != nil {
		req.ExtraParams = bifrostReq.Params.ExtraParams
	}

	if ctx != nil && ctx.Value(schemas.BifrostContextKeyDisableStore) == true {
		req.Store = new(false)
		if _, ok := req.ExtraParams["store"]; ok {
			req.ExtraParams = maps.Clone(req.ExtraParams)
			req.ExtraParams["store"] = false
		}
	}

	if features, ok := ProviderFeatures[bifrostReq.Provider]; ok && !features.ContextManagement {
		req.ContextManagement = nil
		delete(req.ExtraParams, "context_management")
	}

	// access_programs (Daybreak) is defined only by OpenAI's own Responses API; the other
	// backends sharing this converter would reject or ignore it. Unlike the feature table
	// above this is default-closed, and keyed on the base provider so a custom provider
	// fronting OpenAI keeps it. req holds a copy of the params, so the caller's value
	// survives for a fallback to OpenAI.
	if req.AccessPrograms != nil && schemas.ResolveBaseProvider(ctx, bifrostReq.Provider) != schemas.OpenAI {
		req.AccessPrograms = nil
	}

	// Persistent reasoning dropped from the parameters or a configuration_update item is reported
	// once (x-bifrost-dropped-compat-params); the request runs as ordinary reasoning.
	if droppedExperimental {
		schemas.AppendToContextList(ctx, schemas.BifrostContextKeyCompatDroppedParams, "reasoning.experimental")
	}

	return req
}

// samplingParamUnsupported reports whether the model rejects a sampling field
// (top_p, temperature, top_logprobs, logprobs). The datasheet can mark it
// unsupported outright, or conditionally via "when_effort_none" — accepted only
// while reasoning is off. The fallback is name detection: OpenAI reasoning models
// (o1/o3 series, GPT-6) reject it, except GPT-5.x while effort is "none". An
// omitted effort counts as "none" only where that is the model's default: the
// datasheet's default_reasoning_effort, else GPT-5.1 through 5.4 by name. The
// -pro variants always reason, so they always strip.
// Gated on the OpenAI-family name rather than caps.SupportsReasoning:
// this asks whether the API rejects the field, which is not the same question for
// xAI/Groq.
func samplingParamUnsupported(caps schemas.ModelCaps, field, model, effort string) bool {
	effortIsNone := effort == schemas.ReasoningEffortNone || (effort == "" && !omittedEffortReasons(caps, model))
	// An outright unsupported_fields entry outranks the conditional label: the
	// row rejects the field whatever the effort. Probed with a false fallback so
	// only an explicit true short-circuits.
	if caps.FieldUnsupported(field, false) {
		return true
	}
	if caps.FieldCondition(field) == schemas.ConditionWhenEffortNone {
		return !effortIsNone
	}

	fallback := true
	if !IsOpenAIReasoningModel(model) {
		fallback = false
	} else {
		_, parsedModel := schemas.ParseModelString(model, schemas.OpenAI)
		modelLower := strings.ToLower(parsedModel)
		if strings.Contains(modelLower, "gpt-5.") && effortIsNone &&
			!strings.Contains(modelLower, "-pro") {
			fallback = false
		}
	}
	return caps.FieldUnsupported(field, fallback)
}

// filterUnsupportedTools removes tool types that OpenAI doesn't support
// defaultImageDetail fills "auto" into any input_image content block missing the
// detail field, in the message's own content and in a tool output's blocks (an
// image returned by a tool). Clones on write — the Content and Output pointers and
// the image block pointers inside them are shared with the caller's input.
func defaultImageDetail(message schemas.ResponsesMessage) schemas.ResponsesMessage {
	if message.Content != nil {
		if blocks, changed := withDefaultImageDetail(message.Content.ContentBlocks); changed {
			contentCopy := *message.Content
			contentCopy.ContentBlocks = blocks
			message.Content = &contentCopy
		}
	}
	if message.ResponsesToolMessage != nil && message.ResponsesToolMessage.Output != nil {
		if blocks, changed := withDefaultImageDetail(message.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks); changed {
			outputCopy := *message.ResponsesToolMessage.Output
			outputCopy.ResponsesFunctionToolCallOutputBlocks = blocks
			toolMsgCopy := *message.ResponsesToolMessage
			toolMsgCopy.Output = &outputCopy
			message.ResponsesToolMessage = &toolMsgCopy
		}
	}
	return message
}

// withDefaultImageDetail returns a copy of blocks with detail "auto" on every
// input_image that lacks one, or blocks itself and false when none does.
func withDefaultImageDetail(blocks []schemas.ResponsesMessageContentBlock) ([]schemas.ResponsesMessageContentBlock, bool) {
	needsDetail := func(block schemas.ResponsesMessageContentBlock) bool {
		return block.Type == schemas.ResponsesInputMessageContentBlockTypeImage &&
			block.ResponsesInputMessageContentBlockImage != nil &&
			block.ResponsesInputMessageContentBlockImage.Detail == nil
	}
	if !slices.ContainsFunc(blocks, needsDetail) {
		return blocks, false
	}

	newBlocks := slices.Clone(blocks)
	for i, block := range newBlocks {
		if needsDetail(block) {
			imageCopy := *block.ResponsesInputMessageContentBlockImage
			imageCopy.Detail = schemas.Ptr("auto")
			newBlocks[i].ResponsesInputMessageContentBlockImage = &imageCopy
		}
	}
	return newBlocks, true
}

// isMantleGPTOSSResponses reports whether the request is gpt-oss served by Bedrock Mantle's
// /v1 Responses backend; gpt-5.x on /openai/v1 and gpt-oss elsewhere keep output_text history.
func isMantleGPTOSSResponses(ctx *schemas.BifrostContext, provider schemas.ModelProvider, capModel string) bool {
	base := schemas.ResolveBaseProvider(ctx, provider)
	return (base == schemas.Bedrock || base == schemas.BedrockMantle) &&
		strings.Contains(strings.ToLower(capModel), "gpt-oss") &&
		schemas.ResolveBedrockMantleBasePath(capModel) == schemas.BedrockMantleBasePathV1
}

// assistantOutputTextAsInputText retags a replayed assistant message's output_text blocks
// as input_text. Mantle /v1 strips id, status and annotations from assistant items before
// validating, so output_text history matches no input variant and the turn fails (#7074).
// openAIComputerAction replaces what OpenAI's computer actions lack: zoom becomes a
// screenshot and the region goes. It reports whether anything changed.
func openAIComputerAction(action schemas.ResponsesComputerToolCallAction) (schemas.ResponsesComputerToolCallAction, bool) {
	if action.Type != "zoom" && action.Region == nil {
		return action, false
	}
	action.Region = nil
	if action.Type == "zoom" {
		action.Type = "screenshot"
	}
	return action, true
}

// openAIComputerToolMessage applies openAIComputerAction to a computer call's action and to
// every entry of its actions list, copying before it changes anything.
func openAIComputerToolMessage(toolMsg *schemas.ResponsesToolMessage) *schemas.ResponsesToolMessage {
	var out *schemas.ResponsesToolMessage
	own := func() *schemas.ResponsesToolMessage {
		if out == nil {
			c := *toolMsg
			out = &c
		}
		return out
	}
	if toolMsg.Action != nil && toolMsg.Action.ResponsesComputerToolCallAction != nil {
		if action, changed := openAIComputerAction(*toolMsg.Action.ResponsesComputerToolCallAction); changed {
			actionStruct := *toolMsg.Action
			actionStruct.ResponsesComputerToolCallAction = &action
			own().Action = &actionStruct
		}
	}
	if toolMsg.ResponsesComputerToolCall != nil {
		var actions []schemas.ResponsesComputerToolCallAction
		for i, entry := range toolMsg.ResponsesComputerToolCall.Actions {
			if cleaned, changed := openAIComputerAction(entry); changed {
				if actions == nil {
					actions = slices.Clone(toolMsg.ResponsesComputerToolCall.Actions)
				}
				actions[i] = cleaned
			}
		}
		if actions != nil {
			call := *toolMsg.ResponsesComputerToolCall
			call.Actions = actions
			own().ResponsesComputerToolCall = &call
		}
	}
	if out == nil {
		return toolMsg
	}
	return out
}

// computerCallActionAsActions replays a computer_call's single action as its actions list.
// The GA computer tool rejects action, alone or beside actions, on OpenAI, Azure and Bedrock.
func computerCallActionAsActions(message schemas.ResponsesMessage) schemas.ResponsesMessage {
	if message.Type == nil || *message.Type != schemas.ResponsesMessageTypeComputerCall || message.ResponsesToolMessage == nil {
		return message
	}
	toolMsg := *message.ResponsesToolMessage
	if toolMsg.Action == nil || toolMsg.Action.ResponsesComputerToolCallAction == nil {
		return message
	}
	call := schemas.ResponsesComputerToolCall{}
	if toolMsg.ResponsesComputerToolCall != nil {
		call = *toolMsg.ResponsesComputerToolCall
	}
	if len(call.Actions) == 0 {
		call.Actions = []schemas.ResponsesComputerToolCallAction{*toolMsg.Action.ResponsesComputerToolCallAction}
	}
	toolMsg.ResponsesComputerToolCall = &call
	toolMsg.Action = nil
	message.ResponsesToolMessage = &toolMsg
	return message
}

func assistantOutputTextAsInputText(message schemas.ResponsesMessage) schemas.ResponsesMessage {
	if message.Role == nil || *message.Role != schemas.ResponsesInputMessageRoleAssistant ||
		message.Content == nil || len(message.Content.ContentBlocks) == 0 {
		return message
	}
	fixNeeded := false
	for _, block := range message.Content.ContentBlocks {
		if block.Type == schemas.ResponsesOutputMessageContentTypeText {
			fixNeeded = true
			break
		}
	}
	if !fixNeeded {
		return message
	}

	newBlocks := make([]schemas.ResponsesMessageContentBlock, len(message.Content.ContentBlocks))
	copy(newBlocks, message.Content.ContentBlocks)
	for i := range newBlocks {
		if newBlocks[i].Type == schemas.ResponsesOutputMessageContentTypeText {
			newBlocks[i].Type = schemas.ResponsesInputMessageContentBlockTypeText
			newBlocks[i].ResponsesOutputMessageContentText = nil
		}
	}

	contentCopy := *message.Content
	contentCopy.ContentBlocks = newBlocks
	message.Content = &contentCopy
	return message
}

// isOpenAISupportedToolType reports whether a tool type is forwarded to OpenAI-compatible providers.
func isOpenAISupportedToolType(t schemas.ResponsesToolType, provider schemas.ModelProvider, caps schemas.ModelCaps) bool {
	if provider == schemas.Vertex {
		return vertexServesToolType(t, caps)
	}
	switch t {
	case schemas.ResponsesToolTypeFunction,
		schemas.ResponsesToolTypeFileSearch,
		schemas.ResponsesToolTypeComputer,
		schemas.ResponsesToolTypeWebSearch,
		schemas.ResponsesToolTypeWebFetch,
		schemas.ResponsesToolTypeMCP,
		schemas.ResponsesToolTypeApplyPatch,
		schemas.ResponsesToolTypeCustom,
		schemas.ResponsesToolTypeWebSearchPreview,
		schemas.ResponsesToolTypeMemory,
		schemas.ResponsesToolTypeToolSearch,
		schemas.ResponsesToolTypeNamespace:
		return true
	case schemas.ResponsesToolTypeShell,
		schemas.ResponsesToolTypeLocalShell,
		schemas.ResponsesToolTypeCodeInterpreter,
		schemas.ResponsesToolTypeImageGeneration,
		schemas.ResponsesToolTypeComputerUsePreview,
		schemas.ResponsesToolTypeProgrammaticToolCalling:
		return provider != schemas.BedrockMantle && provider != schemas.Bedrock
	case schemas.ResponsesToolTypeXSearch:
		return provider == schemas.XAI
	case schemas.ResponsesToolTypeVideoRead:
		return caps.SupportsVideoRead(defaultSupportsAstraFeature(provider, caps.Model()))
	case schemas.ResponsesToolTypeClock:
		return caps.SupportsPersistentReasoning(defaultSupportsAstraFeature(provider, caps.Model()))
	}
	return false
}

// filterUnsupportedTools keeps the tools baseProvider accepts and returns the types it dropped.
// vertexServesToolType reports whether Vertex's openai publisher accepts tool type t. Tools the
// client runs always go. Vertex runs no hosted tools today ("Hosted tools are not supported on
// Google Cloud"), so each hosted tool defaults to dropped, and a datasheet record for the model on
// Vertex turns it on. local_shell is retired by OpenAI, and web_fetch and memory are Anthropic tools
// the OpenAI wire cannot carry, so none of them ever goes.
func vertexServesToolType(t schemas.ResponsesToolType, caps schemas.ModelCaps) bool {
	switch t {
	case schemas.ResponsesToolTypeFunction,
		schemas.ResponsesToolTypeCustom,
		schemas.ResponsesToolTypeShell,
		schemas.ResponsesToolTypeNamespace:
		return true
	case schemas.ResponsesToolTypeToolSearch:
		// A client-run tool_search is kept by filterUnsupportedTools before this is asked.
		return caps.SupportsToolSearch(false)
	case schemas.ResponsesToolTypeWebSearch, schemas.ResponsesToolTypeWebSearchPreview:
		return caps.SupportsWebSearch(false)
	case schemas.ResponsesToolTypeFileSearch:
		return caps.SupportsFileSearch(false)
	case schemas.ResponsesToolTypeCodeInterpreter:
		return caps.SupportsCodeExecution(false)
	case schemas.ResponsesToolTypeImageGeneration:
		return caps.SupportsImageGenTool(false)
	case schemas.ResponsesToolTypeMCP:
		return caps.SupportsMCP(false)
	case schemas.ResponsesToolTypeComputer, schemas.ResponsesToolTypeComputerUsePreview:
		return caps.SupportsComputerUse(false)
	case schemas.ResponsesToolTypeApplyPatch:
		return caps.SupportsApplyPatch(false)
	case schemas.ResponsesToolTypeProgrammaticToolCalling:
		return caps.SupportsProgrammaticToolCalling(false)
	case schemas.ResponsesToolTypeVideoRead:
		return caps.SupportsVideoRead(false)
	case schemas.ResponsesToolTypeClock:
		return caps.SupportsPersistentReasoning(false)
	}
	return false
}

func (resp *OpenAIResponsesRequest) filterUnsupportedTools(webSearchContentTypesSupported bool, baseProvider schemas.ModelProvider, caps schemas.ModelCaps) (dropped []string) {
	if len(resp.Tools) == 0 {
		return nil
	}

	// Filter tools to only include supported types
	filteredTools := make([]schemas.ResponsesTool, 0, len(resp.Tools))
	for i := range resp.Tools {
		tool := &resp.Tools[i]
		// OpenRouter exposes server-side tools under the "openrouter:" namespace
		// (web_search, web_fetch, datetime, image_generation, apply_patch, subagent, ...).
		// They are native to OpenRouter and must not be stripped by the
		// OpenAI-oriented whitelist. Match the whole namespace so future tools are
		// covered without per-tool additions.
		isOpenRouterServerTool := resp.Provider == schemas.OpenRouter &&
			strings.HasPrefix(string(tool.Type), schemas.ResponsesToolTypeOpenRouterPrefix)
		// The client runs a client tool_search itself, so Vertex accepts it whatever its record says.
		// defer_loading is still not sent unless the record turns tool search on, so a deferred tool
		// the gateway search did not hold back goes to Vertex eagerly.
		clientSearchOnVertex := baseProvider == schemas.Vertex && tool.IsClientToolSearch()
		if isOpenAISupportedToolType(tool.Type, baseProvider, caps) || isOpenRouterServerTool || clientSearchOnVertex {
			// check for computer use preview
			if tool.Type == schemas.ResponsesToolTypeComputerUsePreview && tool.ResponsesToolComputerUsePreview != nil && tool.ResponsesToolComputerUsePreview.EnableZoom != nil {
				newTool := *tool
				newComputerUse := &schemas.ResponsesToolComputerUsePreview{
					DisplayHeight: tool.ResponsesToolComputerUsePreview.DisplayHeight,
					DisplayWidth:  tool.ResponsesToolComputerUsePreview.DisplayWidth,
					Environment:   tool.ResponsesToolComputerUsePreview.Environment,
					// EnableZoom is intentionally omitted (nil) - OpenAI doesn't support it
				}
				newTool.ResponsesToolComputerUsePreview = newComputerUse
				filteredTools = append(filteredTools, newTool)
			} else if tool.Type == schemas.ResponsesToolTypeWebSearch && tool.ResponsesToolWebSearch != nil {
				// Create a proper deep copy with new nested pointers to avoid mutating the original
				newTool := *tool
				newWebSearch := &schemas.ResponsesToolWebSearch{}

				// MaxUses is intentionally omitted (nil) - OpenAI doesn't support it

				// Handle Filters: OpenAI doesn't support BlockedDomains or TimeRangeFilter
				if tool.ResponsesToolWebSearch.Filters != nil {
					hasAllowedDomains := len(tool.ResponsesToolWebSearch.Filters.AllowedDomains) > 0

					if hasAllowedDomains {
						// Keep only AllowedDomains (copy the slice to avoid sharing)
						newWebSearch.Filters = &schemas.ResponsesToolWebSearchFilters{
							AllowedDomains: append([]string(nil), tool.ResponsesToolWebSearch.Filters.AllowedDomains...),
							// BlockedDomains and TimeRangeFilter are intentionally omitted - OpenAI doesn't support it
						}
					}
					// If only blocked domains or both empty, Filters stays nil
				}

				if tool.ResponsesToolWebSearch.ExternalWebAccess != nil {
					externalWebAccess := *tool.ResponsesToolWebSearch.ExternalWebAccess
					newWebSearch.ExternalWebAccess = &externalWebAccess
				}
				if webSearchContentTypesSupported && len(tool.ResponsesToolWebSearch.SearchContentTypes) > 0 {
					newWebSearch.SearchContentTypes = append([]string(nil), tool.ResponsesToolWebSearch.SearchContentTypes...)
				}

				// Copy other fields if they exist
				if tool.ResponsesToolWebSearch.UserLocation != nil {
					newWebSearch.UserLocation = tool.ResponsesToolWebSearch.UserLocation
				}
				if tool.ResponsesToolWebSearch.SearchContextSize != nil {
					newWebSearch.SearchContextSize = tool.ResponsesToolWebSearch.SearchContextSize
				}

				newTool.ResponsesToolWebSearch = newWebSearch
				filteredTools = append(filteredTools, newTool)
			} else {
				filteredTools = append(filteredTools, *tool)
			}
		} else {
			dropped = append(dropped, string(tool.Type))
		}
	}
	resp.Tools = filteredTools

	// If every tool was stripped, a leftover tool_choice would cause a 400 from
	// the upstream ("tool_choice must be specified with tools").
	if len(resp.Tools) == 0 {
		resp.ToolChoice = nil
	} else if len(dropped) > 0 {
		resp.ToolChoice = toolChoiceWithoutDroppedTools(resp.ToolChoice, resp.Tools)
	}
	return dropped
}

// toolChoiceWithoutDroppedTools returns choice with references to tools no longer in tools
// removed: a choice pinning a missing hosted tool becomes nil, and an allowed_tools set keeps
// only the entries still present (nil when none are). The upstream rejects a choice that names
// a missing tool. Function and custom choices are kept, since they name client tools. choice is
// never written; a pruned allowed_tools set is a copy.
func toolChoiceWithoutDroppedTools(choice *schemas.ResponsesToolChoice, tools []schemas.ResponsesTool) *schemas.ResponsesToolChoice {
	if choice == nil || choice.ResponsesToolChoiceStruct == nil {
		return choice
	}
	present := func(toolType string) bool {
		switch toolType {
		case string(schemas.ResponsesToolChoiceTypeFunction), string(schemas.ResponsesToolChoiceTypeCustom):
			return true
		}
		for i := range tools {
			// web_search_preview pins either spelling of the hosted web search.
			if string(tools[i].Type) == toolType || (strings.HasPrefix(toolType, "web_search") && strings.HasPrefix(string(tools[i].Type), "web_search")) {
				return true
			}
		}
		return false
	}
	st := choice.ResponsesToolChoiceStruct
	switch st.Type {
	case schemas.ResponsesToolChoiceTypeNone, schemas.ResponsesToolChoiceTypeAuto, schemas.ResponsesToolChoiceTypeAny, schemas.ResponsesToolChoiceTypeRequired:
		return choice
	case schemas.ResponsesToolChoiceTypeAllowedTools:
		kept := make([]schemas.ResponsesToolChoiceAllowedToolDef, 0, len(st.Tools))
		for _, def := range st.Tools {
			if present(def.Type) {
				kept = append(kept, def)
			}
		}
		if len(kept) == len(st.Tools) {
			return choice
		}
		if len(kept) == 0 {
			return nil
		}
		pruned := *st
		pruned.Tools = kept
		return &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &pruned}
	}
	if present(string(st.Type)) {
		return choice
	}
	return nil
}

// OpenAICompactionRequest is the wire format for POST /v1/responses/compact.
// It is a strict subset of OpenAIResponsesRequest — no tools, no sampling params, no streaming.
type OpenAICompactionRequest struct {
	Model                string                      `json:"model"`
	Input                OpenAIResponsesRequestInput `json:"input,omitempty"`
	Instructions         *string                     `json:"instructions,omitempty"`
	PreviousResponseID   *string                     `json:"previous_response_id,omitempty"`
	PromptCacheKey       *string                     `json:"prompt_cache_key,omitempty"`
	PromptCacheRetention *string                     `json:"prompt_cache_retention,omitempty"`
	PromptCacheOptions   *schemas.PromptCacheOptions `json:"prompt_cache_options,omitempty"`
	ServiceTier          *schemas.BifrostServiceTier `json:"service_tier,omitempty"`
	ExtraParams          map[string]interface{}      `json:"-"`
}

// GetExtraParams implements RequestBodyWithExtraParams.
func (r *OpenAICompactionRequest) GetExtraParams() map[string]interface{} { return r.ExtraParams }

// MarshalJSON serializes the compaction request. The embedded Input is shadowed
// by a json.RawMessage so the OpenAIResponsesRequestInput union is written via
// its own MarshalJSON (a pointer-receiver method that default struct encoding of
// the value field would skip, emitting `input` as an object the endpoint
// rejects). Empty input is omitted, since a previous_response_id-only compaction
// is valid. Mirrors OpenAIResponsesRequest.MarshalJSON.
func (r *OpenAICompactionRequest) MarshalJSON() ([]byte, error) {
	type Alias OpenAICompactionRequest
	var input json.RawMessage
	if r.Input.OpenAIResponsesRequestInputStr != nil || r.Input.OpenAIResponsesRequestInputArray != nil {
		b, err := r.Input.MarshalJSON()
		if err != nil {
			return nil, err
		}
		input = json.RawMessage(b)
	}
	return utils.MarshalSorted(struct {
		*Alias
		Input json.RawMessage `json:"input,omitempty"`
	}{Alias: (*Alias)(r), Input: input})
}

// ToOpenAICompactionRequest converts a BifrostCompactionRequest to the OpenAI wire format.
func ToOpenAICompactionRequest(ctx *schemas.BifrostContext, req *schemas.BifrostCompactionRequest) *OpenAICompactionRequest {
	if req == nil {
		return nil
	}
	r := &OpenAICompactionRequest{
		Model:                req.Model,
		Instructions:         req.Instructions,
		PreviousResponseID:   req.PreviousResponseID,
		PromptCacheKey:       req.PromptCacheKey,
		PromptCacheRetention: req.PromptCacheRetention,
		PromptCacheOptions:   req.PromptCacheOptions,
		ServiceTier:          req.ServiceTier,
		ExtraParams:          req.ExtraParams,
	}
	if len(req.Input) > 0 {
		// Run through the same normalization as ToOpenAIResponsesRequest so reasoning
		// role cleanup, compaction-content conversion, etc. are applied consistently.
		normalized := ToOpenAIResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
			Provider: req.Provider,
			Model:    req.Model,
			Input:    req.Input,
		})
		if normalized != nil {
			r.Input = normalized.Input
		}
	}
	return r
}

// ToBifrostCompactionRequest converts an OpenAICompactionRequest to Bifrost format.
func (r *OpenAICompactionRequest) ToBifrostCompactionRequest(ctx *schemas.BifrostContext) *schemas.BifrostCompactionRequest {
	if r == nil {
		return nil
	}

	provider, model := schemas.ParseModelString(r.Model, "")
	input := r.Input.OpenAIResponsesRequestInputArray
	if len(input) == 0 && r.Input.OpenAIResponsesRequestInputStr != nil {
		input = []schemas.ResponsesMessage{
			{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: r.Input.OpenAIResponsesRequestInputStr},
			},
		}
	}
	return &schemas.BifrostCompactionRequest{
		Provider:             provider,
		Model:                model,
		Input:                input,
		Instructions:         r.Instructions,
		PreviousResponseID:   r.PreviousResponseID,
		PromptCacheKey:       r.PromptCacheKey,
		PromptCacheRetention: r.PromptCacheRetention,
		PromptCacheOptions:   r.PromptCacheOptions,
		ServiceTier:          r.ServiceTier,
		ExtraParams:          r.ExtraParams,
	}
}
