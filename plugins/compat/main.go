// Package compat provides LiteLLM-compatible request normalization for the
// Bifrost gateway. It drops unsupported model params first, then rewrites
// requests to a compatible endpoint type when the target model does not support
// the caller's original request type.
package compat

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/modelcatalog"
)

const PluginName = "compat"

// Config defines the configuration for the compat plugin.
type Config struct {
	ConvertTextToChat                   bool `json:"convert_text_to_chat"`
	ConvertChatToResponses              bool `json:"convert_chat_to_responses"`
	ShouldDropParams                    bool `json:"should_drop_params"`
	ShouldConvertParams                 bool `json:"should_convert_params"`
	AzureDeepseek                       bool `json:"azure_deepseek"`
	ForceReasoningOnlyModelsToResponses bool `json:"force_reasoning_only_models_to_responses"`
	ConvertDecisionToResponses          bool `json:"convert_decision_to_responses"`
}

// UnmarshalJSON defaults all bool fields to true when absent from JSON, except
// ConvertDecisionToResponses: emulating a decision through a chat model is opt-in.
func (c *Config) UnmarshalJSON(data []byte) error {
	type config struct {
		ConvertTextToChat                   *bool `json:"convert_text_to_chat"`
		ConvertChatToResponses              *bool `json:"convert_chat_to_responses"`
		ShouldDropParams                    *bool `json:"should_drop_params"`
		ShouldConvertParams                 *bool `json:"should_convert_params"`
		AzureDeepseek                       *bool `json:"azure_deepseek"`
		ForceReasoningOnlyModelsToResponses *bool `json:"force_reasoning_only_models_to_responses"`
		ConvertDecisionToResponses          *bool `json:"convert_decision_to_responses"`
	}
	var s config
	if err := sonic.Unmarshal(data, &s); err != nil {
		return err
	}
	c.ConvertTextToChat = s.ConvertTextToChat == nil || *s.ConvertTextToChat
	c.ConvertChatToResponses = s.ConvertChatToResponses == nil || *s.ConvertChatToResponses
	c.ShouldDropParams = s.ShouldDropParams == nil || *s.ShouldDropParams
	c.ShouldConvertParams = s.ShouldConvertParams == nil || *s.ShouldConvertParams
	c.AzureDeepseek = s.AzureDeepseek == nil || *s.AzureDeepseek
	c.ForceReasoningOnlyModelsToResponses = s.ForceReasoningOnlyModelsToResponses == nil || *s.ForceReasoningOnlyModelsToResponses
	c.ConvertDecisionToResponses = s.ConvertDecisionToResponses != nil && *s.ConvertDecisionToResponses
	return nil
}

// IsEnabled returns true if any compat feature is enabled
func (c Config) IsEnabled() bool {
	return c.ConvertTextToChat || c.ConvertChatToResponses || c.ShouldDropParams || c.ShouldConvertParams || c.AzureDeepseek || c.ForceReasoningOnlyModelsToResponses || c.ConvertDecisionToResponses
}

// CompatPlugin provides LiteLLM-compatible request/response transformations.
// When enabled, it automatically converts text completion requests to chat
// completion requests for models that only support chat completions, matching
// LiteLLM's behavior. It also converts chat completion requests to responses
// for models that only support the responses endpoint.
// The plugin is registered once per process, so it holds no per-request state:
// anything PreLLMHook needs to hand to PostLLMHook travels on the request's
// BifrostContext instead.
type CompatPlugin struct {
	config       atomic.Pointer[Config]
	logger       schemas.Logger
	modelCatalog *modelcatalog.ModelCatalog
}

// Init creates a new compat plugin instance with model catalog support.
// The model catalog is used to determine if a model supports text completion or
// chat completion natively. If the model catalog is nil, the plugin will
// convert all text completion requests to chat completion and all chat
// completion requests to responses.
func Init(config Config, logger schemas.Logger, mc *modelcatalog.ModelCatalog) (*CompatPlugin, error) {
	p := &CompatPlugin{
		logger:       logger,
		modelCatalog: mc,
	}
	p.UpdateConfig(config)
	return p, nil
}

// UpdateConfig replaces the plugin's configuration. A request already in PreLLMHook finishes on the
// configuration it started with.
func (p *CompatPlugin) UpdateConfig(config Config) {
	p.config.Store(&config)
}

// GetName returns the plugin name
func (p *CompatPlugin) GetName() string {
	return PluginName
}

// HTTPTransportPreAuthHook is a no-op: this plugin does no credential work, so it has
// nothing to do before the transport authenticates the request (HTTPTransportPlugin interface).
func (*CompatPlugin) HTTPTransportPreAuthHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return nil, nil
}

// HTTPTransportPreHook is not used for this plugin
func (p *CompatPlugin) HTTPTransportPreHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return nil, nil
}

