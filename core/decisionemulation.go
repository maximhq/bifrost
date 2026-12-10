package bifrost

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/cohere"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
)

// errDecisionNoContent is returned when an emulating response carries neither the
// emit_decision function call nor a JSON-object message body.
var errDecisionNoContent = errors.New("model returned no decision function call or structured output")

// decisionPathContextKey keys core-internal decision path state on the context.
type decisionPathContextKey string

// codeModeRankerDecisionKey marks a code mode discovery ranker call. Its path is
// chosen per attempt in the dispatch, and an emulated answer that does not fit
// the questions is rejected without echoing it, since the ranker logs the
// error on a row that must not hold the query or candidate ids.
const codeModeRankerDecisionKey decisionPathContextKey = "code-mode-ranker-decision"

// rankerUnfitAnswerMessage replaces the parser's error for a ranker call: the
// parser quotes the model's choices and probability keys.
const rankerUnfitAnswerMessage = "decision answer was rejected: the answer does not fit the questions"

// decisionSystemPrompt frames the judgment task for an emulating LLM.
const decisionSystemPrompt = "You are a judgment engine. Read the given state and answer every question by " +
	"calling the provided function exactly once. For each question emit the requested value and your " +
	"confidence from 0 to 1. For every choice and score question also report the full probability " +
	"distribution over its options or levels; the probabilities must sum to 1. For choice, select an option " +
	"with the highest probability. Base every answer only on the state; do not invent facts."

// decisionServedNatively reports whether provider serves model on its native
// decisions endpoint, by the same rules the compat plugin uses to mark a
// decision for emulation: the datasheet's supports_decisions row, or without a
// row the decisions model families each provider recognizes by name. Typesafe,
// vLLM and SGLang serve every model natively. A custom provider is native on
// the bases whose Decision method sends every model (Typesafe, OpenAI, vLLM,
// SGLang), and on the Gemini base for Gemini Decision models.
func (bifrost *Bifrost) decisionServedNatively(provider schemas.ModelProvider, model string) bool {
	if config, err := bifrost.account.GetConfigForProvider(provider); err == nil && config != nil && config.CustomProviderConfig != nil {
		switch config.CustomProviderConfig.BaseProviderType {
		case schemas.Typesafe, schemas.OpenAI, schemas.VLLM, schemas.SGL:
			return true
		case schemas.Gemini:
			return schemas.IsGeminiDecisionModel(model)
		}
		return false
	}
	if provider == schemas.Typesafe || provider == schemas.VLLM || provider == schemas.SGL {
		return true
	}
	fallback := (provider == schemas.OpenAI && schemas.DefaultSupportsDecisions(model)) || schemas.IsTypesafeModel(model) ||
		(provider == schemas.Cloudflare && schemas.IsClefModel(model)) ||
		(provider == schemas.Perplexity && schemas.IsPerplexityDeciderModel(model)) ||
		(provider == schemas.Ollama && schemas.IsOllamaDecisionModel(model)) ||
		(provider == schemas.Azure && (schemas.IsMicrosoftDecisionModel(model) || schemas.DefaultSupportsDecisions(model))) ||
		(provider == schemas.Databricks && schemas.IsDatabricksDecisionModel(model)) ||
		(provider == schemas.Baseten && schemas.IsBasetenDecisionModel(model)) ||
		(provider == schemas.Sarvam && schemas.IsSarvamDecisionModel(model)) ||
		(provider == schemas.Gemini && schemas.IsGeminiDecisionModel(model))
	return schemas.ResolveModelCaps(provider, model).SupportsDecisions(fallback)
}

