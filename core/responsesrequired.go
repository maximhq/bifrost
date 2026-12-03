package bifrost

import (
	"net/http"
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
// it convert up front. The compat plugin routes such a model before the first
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

// routeLearnedChatViaResponses marks a chat request for the Responses conversion
// when an earlier request proved its provider and model need it. Until a first
// model is learned it only reads a flag, so most deployments never pay the lookup.
func (bifrost *Bifrost) routeLearnedChatViaResponses(ctx *schemas.BifrostContext, provider schemas.Provider, req *schemas.BifrostChatRequest) {
	if !bifrost.responsesOnlyChatLearned.Load() {
		return
	}
	if _, learned := bifrost.responsesOnlyChatModels.Load(responsesOnlyChatModel{provider.GetProviderKey(), req.Model}); learned && chatServableViaResponses(ctx, provider, req) {
		ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ResponsesRequest)
	}
}

// learnResponsesOnlyChatModel remembers a provider and model whose chat requests
// go through the Responses API.
func (bifrost *Bifrost) learnResponsesOnlyChatModel(provider schemas.ModelProvider, model string) {
	if _, loaded := bifrost.responsesOnlyChatModels.LoadOrStore(responsesOnlyChatModel{provider, model}, struct{}{}); !loaded {
		bifrost.responsesOnlyChatLearned.Store(true)
		bifrost.logger.Info("model %s (%s) requires the Responses API for this chat request; serving its chat requests through Responses", model, provider)
	}
}

// replayChatViaResponses reports whether a failed chat request is replayed through
// the Responses API: the provider answered that it needs /v1/responses and the
// conversion keeps what the caller asked for. It marks the request for the
// conversion and remembers the provider and model for later requests. Otherwise
// the caller gets the provider's error unchanged.
func (bifrost *Bifrost) replayChatViaResponses(ctx *schemas.BifrostContext, provider schemas.Provider, req *schemas.BifrostChatRequest, err *schemas.BifrostError) bool {
	if !isResponsesRequiredError(err) || !chatServableViaResponses(ctx, provider, req) {
		return false
	}
	bifrost.learnResponsesOnlyChatModel(provider.GetProviderKey(), req.Model)
	ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ResponsesRequest)
	return true
}
