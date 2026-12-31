package anthropic

import (
	"encoding/json"
	"errors"
	"fmt"
	"unsafe"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// AnthropicRequestBuildConfig holds the dynamic, per-call inputs to
// BuildAnthropic{Chat,Responses}RequestBody. The static, per-provider
// request-shaping flags (DeleteModelField, AddAnthropicVersion, etc.) live in
// AnthropicProviderRequestDefaultsMap and are looked up by Provider inside the
// builder — callers do not pass them.
type AnthropicRequestBuildConfig struct {
	// Provider is used for feature-gating (field stripping, header injection,
	// tool validation) and to look up static request-shaping defaults from
	// AnthropicProviderRequestDefaultsMap. Required.
	Provider schemas.ModelProvider

	// Model overrides the model field. When empty the model is read from
	// the request. Azure, Vertex, and Bedrock set this to the deployment /
	// model name.
	Model string

	IsStreaming bool

	// IsCountTokens enables token-counting mode: strips max_tokens and
	// temperature from the body and keeps (or sets) the model field.
	IsCountTokens bool

	// ExcludeFields lists JSON top-level keys to remove from the final body
	// in both raw and typed paths. Used by Anthropic native count-tokens to
	// strip max_tokens and temperature after typed conversion.
	ExcludeFields []string

	// IncludeFields maps JSON top-level keys to values set on the final body in
	// both raw and typed paths, after ExcludeFields. Used by the Bedrock
	// InvokeModel egress for amazon-bedrock-guardrailConfig, which has no
	// slot in the Anthropic Messages schema.
	IncludeFields map[string]any

	// ValidateTools runs ValidateToolsForProvider before typed conversion,
	// returning an error for any tool unsupported by the provider. Set true
	// on Responses-API paths (the chat API doesn't carry ResponsesTool types).
	ValidateTools bool

	NativeStructuredOutput bool // send response formats as output_config.format where the provider otherwise gets the bf_so_* tool, and keep tool strict

	// BetaHeaderOverrides / ProviderExtraHeaders feed into the body-side
	// anthropic_beta injection when the provider's defaults set
	// InjectBetaHeadersIntoBody = true (Bedrock InvokeModel only). Both come from the
	// caller's NetworkConfig at request time.
	BetaHeaderOverrides  map[string]bool
	ProviderExtraHeaders map[string]schemas.SecretVar

	// ShouldSendBackRawRequest / ShouldSendBackRawResponse control whether raw
	// request/response bytes are attached to BifrostError.ExtraFields via
	// providerUtils.EnrichError.
	ShouldSendBackRawRequest  bool
	ShouldSendBackRawResponse bool
}

// AnthropicProviderRequestDefaults captures the static, per-provider request-
// shaping flags applied by BuildAnthropic{Chat,Responses}RequestBody.
//
// Keep this in lockstep with ProviderFeatures (utils.go) — together they
// describe everything an Anthropic-family provider needs for request shaping.
type AnthropicProviderRequestDefaults struct {
	// DeleteModelField removes "model" from the output JSON body. Used by
	// providers that put model in the URL (Vertex, Bedrock). Ignored when
	// IsCountTokens is true — those calls retain model for routing.
	DeleteModelField bool

	// DeleteRegionField removes the "region" field from the body (Vertex only).
	DeleteRegionField bool

	// DeleteStreamField removes "stream" from the body unconditionally.
	// Bedrock determines streaming via URL endpoint (invoke vs
	// invoke-with-response-stream); the body must never carry a stream field.
	DeleteStreamField bool

	// AddAnthropicVersion injects "anthropic_version" into the body when the
	// field is absent (Vertex, Bedrock).
	AddAnthropicVersion bool
	AnthropicVersion    string

	// StripCacheControlScope calls SetStripCacheControlScope(true) on the
	// typed request struct before marshalling (Vertex only).
	StripCacheControlScope bool

	// RemapToolVersions runs RemapRawToolVersionsForProvider on the body to
	// downgrade unsupported tool type versions (Vertex, Bedrock).
	RemapToolVersions bool

	// InjectBetaHeadersIntoBody serialises filtered beta headers into the JSON
	// body as "anthropic_beta" (Bedrock InvokeModel only; others use the HTTP header).
	InjectBetaHeadersIntoBody bool

	// InlineURLSources fetches URL-sourced images and documents and rewrites them
	// as inline base64/text sources. Set for hosts that reject remote sources —
	// Bedrock Mantle answers them with "URL content sources are not yet supported
	// for this model". Native Anthropic accepts URLs and fetches them itself, so
	// it leaves this off and avoids a redundant download.
	InlineURLSources bool

	// KeepUnsignedThinking replays thinking blocks with an empty signature (self-hosted servers never sign).
	KeepUnsignedThinking bool

	CachePrefixKeysLast bool // emit tools, system, messages, safeguards as the last body keys (Vertex prompt cache, see moveCachePrefixKeysLast)
}

// AnthropicProviderRequestDefaultsMap maps each Anthropic-family provider to
// the static request-shaping defaults it needs. The builder reads from this
// map directly using cfg.Provider — callers do not set these fields.
var AnthropicProviderRequestDefaultsMap = map[schemas.ModelProvider]AnthropicProviderRequestDefaults{
	schemas.Anthropic: {},
	schemas.Azure:     {},
	// Classic Bedrock InvokeModel / InvokeModelWithResponseStream, used by the
	// Bedrock provider for Claude requests that need a feature Converse cannot
	// deliver (today: compaction, see the InvokeModel section of bedrock/bedrock.go and #6825).
	// Per the AWS Messages API reference
	// (https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters-anthropic-claude-messages-request-response.html):
	// the model is in the URL (no body field), streaming is selected by the URL
	// (no stream field), anthropic_version must be "bedrock-2023-05-31", and beta
	// features are opted into through the anthropic_beta body array. Tool type
	// versions are remapped to the pair the hosted Claude generation expects, and
	// URL image/document sources are inlined because AWS-hosted Claude has no URL
	// fetcher (the Converse path already does the same).
	schemas.Bedrock: {
		DeleteModelField:          true,
		DeleteStreamField:         true,
		AddAnthropicVersion:       true,
		AnthropicVersion:          "bedrock-2023-05-31",
		RemapToolVersions:         true,
		InjectBetaHeadersIntoBody: true,
		InlineURLSources:          true,
	},
	// Bedrock Mantle native-Anthropic endpoint (/anthropic/v1/messages): the
	// request is the plain Anthropic Messages body (model in body, version as the
	// anthropic-version HTTP header, stream as a body field), unlike classic
	// Bedrock's InvokeModel shape above. Tool type versions are remapped.
	schemas.BedrockMantle: {
		RemapToolVersions: true,
		// AWS-hosted Claude has no URL fetcher: a {"type":"url"} image or document
		// source comes back as 400 "URL content sources are not yet supported for
		// this model". Bedrock's Converse path already inlines these; this keeps
		// the native-Anthropic surface at parity.
		InlineURLSources: true,
	},
	// Databricks Anthropic Messages API: the plain Anthropic body, model in body. Claude there has
	// no URL fetcher either; a URL document answers "URL content sources are not yet supported
	// for this model" (verified live).
	schemas.Databricks: {InlineURLSources: true},
	schemas.DeepSeek:   {},
	// Vertex publisher endpoint: model + region in URL, anthropic_version
	// required, cache_control.scope stripped at marshal time, tool versions
	// remapped. Betas go in the anthropic-beta header only: Vertex ignores the
	// body field and rejects values it does not list (verified live 2026-11-11).
	schemas.Vertex: {
		DeleteModelField:       true,
		DeleteRegionField:      true,
		AddAnthropicVersion:    true,
		AnthropicVersion:       "vertex-2023-10-16",
		StripCacheControlScope: true,
		RemapToolVersions:      true,
		CachePrefixKeysLast:    true,
	},
	// vLLM and SGLang serve /v1/messages without signing their thinking; the model
	// needs its own unsigned reasoning back on the next turn.
	schemas.SGL:  {KeepUnsignedThinking: true},
	schemas.VLLM: {KeepUnsignedThinking: true},
}

// BuildAnthropicResponsesRequestBody is the single implementation of the
// Anthropic-family request-body assembly pipeline, shared by the Anthropic,
// Azure, and Vertex providers. Provider-specific behaviour is encoded in the
// supplied AnthropicRequestBuildConfig; the shared steps (large-payload guard,
// raw-vs-typed branching, field stripping, beta-header injection, fallbacks
// deletion) are handled here.
func BuildAnthropicResponsesRequestBody(ctx *schemas.BifrostContext, request *schemas.BifrostResponsesRequest, cfg AnthropicRequestBuildConfig) ([]byte, *schemas.BifrostError) {
	if providerUtils.IsLargePayloadPassthroughEnabled(ctx) {
		return nil, nil
	}

	// capModel is the canonical model used for capability gating in the raw-body
	capModel := schemas.ResolveCanonicalModel(ctx, request.Model)

	defaults := AnthropicProviderRequestDefaultsMap[cfg.Provider]

	newErr := func(msg string, err error, reqBody []byte) *schemas.BifrostError {
		bifrostErr := providerUtils.NewBifrostOperationError(msg, err)
		if badRequest, ok := providerUtils.AsBifrostBadRequestError(err); ok {
			bifrostErr = badRequest
		}
		return providerUtils.EnrichError(
			ctx,
			bifrostErr,
			reqBody,
			nil,
			cfg.ShouldSendBackRawRequest,
			cfg.ShouldSendBackRawResponse,
		)
	}

	var jsonBody []byte
	var err error

	if useRawBody, ok := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); ok && useRawBody {
		jsonBody = request.GetRawRequestBody()

		// Server-side thread state is bound to the account that created it, and
		// Bifrost's per-request key selection, retries, and fallbacks cannot keep
		// a continuation on that account, so the field never goes upstream. The
		// integration refuses thread continuations outright; a create request
		// carries the full conversation and serves fine without the field.
		if providerUtils.JSONFieldExists(jsonBody, "thread") {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "thread")
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		if cfg.IsCountTokens {
			// Token-counting mode: strip max_tokens / temperature and set model.
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "max_tokens")
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "temperature")
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "model", cfg.Model)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		} else {
			// Normal path: handle model field per provider.
			if cfg.Model != "" {
				if defaults.DeleteModelField {
					// Vertex/Bedrock: model lives in the URL.
					jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "model")
					if err != nil {
						return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
					}
				} else {
					// Azure: replace model with deployment name.
					jsonBody, err = providerUtils.SetJSONField(jsonBody, "model", cfg.Model)
					if err != nil {
						return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
					}
				}
			} else {
				// Anthropic native: use the alias-resolved model from the request
				jsonBody, err = providerUtils.SetJSONField(jsonBody, "model", request.Model)
				if err != nil {
					return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
				}
			}

			// Ensure max_tokens is present.
			if !providerUtils.JSONFieldExists(jsonBody, "max_tokens") {
				modelForTokens := cfg.Model
				if modelForTokens == "" {
					if r := providerUtils.GetJSONField(jsonBody, "model"); r.Exists() {
						modelForTokens = r.String()
					}
				}
				jsonBody, err = providerUtils.SetJSONField(jsonBody, "max_tokens", providerUtils.GetMaxOutputTokensOrDefault(cfg.Provider, modelForTokens, AnthropicDefaultMaxTokens))
				if err != nil {
					return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
				}
			}
			if maxTokens := providerUtils.GetJSONField(jsonBody, "max_tokens"); maxTokens.Exists() {
				if clamped := clampToModelOutputCeiling(schemas.ResolveModelCaps(cfg.Provider, capModel), int(maxTokens.Int())); int64(clamped) != maxTokens.Int() {
					jsonBody, err = providerUtils.SetJSONField(jsonBody, "max_tokens", clamped)
					if err != nil {
						return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
					}
					jsonBody, err = fitRawThinkingBudget(jsonBody, clamped)
					if err != nil {
						return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
					}
				}
			}

		}

		if cfg.IsStreaming {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "stream", true)
		} else {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "stream")
		}
		if err != nil {
			return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
		}

		jsonBody, err = StripAutoInjectableTools(jsonBody)
		if err != nil {
			return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
		}

		if defaults.RemapToolVersions {
			// request.Model is the alias-resolved model id; pass it so
			// computer-use / text-editor / bash tools get normalized to the
			// canonical {type, name} pair Anthropic expects for the model's generation.
			jsonBody, err = RemapRawToolVersionsForProvider(jsonBody, cfg.Provider, capModel)
			if err != nil {
				return nil, newErr(err.Error(), nil, jsonBody)
			}
		}

		if defaults.DeleteRegionField {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "region")
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		if request.Params != nil {
			jsonBody, err = setRawServiceTier(jsonBody, request.Params.ServiceTier)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		jsonBody, err = StripUnsupportedFieldsFromRawBody(jsonBody, cfg.Provider, capModel, cfg.NativeStructuredOutput)
		if err != nil {
			return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
		}

		if !cfg.IsCountTokens {
			jsonBody, err = applyRawDropBlockRetry(ctx, jsonBody, cfg.Provider)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		jsonBody, err = ApplyDefaultEagerInputStreamingToRawBody(jsonBody, cfg.Provider, capModel)
		if err != nil {
			return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
		}

		if defaults.AddAnthropicVersion && !providerUtils.JSONFieldExists(jsonBody, "anthropic_version") {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "anthropic_version", defaults.AnthropicVersion)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		// Probe-unmarshal to auto-inject beta headers required by fields that
		// survived stripping, so raw-body callers don't need to supply headers
		// manually.
		var probe AnthropicMessageRequest
		if unmarshalErr := schemas.Unmarshal(jsonBody, &probe); unmarshalErr == nil {
			// Cloud bodies may no longer contain model; capability checks still need it.
			probe.Model = capModel
			_ = AddMissingBetaHeadersToContext(ctx, &probe, cfg.Provider)
		}

		for _, field := range cfg.ExcludeFields {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, field)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}
		for field, value := range cfg.IncludeFields {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, field, value)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}
	} else {
		if cfg.ValidateTools && request.Params != nil && request.Params.Tools != nil {
			// Silently drop provider-unsupported tools (e.g. an `mcp` server tool
			// on Vertex, whose Converse API has no remote-MCP connector) rather
			// than failing the whole request. Mirrors ValidateChatToolsForProvider
			// and the Bedrock Responses path. Use a shallow copy so the shared
			// (possibly pooled) request and its Params are never mutated.
			if keep, dropped := ValidateResponsesToolsForProvider(request.Params.Tools, schemas.ResolveModelCaps(cfg.Provider, capModel)); len(dropped) > 0 {
				reqCopy := *request
				paramsCopy := *request.Params
				paramsCopy.Tools = keep
				reqCopy.Params = &paramsCopy
				request = &reqCopy
			}
		}

		ct, ch := providerUtils.StartPhaseSpan(ctx, "convertor")
		reqBody, convErr := toAnthropicResponsesRequest(ctx, request, cfg.NativeStructuredOutput)
		if convErr != nil {
			if ct != nil {
				ct.EndSpan(ch, schemas.SpanStatusError, convErr.Error())
			}
			if errors.Is(convErr, ErrReasoningMaxTokensTooLow) {
				return nil, providerUtils.EnrichError(
					ctx,
					providerUtils.NewBifrostBadRequestError(convErr.Error()),
					jsonBody,
					nil,
					cfg.ShouldSendBackRawRequest,
					cfg.ShouldSendBackRawResponse,
				)
			}
			return nil, newErr(schemas.ErrRequestBodyConversion, convErr, jsonBody)
		}
		if reqBody == nil {
			if ct != nil {
				ct.EndSpan(ch, schemas.SpanStatusError, "request body is not provided")
			}
			return nil, newErr("request body is not provided", nil, jsonBody)
		}
		if ct != nil {
			ct.EndSpan(ch, schemas.SpanStatusOk, "")
		}

		if cfg.Model != "" {
			reqBody.Model = cfg.Model
		}

		if defaults.StripCacheControlScope {
			reqBody.SetStripCacheControlScope(true)
		}

		if cfg.IsStreaming {
			reqBody.Stream = schemas.Ptr(true)
		}

		// Strip request- and tool-level fields the target provider doesn't
		// support. ToAnthropicResponsesRequest doesn't do this internally
		// (unlike ToAnthropicChatRequest), so the builder must — keeping
		// behaviour symmetric across raw and typed paths and across both
		// chat/responses APIs. Gate on capModel, not request.Model: the
		// model-capability predicates match on canonical Anthropic model names,
		// so a Bifrost alias would otherwise match none of them and skip every
		// model-level strip. The raw path above already uses capModel.
		stripUnsupportedAnthropicFields(reqBody, cfg.Provider, capModel, cfg.NativeStructuredOutput)
		applyDefaultEagerInputStreaming(reqBody, cfg.Provider, capModel)

		// stripUnsupportedAnthropicFields above rewrites thinking for the whole
		// adaptive-only family one pass AFTER the conversion, so a
		// converter-only restore of a caller's own thinking mode would be
		// silently undone here. Re-assert it -- scoped exactly as the converter
		// scopes it, to a recorded native Anthropic Messages ingress plus the
		// model -- and leave that shared strip itself untouched, so every other
		// caller of it keeps its existing behaviour, including the
		// OpenAI-shaped chat path that promotes thinking out of ExtraParams.
		//
		// This runs BEFORE AddMissingBetaHeadersToContext, which DERIVES beta
		// headers by reading this very body: deriving them first would describe
		// a body that is about to be replaced, and would disagree with the raw
		// path, whose derivation already reads a body the raw-body strip
		// exemption left alone. Restoring first is what keeps one request's
		// body and the headers describing it decided from the same bytes on
		// both paths.
		restoreNativeAnthropicRequestSurface(ctx, reqBody, request.Params, cfg.Provider, capModel)
		hoistPerMessageEffort(reqBody, request.Input, schemas.ResolveBaseProvider(ctx, request.Provider), capModel)
		if !cfg.IsCountTokens {
			applyDropBlockRetry(ctx, reqBody, cfg.Provider)
		}

		AddMissingBetaHeadersToContext(ctx, reqBody, cfg.Provider)

		mt, mh := providerUtils.StartPhaseSpan(ctx, "request-marshal")
		jsonBody, err = providerUtils.MarshalProviderRequest(reqBody)
		if mt != nil {
			if err != nil {
				mt.EndSpan(mh, schemas.SpanStatusError, err.Error())
			} else {
				mt.EndSpan(mh, schemas.SpanStatusOk, "")
			}
		}
		if err != nil {
			return nil, newErr(schemas.ErrProviderRequestMarshal, fmt.Errorf("failed to marshal request body: %w", err), jsonBody)
		}

		if ctx.Value(schemas.BifrostContextKeyPassthroughExtraParams) == true {
			extraParams := reqBody.GetExtraParams()
			if len(extraParams) > 0 {
				jsonBody, err = providerUtils.MergeExtraParamsIntoJSON(jsonBody, extraParams)
				if err != nil {
					return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
				}
				addBetaHeadersForMergedExtraParams(ctx, jsonBody, cfg.Provider, capModel)
			}
		}

		if defaults.AddAnthropicVersion && !providerUtils.JSONFieldExists(jsonBody, "anthropic_version") {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "anthropic_version", defaults.AnthropicVersion)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		if cfg.IsCountTokens {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "max_tokens")
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "temperature")
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		} else if defaults.DeleteModelField {
			// Vertex/Bedrock: model is in the URL, remove it from the body.
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "model")
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		if defaults.DeleteRegionField {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "region")
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		for _, field := range cfg.ExcludeFields {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, field)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}
		for field, value := range cfg.IncludeFields {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, field, value)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}
	}

	jsonBody, err = StripEmptyThinkingBlocks(jsonBody, defaults.KeepUnsignedThinking)
	if err != nil {
		return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
	}

	// Strip Bifrost cross-provider fallback strings, but preserve Anthropic
	// native server-side fallback objects (server-side-fallback-2026-06-01).
	jsonBody, err = stripBifrostFallbacksFromBody(jsonBody, cfg.Provider)
	if err != nil {
		return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
	}

	if cfg.IsCountTokens {
		// The count_tokens endpoint rejects fallback_credit_token outright.
		jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "fallback_credit_token")
		if err != nil {
			return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
		}
	}

	if defaults.DeleteStreamField {
		jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "stream")
		if err != nil {
			return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
		}
	}

	jsonBody, err = normalizeBase64TextSources(jsonBody)
	if err != nil {
		return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
	}

	if defaults.InlineURLSources {
		jsonBody, err = InlineURLContentSources(ctx, jsonBody)
		if err != nil {
			return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
		}
	}

	if defaults.InjectBetaHeadersIntoBody {
		if betaHeaders := FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, cfg.ProviderExtraHeaders), cfg.Provider, cfg.BetaHeaderOverrides); len(betaHeaders) > 0 {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "anthropic_beta", betaHeaders)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}
	}

	// Last, so no later edit appends a key after messages.
	if defaults.CachePrefixKeysLast {
		jsonBody = moveCachePrefixKeysLast(jsonBody)
	}

	return jsonBody, nil
}

