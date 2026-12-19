package openai

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// ToBifrostChatRequest converts an OpenAI chat request to Bifrost format
func (req *OpenAIChatRequest) ToBifrostChatRequest(ctx *schemas.BifrostContext) *schemas.BifrostChatRequest {
	provider, model := schemas.ParseModelString(req.Model, "")
	params := req.ChatParameters
	if params.MaxCompletionTokens == nil && req.MaxTokens != nil {
		params.MaxCompletionTokens = req.MaxTokens
	}
	// OpenAI chat has no reasoning.summary; on this integration it is only sent via passthrough extra_params.
	if params.Reasoning != nil && params.Reasoning.Summary != nil {
		reasoning := *params.Reasoning
		reasoning.Summary = nil
		params.Reasoning = &reasoning
	}

	return &schemas.BifrostChatRequest{
		Provider:  provider,
		Model:     model,
		Input:     ConvertOpenAIMessagesToBifrostMessages(req.Messages),
		Params:    &params,
		Fallbacks: schemas.ParseFallbacks(req.Fallbacks),
	}
}

// chatToolImagesSupported reports whether a tool's images may move into user
// content for this destination. The datasheet's supports_vision decides when the
// model has a record. Without one, only OpenAI and Azure OpenAI (and custom
// providers built on them) default to yes: every other OpenAI-compatible host
// serves text-only models that reject an image_url part with a 400, so they keep
// the placeholder.
func chatToolImagesSupported(ctx *schemas.BifrostContext, caps schemas.ModelCaps, provider schemas.ModelProvider) bool {
	base := schemas.ResolveBaseProvider(ctx, provider)
	return caps.SupportsVision(base == schemas.OpenAI || base == schemas.Azure)
}