// HTTPTransportPostHook is not used for this plugin
func (p *CompatPlugin) HTTPTransportPostHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponse) error {
	return nil
}

// HTTPTransportResponseHeadersHook leaves response headers unchanged.
func (p *CompatPlugin) HTTPTransportResponseHeadersHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, _ *schemas.HTTPResponseMetadata) error {
	return nil
}

// HTTPTransportStreamChunkHook passes through streaming chunks unchanged.
func (p *CompatPlugin) HTTPTransportStreamChunkHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, chunk *schemas.BifrostStreamChunk) (*schemas.BifrostStreamChunk, error) {
	return chunk, nil
}

// PreRequestHook makes the configured convert_decision_to_responses visible before PreLLMHook,
// so the model-catalog resolver, whose PreRequestHook runs later, counts a custom provider that
// allows only responses as one that can serve an emulated decision. It writes the setting's value
// for this request to its own context key on every decision request, true or false, so a reused
// context follows a later config change, and it leaves the caller's x-bf-compat override alone.
func (p *CompatPlugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	if ctx != nil && req != nil && req.RequestType == schemas.DecisionRequest {
		ctx.SetValue(schemas.BifrostContextKeyCompatConfiguredDecisionEmulation, p.config.Load().ConvertDecisionToResponses)
	}
	return nil
}