// emulateDecisionViaResponses answers a decision request through a general model
// when the provider has no native decision support. It runs against the provider's
// own Responses API - the richest interface every provider implements (natively on
// openai/anthropic/gemini, via chat translation elsewhere) - encoding the questions
// as a forced function tool and mapping the function-call arguments back to the
// neutral DecisionResponse shape. Used for both the primary path (an LLM named as
// the decision model) and fallbacks (an LLM after the native provider fails) - both
// flow through the same dispatch case.
func (bifrost *Bifrost) emulateDecisionViaResponses(
	ctx *schemas.BifrostContext,
	provider schemas.Provider,
	key schemas.Key,
	req *schemas.BifrostDecisionRequest,
) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
	if req == nil || len(req.Questions) == 0 {
		return nil, providerUtils.NewBifrostBadRequestError("decision request requires at least one question")
	}
	// Extensions the caller asked to reach the wire (e.g. images) have no
	// meaning to an emulating chat model; refusing beats a silent text-only
	// answer.
	if len(req.ExtraParams) > 0 && ctx != nil {
		if passthrough, _ := ctx.Value(schemas.BifrostContextKeyPassthroughExtraParams).(bool); passthrough {
			keys := make([]string, 0, len(req.ExtraParams))
			for key := range req.ExtraParams {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			return nil, providerUtils.NewBifrostBadRequestError("decision emulation cannot honor native request extensions (" + strings.Join(keys, ", ") + "); route the request to a provider that serves them natively")
		}
	}

	// The state reaches the model as text, so an image, audio, or any other
	// non-text part would be read as its encoding; refusing beats a silent
	// answer that never saw the evidence.
	if partType := req.Input.NonTextPartType(); partType != "" {
		return nil, providerUtils.NewBifrostBadRequestError(fmt.Sprintf("decision emulation cannot read an %q part in the input; route the request to a provider that accepts it", partType))
	}

	names, err := schemas.DecisionQuestionNames(req.Questions)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}
	tool, err := providerUtils.BuildDecisionResponsesTool(req.Questions, names)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}

	// Input as the user message: text verbatim, anything else as sorted JSON.
	stateText, marshalErr := decisionStateText(req.Input)
	if marshalErr != nil {
		return nil, providerUtils.NewBifrostBadRequestError("decision state could not be serialized: " + marshalErr.Error())
	}

	instructions := decisionSystemPrompt
	userRole := schemas.ResponsesInputMessageRoleUser
	toolChoice := decisionToolChoice(ctx, req.Provider, req.Model)
	responsesReq := &schemas.BifrostResponsesRequest{
		Provider: req.Provider,
		Model:    req.Model,
		Input: []schemas.ResponsesMessage{
			{
				Role:    &userRole,
				Content: &schemas.ResponsesMessageContent{ContentStr: &stateText},
			},
		},
		Params: &schemas.ResponsesParameters{
			Instructions: &instructions,
			Tools:        []schemas.ResponsesTool{*tool},
			ToolChoice:   toolChoice,
		},
	}

	resp, respErr := provider.Responses(ctx, key, responsesReq)
	if respErr != nil {
		return nil, respErr
	}

	if req.SafeguardStage != 0 && resp != nil && (resp.IncompleteDetails != nil || resp.Status != nil && *resp.Status != "completed") {
		return nil, providerUtils.NewBifrostOperationError("incomplete safeguard decision response", nil)
	}

	argsJSON, extractErr := extractDecisionToolArguments(resp)
	if extractErr != nil {
		return nil, unusableDecisionAnswer(extractErr.Error(), resp)
	}

	answers, parseErr := providerUtils.ParseDecisionAnswers([]byte(argsJSON), req.Questions, names)
	if parseErr != nil {
		message := parseErr.Error()
		if ctx != nil {
			if rankerCall, _ := ctx.Value(codeModeRankerDecisionKey).(bool); rankerCall {
				message = rankerUnfitAnswerMessage
			}
		}
		return nil, unusableDecisionAnswer(message, resp)
	}

	decision := &schemas.BifrostDecisionResponse{
		Model:   modelForDecisionResponse(resp, req),
		Answers: answers,
	}
	// Carry the underlying response's id and resolved-model/latency metadata so
	// downstream pricing and integrations see the model that actually handled the
	// turn, not just the requested one. RequestType is deliberately not copied -
	// post-hooks run before final normalization.
	if resp != nil {
		if resp.ID != nil {
			decision.ID = *resp.ID
		}
		decision.ExtraFields.ResolvedModelUsed = resp.Model
		decision.ExtraFields.Latency = resp.ExtraFields.Latency
		if resp.Usage != nil {
			decision.Usage = resp.Usage.ToBifrostLLMUsage()
		}
	}
	// Provider/Model on ExtraFields drive downstream cost calculation.
	decision.ExtraFields.Provider = req.Provider
	decision.ExtraFields.OriginalModelRequested = req.Model
	return decision, nil
}

// unusableDecisionAnswer is the error for an emulating response that answered
// but cannot be used. The provider billed the call, so its usage rides on the
// error for governance and the log row.
func unusableDecisionAnswer(message string, resp *schemas.BifrostResponsesResponse) *schemas.BifrostError {
	bifrostErr := providerUtils.NewBifrostOperationError(message, nil)
	if resp != nil && resp.Usage != nil {
		bifrostErr.ExtraFields.BilledUsage = resp.Usage.ToBifrostLLMUsage()
	}
	return bifrostErr
}