// ToOpenAIChatRequest converts a Bifrost chat completion request to OpenAI format
func ToOpenAIChatRequest(ctx *schemas.BifrostContext, bifrostReq *schemas.BifrostChatRequest) *OpenAIChatRequest {
	if bifrostReq == nil || bifrostReq.Input == nil {
		return nil
	}

	// Canonical model for capability gating only; wire model (openaiReq.Model) is untouched.
	capModel := schemas.ResolveCanonicalModel(ctx, bifrostReq.Model)
	// The request's own row wins; base-family rows are only a fallback.
	caps := schemas.ResolveModelCapsForRequest(ctx, bifrostReq.Provider, capModel)

	openaiReq := &OpenAIChatRequest{
		Model:    bifrostReq.Model,
		Messages: convertBifrostMessagesToOpenAIMessages(bifrostReq.Input, chatToolImagesSupported(ctx, caps, bifrostReq.Provider)),
		Provider: bifrostReq.Provider,
	}

	// OpenRouter replays reasoning_details (signed thinking, redacted blocks) to the underlying
	// model; without it Claude re-reasons every tool-call turn. A message whose details are all
	// unsigned text adds nothing reasoning_content lacks and can become an unsigned Claude
	// thinking block, so details are sent only for messages where one carries a signature or
	// encrypted data, and then whole: OpenRouter needs the model's sequence unmodified.
	//
	// openaiReq.Messages may be longer than bifrostReq.Input because hoistChatToolResultImages
	// injects extra user messages when a tool result contains images but has no following user
	// turn. Use a separate inputAssistIdx that tracks only the assistant messages in Input so
	// the two slices stay aligned regardless of injected messages.
	if schemas.ResolveBaseProvider(ctx, bifrostReq.Provider) == schemas.OpenRouter {
		inputAssistIdx := 0
		for i := range openaiReq.Messages {
			assistantMessage := openaiReq.Messages[i].OpenAIChatAssistantMessage
			if assistantMessage == nil {
				continue
			}
			for inputAssistIdx < len(bifrostReq.Input) && bifrostReq.Input[inputAssistIdx].ChatAssistantMessage == nil {
				inputAssistIdx++
			}
			if inputAssistIdx >= len(bifrostReq.Input) {
				break
			}
			details := bifrostReq.Input[inputAssistIdx].ChatAssistantMessage.ReasoningDetails
			if slices.ContainsFunc(details, func(d schemas.ChatReasoningDetails) bool {
				return (d.Signature != nil && *d.Signature != "") || (d.Data != nil && *d.Data != "")
			}) {
				assistantMessage.ReasoningDetails = details
			}
			inputAssistIdx++
		}
	}

	if !caps.SupportsDeveloperRole(true) {
		for i := range openaiReq.Messages {
			if openaiReq.Messages[i].Role == schemas.ChatMessageRoleDeveloper {
				openaiReq.Messages[i].Role = schemas.ChatMessageRoleSystem
			}
		}
	}

	if !caps.SupportsMidConversationSystem(true) {
		openaiReq.Messages = inlineChatMidConversationSystem(openaiReq.Messages)
	}

	if bifrostReq.Params != nil {
		openaiReq.ChatParameters = *bifrostReq.Params
		openaiReq.ServiceTier = serviceTierForModel(caps, openaiReq.ServiceTier)
		if openaiReq.ChatParameters.MaxCompletionTokens != nil && *openaiReq.ChatParameters.MaxCompletionTokens < MinMaxCompletionTokens {
			openaiReq.ChatParameters.MaxCompletionTokens = schemas.Ptr(MinMaxCompletionTokens)
		}
		// Drop user field if it exceeds OpenAI's 64 character limit
		openaiReq.ChatParameters.User = SanitizeUserField(openaiReq.ChatParameters.User)
		// Fable 5.1+ rejects forced tool use outright. Drop the choice so the model
		// answers under the default "auto" rather than the provider returning a 400.
		if openaiReq.ChatParameters.ToolChoice.IsForced() &&
			!caps.SupportsForcedToolChoice(schemas.DefaultSupportsForcedToolChoice(capModel)) {
			openaiReq.ChatParameters.ToolChoice = nil
		}
		// The Anthropic integration emits the provider-generic forced tool choice "any".
		// OpenAI accepts only "none", "auto" and "required" as string tool choices and
		// rejects "any" with HTTP 400, so map it to "required" on a copy of the choice
		// without mutating the caller's parameters. Destinations that accept "any"
		// natively keep it.
		if tc := openaiReq.ChatParameters.ToolChoice; tc != nil && tc.ChatToolChoiceStr != nil &&
			*tc.ChatToolChoiceStr == string(schemas.ChatToolChoiceTypeAny) &&
			!caps.ToolChoiceAnySupported(toolChoiceAnySupported(bifrostReq.Provider, capModel)) {
			openaiReq.ChatParameters.ToolChoice = &schemas.ChatToolChoice{
				ChatToolChoiceStr: schemas.Ptr(string(schemas.ChatToolChoiceTypeRequired)),
			}
		}
		openaiReq.ExtraParams = bifrostReq.Params.ExtraParams

		// Normalize tool parameters for deterministic JSON serialization (improves prompt caching)
		if len(openaiReq.ChatParameters.Tools) > 0 {
			// OpenAI and Azure Chat Completions reject a root composition on every model; only
			// their Responses API takes one, so the model's capability does not apply here.
			baseProvider := schemas.ResolveBaseProvider(ctx, bifrostReq.Provider)
			flattenRoot := baseProvider == schemas.OpenAI || baseProvider == schemas.Azure ||
				!caps.SupportsRootSchemaComposition(schemas.ModelSupportsRootSchemaComposition(capModel))
			normalizedTools := make([]schemas.ChatTool, len(openaiReq.ChatParameters.Tools))
			for i, tool := range openaiReq.ChatParameters.Tools {
				normalizedTools[i] = tool
				if tool.Function != nil && tool.Function.Parameters != nil {
					funcCopy := *tool.Function
					funcCopy.Parameters = schemas.FlattenRootCompositionIf(tool.Function.Parameters, flattenRoot).Normalized()
					normalizedTools[i].Function = &funcCopy
					// The by-value copy carried over any precomputed serialized cache
					// (shared MCP tools cache it at the source). Drop it so MarshalJSON
					// re-emits from the normalized params instead of the stale bytes.
					normalizedTools[i].InvalidateSerialized()
				}
			}
			openaiReq.ChatParameters.Tools = normalizedTools
		}
	}

	if ctx != nil && ctx.Value(schemas.BifrostContextKeyDisableStore) == true {
		openaiReq.Store = new(false)
		if _, ok := openaiReq.ExtraParams["store"]; ok {
			openaiReq.ExtraParams = maps.Clone(openaiReq.ExtraParams)
			openaiReq.ExtraParams["store"] = false
		}
	}

	// gpt-5.6 and later take caching intent as prompt_cache_breakpoint on a text
	// part rather than as Anthropic-style cache_control, which the serializer
	// strips. Same translation as the Responses path (applyResponsesCacheBreakpoints),
	// resolved on the base provider so a custom provider built on OpenAI is not
	// sent down the strip-only default.
	// The request stays in the provider's default mode: see
	// responsesIsOpenAIFamilyBreakpointTarget for why Bifrost never sets explicit mode.
	if chatUsesPromptCacheBreakpoints(caps, schemas.ResolveBaseProvider(ctx, bifrostReq.Provider), capModel) {
		ceiling := promptCacheBreakpointCeiling(ctx, true, openaiReq.ChatParameters.PromptCacheOptions, openaiReq.ExtraParams)
		openaiReq.Messages = applyChatCacheBreakpoints(openaiReq.Messages, ceiling)
		openaiReq.Messages = stripChatCacheBreakpointTTL(openaiReq.Messages)
		if opts := openaiReq.ChatParameters.PromptCacheOptions; opts != nil && opts.TTL != nil && *opts.TTL != "30m" {
			optsCopy := *opts
			optsCopy.TTL = nil
			openaiReq.ChatParameters.PromptCacheOptions = &optsCopy
		}
	}

	// OpenRouter forwards cache_control verbatim to Claude, which rejects more than four
	// markers outright, so clamp the same way the direct Anthropic path does.
	if schemas.ResolveBaseProvider(ctx, bifrostReq.Provider) == schemas.OpenRouter && schemas.IsAnthropicModel(capModel) {
		clampOpenRouterCacheControl(openaiReq, maxResponsesCacheBreakpoints)
	}

	// prompt_cache_options is a gpt-5.6+ model field, valid on any host serving one.
	if !caps.SupportsPromptCacheBreakpoint(schemas.ModelSupportsPromptCacheBreakpoint(capModel)) ||
		caps.FieldUnsupported(schemas.FieldPromptCacheOptions, false) {
		openaiReq.ChatParameters.PromptCacheOptions = nil
	}

	switch bifrostReq.Provider {
	case schemas.OpenAI, schemas.Azure:
		openaiReq.normalizeReasoningEffort(caps)
		openaiReq.stripUnsupportedSamplingParams(caps)
		// URL-sourced documents are NOT inlined here. Chat Completions rejects file_url, so they
		// still have to be resolved before the request goes out - but that is a network fetch that
		// can fail, and this function has no way to report a failure. Callers invoke
		// ResolveChatFileURLs after conversion, where the error can propagate; see its doc comment.
		return openaiReq
	case schemas.BedrockMantle, schemas.Bedrock:
		openaiReq.filterOpenAISpecificParameters(caps)
		if !isGPTOSS(capModel) {
			openaiReq.stripUnsupportedSamplingParams(caps)
		}
		return openaiReq
	case schemas.DeepSeek:
		openaiReq.filterOpenAISpecificParameters(caps)
		// DeepSeek's chat-completions endpoint still uses the legacy max_tokens
		// field and ignores max_completion_tokens.
		if openaiReq.MaxCompletionTokens != nil {
			openaiReq.MaxTokens = openaiReq.MaxCompletionTokens
			openaiReq.MaxCompletionTokens = nil
		}
		// DeepSeek is asymmetric: it rejects reasoning_content on ordinary assistant
		// turns, but *requires* it to be replayed on assistant tool_call turns and 400s
		// without it. Stripping both forced thinking off for every tool-calling conversation
		// — see issue #5887.
		openaiReq.stripReasoningDetailsExceptToolCalls()
		openaiReq.downgradeJSONSchemaToJSONObject()
		return openaiReq
	case schemas.Groq, schemas.Cerebras, schemas.VLLM:
		openaiReq.filterOpenAISpecificParameters(caps)
		openaiReq.renameAssistantReasoningToAlias()
		return openaiReq
	case schemas.XAI:
		openaiReq.filterOpenAISpecificParameters(caps)
		openaiReq.applyXAICompatibility(caps)
		return openaiReq
	case schemas.Gemini:
		openaiReq.filterOpenAISpecificParameters(caps)
		// Removing extra parameters that are not supported by Gemini
		openaiReq.ServiceTier = nil
		return openaiReq
	case schemas.Mistral:
		openaiReq.filterOpenAISpecificParameters(caps)
		openaiReq.applyMistralCompatibility(caps)
		return openaiReq
	case schemas.MiniMax:
		droppedDisabled := openaiReq.filterOpenAISpecificParameters(caps)
		openaiReq.applyMiniMaxCompatibility(capModel, droppedDisabled)
		return openaiReq
	case schemas.BytePlus:
		droppedDisabled := openaiReq.filterOpenAISpecificParameters(caps)
		openaiReq.applyBytePlusCompatibility(droppedDisabled)
		return openaiReq
	case schemas.Baseten:
		openaiReq.filterOpenAISpecificParameters(caps)
		openaiReq.applyBasetenCompatibility()
		return openaiReq
	case schemas.OpencodeGo, schemas.OpencodeZen:
		openaiReq.filterOpenAISpecificParameters(caps)
		// OpenCode's chat-completions endpoints still use the legacy max_tokens
		// field and ignore max_completion_tokens.
		if openaiReq.MaxCompletionTokens != nil {
			openaiReq.MaxTokens = openaiReq.MaxCompletionTokens
			openaiReq.MaxCompletionTokens = nil
		}
		return openaiReq
	case schemas.Databricks:
		openaiReq.filterOpenAISpecificParameters(caps)
		// Llama, gpt-oss and Qwen endpoints reject max_completion_tokens with a 400
		// ("unknown field"). Every chat endpoint checked on a live workspace accepts
		// max_tokens, on both Model Serving and the Unity AI Gateway.
		if openaiReq.MaxCompletionTokens != nil {
			openaiReq.MaxTokens = openaiReq.MaxCompletionTokens
			openaiReq.MaxCompletionTokens = nil
		}
		return openaiReq
	case schemas.Ollama:
		openaiReq.filterOpenAISpecificParameters(caps)
		// Ollama's chat-completions endpoints still use the legacy max_tokens
		// field and ignore max_completion_tokens.
		if openaiReq.MaxCompletionTokens != nil {
			openaiReq.MaxTokens = openaiReq.MaxCompletionTokens
			openaiReq.MaxCompletionTokens = nil
		}
		return openaiReq
	case schemas.Vertex:
		openaiReq.filterOpenAISpecificParameters(caps)
		// A custom container's OpenAI contract is independent of the model name.
		// Publisher-specific Mistral/MaaS rewrites do not apply to these endpoints.
		if schemas.GetVertexEndpoint(ctx) != nil {
			return openaiReq
		}

		// Apply Mistral-specific transformations for Vertex Mistral models
		if schemas.IsMistralModel(bifrostReq.Model) {
			openaiReq.applyMistralCompatibility(caps)
		} else if openaiReq.Reasoning != nil && openaiReq.Reasoning.Effort != nil &&
			*openaiReq.Reasoning.Effort == "none" {
			// Vertex Model Garden MaaS models (gpt-oss, Qwen3, kimi-k2-thinking,
			// minimax-m2, ...) reject reasoning_effort "none" — only
			// minimal/low/medium/high are accepted. Drop it so the model uses its
			// default. (Mistral on Vertex does accept "none" and is handled above;
			// // proprietary OpenAI/Azure GPT-5.1+ keep "none" via their own cases.)
			openaiReq.Reasoning.Effort = nil
		}
		return openaiReq
	case schemas.Fireworks:
		// Fireworks uses prompt_cache_isolation_key for cache isolation on chat/completions.
		// Preserve it before the generic filter strips prompt_cache_key.
		if openaiReq.ChatParameters.PromptCacheKey != nil && openaiReq.PromptCacheIsolationKey == nil {
			openaiReq.PromptCacheIsolationKey = openaiReq.ChatParameters.PromptCacheKey
		}
		// Fireworks supports predicted outputs; save before the filter strips them.
		prediction := openaiReq.ChatParameters.Prediction
		openaiReq.filterOpenAISpecificParameters(caps)
		openaiReq.ChatParameters.Prediction = prediction
		return openaiReq
	default:
		// Check if provider is a custom provider
		if isCustomProvider, ok := ctx.Value(schemas.BifrostContextKeyIsCustomProvider).(bool); ok && isCustomProvider {
			// This branch returns before the generic filter, so renames must run here
			// too. Only when a row (the provider's own or its base family's) answers
			// for the model: with no row at all there is nothing to normalize
			// against, and the name-based fallback ladder would clamp a value the
			// upstream takes verbatim (minimal -> low, max -> xhigh).
			if caps.Record() != nil {
				droppedDisabled := openaiReq.normalizeReasoningEffort(caps)
				openaiReq.applyBaseFamilyReasoningCompatibility(ctx, bifrostReq.Provider, capModel, droppedDisabled)
			} else {
				openaiReq.estimateReasoningEffortFromBudget(caps)
			}
			// A custom provider reports its own name, so a DeepSeek-based one lands here
			// and still needs the json_schema downgrade DeepSeek's endpoint requires.
			switch schemas.ResolveBaseProvider(ctx, bifrostReq.Provider) {
			case schemas.DeepSeek:
				openaiReq.downgradeJSONSchemaToJSONObject()
			case schemas.VLLM:
				openaiReq.renameAssistantReasoningToAlias()
			}
			return openaiReq
		}
		// A custom provider hosted on a standard base family is not marked custom
		// by bifrost, so the branch above skips it. With no row anywhere, keep the
		// caller's effort verbatim instead of clamping it onto the name ladder.
		if rowlessCustomProvider(ctx, bifrostReq.Provider, caps) {
			openaiReq.estimateReasoningEffortFromBudget(caps)
			openaiReq.stripOpenAIOnlyFields(caps)
			return openaiReq
		}
		droppedDisabled := openaiReq.filterOpenAISpecificParameters(caps)
		openaiReq.applyBaseFamilyReasoningCompatibility(ctx, bifrostReq.Provider, capModel, droppedDisabled)
		return openaiReq
	}
}

