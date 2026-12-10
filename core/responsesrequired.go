package bifrost

import (
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

// OpenAI's newer reasoning models reject function tools combined with
// reasoning_effort on Chat Completions with a 400 that names the fix: "Function
// tools with reasoning_effort are not supported for <model> in
// /v1/chat/completions. To use function tools, use /v1/responses or set
// reasoning_effort to 'none'." A chat client cannot act on that, so core does: it
// replays the request through the provider's Responses API, converts the answer
// back to chat, and remembers the provider and model so later chat requests for
// it with that shape (function tools, reasoning not turned off) convert up front;
// its other chat requests stay on Chat Completions. The compat plugin routes such a model before the first
// call when its datasheet row sets supports_reasoning_with_tool_calls false; this
// covers models whose row does not say so.

// responsesOnlyChatModel identifies a provider and model whose chat requests go
// through the Responses API.
type responsesOnlyChatModel struct {
	provider schemas.ModelProvider
	model    string
}

// chatViaResponsesContextKey holds the chatReplay a provider's 400 was replayed
// through the Responses API for. Retries of that request reuse the same object and
// keep the conversion; any other request on the same context (a later agent turn)
// is a different object and is decided on its own.
type chatViaResponsesContextKey struct{}

// chatReplay names the chat request object a replay was made for and the provider
// and model it was rejected on. A retry that resolves the same object to another
// model (key rotation to a key with a different alias) no longer matches, so that
// attempt is decided like any other request.
type chatReplay struct {
	request *schemas.BifrostChatRequest
	target  responsesOnlyChatModel
}

// isResponsesRequiredError reports whether a Chat Completions failure is the
// provider telling the caller to send the request to /v1/responses instead.
func isResponsesRequiredError(err *schemas.BifrostError) bool {
	if err == nil || err.Error == nil || err.StatusCode == nil || *err.StatusCode != http.StatusBadRequest {
		return false
	}
	return strings.Contains(err.Error.Message, "/v1/chat/completions") && strings.Contains(err.Error.Message, "use /v1/responses")
}

// chatServableViaResponses reports whether the Responses conversion keeps what the
// caller asked for: the provider serves Responses natively, the request is not a
// raw body sent byte for byte, and every parameter and message it carries is one
// the conversion maps without loss (an allowlist, so anything not known to convert
// keeps the provider's error).
func chatServableViaResponses(ctx *schemas.BifrostContext, provider schemas.Provider, req *schemas.BifrostChatRequest) bool {
	if !schemas.ChatReasoningModeRequiresResponses(schemas.ResolveBaseProvider(ctx, provider.GetProviderKey())) {
		return false
	}
	if useRawBody, _ := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); useRawBody {
		return false
	}
	return chatParamsConvertLosslessly(req.Params) && !slices.ContainsFunc(req.Input, func(message schemas.ChatMessage) bool { return !chatMessageConvertsLosslessly(&message) })
}

// chatParamsConvertLosslessly reports whether ToResponsesRequest carries every set
// chat parameter. It clears the fields the conversion maps and requires the rest
// to be unset, so a field added to ChatParameters later is not converted until it
// is added here. ExtraParams must be empty: its keys are forwarded unchecked.
func chatParamsConvertLosslessly(p *schemas.ChatParameters) bool {
	if p == nil {
		return true
	}
	if len(p.ExtraParams) > 0 || (p.N != nil && *p.N != 1) {
		return false
	}
	// Only these reasoning settings, a response format the converter understands, a
	// text-only modality and the stream options it maps carry over.
	if p.Reasoning != nil && (p.Reasoning.Enabled != nil || p.Reasoning.Display != nil) {
		return false
	}
	if p.ResponseFormat != nil && schemas.ResponsesTextConfigFormatFromChatResponseFormat(p.ResponseFormat) == nil {
		return false
	}
	if slices.ContainsFunc(p.Modalities, func(modality string) bool { return modality != "text" }) {
		return false
	}
	if p.StreamOptions != nil && p.StreamOptions.IncludeUsage != nil && !*p.StreamOptions.IncludeUsage {
		return false
	}
	if slices.ContainsFunc(p.Tools, func(tool schemas.ChatTool) bool {
		return tool.Type != schemas.ChatToolTypeFunction && tool.Type != schemas.ChatToolTypeCustom
	}) {
		return false
	}
	rest := *p
	rest.ExtraParams, rest.N, rest.Reasoning, rest.ResponseFormat, rest.Modalities, rest.StreamOptions, rest.Tools = nil, nil, nil, nil, nil, nil, nil
	rest.LogProbs, rest.MaxCompletionTokens, rest.Metadata, rest.ParallelToolCalls = nil, nil, nil, nil
	rest.PromptCacheKey, rest.PromptCacheRetention, rest.PromptCacheOptions, rest.SafetyIdentifier = nil, nil, nil, nil
	rest.ServiceTier, rest.Store, rest.Temperature, rest.TopLogProbs, rest.TopP = nil, nil, nil, nil, nil
	rest.ToolChoice, rest.User, rest.Verbosity = nil, nil, nil
	// An empty slice, map or raw value is omitted on the wire like an unset one.
	value := reflect.ValueOf(&rest).Elem()
	for i := 0; i < value.NumField(); i++ {
		if field := value.Field(i); (field.Kind() == reflect.Slice || field.Kind() == reflect.Map) && field.Len() == 0 {
			field.SetZero()
		}
	}
	return value.IsZero()
}