// decisionToolChoice picks the tool_choice that forces the emit_decision call.
// It prefers the "required" mode over a named-function choice: emit_decision is
// the only tool, so "required" obliges the model to call it, and the string mode
// is accepted by OpenAI, Anthropic, and OpenAI-compatible providers like
// Perplexity that reject the named-function object. Bedrock Mantle's
// OpenAI-compatible surface is the exception: it accepts only "auto" for gpt-oss
// ("Supported options: [auto]"), so the call there rests on the system prompt,
// and extraction already accepts a lone call or a JSON text body.
//
// A model that rejects tool_choice outright (supports_tool_choice=false on its
// datasheet record, or a Cohere reasoning model when there is no record) gets
// nil, so the field is omitted and the call rests on the system prompt the same
// way.
func decisionToolChoice(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string) *schemas.ResponsesToolChoice {
	canonicalModel := schemas.ResolveCanonicalModel(ctx, model)
	fallback := true
	if provider == schemas.Cohere {
		fallback = cohere.DefaultSupportsToolChoice(canonicalModel)
	}
	if !schemas.ResolveModelCaps(provider, canonicalModel).SupportsToolChoice(fallback) {
		return nil
	}
	choice := string(schemas.ResponsesToolChoiceTypeRequired)
	if provider == schemas.BedrockMantle && !schemas.IsAnthropicModelFamily(ctx, model) {
		choice = string(schemas.ResponsesToolChoiceTypeAuto)
	}
	return &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: &choice}
}

// decisionStateText renders the input into a message body: text verbatim,
// and messages, a structured input, or null as sorted JSON.
func decisionStateText(input schemas.DecisionInput) (string, error) {
	var value interface{} = input.Structured
	switch {
	case input.Text != nil:
		return *input.Text, nil
	case input.Messages != nil:
		value = input.Messages
	}
	raw, err := providerUtils.MarshalSorted(value)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// modelForDecisionResponse prefers the model the response reported (the resolved
// model after any provider-side handoff), falling back to the request.
func modelForDecisionResponse(resp *schemas.BifrostResponsesResponse, req *schemas.BifrostDecisionRequest) string {
	if resp != nil && resp.Model != "" {
		return resp.Model
	}
	return req.Model
}

// extractDecisionToolArguments pulls the emit_decision function-call arguments from
// the Responses output items. Falls back to a lone function call, then to a plain
// output-text message for models that answered via native structured output.
func extractDecisionToolArguments(resp *schemas.BifrostResponsesResponse) (string, error) {
	if resp == nil || len(resp.Output) == 0 {
		return "", errDecisionNoContent
	}

	// Collect every function call, counting emit_decision calls separately, before
	// returning: a duplicate or ambiguous set must be rejected rather than silently
	// taking the first. Providers may drop MaxToolCalls/ParallelToolCalls on the
	// Responses-to-Chat fallback, so extraction cannot assume a single call.
	var namedCalls []string
	var allCalls []string
	for i := range resp.Output {
		item := resp.Output[i]
		if item.Type == nil || *item.Type != schemas.ResponsesMessageTypeFunctionCall {
			continue
		}
		if item.ResponsesToolMessage == nil || item.ResponsesToolMessage.Arguments == nil {
			continue
		}
		allCalls = append(allCalls, *item.ResponsesToolMessage.Arguments)
		if item.ResponsesToolMessage.Name != nil && *item.ResponsesToolMessage.Name == providerUtils.DecisionToolName {
			namedCalls = append(namedCalls, *item.ResponsesToolMessage.Arguments)
		}
	}
	switch {
	case len(namedCalls) > 1:
		return "", fmt.Errorf("model returned %d %s calls; expected exactly one", len(namedCalls), providerUtils.DecisionToolName)
	case len(namedCalls) == 1:
		return namedCalls[0], nil
	case len(allCalls) > 1:
		// No call round-tripped the name, and there is more than one - ambiguous.
		return "", fmt.Errorf("model returned %d tool calls with no unambiguous %s call", len(allCalls), providerUtils.DecisionToolName)
	case len(allCalls) == 1:
		// A single function call is acceptable even if the name did not round-trip.
		return allCalls[0], nil
	}

	// Native structured-output path: the JSON object arrives as output text.
	for i := range resp.Output {
		item := resp.Output[i]
		if item.Type != nil && *item.Type != schemas.ResponsesMessageTypeMessage {
			continue
		}
		if item.Content == nil {
			continue
		}
		if item.Content.ContentStr != nil && isJSONObject(*item.Content.ContentStr) {
			return *item.Content.ContentStr, nil
		}
		for _, block := range item.Content.ContentBlocks {
			if block.Text != nil && isJSONObject(*block.Text) {
				return *block.Text, nil
			}
		}
	}
	return "", errDecisionNoContent
}

// isJSONObject reports whether s parses as a JSON object.
func isJSONObject(s string) bool {
	var obj map[string]interface{}
	return sonic.Unmarshal([]byte(s), &obj) == nil
}