// serviceTierForModel filters a requested tier against the final target model's
// capabilities. Omitting an unsupported tier lets the provider use its default
// instead of returning an unsupported-tier error.
func serviceTierForModel(caps schemas.ModelCaps, tier *schemas.BifrostServiceTier) *schemas.BifrostServiceTier {
	if tier == nil {
		return nil
	}
	fallback := true
	if caps.Provider() == schemas.Bedrock || caps.Provider() == schemas.BedrockMantle {
		// Bedrock defaults to Standard when the field is omitted. Non-standard
		// tiers are model-specific, so unknown catalog state must fail closed.
		if *tier == schemas.BifrostServiceTierDefault || *tier == schemas.BifrostServiceTierAuto {
			return nil
		}
		fallback = false
	}
	if !caps.ServiceTierSupported(*tier, fallback) {
		return nil
	}
	return tier
}

// filterOpenAISpecificParameters strips OpenAI-only fields for compat providers.
// It returns normalizeReasoningEffort's droppedDisabled, which the MiniMax and
// BytePlus passes need to emit thinking:disabled.
func (req *OpenAIChatRequest) filterOpenAISpecificParameters(caps schemas.ModelCaps) (droppedDisabled bool) {
	// Handle reasoning parameter: OpenAI uses effort-based reasoning
	// Priority: effort (native) > max_tokens (estimated)
	droppedDisabled = req.normalizeReasoningEffort(caps)
	req.stripOpenAIOnlyFields(caps)
	return droppedDisabled
}