// chatMessageConvertsLosslessly reports whether ToResponsesMessages keeps
// everything a chat message carries: no participant name (the Responses input has
// none), content blocks the role's Responses item takes, an assistant message that
// is either text or a refusal (the conversion keeps only the refusal when both are
// set), a refusal without tool calls, and has no audio, images, annotations or Azure
// context, and a tool result whose media every Responses provider reads
// (ToolResultForResponses changes nothing) with no image file id or prompt cache
// breakpoint, which a function_call_output does not keep.
func chatMessageConvertsLosslessly(message *schemas.ChatMessage) bool {
	if message.Name != nil {
		return false
	}
	switch message.Role {
	case schemas.ChatMessageRoleSystem, schemas.ChatMessageRoleDeveloper:
		return message.ChatToolMessage == nil && message.ChatAssistantMessage == nil && chatContentConvertsLosslessly(message.Content, schemas.ChatContentBlockTypeText)
	case schemas.ChatMessageRoleUser:
		return message.ChatToolMessage == nil && message.ChatAssistantMessage == nil && chatContentConvertsLosslessly(message.Content, schemas.ChatContentBlockTypeText, schemas.ChatContentBlockTypeImage, schemas.ChatContentBlockTypeFile)
	case schemas.ChatMessageRoleAssistant:
		if message.ChatToolMessage != nil {
			return false
		}
		if am := message.ChatAssistantMessage; am != nil {
			if am.Audio != nil || len(am.Images) > 0 || len(am.Annotations) > 0 || len(am.Context) > 0 {
				return false
			}
			if am.Refusal != nil && message.Content != nil && ((message.Content.ContentStr != nil && *message.Content.ContentStr != "") || len(message.Content.ContentBlocks) > 0) {
				return false
			}
			// With tool calls the conversion emits only the calls, so a refusal would be lost.
			if am.Refusal != nil && len(am.ToolCalls) > 0 {
				return false
			}
		}
		return chatContentConvertsLosslessly(message.Content, schemas.ChatContentBlockTypeText)
	case schemas.ChatMessageRoleTool:
		// A function_call_output keeps neither a block's prompt cache breakpoint nor an
		// image's file id.
		return message.ChatAssistantMessage == nil && message.ChatToolMessage != nil && schemas.ToolResultForResponses(message) == message &&
			chatContentConvertsLosslessly(message.Content, schemas.ChatContentBlockTypeText, schemas.ChatContentBlockTypeImage, schemas.ChatContentBlockTypeFile) &&
			(message.Content == nil || !slices.ContainsFunc(message.Content.ContentBlocks, func(block schemas.ChatContentBlock) bool { return block.PromptCacheBreakpoint != nil }))
	}
	return false
}

// chatContentConvertsLosslessly reports whether every content block is one of the
// allowed types and carries only fields the Responses content block keeps.
func chatContentConvertsLosslessly(content *schemas.ChatMessageContent, allowed ...schemas.ChatContentBlockType) bool {
	if content == nil {
		return true
	}
	return !slices.ContainsFunc(content.ContentBlocks, func(block schemas.ChatContentBlock) bool {
		return !slices.Contains(allowed, block.Type) || block.Refusal != nil || block.InputAudio != nil ||
			(block.Citations != nil && block.Type != schemas.ChatContentBlockTypeFile) ||
			(block.ImageURLStruct != nil && block.ImageURLStruct.FileID != nil)
	})
}