// BuildAnthropicChatRequestBody is the chat-completion analogue of
// BuildAnthropicResponsesRequestBody, shared by Anthropic, Azure, Vertex, and
// Bedrock for ChatCompletion / ChatCompletionStream paths. It mirrors the
// responses pipeline (raw vs typed branching, field stripping, beta-header
// injection, fallbacks deletion) but operates on BifrostChatRequest +
// ToAnthropicChatRequest. IsCountTokens is not honoured here — count-tokens
// is a Responses-API concept.
func BuildAnthropicChatRequestBody(ctx *schemas.BifrostContext, request *schemas.BifrostChatRequest, cfg AnthropicRequestBuildConfig) ([]byte, *schemas.BifrostError) {
	if providerUtils.IsLargePayloadPassthroughEnabled(ctx) {
		return nil, nil
	}

	// capModel is the canonical model used for capability gating in the raw-body
	// path; the wire request.Model may be an opaque alias/deployment id.
	capModel := schemas.ResolveCanonicalModel(ctx, request.Model)

	defaults := AnthropicProviderRequestDefaultsMap[cfg.Provider]

	newErr := func(msg string, err error, reqBody []byte) *schemas.BifrostError {
		bifrostErr := providerUtils.NewBifrostOperationError(msg, err)
		if badRequest, ok := providerUtils.AsBifrostBadRequestError(err); ok {
			bifrostErr = badRequest
		}
		return providerUtils.EnrichError(
			ctx,
			bifrostErr,
			reqBody,
			nil,
			cfg.ShouldSendBackRawRequest,
			cfg.ShouldSendBackRawResponse,
		)
	}

	var jsonBody []byte
	var err error

	if useRawBody, ok := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); ok && useRawBody {
		jsonBody = request.GetRawRequestBody()

		if cfg.Model != "" {
			if defaults.DeleteModelField {
				jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "model")
				if err != nil {
					return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
				}
			} else {
				jsonBody, err = providerUtils.SetJSONField(jsonBody, "model", cfg.Model)
				if err != nil {
					return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
				}
			}
		} else {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "model", request.Model)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		if !providerUtils.JSONFieldExists(jsonBody, "max_tokens") {
			modelForTokens := cfg.Model
			if modelForTokens == "" {
				if r := providerUtils.GetJSONField(jsonBody, "model"); r.Exists() {
					modelForTokens = r.String()
				}
			}
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "max_tokens", providerUtils.GetMaxOutputTokensOrDefault(cfg.Provider, modelForTokens, AnthropicDefaultMaxTokens))
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}
		if maxTokens := providerUtils.GetJSONField(jsonBody, "max_tokens"); maxTokens.Exists() {
			if clamped := clampToModelOutputCeiling(schemas.ResolveModelCaps(cfg.Provider, capModel), int(maxTokens.Int())); int64(clamped) != maxTokens.Int() {
				jsonBody, err = providerUtils.SetJSONField(jsonBody, "max_tokens", clamped)
				if err != nil {
					return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
				}
				jsonBody, err = fitRawThinkingBudget(jsonBody, clamped)
				if err != nil {
					return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
				}
			}
		}

		if cfg.IsStreaming {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "stream", true)
		} else {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "stream")
		}
		if err != nil {
			return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
		}

		jsonBody, err = StripAutoInjectableTools(jsonBody)
		if err != nil {
			return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
		}

		if defaults.RemapToolVersions {
			jsonBody, err = RemapRawToolVersionsForProvider(jsonBody, cfg.Provider, capModel)
			if err != nil {
				return nil, newErr(err.Error(), nil, jsonBody)
			}
		}

		if defaults.DeleteRegionField {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "region")
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		if request.Params != nil {
			jsonBody, err = setRawServiceTier(jsonBody, request.Params.ServiceTier)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		jsonBody, err = StripUnsupportedFieldsFromRawBody(jsonBody, cfg.Provider, capModel, cfg.NativeStructuredOutput)
		if err != nil {
			return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
		}

		if !cfg.IsCountTokens {
			jsonBody, err = applyRawDropBlockRetry(ctx, jsonBody, cfg.Provider)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		jsonBody, err = ApplyDefaultEagerInputStreamingToRawBody(jsonBody, cfg.Provider, capModel)
		if err != nil {
			return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
		}

		if defaults.AddAnthropicVersion && !providerUtils.JSONFieldExists(jsonBody, "anthropic_version") {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "anthropic_version", defaults.AnthropicVersion)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		var probe AnthropicMessageRequest
		if unmarshalErr := schemas.Unmarshal(jsonBody, &probe); unmarshalErr == nil {
			probe.Model = capModel

			_ = AddMissingBetaHeadersToContext(ctx, &probe, cfg.Provider)
		}

		for _, field := range cfg.ExcludeFields {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, field)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}
		for field, value := range cfg.IncludeFields {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, field, value)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}
	} else {
		ct, ch := providerUtils.StartPhaseSpan(ctx, "convertor")
		reqBody, convErr := toAnthropicChatRequest(ctx, request, cfg.NativeStructuredOutput, false)
		if convErr != nil {
			if ct != nil {
				ct.EndSpan(ch, schemas.SpanStatusError, convErr.Error())
			}
			if errors.Is(convErr, ErrReasoningMaxTokensTooLow) {
				return nil, providerUtils.EnrichError(
					ctx,
					providerUtils.NewBifrostBadRequestError(convErr.Error()),
					jsonBody,
					nil,
					cfg.ShouldSendBackRawRequest,
					cfg.ShouldSendBackRawResponse,
				)
			}
			return nil, newErr(schemas.ErrRequestBodyConversion, convErr, jsonBody)
		}
		if reqBody == nil {
			if ct != nil {
				ct.EndSpan(ch, schemas.SpanStatusError, "request body is not provided")
			}
			return nil, newErr("request body is not provided", nil, jsonBody)
		}
		if ct != nil {
			ct.EndSpan(ch, schemas.SpanStatusOk, "")
		}

		if cfg.Model != "" {
			reqBody.Model = cfg.Model
		}

		if defaults.StripCacheControlScope {
			reqBody.SetStripCacheControlScope(true)
		}

		if cfg.IsStreaming {
			reqBody.Stream = schemas.Ptr(true)
		}

		// Re-strip with cfg.Provider (canonical) in case the request was
		// routed through a custom-provider alias whose name doesn't match
		// the ProviderFeatures map entry. Idempotent — ToAnthropicChatRequest
		// already strips using bifrostReq.Provider, so this only changes
		// behaviour when the two diverge. Gate on capModel for the same reason
		// as the responses builder: the model predicates match canonical
		// Anthropic model names, not Bifrost aliases.
		stripUnsupportedAnthropicFields(reqBody, cfg.Provider, capModel, cfg.NativeStructuredOutput)
		applyDefaultEagerInputStreaming(reqBody, cfg.Provider, capModel)
		if !cfg.IsCountTokens {
			applyDropBlockRetry(ctx, reqBody, cfg.Provider)
		}

		AddMissingBetaHeadersToContext(ctx, reqBody, cfg.Provider)

		mt, mh := providerUtils.StartPhaseSpan(ctx, "request-marshal")
		jsonBody, err = providerUtils.MarshalProviderRequest(reqBody)
		if mt != nil {
			if err != nil {
				mt.EndSpan(mh, schemas.SpanStatusError, err.Error())
			} else {
				mt.EndSpan(mh, schemas.SpanStatusOk, "")
			}
		}
		if err != nil {
			return nil, newErr(schemas.ErrProviderRequestMarshal, fmt.Errorf("failed to marshal request body: %w", err), jsonBody)
		}

		if ctx.Value(schemas.BifrostContextKeyPassthroughExtraParams) == true {
			extraParams := reqBody.GetExtraParams()
			if len(extraParams) > 0 {
				jsonBody, err = providerUtils.MergeExtraParamsIntoJSON(jsonBody, extraParams)
				if err != nil {
					return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
				}
				addBetaHeadersForMergedExtraParams(ctx, jsonBody, cfg.Provider, capModel)
			}
		}

		if defaults.AddAnthropicVersion && !providerUtils.JSONFieldExists(jsonBody, "anthropic_version") {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "anthropic_version", defaults.AnthropicVersion)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		if defaults.DeleteModelField {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "model")
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		if defaults.DeleteRegionField {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "region")
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}

		for _, field := range cfg.ExcludeFields {
			jsonBody, err = providerUtils.DeleteJSONField(jsonBody, field)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}
		for field, value := range cfg.IncludeFields {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, field, value)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}
	}

	jsonBody, err = StripEmptyThinkingBlocks(jsonBody, defaults.KeepUnsignedThinking)
	if err != nil {
		return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
	}

	// Strip Bifrost cross-provider fallback strings, but preserve Anthropic
	// native server-side fallback objects (server-side-fallback-2026-06-01).
	jsonBody, err = stripBifrostFallbacksFromBody(jsonBody, cfg.Provider)
	if err != nil {
		return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
	}

	if defaults.DeleteStreamField {
		jsonBody, err = providerUtils.DeleteJSONField(jsonBody, "stream")
		if err != nil {
			return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
		}
	}

	jsonBody, err = normalizeBase64TextSources(jsonBody)
	if err != nil {
		return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
	}

	if defaults.InlineURLSources {
		jsonBody, err = InlineURLContentSources(ctx, jsonBody)
		if err != nil {
			return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
		}
	}

	if defaults.InjectBetaHeadersIntoBody {
		if betaHeaders := FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, cfg.ProviderExtraHeaders), cfg.Provider, cfg.BetaHeaderOverrides); len(betaHeaders) > 0 {
			jsonBody, err = providerUtils.SetJSONField(jsonBody, "anthropic_beta", betaHeaders)
			if err != nil {
				return nil, newErr(schemas.ErrProviderRequestMarshal, err, jsonBody)
			}
		}
	}

	// Last, so no later edit appends a key after messages.
	if defaults.CachePrefixKeysLast {
		jsonBody = moveCachePrefixKeysLast(jsonBody)
	}

	return jsonBody, nil
}