// stripOpenAIOnlyFields drops the OpenAI-native passthrough params without
// touching reasoning effort.
func (req *OpenAIChatRequest) stripOpenAIOnlyFields(caps schemas.ModelCaps) {
	// OpenAI-native passthrough params. Compat providers reject them, so the
	// fallback strips; a datasheet row can opt an individual model back in.
	if caps.FieldUnsupported(schemas.FieldPrediction, true) {
		req.ChatParameters.Prediction = nil
	}
	if caps.FieldUnsupported(schemas.FieldPromptCacheKey, true) {
		req.ChatParameters.PromptCacheKey = nil
	}
	if caps.FieldUnsupported(schemas.FieldPromptCacheRetention, true) {
		req.ChatParameters.PromptCacheRetention = nil
	}
	if caps.FieldUnsupported(schemas.FieldVerbosity, true) {
		req.ChatParameters.Verbosity = nil
	}
	if caps.FieldUnsupported(schemas.FieldStore, true) {
		req.ChatParameters.Store = nil
	}
	if caps.FieldUnsupported(schemas.FieldWebSearchOptions, true) {
		req.ChatParameters.WebSearchOptions = nil
	}
}

// estimateReasoningEffortFromBudget fills Reasoning.Effort from a token budget
// without normalizing it against a row's ladder. Rowless custom providers have
// no row, but the chat encoder only carries effort, so a budget-only request
// would otherwise lose its reasoning control.
func (req *OpenAIChatRequest) estimateReasoningEffortFromBudget(caps schemas.ModelCaps) {
	if req.ChatParameters.Reasoning == nil || req.ChatParameters.Reasoning.Effort != nil ||
		req.ChatParameters.Reasoning.MaxTokens == nil {
		return
	}
	maxCompletionTokens := caps.MaxOutputTokens(0)
	if req.ChatParameters.MaxCompletionTokens != nil {
		maxCompletionTokens = *req.ChatParameters.MaxCompletionTokens
	} else if maxCompletionTokens == 0 {
		maxCompletionTokens = utils.GetMaxOutputTokensOrDefault(req.Provider, req.Model, DefaultCompletionMaxTokens)
	}
	reasoningCopy := *req.ChatParameters.Reasoning
	effort := utils.GetReasoningEffortFromBudgetTokens(*req.ChatParameters.Reasoning.MaxTokens, MinReasoningMaxTokens, maxCompletionTokens)
	// An inferred "none" still obeys an always-reasoning model; only the caller's own effort stays verbatim.
	if effort == schemas.ReasoningEffortNone {
		if canDisable := caps.CanDisableReasoning(defaultCanDisableReasoning(caps.Model())); !canDisable {
			effort = caps.LowestActiveReasoningEffort(defaultEffortControlFor(req.Provider, caps.Provider(), caps.Model()), canDisable)
		}
	}
	reasoningCopy.Effort = schemas.Ptr(effort)
	reasoningCopy.MaxTokens = nil
	req.ChatParameters.Reasoning = &reasoningCopy
}