// chatHasFunctionToolsWithReasoning reports whether a chat request has the shape
// the provider rejects on Chat Completions: function tools with reasoning not
// turned off. An unset reasoning_effort counts, because the model then applies its
// own default effort, and the models that reject the shape reject that too.
func chatHasFunctionToolsWithReasoning(p *schemas.ChatParameters) bool {
	if p == nil || !slices.ContainsFunc(p.Tools, func(tool schemas.ChatTool) bool { return tool.Type == schemas.ChatToolTypeFunction }) {
		return false
	}
	return p.Reasoning == nil || p.Reasoning.Effort == nil || *p.Reasoning.Effort != schemas.ReasoningEffortNone
}

// applyChatStoreDefault sets store to false on a Responses request automatically
// converted from chatReq when the caller left store unset: Chat Completions does
// not store a request by default while the Responses API does. An explicit store
// is kept as sent.
func applyChatStoreDefault(chatReq *schemas.BifrostChatRequest, responsesReq *schemas.BifrostResponsesRequest) {
	if chatReq.Params != nil && chatReq.Params.Store != nil {
		return
	}
	if responsesReq.Params == nil {
		responsesReq.Params = &schemas.ResponsesParameters{}
	}
	responsesReq.Params.Store = schemas.Ptr(false)
}

// chatViaResponses reports whether core itself sends a chat request through the
// Responses API, deciding for each dispatch: request is the object the caller
// dispatched (retries reuse it) and prepared is what goes on the wire. It holds
// when an earlier attempt of this request was replayed on the same provider and
// model (see replayChatViaResponses)
// or when an earlier request proved its provider and model reject its shape on
// Chat Completions; other requests for the model stay on chat. Until a first model
// is learned it reads one context value and a flag, so most deployments never pay
// the lookup.
func (bifrost *Bifrost) chatViaResponses(ctx *schemas.BifrostContext, provider schemas.Provider, request, prepared *schemas.BifrostChatRequest) bool {
	if replayed, ok := ctx.Value(chatViaResponsesContextKey{}).(chatReplay); ok && replayed.request == request && replayed.target == (responsesOnlyChatModel{provider.GetProviderKey(), prepared.Model}) {
		return true
	}
	if !bifrost.responsesOnlyChatLearned.Load() || !chatHasFunctionToolsWithReasoning(prepared.Params) {
		return false
	}
	_, learned := bifrost.responsesOnlyChatModels.Load(responsesOnlyChatModel{provider.GetProviderKey(), prepared.Model})
	return learned && chatServableViaResponses(ctx, provider, prepared)
}

// learnResponsesOnlyChatModel remembers a provider and model whose chat requests
// go through the Responses API.
func (bifrost *Bifrost) learnResponsesOnlyChatModel(provider schemas.ModelProvider, model string) {
	if _, loaded := bifrost.responsesOnlyChatModels.LoadOrStore(responsesOnlyChatModel{provider, model}, struct{}{}); !loaded {
		bifrost.responsesOnlyChatLearned.Store(true)
		bifrost.logger.Info("model %s (%s) requires the Responses API for chat requests with function tools and reasoning; serving those through Responses", model, provider)
	}
}

// replayChatViaResponses reports whether a failed chat request is replayed through
// the Responses API: the provider answered that it needs /v1/responses and the
// conversion keeps what the caller asked for (prepared is what went on the wire).
// It records request with its provider and model on the context so the replay and
// its retries on that model convert, and
// remembers the provider and model for later requests. Otherwise the caller gets
// the provider's error unchanged.
func (bifrost *Bifrost) replayChatViaResponses(ctx *schemas.BifrostContext, provider schemas.Provider, request, prepared *schemas.BifrostChatRequest, err *schemas.BifrostError) bool {
	if !isResponsesRequiredError(err) || !chatServableViaResponses(ctx, provider, prepared) {
		return false
	}
	bifrost.learnResponsesOnlyChatModel(provider.GetProviderKey(), prepared.Model)
	ctx.SetValue(chatViaResponsesContextKey{}, chatReplay{request, responsesOnlyChatModel{provider.GetProviderKey(), prepared.Model}})
	return true
}