// PreLLMHook intercepts requests and applies LiteLLM-compatible request normalization.
func (p *CompatPlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	if ctx == nil || req == nil {
		return req, nil, nil
	}

	// A fallback re-runs the full plugin pipeline on the same context, and the
	// dropped-param list below is only written when something was actually
	// dropped. Without this clear, an attempt that drops nothing inherits the
	// previous attempt's list and PostLLMHook reports it as this response's.
	ctx.ClearValue(schemas.BifrostContextKeyCompatDroppedParams)

	convertTextToChatOverride, convertTextToChatOverrideEnabled := ctx.Value(schemas.BifrostContextKeyCompatConvertTextToChat).(bool)
	convertChatToResponsesOverride, convertChatToResponsesOverrideEnabled := ctx.Value(schemas.BifrostContextKeyCompatConvertChatToResponses).(bool)
	shouldDropParamsOverride, shouldDropParamsOverrideEnabled := ctx.Value(schemas.BifrostContextKeyCompatShouldDropParams).(bool)
	shouldConvertParamsOverride, shouldConvertParamsOverrideEnabled := ctx.Value(schemas.BifrostContextKeyCompatShouldConvertParams).(bool)
	azureDeepseekOverride, azureDeepseekOverrideEnabled := ctx.Value(schemas.BifrostContextKeyCompatAzureDeepseek).(bool)
	reasoningOnlyOverride, reasoningOnlyOverrideEnabled := ctx.Value(schemas.BifrostContextKeyCompatForceReasoningOnlyToResponses).(bool)
	decisionToResponsesOverride, decisionToResponsesOverrideEnabled := ctx.Value(schemas.BifrostContextKeyCompatConvertDecisionToResponses).(bool)

	config := p.config.Load()
	modifiedReq := req
	if (shouldDropParamsOverrideEnabled && shouldDropParamsOverride) || (shouldConvertParamsOverrideEnabled && shouldConvertParamsOverride) || config.ShouldConvertParams || config.ShouldDropParams {
		modifiedReq = cloneBifrostReq(req)
	}

	// Text completion → chat conversion
	if (convertTextToChatOverrideEnabled && convertTextToChatOverride) || config.ConvertTextToChat {
		if (modifiedReq.RequestType == schemas.TextCompletionRequest || modifiedReq.RequestType == schemas.TextCompletionStreamRequest) && modifiedReq.TextCompletionRequest != nil {
			p.markForConversion(ctx, modifiedReq.TextCompletionRequest.Provider, modifiedReq.TextCompletionRequest.Model, schemas.TextCompletionRequest, schemas.ChatCompletionRequest)
		}
	}

	// Chat completion → responses conversion
	if (convertChatToResponsesOverrideEnabled && convertChatToResponsesOverride) || config.ConvertChatToResponses {
		if (modifiedReq.RequestType == schemas.ChatCompletionRequest || modifiedReq.RequestType == schemas.ChatCompletionStreamRequest) && modifiedReq.ChatRequest != nil {
			p.markForConversion(ctx, modifiedReq.ChatRequest.Provider, modifiedReq.ChatRequest.Model, schemas.ChatCompletionRequest, schemas.ResponsesRequest)
		}
	}

	// Decision → responses emulation
	if (decisionToResponsesOverrideEnabled && decisionToResponsesOverride) || config.ConvertDecisionToResponses {
		if modifiedReq.RequestType == schemas.DecisionRequest && modifiedReq.DecisionRequest != nil {
			p.markDecisionForEmulation(ctx, modifiedReq.DecisionRequest.Provider, modifiedReq.DecisionRequest.Model)
		}
	}

	// Azure DeepSeek: coding harnesses need reasoning, which only chat completions
	// supports on Azure, so their Responses requests are converted by core (see azure.go).
	// This must run before the param drop below, which reads the conversion decision.
	// With AzureDeepseek off the request stays on /v1/responses and the drop below strips reasoning.
	if ((azureDeepseekOverrideEnabled && azureDeepseekOverride) || config.AzureDeepseek) && shouldConvertAzureDeepSeekResponsesToChat(ctx, modifiedReq) {
		ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ChatCompletionRequest)
	}

	// Chat requests on models that reject reasoning alongside tools go to Responses,
	// which keeps reasoning. Must run before the param drop below, which would otherwise force reasoning off.
	if (reasoningOnlyOverrideEnabled && reasoningOnlyOverride) || config.ForceReasoningOnlyModelsToResponses {
		p.markReasoningWithToolsForResponses(ctx, modifiedReq)
	}

	// Compute unsupported parameters to drop based on model catalog allowlist
	if ((shouldDropParamsOverrideEnabled && shouldDropParamsOverride) || config.ShouldDropParams) && p.modelCatalog != nil {
		reqProvider, model, _ := modifiedReq.GetRequestFields()
		if model != "" {
			supportedParams := p.supportedParametersFor(reqProvider, model)
			if supportedParams == nil {
				ctx.Log(schemas.LogLevelDebug, fmt.Sprintf("model catalog has no supported-parameter list for model %s, no params dropped", model))
			} else {
				droppedParams := dropUnsupportedParams(ctx, modifiedReq, supportedParams)
				if len(droppedParams) == 0 {
					ctx.Log(schemas.LogLevelDebug, fmt.Sprintf("no unsupported params to drop for model %s", model))
				} else {
					ctx.SetValue(schemas.BifrostContextKeyCompatDroppedParams, droppedParams)
					p.logger.Debug("compat: dropped unsupported params for model %s: %v", model, droppedParams)
					ctx.Log(schemas.LogLevelWarn, fmt.Sprintf("dropped %d unsupported param(s) for model %s: %s", len(droppedParams), model, strings.Join(droppedParams, ", ")))
					// service_tier decides what the caller is billed. Dropping it
					// downgrades the request to the provider's default tier with no
					// upstream error and no difference in the response body, so it
					// is worth surfacing above Debug.
					if slices.Contains(droppedParams, "service_tier") {
						msg := fmt.Sprintf("dropped service_tier for model %s - the model catalog does not list service_tier support for this model, so the request will be served and billed at the provider's default tier", model)
						p.logger.Warn("compat: " + msg)
						ctx.Log(schemas.LogLevelWarn, msg)
					}
				}
			}
		}
	}

	// Convert param values the model cannot accept. Runs after the drop above so a
	// dropped param is never converted. Fallbacks rerun this hook, so each attempt
	// is fitted to its own model. Namespace-tool flattening used to live under
	// this flag too; it moved to core dispatch (prepareResponsesRequest).
	if ((shouldConvertParamsOverrideEnabled && shouldConvertParamsOverride) || config.ShouldConvertParams) && p.modelCatalog != nil {
		provider, model, _ := modifiedReq.GetRequestFields()
		if model != "" {
			if changes := p.convertUnsupportedParamValues(modifiedReq, provider, model); len(changes) > 0 {
				p.logger.Debug("compat: converted param values for model %s: %v", model, changes)
				ctx.Log(schemas.LogLevelWarn, fmt.Sprintf("converted %d param value(s) for model %s: %s", len(changes), model, strings.Join(changes, ", ")))
			} else {
				ctx.Log(schemas.LogLevelDebug, fmt.Sprintf("no param values converted for model %s (%s)", model, provider))
			}
		}
	}

	return modifiedReq, nil, nil
}

// PostLLMHook converts provider responses back to the caller-facing shape
func (p *CompatPlugin) PostLLMHook(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if ctx == nil {
		return result, bifrostErr, nil
	}

	if changeType, ok := ctx.Value(schemas.BifrostContextKeyChangeRequestType).(schemas.RequestType); ok {
		if result != nil {
			extraFields := result.GetExtraFields()
			if extraFields != nil {
				extraFields.ConvertedRequestType = changeType
			}
		}
		if bifrostErr != nil {
			bifrostErr.ExtraFields.ConvertedRequestType = changeType
		}
	}

	if result != nil {
		if droppedParams, ok := ctx.Value(schemas.BifrostContextKeyCompatDroppedParams).([]string); ok {
			if extraFields := result.GetExtraFields(); extraFields != nil {
				extraFields.DroppedCompatPluginParams = droppedParams
			}
		}
	}

	return result, bifrostErr, nil
}