// normalizeReasoningEffort renames an effort onto the row's ladder and estimates
// one from a token budget. A row that rejects reasoning_effort gets no effort;
// droppedDisabled reports that the dropped effort was the disabled state, so a
// compat pass can still turn it into thinking:disabled. It is returned rather
// than stored on the request: OpenAIChatRequest sits at the top of a size class,
// and one more field would add 64 B to every chat request.
func (req *OpenAIChatRequest) normalizeReasoningEffort(caps schemas.ModelCaps) (droppedDisabled bool) {
	// A row that rejects reasoning_effort keeps the field out of the caller's
	// passthrough params even when the typed reasoning object is absent.
	rejectsEffort := reasoningEffortUnsupported(caps)
	if rejectsEffort {
		req.ExtraParams = withoutReasoningEffort(req.ExtraParams)
	}
	if req.ChatParameters.Reasoning != nil {
		reasoningCopy := *req.ChatParameters.Reasoning
		req.ChatParameters.Reasoning = &reasoningCopy
		// Whether this request asks for reasoning to be off, read before
		// normalization renames the effort. The always-reasoning correction below
		// answers that request, and only it: after normalization a disabled spelling
		// and an active level the row also renames none onto are indistinguishable.
		// A token budget the gateway scales to the disabled effort asks for it too.
		disableRequested := false
		// A row that rejects reasoning_effort still gets a budget-and-effort
		// request normalized, but never gains an estimate from a token budget.
		if req.ChatParameters.Reasoning.Effort != nil {
			// Native field is provided, use it (and clear max_tokens)
			effort := *req.ChatParameters.Reasoning.Effort
			disableRequested = effort == schemas.ReasoningEffortNone
			req.ChatParameters.Reasoning.Effort = schemas.Ptr(normalizeReasoningEffort(req.Provider, caps, effort))
			// Clear max_tokens since OpenAI doesn't use it
			req.ChatParameters.Reasoning.MaxTokens = nil
		} else if req.ChatParameters.Reasoning.MaxTokens != nil {
			// Estimate effort from max_tokens
			maxTokens := *req.ChatParameters.Reasoning.MaxTokens
			// The resolved row already answers for this request, including a row
			// inherited from the base provider; re-resolving here would miss it.
			// The catalog fallback is lazy: a resolved or caller limit skips it.
			maxCompletionTokens := caps.MaxOutputTokens(0)
			if req.ChatParameters.MaxCompletionTokens != nil {
				maxCompletionTokens = *req.ChatParameters.MaxCompletionTokens
			} else if maxCompletionTokens == 0 {
				maxCompletionTokens = utils.GetMaxOutputTokensOrDefault(req.Provider, req.Model, DefaultCompletionMaxTokens)
			}
			effort := utils.GetReasoningEffortFromBudgetTokens(maxTokens, MinReasoningMaxTokens, maxCompletionTokens)
			disableRequested = effort == schemas.ReasoningEffortNone
			// A row that rejects reasoning_effort never gains an estimate from a token
			// budget. A zero budget is still reported, because it asks for no reasoning
			// and the compatibility switch below is the only channel left for that; a
			// non-zero one is left exactly as the caller sent it, field and all.
			if rejectsEffort {
				if !disableRequested {
					return droppedDisabled
				}
			} else {
				req.ChatParameters.Reasoning.Effort = schemas.Ptr(normalizeReasoningEffort(req.Provider, caps, effort))
			}
			// Clear max_tokens since OpenAI doesn't use it
			req.ChatParameters.Reasoning.MaxTokens = nil
		}
		// A model that always reasons cannot turn it off, so a request asking to
		// disable it gets the lowest active level instead. Only a request that asked
		// counts: an explicit active level the row also renames none onto (none ->
		// medium with medium published) is reasoning the caller asked for.
		canDisable := false
		if disableRequested {
			canDisable = caps.CanDisableReasoning(defaultCanDisableReasoning(caps.Model()))
		}
		if disableRequested && !canDisable &&
			req.ChatParameters.Reasoning.Effort != nil && caps.IsDisabledEffortLabel(*req.ChatParameters.Reasoning.Effort) {
			req.ChatParameters.Reasoning.Effort = schemas.Ptr(caps.LowestActiveReasoningEffort(defaultEffortControlFor(req.Provider, caps.Provider(), caps.Model()), canDisable))
		}
		// A row that rejects reasoning_effort must not carry one. Report the
		// disabled state first: the MiniMax/BytePlus pass still translates it
		// into thinking:disabled, and a row can spell "none" in its own dialect.
		if rejectsEffort {
			if e := req.ChatParameters.Reasoning.Effort; e != nil {
				droppedDisabled = *e == schemas.ReasoningEffortNone
				if !droppedDisabled {
					if label, ok := caps.EffortLabelFor(schemas.ReasoningEffortNone); ok && label == *e &&
						caps.CanDisableReasoning(defaultCanDisableReasoning(caps.Model())) {
						droppedDisabled = true
					}
				}
				req.ChatParameters.Reasoning.Effort = nil
			} else if disableRequested && canDisable {
				// The budget already asked for no reasoning, but a row that rejects
				// reasoning_effort gets no estimate to report that through. The
				// compatibility switch is the only channel left; without it the
				// request would carry neither an effort nor a disabled state and the
				// model would keep reasoning. A row that cannot disable reasoning is
				// not asked to: telling the upstream it is off would contradict it.
				droppedDisabled = true
			}
		}
	}
	return droppedDisabled
}

// isReasoningDisabled reports whether reasoning was explicitly turned off: the
// effort is "none", or normalizeReasoningEffort dropped a disabled effort the
// row does not accept (droppedDisabled).
func (req *OpenAIChatRequest) isReasoningDisabled(droppedDisabled bool) bool {
	if droppedDisabled {
		return true
	}
	return req.Reasoning != nil && req.Reasoning.Effort != nil && *req.Reasoning.Effort == schemas.ReasoningEffortNone
}

// stripUnsupportedSamplingParams drops sampling fields OpenAI rejects at the request's reasoning effort.
func (req *OpenAIChatRequest) stripUnsupportedSamplingParams(caps schemas.ModelCaps) {
	effort := ""
	if req.ChatParameters.Reasoning != nil && req.ChatParameters.Reasoning.Effort != nil {
		effort = *req.ChatParameters.Reasoning.Effort
	}
	model := caps.Model()
	if samplingParamUnsupported(caps, schemas.FieldTopP, model, effort) {
		req.ChatParameters.TopP = nil
	}
	if samplingParamUnsupported(caps, schemas.FieldTemperature, model, effort) {
		req.ChatParameters.Temperature = nil
	}
	if samplingParamUnsupported(caps, schemas.FieldTopLogprobs, model, effort) {
		req.ChatParameters.TopLogProbs = nil
	}
	if samplingParamUnsupported(caps, schemas.FieldLogprobs, model, effort) {
		req.ChatParameters.LogProbs = nil
	}
}

// mistralLegacyEffortControl is the ladder used when the datasheet publishes none for a
// Mistral model: older Mistral reasoning models accept only "none" and "high".
var mistralLegacyEffortControl = &schemas.EffortControl{Levels: []string{schemas.ReasoningEffortNone, schemas.ReasoningEffortHigh}}

// applyMistralCompatibility applies Mistral-specific transformations to the request.
// Reasoning effort follows the model's datasheet ladder (per-model on Mistral today, e.g.
// low/high/max on GLM 5.3), falling back to the legacy none/high clamp without one.
func (req *OpenAIChatRequest) applyMistralCompatibility(caps schemas.ModelCaps) {
	// Mistral uses max_tokens instead of max_completion_tokens
	if req.MaxCompletionTokens != nil {
		req.MaxTokens = req.MaxCompletionTokens
		req.MaxCompletionTokens = nil
	}

	// Mistral does not support ToolChoiceStruct, only simple tool choice strings are supported
	if req.ToolChoice != nil && req.ToolChoice.ChatToolChoiceStruct != nil {
		req.ToolChoice.ChatToolChoiceStr = schemas.Ptr("any")
		req.ToolChoice.ChatToolChoiceStruct = nil
	}

	if req.Reasoning != nil && req.Reasoning.Effort != nil {
		// Clamp only: filterOpenAISpecificParameters already applied the rename table.
		req.Reasoning.Effort = schemas.Ptr(caps.ClampReasoningEffort(*req.Reasoning.Effort, mistralLegacyEffortControl))
	}

	// Mistral rejects unknown assistant fields with 422 extra_forbidden, reasoning_content included
	for i := range req.Messages {
		if assistantMessage := req.Messages[i].OpenAIChatAssistantMessage; assistantMessage != nil {
			assistantMessage.Reasoning = nil
		}
	}
}