// ProviderExtraFields keys under which a Bedrock native InvokeModel response keeps the
// amazon-bedrock-guardrailAction / amazon-bedrock-trace fields AnthropicMessageResponse drops.
const (
	BedrockInvokeGuardrailActionKey = "invoke_guardrail_action"
	BedrockInvokeGuardrailTraceKey  = "invoke_guardrail_trace"
)

// bedrockInvokeGuardrailOutcome reads the amazon-bedrock-guardrailAction and amazon-bedrock-trace
// top-level fields of a native InvokeModel body or stream event. The trace is returned verbatim:
// it has AWS's own shape, which the Converse-typed trace cannot represent.
func bedrockInvokeGuardrailOutcome(body []byte) (action string, trace json.RawMessage) {
	if a := providerUtils.GetJSONField(body, "amazon-bedrock-guardrailAction"); a.Exists() {
		action = a.String()
	}
	if t := providerUtils.GetJSONField(body, "amazon-bedrock-trace"); t.Exists() {
		trace = json.RawMessage(t.Raw)
	}
	return action, trace
}

// setBedrockInvokeGuardrailOutcome records a native InvokeModel guardrail outcome on the response.
func setBedrockInvokeGuardrailOutcome(resp *schemas.BifrostResponsesResponse, action string, trace json.RawMessage) {
	if action == "" && len(trace) == 0 {
		return
	}
	if resp.ProviderExtraFields == nil {
		resp.ProviderExtraFields = make(map[string]interface{}, 2)
	}
	if action != "" {
		resp.ProviderExtraFields[BedrockInvokeGuardrailActionKey] = action
	}
	if len(trace) > 0 {
		resp.ProviderExtraFields[BedrockInvokeGuardrailTraceKey] = trace
	}
}

