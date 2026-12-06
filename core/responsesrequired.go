package bifrost

import (
	"net/http"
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
// raw body sent byte for byte, and it sets no chat parameter the Responses API
// lacks (the same guard routeChatReasoningMode applies).
func chatServableViaResponses(ctx *schemas.BifrostContext, provider schemas.Provider, req *schemas.BifrostChatRequest) bool {
	if !schemas.ChatReasoningModeRequiresResponses(schemas.ResolveBaseProvider(ctx, provider.GetProviderKey())) {
		return false
	}
	if useRawBody, _ := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); useRawBody {
		return false
	}
	return req.Params == nil || len(chatParamsWithoutResponsesEquivalent(req.Params)) == 0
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

// keepChatStoreDefault returns req with store set to false when the caller left it
// unset: Chat Completions does not store a request by default while the Responses
// API does, so a converted request keeps the chat default. An explicit store is
// kept as sent.
func keepChatStoreDefault(req *schemas.BifrostChatRequest) *schemas.BifrostChatRequest {
	if req.Params != nil && req.Params.Store != nil {
		return req
	}
	converted := *req
	var params schemas.ChatParameters
	if req.Params != nil {
		params = *req.Params
	}
	params.Store = schemas.Ptr(false)
	converted.Params = &params
	return &converted
}

// routeLearnedChatViaResponses marks a chat request for the Responses conversion
// when an earlier request proved its provider and model reject its shape on Chat
// Completions, and returns the request to send (see keepChatStoreDefault). Other
// requests for the model stay on chat unchanged. Until a first model is learned it
// only reads a flag, so most deployments never pay the lookup.
func (bifrost *Bifrost) routeLearnedChatViaResponses(ctx *schemas.BifrostContext, provider schemas.Provider, req *schemas.BifrostChatRequest) *schemas.BifrostChatRequest {
	if !bifrost.responsesOnlyChatLearned.Load() || !chatHasFunctionToolsWithReasoning(req.Params) {
		return req
	}
	if _, learned := bifrost.responsesOnlyChatModels.Load(responsesOnlyChatModel{provider.GetProviderKey(), req.Model}); !learned || !chatServableViaResponses(ctx, provider, req) {
		return req
	}
	ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ResponsesRequest)
	return keepChatStoreDefault(req)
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
// conversion keeps what the caller asked for. It marks the request for the
// conversion and remembers the provider and model for later requests; the caller
// replays keepChatStoreDefault(req). Otherwise the caller gets the provider's error
// unchanged.
func (bifrost *Bifrost) replayChatViaResponses(ctx *schemas.BifrostContext, provider schemas.Provider, req *schemas.BifrostChatRequest, err *schemas.BifrostError) bool {
	if !isResponsesRequiredError(err) || !chatServableViaResponses(ctx, provider, req) {
		return false
	}
	bifrost.learnResponsesOnlyChatModel(provider.GetProviderKey(), req.Model)
	ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ResponsesRequest)
	return true
}