// applyMiniMaxCompatibility turns reasoning effort "none", which MiniMax rejects, into thinking:disabled.
// M3.1 always thinks and rejects disabled too, so there the effort is only dropped.
// It reads isReasoningDisabled, not the effort field: a row that rejects
// reasoning_effort has already dropped the effort by the time this runs.
func (req *OpenAIChatRequest) applyMiniMaxCompatibility(model string, droppedDisabled bool) {
	if req.Reasoning == nil || !req.isReasoningDisabled(droppedDisabled) {
		return
	}
	req.Reasoning = nil
	if strings.Contains(strings.ToLower(model), "m3.1") {
		return
	}
	if _, ok := req.ExtraParams["thinking"]; !ok {
		extraParams := make(map[string]interface{}, len(req.ExtraParams)+1)
		maps.Copy(extraParams, req.ExtraParams)
		extraParams["thinking"] = map[string]interface{}{"type": "disabled"}
		req.ExtraParams = extraParams
	}
}

// applyBaseFamilyReasoningCompatibility runs the BytePlus/MiniMax effort
// translation for a custom provider, whose own key never matches the switch.
func (req *OpenAIChatRequest) applyBaseFamilyReasoningCompatibility(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string, droppedDisabled bool) {
	switch schemas.ResolveBaseProvider(ctx, provider) {
	case schemas.BytePlus:
		req.applyBytePlusCompatibility(droppedDisabled)
	case schemas.MiniMax:
		req.applyMiniMaxCompatibility(model, droppedDisabled)
	}
}

// thinkingType reads the caller-supplied thinking switch from either map shape
// ExtraParams accepts.
func thinkingType(v interface{}) string {
	switch t := v.(type) {
	case map[string]string:
		return t["type"]
	case map[string]interface{}:
		if s, ok := t["type"].(string); ok {
			return s
		}
	}
	if v == nil {
		return ""
	}
	// Any other value, including a raw/encoded type, reaches the wire through its own marshal.
	encoded, err := utils.MarshalSorted(v)
	if err != nil {
		return ""
	}
	return utils.GetJSONField(encoded, "type").String()
}

// applyBytePlusCompatibility maps reasoning effort onto Ark's thinking switch. Ark rejects effort
// "none" and returns 400 when reasoning_effort is sent alongside thinking:disabled, so "none"
// becomes thinking:disabled, any effort is dropped once thinking is disabled, and "none" is dropped
// without touching a thinking type the caller already set. The effort is dropped from the typed
// field and from passthrough once the thinking switch is disabled; a caller switch left
// enabled keeps the passthrough effort. The params map is copied only when thinking is
// added, so requests without reasoning pay nothing.
func (req *OpenAIChatRequest) applyBytePlusCompatibility(droppedDisabled bool) {
	// isReasoningDisabled also covers a "none" that a row rejecting
	// reasoning_effort already dropped from the effort field.
	disabled := req.isReasoningDisabled(droppedDisabled)
	// A caller can send the disabled switch with no typed reasoning object at all,
	// carrying its effort only in the passthrough params. Ark still rejects that
	// pair, so the switch alone must drop the effort it is paired with.
	if thinking, ok := req.ExtraParams["thinking"]; ok {
		if thinkingType(thinking) == "disabled" {
			req.Reasoning = nil
			req.ExtraParams = withoutReasoningEffort(req.ExtraParams)
			return
		}
		// An enabled switch reaches the wire, so it keeps the passthrough effort.
		if disabled {
			req.Reasoning = nil
		}
		return
	}
	if req.Reasoning == nil || (req.Reasoning.Effort == nil && !disabled) {
		return
	}
	if !disabled {
		return
	}
	req.Reasoning = nil
	req.ExtraParams = withoutReasoningEffort(req.ExtraParams)
	extraParams := make(map[string]interface{}, len(req.ExtraParams)+1)
	maps.Copy(extraParams, req.ExtraParams)
	extraParams["thinking"] = map[string]interface{}{"type": "disabled"}
	req.ExtraParams = extraParams
}

// applyBasetenCompatibility fits the request to Baseten's chat schema, which sets
// additionalProperties:false, so any key it does not define is a 400. It defines
// max_tokens but not max_completion_tokens, so the limit moves there. The OpenAI-
// and Anthropic-only fields below are not in the schema and are dropped. Its
// message roles are system, user, assistant and tool, so developer becomes system.
// Baseten-native fields (min_p, chat_template_args, ...) still reach the wire as
// extra params.
func (req *OpenAIChatRequest) applyBasetenCompatibility() {
	if req.MaxCompletionTokens != nil {
		req.MaxTokens = req.MaxCompletionTokens
		req.MaxCompletionTokens = nil
	}
	p := &req.ChatParameters
	p.ServiceTier = nil
	p.Audio = nil
	p.Metadata = nil
	p.Modalities = nil
	p.SafetyIdentifier = nil
	p.Prediction = nil
	p.PromptCacheKey = nil
	p.PromptCacheRetention = nil
	p.PromptCacheOptions = nil
	p.Store = nil
	p.Verbosity = nil
	p.WebSearchOptions = nil
	p.Speed = nil
	p.InferenceGeo = nil
	p.MCPServers = nil
	p.Container = nil
	p.CacheControl = nil
	p.TaskBudget = nil
	p.ContextManagement = nil
	p.IncludeServerSideToolInvocations = nil
	req.PromptCacheIsolationKey = nil
	for i := range req.Messages {
		if req.Messages[i].Role == schemas.ChatMessageRoleDeveloper {
			req.Messages[i].Role = schemas.ChatMessageRoleSystem
		}
	}
}

// clampBasetenResponsesEffort fits an effort to the minimal..high range Baseten's
// /v1/responses accepts: none becomes minimal, its lowest level, and xhigh or max
// become high.
func clampBasetenResponsesEffort(effort *string) *string {
	if effort == nil {
		return nil
	}
	switch *effort {
	case schemas.ReasoningEffortNone:
		return schemas.Ptr(schemas.ReasoningEffortMinimal)
	case schemas.ReasoningEffortXHigh, schemas.ReasoningEffortMax:
		return schemas.Ptr(schemas.ReasoningEffortHigh)
	}
	return effort
}