// cachePrefixKeys is the order Anthropic reads the prompt-cache prefix in,
// followed by safeguards so its changing classifier_context stays after messages.
var cachePrefixKeys = [...]string{"tools", "system", "messages", "safeguards"}

// cachePrefixKeySpan is the [start, end) byte range of one top-level member.
type cachePrefixKeySpan struct{ start, end int }

// moveCachePrefixKeysLast re-emits the top-level tools, system, messages and
// safeguards members as the last keys of body, in that order, leaving every
// other member where it was. Member bytes are copied verbatim, so values are
// not re-encoded.
//
// Vertex's Anthropic prompt cache is sensitive to raw key order: when the growing
// messages array precedes the stable tools/system prefix, turn-to-turn cache reads
// miss on a per-request coin flip (#6406). Neither path controls that order on its
// own: AnthropicMessageRequest declares Messages before System and Tools, and
// clients such as Claude Code emit messages first in raw bodies. Safeguards
// carries classifier_context that changes mid-session, so it must also sit
// after messages rather than ahead of the cached prompt.
//
// The body is returned unchanged when it is not an object, carries a duplicate
// cache-prefix key, or is already ordered. Otherwise the cost is one parse of the
// top level and one allocation no larger than body.
func moveCachePrefixKeysLast(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	root := gjson.Parse(unsafe.String(unsafe.SliceData(body), len(body)))
	if !root.IsObject() {
		return body
	}

	var prefix [len(cachePrefixKeys)]cachePrefixKeySpan
	var othersBuf [16]cachePrefixKeySpan
	others := othersBuf[:0]
	ordered, seenPrefix, duplicate := true, false, false
	lastRank := -1

	root.ForEach(func(key, value gjson.Result) bool {
		span := cachePrefixKeySpan{start: key.Index, end: value.Index + len(value.Raw)}
		rank := -1
		switch key.String() {
		case "tools":
			rank = 0
		case "system":
			rank = 1
		case "messages":
			rank = 2
		case "safeguards":
			rank = 3
		}
		if rank < 0 {
			if seenPrefix {
				ordered = false
			}
			others = append(others, span)
			return true
		}
		if prefix[rank].end != 0 {
			duplicate = true
			return false
		}
		if rank <= lastRank {
			ordered = false
		}
		seenPrefix, lastRank = true, rank
		prefix[rank] = span
		return true
	})
	if duplicate || ordered {
		return body
	}

	out := make([]byte, 0, len(body))
	out = append(out, '{')
	first := true
	appendMember := func(s cachePrefixKeySpan) {
		if !first {
			out = append(out, ',')
		}
		first = false
		out = append(out, body[s.start:s.end]...)
	}
	for _, s := range others {
		appendMember(s)
	}
	for _, s := range prefix {
		if s.end != 0 {
			appendMember(s)
		}
	}
	return append(out, '}')
}

// addBetaHeadersForMergedExtraParams re-derives beta headers from the body after the
// ExtraParams passthrough merge. The typed derivation runs before the merge, so a field
// that only arrives through the merge (thinking.block_binding, for one) would otherwise
// reach the wire without the beta it needs. It goes through the raw-body probe, which
// scans messages for signals instead of decoding them, with model set to the canonical
// name so capability gates match it rather than a Bifrost alias. Derivation dedupes by
// prefix, so headers already added are not repeated. Only reached when passthrough is on
// and there are extra params to merge.
func addBetaHeadersForMergedExtraParams(ctx *schemas.BifrostContext, jsonBody []byte, provider schemas.ModelProvider, capModel string) {
	probeBody, err := providerUtils.SetJSONField(jsonBody, "model", capModel)
	if err != nil {
		return
	}
	_ = AddMissingBetaHeadersToContextFromRawBody(ctx, probeBody, provider)
}