// Cleanup performs plugin cleanup.
func (p *CompatPlugin) Cleanup() error {
	return nil
}

// markForConversion checks if the model supports the current request type; if not, mark for conversion
func (p *CompatPlugin) markForConversion(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string, currentType schemas.RequestType, targetType schemas.RequestType) {
	shouldConvert := false
	if p.modelCatalog != nil {
		if !p.modelCatalog.IsRequestTypeSupported(model, provider, currentType) && p.modelCatalog.IsRequestTypeSupported(model, provider, targetType) {
			shouldConvert = true
		}
	} else {
		p.logger.Debug("compat: model calalog is nil")
		ctx.Log(schemas.LogLevelDebug, fmt.Sprintf("model catalog unavailable, skipping %s -> %s conversion check for model %s", currentType, targetType, model))
	}

	if shouldConvert {
		ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, targetType)
		ctx.Log(schemas.LogLevelInfo, fmt.Sprintf("model %s (%s) does not support %s, converting request to %s", model, provider, currentType, targetType))
	}
}

// markDecisionForEmulation marks a decision request for emulation through the
// Responses API unless the model catalog lists the model as a native decisions
// model: its supports_decisions row, or without a row the decisions model
// families the providers recognize by name (gpt-6-luna on OpenAI, Typesafe's
// typesafe/ models, Clef on Cloudflare, deciders on Perplexity, System One
// models on Ollama, Microsoft's decision models and gpt-6-luna on Azure,
// ai_decide and System One models on Databricks, decision-models/ on Baseten,
// Gemini Decision models on Gemini, Rune on Fireworks). gpt-6-luna is native by name only on OpenAI and
// Azure (its /openai/v1/decisions route): another provider hosting it
// (OpenRouter's gpt-6-luna chat models) serves it as a chat model, so it is
// emulated unless that provider's datasheet row says otherwise (OpenRouter's
// openai/gpt-6-luna-decisions).
// Typesafe, vLLM and SGLang serve every model natively, so they are never marked. Custom
// providers have no catalog rows and are matched by their own name, so one
// serving a decisions model (on the Typesafe base, or gpt-6-luna on the OpenAI
// base) would be emulated; the docs ask users to leave the setting off for them.
func (p *CompatPlugin) markDecisionForEmulation(ctx *schemas.BifrostContext, provider schemas.ModelProvider, model string) {
	if provider == schemas.Typesafe || provider == schemas.VLLM || provider == schemas.SGL {
		return
	}
	fallback := (provider == schemas.OpenAI && schemas.DefaultSupportsDecisions(model)) || schemas.IsTypesafeModel(model) ||
		(provider == schemas.Cloudflare && schemas.IsClefModel(model)) ||
		(provider == schemas.Perplexity && schemas.IsPerplexityDeciderModel(model)) ||
		(provider == schemas.Ollama && schemas.IsOllamaDecisionModel(model)) ||
		(provider == schemas.Azure && (schemas.IsMicrosoftDecisionModel(model) || schemas.DefaultSupportsDecisions(model))) ||
		(provider == schemas.Databricks && schemas.IsDatabricksDecisionModel(model)) ||
		(provider == schemas.Baseten && schemas.IsBasetenDecisionModel(model)) ||
		(provider == schemas.Gemini && schemas.IsGeminiDecisionModel(model)) ||
		(provider == schemas.Fireworks && schemas.IsFireworksDecisionModel(model))
	if schemas.ResolveModelCaps(provider, model).SupportsDecisions(fallback) {
		return
	}
	ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ResponsesRequest)
	ctx.Log(schemas.LogLevelInfo, fmt.Sprintf("model %s (%s) does not serve %s natively, emulating it through %s", model, provider, schemas.DecisionRequest, schemas.ResponsesRequest))
}

// markReasoningWithToolsForResponses routes a chat request to Responses when the
// datasheet sets supports_reasoning_with_tool_calls false for the model.
func (p *CompatPlugin) markReasoningWithToolsForResponses(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) {
	if p.modelCatalog == nil || req.ChatRequest == nil {
		return
	}
	if req.RequestType != schemas.ChatCompletionRequest && req.RequestType != schemas.ChatCompletionStreamRequest {
		return
	}
	provider, model := req.ChatRequest.Provider, req.ChatRequest.Model
	supported := p.supportedParametersFor(provider, model)
	// reasoning_with_tool_calls is listed unless the datasheet sets it explicitly false.
	if supported == nil || !slices.Contains(supported, "reasoning") || slices.Contains(supported, "reasoning_with_tool_calls") {
		return
	}
	ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ResponsesRequest)
	ctx.Log(schemas.LogLevelInfo, fmt.Sprintf("model %s (%s) does not support reasoning with tool calls on %s, converting request to %s", model, provider, schemas.ChatCompletionRequest, schemas.ResponsesRequest))
}