// stripReasoningDetailsExceptToolCalls strips reasoning_content from assistant messages that
// carry no tool calls, and preserves it on assistant tool_call turns. This is DeepSeek's
// contract: reasoning_content "must be passed back to the API in all subsequent user
// interaction turns" for tool calls, while an ordinary assistant turn's reasoning_content
// "does not need to participate in the context concatenation".
//
// Mutating in place is safe here — ConvertBifrostMessagesToOpenAIMessages allocates a fresh
// OpenAIChatAssistantMessage per message, so the caller's input is never touched.
func (req *OpenAIChatRequest) stripReasoningDetailsExceptToolCalls() {
	for i := range req.Messages {
		assistantMessage := req.Messages[i].OpenAIChatAssistantMessage
		if assistantMessage == nil || len(assistantMessage.ToolCalls) > 0 {
			continue
		}
		assistantMessage.Reasoning = nil
	}
}

// downgradeJSONSchemaToJSONObject rewrites a json_schema response_format to
// json_object and carries the schema to the model as a system instruction.
//
// DeepSeek's chat endpoint rejects json_schema with HTTP 400 ("This response_format
// type is unavailable now") and accepts only json_object, which in turn requires the
// word "json" somewhere in the prompt. This is a property of the DeepSeek API surface,
// not of a model, so it is not gated on SupportsResponseSchema: the datasheet marks
// the DeepSeek rows supports_response_schema=true because they do support JSON mode.
//
// Only requests that carry json_schema pay for this. The caller's response_format and
// messages are never written: the format is replaced by pointer and the instruction is
// inserted into a new slice (Messages is already a fresh conversion of the input).
func (req *OpenAIChatRequest) downgradeJSONSchemaToJSONObject() {
	if req.ResponseFormat == nil {
		return
	}
	rf, ok := schemas.ParseChatResponseFormat(req.ResponseFormat)
	if !ok || rf.Type != "json_schema" {
		return
	}

	var jsonObject interface{} = json.RawMessage(`{"type":"json_object"}`)
	req.ResponseFormat = &jsonObject

	instruction := jsonSchemaInstruction(rf)
	// The instruction goes after any leading system/developer messages so the
	// client's own system prompt keeps its place at the top of the prompt.
	insertAt := 0
	for insertAt < len(req.Messages) &&
		(req.Messages[insertAt].Role == schemas.ChatMessageRoleSystem || req.Messages[insertAt].Role == schemas.ChatMessageRoleDeveloper) {
		insertAt++
	}
	messages := make([]OpenAIMessage, 0, len(req.Messages)+1)
	messages = append(messages, req.Messages[:insertAt]...)
	messages = append(messages, OpenAIMessage{
		Role:    schemas.ChatMessageRoleSystem,
		Content: &schemas.ChatMessageContent{ContentStr: &instruction},
	})
	messages = append(messages, req.Messages[insertAt:]...)
	req.Messages = messages
}

// jsonSchemaInstruction renders a json_schema response_format as a prompt
// instruction for providers that only offer JSON mode. It always contains the
// lowercase word "json", which DeepSeek's JSON mode requires in the prompt.
func jsonSchemaInstruction(rf *schemas.ChatResponseFormat) string {
	const lead = "Respond with only a valid json object, with no surrounding text or code fences"
	schema := rf.RawSchema()
	if len(schema) == 0 {
		return lead + "."
	}
	name, _ := rf.Name()
	description, _ := rf.Description()
	var sb strings.Builder
	sb.Grow(len(lead) + len(name) + len(description) + len(schema) + 80)
	sb.WriteString(lead)
	sb.WriteString(", that conforms to the following JSON Schema")
	if name != "" {
		sb.WriteString(" (")
		sb.WriteString(name)
		sb.WriteString(")")
	}
	sb.WriteString(".")
	if description != "" {
		sb.WriteString(" ")
		sb.WriteString(description)
	}
	sb.WriteString("\n\nJSON Schema:\n")
	sb.Write(schema)
	return sb.String()
}

// renameAssistantReasoningToAlias moves replayed assistant reasoning from
// reasoning_content to the "reasoning" key, for providers that only accept the latter.
func (req *OpenAIChatRequest) renameAssistantReasoningToAlias() {
	for i := range req.Messages {
		assistantMessage := req.Messages[i].OpenAIChatAssistantMessage
		if assistantMessage == nil || assistantMessage.Reasoning == nil {
			continue
		}
		if assistantMessage.ReasoningAlias == nil {
			assistantMessage.ReasoningAlias = assistantMessage.Reasoning
		}
		assistantMessage.Reasoning = nil
	}
}

// applyXAICompatibility applies xAI-specific transformations to the request.
// Each gate prefers the datasheet's unsupported_fields entry, falling back to
// the per-model name detection below.
func (req *OpenAIChatRequest) applyXAICompatibility(caps schemas.ModelCaps) {
	model := caps.Model()
	isGrokReasoning := schemas.IsGrokReasoningModel(model)

	if caps.FieldUnsupported(schemas.FieldPresencePenalty, isGrokReasoning) {
		req.ChatParameters.PresencePenalty = nil
	}

	// Only non-mini grok-3 models support frequency_penalty and stop
	// grok-3-mini only supports reasoning_effort in reasoning mode
	penaltyUnsupported := isGrokReasoning &&
		(!strings.Contains(model, "grok-3") || strings.Contains(model, "grok-3-mini"))
	if caps.FieldUnsupported(schemas.FieldFrequencyPenalty, penaltyUnsupported) {
		req.ChatParameters.FrequencyPenalty = nil
	}
	if caps.FieldUnsupported(schemas.FieldStop, penaltyUnsupported) {
		req.ChatParameters.Stop = nil
	}

	// Strip reasoning_effort only for the models known to reject it; current-generation
	// models (grok-4.5, grok-4.6, grok-4.20-*) accept it. See SupportsGrokReasoningEffort.
	effortUnsupported := isGrokReasoning && !schemas.SupportsGrokReasoningEffort(model)
	if req.ChatParameters.Reasoning != nil &&
		caps.FieldUnsupported(schemas.FieldReasoningEffort, effortUnsupported) {
		req.ChatParameters.Reasoning.Effort = nil
	}
}

// chatUsesPromptCacheBreakpoints is the Chat Completions half of the gate behind
// responsesIsOpenAIFamilyBreakpointTarget: the OpenAI family on gpt-5.6 and later. OpenRouter
// is deliberately absent, since it accepts cache_control verbatim on this path.
func chatUsesPromptCacheBreakpoints(caps schemas.ModelCaps, provider schemas.ModelProvider, model string) bool {
	switch provider {
	case schemas.OpenAI, schemas.Azure, schemas.BedrockMantle, schemas.Bedrock:
		return caps.SupportsPromptCacheBreakpoint(schemas.ModelSupportsPromptCacheBreakpoint(model))
	default:
		return false
	}
}

type openRouterCacheRef struct {
	tool, msg, block, toolCall int
}

// clampOpenRouterCacheControl drops the earliest surplus markers so at most n remain
// (same trade-off as clampAnthropicCacheBreakpoints).
func clampOpenRouterCacheControl(req *OpenAIChatRequest, n int) {
	if req == nil {
		return
	}
	var buf [8]openRouterCacheRef // stays on the stack for the usual marker counts
	refs := buf[:0]
	for i := range req.ChatParameters.Tools {
		if req.ChatParameters.Tools[i].CacheControl != nil {
			refs = append(refs, openRouterCacheRef{tool: i, msg: -1, block: -1, toolCall: -1})
		}
	}
	for i := range req.Messages {
		msg := &req.Messages[i]
		if msg.Content != nil {
			for j := range msg.Content.ContentBlocks {
				if msg.Content.ContentBlocks[j].CacheControl != nil {
					refs = append(refs, openRouterCacheRef{tool: -1, msg: i, block: j, toolCall: -1})
				}
			}
		}
		if msg.OpenAIChatAssistantMessage != nil {
			for j := range msg.OpenAIChatAssistantMessage.ToolCalls {
				if msg.OpenAIChatAssistantMessage.ToolCalls[j].CacheControl != nil {
					refs = append(refs, openRouterCacheRef{tool: -1, msg: i, block: -1, toolCall: j})
				}
			}
		}
	}
	excess := len(refs) - n
	if excess <= 0 {
		return
	}

	toolsCopied := false
	contentCopied := map[int]bool{}
	assistantCopied := map[int]bool{}
	for _, ref := range refs[:excess] {
		switch {
		case ref.tool >= 0:
			if !toolsCopied {
				req.ChatParameters.Tools = slices.Clone(req.ChatParameters.Tools)
				toolsCopied = true
			}
			req.ChatParameters.Tools[ref.tool].CacheControl = nil
			req.ChatParameters.Tools[ref.tool].InvalidateSerialized()
		case ref.block >= 0:
			msg := &req.Messages[ref.msg]
			if !contentCopied[ref.msg] {
				contentCopy := *msg.Content
				contentCopy.ContentBlocks = slices.Clone(msg.Content.ContentBlocks)
				msg.Content = &contentCopy
				contentCopied[ref.msg] = true
			}
			msg.Content.ContentBlocks[ref.block].CacheControl = nil
		case ref.toolCall >= 0:
			msg := &req.Messages[ref.msg]
			if !assistantCopied[ref.msg] {
				assistantCopy := *msg.OpenAIChatAssistantMessage
				assistantCopy.ToolCalls = slices.Clone(msg.OpenAIChatAssistantMessage.ToolCalls)
				msg.OpenAIChatAssistantMessage = &assistantCopy
				assistantCopied[ref.msg] = true
			}
			msg.OpenAIChatAssistantMessage.ToolCalls[ref.toolCall].CacheControl = nil
		}
	}
}

// stripChatCacheBreakpointTTL drops breakpoint ttl, which Chat Completions rejects (Responses-only).
// Copies only the touched messages, since they alias bifrostReq.Input.
func stripChatCacheBreakpointTTL(messages []OpenAIMessage) []OpenAIMessage {
	var out []OpenAIMessage
	for i := range messages {
		if messages[i].Content == nil {
			continue
		}
		var blocks []schemas.ChatContentBlock
		for j, block := range messages[i].Content.ContentBlocks {
			if block.PromptCacheBreakpoint == nil || block.PromptCacheBreakpoint.TTL == nil {
				continue
			}
			if blocks == nil {
				blocks = append([]schemas.ChatContentBlock(nil), messages[i].Content.ContentBlocks...)
			}
			bp := *block.PromptCacheBreakpoint
			bp.TTL = nil
			blocks[j].PromptCacheBreakpoint = &bp
		}
		if blocks == nil {
			continue
		}
		if out == nil {
			out = append([]OpenAIMessage(nil), messages...)
		}
		content := *out[i].Content
		content.ContentBlocks = blocks
		out[i].Content = &content
	}
	if out == nil {
		return messages
	}
	return out
}

// applyChatCacheBreakpoints rewrites ephemeral cache_control markers on text parts
// into prompt_cache_breakpoint, for every role including tool messages, which is where
// an agent loop's per-turn marker lands after a tool call. Only text parts are
// marked: that is the one Chat Completions part type with a verified breakpoint
// field, and a rejected field costs more than the miss it would fix. The same
// ceiling (promptCacheBreakpointCeiling) and keep-the-latest rule as the Responses
// path apply.
//
// Messages, their Content pointers and the part arrays alias bifrostReq.Input, which
// plugins and the fallback chain reuse, so everything touched is copied first.
func applyChatCacheBreakpoints(messages []OpenAIMessage, ceiling int) []OpenAIMessage {
	type blockRef struct{ msg, block int }
	var refs []blockRef
	existing := 0
	for i := range messages {
		if messages[i].Content == nil {
			continue
		}
		for j, block := range messages[i].Content.ContentBlocks {
			if block.PromptCacheBreakpoint != nil {
				existing++
				continue
			}
			if block.CacheControl == nil || block.CacheControl.Type != schemas.CacheControlTypeEphemeral ||
				block.Type != schemas.ChatContentBlockTypeText || block.Text == nil {
				continue
			}
			refs = append(refs, blockRef{msg: i, block: j})
		}
	}
	if len(refs) == 0 {
		return messages
	}
	budget := ceiling - existing
	if budget <= 0 {
		return messages
	}
	if len(refs) > budget {
		refs = refs[len(refs)-budget:]
	}

	out := make([]OpenAIMessage, len(messages))
	copy(out, messages)
	copied := make(map[int]bool, len(refs))
	for _, ref := range refs {
		if !copied[ref.msg] {
			contentCopy := *out[ref.msg].Content
			contentCopy.ContentBlocks = append(
				make([]schemas.ChatContentBlock, 0, len(contentCopy.ContentBlocks)), contentCopy.ContentBlocks...)
			out[ref.msg].Content = &contentCopy
			copied[ref.msg] = true
		}
		out[ref.msg].Content.ContentBlocks[ref.block].PromptCacheBreakpoint = &schemas.PromptCacheBreakpoint{
			Mode: schemas.Ptr(PromptCacheBreakpointModeExplicit),
		}
	}
	return out
}
