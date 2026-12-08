// Behaviour of other vendors' Anthropic-compatible mounts: which provider a base
// URL stands for, and how effort and thinking are shaped for it.

package anthropic

import (
	"strconv"
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// glm5Minor returns the GLM-5.x minor revision of a (lowercased) model name,
// or -1 when the model is not a glm-5.<digit>... shape. Covers Coding Plan
// aliases (glm-5.2[1m]) via the leading-digit parse. Mirrors the helper of the
// same name in core/providers/openai/utils.go — keep the two in lockstep.
func glm5Minor(modelLower string) int {
	rest, ok := strings.CutPrefix(modelLower, "glm-5.")
	if !ok {
		return -1
	}
	digits := 0
	for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
		digits++
	}
	if digits == 0 {
		return -1
	}
	minor, err := strconv.Atoi(rest[:digits])
	if err != nil {
		return -1
	}
	return minor
}

// bareModelName lowercases model and strips any provider/routing prefix so the
// vendor model predicates below match the same strings the upstream sees.
func bareModelName(model string) string {
	m := strings.ToLower(model)
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	return m
}

// ZhipuForcedThinkingModel reports whether a GLM model cannot disable thinking
// on z.ai: GLM-5.3+ errors on thinking.type:"disabled" ("GLM-5.3 no longer
// supports disabling thinking"), and GLM-4.7 / GLM-4.5V are forced-thinking
// (disabled is not honored).
//
// Source: https://docs.z.ai/guides/capabilities/thinking (verified 2026-08-16)
func ZhipuForcedThinkingModel(model string) bool {
	m := bareModelName(model)
	if glm5Minor(m) >= 3 {
		return true
	}
	return strings.HasPrefix(m, "glm-4.7") || strings.HasPrefix(m, "glm-4.5v")
}

// ZhipuRequiresThinkingModel reports whether a GLM model requires an explicit
// thinking:{type:"enabled"} field on z.ai's Anthropic mount: the mount treats an
// absent thinking field as disabled, and GLM-5.3+ answers that with a 1210
// error ("This model always engages in thinking and cannot be disabled") —
// verified live 2026-08-16 (no-thinking and effort-only requests both 400).
// GLM-4.7 tolerates an absent field (Claude Code's default traffic against the
// mount carries none), so the requirement starts at 5.3.
func ZhipuRequiresThinkingModel(model string) bool {
	return glm5Minor(bareModelName(model)) >= 3
}

// zhipuThinkingBudget picks the budget_tokens value for a thinking field the
// gateway rewrites or synthesizes on z.ai's mount: the caller's effort derives
// one when present, otherwise the minimum — the closest legal shape to "think
// as little as possible" when the caller gave no reasoning signal.
func zhipuThinkingBudget(effort *string, maxTokens int) int {
	budget := MinimumReasoningMaxTokens
	if effort != nil {
		if derived, err := providerUtils.GetBudgetTokensFromReasoningEffort(*effort, MinimumReasoningMaxTokens, maxTokens); err == nil {
			budget = derived
		}
	}
	if maxTokens > 1 && budget >= maxTokens {
		budget = maxTokens - 1
	}
	return budget
}

// dropRawThinkingBesideEffort removes the thinking field of a raw body that also
// carries an effort. Model Studio's mount rejects a thinking budget set together
// with an effort and engages thinking from the effort itself. A disabled thinking
// field stays, as on converted requests.
func dropRawThinkingBesideEffort(jsonBody []byte) ([]byte, error) {
	if !providerUtils.JSONFieldExists(jsonBody, "output_config.effort") {
		return jsonBody, nil
	}
	thinking := providerUtils.GetJSONField(jsonBody, "thinking")
	if !thinking.Exists() || thinking.Get("type").String() == "disabled" {
		return jsonBody, nil
	}
	return providerUtils.DeleteJSONField(jsonBody, "thinking")
}

// clampAlibabaMountEffortForModel maps an effort value onto the officially
// valid reasoning_effort enum Model Studio's Anthropic mount accepts for a
// given model family. The mount proxies Messages to chat-completions
// internally (errors surface with a chatcmpl-* id) and validates
// output_config.effort against the per-model reasoning_effort ladder —
// rejecting out-of-enum values outright ("'reasoning_effort' must be one of:
// ...") instead of mapping them server-side, so the gateway emits only
// officially valid values itself. Per the vendor API docs (supplied
// 2026-08-23; authoritative):
//
//   - qwen3.8-max: valid xhigh/medium/low. max→xhigh; every other value
//     forwards verbatim.
//   - GLM-5.3+ (the revision that narrowed the enum; the vendor's matrix
//     groups kimi-k3 here, but it never reaches this function — see below):
//     valid max/high/low. xhigh→max, medium→high, minimal→low, none→low.
//   - glm-5.2/glm-5.1/glm-5: valid high/max. xhigh→max, low→high,
//     medium→high, minimal→high, none→high — `low` is out of this family's
//     enum, so the two mildest tiers collapse onto the mildest valid one.
//   - deepseek-v4-pro-0813 / deepseek-v4-flash-0731 (dated snapshots): valid
//     max/high/low. xhigh→high, medium→high, minimal→low, none→low.
//   - deepseek-v4-pro / deepseek-v4-flash (non-dated): same as the GLM-5.2
//     family (valid high/max).
//   - Anything else: verbatim. kimi-k3 never reaches here — its effort is
//     stripped upstream by providerSupportsEffortModel.
func clampAlibabaMountEffortForModel(model, effort string) string {
	m := bareModelName(model)
	switch {
	case strings.HasPrefix(m, "qwen3.8-max"):
		if effort == "max" {
			return "xhigh"
		}
		return effort
	case strings.HasPrefix(m, "deepseek-v4-pro-0813"), strings.HasPrefix(m, "deepseek-v4-flash-0731"):
		switch effort {
		case "xhigh", "medium":
			return "high"
		case "minimal", "none":
			return "low"
		}
		return effort
	case glm5Minor(m) >= 3:
		switch effort {
		case "xhigh":
			return "max"
		case "medium":
			return "high"
		case "minimal", "none":
			return "low"
		}
		return effort
	case glm5Minor(m) >= 0,
		strings.HasPrefix(m, "deepseek-v4-pro"),
		strings.HasPrefix(m, "deepseek-v4-flash"):
		switch effort {
		case "xhigh":
			return "max"
		case "low", "medium", "minimal", "none":
			// `low` is out of this family's enum (high/max only), so the
			// mildest tiers all collapse onto the mildest valid value.
			return "high"
		}
		return effort
	}
	return effort
}

// providerSupportsEffortModel scopes output_config.effort to the model families
// each non-Anthropic vendor documents on its Anthropic-compatible mount. It only
// runs for providers whose ProviderFeatures entry sets OutputConfigEffort.
//
//   - Zhipu: z.ai documents reasoning_effort for "GLM-5.2 and above"; on the
//     Coding Plan Anthropic mount out-of-scale values are mapped server-side
//     (GLM-5.3: none/minimal/low→low, medium/high→high, xhigh/max→max), so any
//     Bifrost effort value is safe to forward verbatim.
//   - Alibaba: the mount's API page documents no effort field at all (see Q in
//     types.go); live verification (2026-08-23) shows the mount proxies Messages
//     to its OpenAI-dialect backend, which validates output_config.effort against
//     the per-model reasoning_effort ladder documented on the Model Studio model
//     page — it does NOT map out-of-enum values server-side (max 400s). The
//     gateway therefore clamps to each family's valid values
//     (clampAlibabaMountEffortForModel) at every emission site.
//   - DeepSeek: the Anthropic mount documents output_config "Only effort is
//     supported" mount-wide (https://api-docs.deepseek.com/guides/anthropic_api),
//     with the effort mapping (low→low, medium/xhigh→high, max→max) identical
//     across models. The mount also aliases any non-current model name to
//     deepseek-v4-flash upstream, so effort forwarding is safe for every model
//     name — including production aliases like "deepseek-flash" that carry no
//     version suffix. Values forward verbatim like Zhipu's.
//
// Cites: Z on the OutputConfigEffort flag (types.go); the alibaba mount is an
// empirical contract (live-verified 2026-08-23); per-model matrix from the
// vendor model-page docs supplied 2026-08-23; deepseek verified 2026-09-10.
func providerSupportsEffortModel(provider schemas.ModelProvider, model string) bool {
	m := bareModelName(model)
	switch provider {
	case schemas.Zhipu:
		return glm5Minor(m) >= 2
	case schemas.Alibaba:
		return strings.HasPrefix(m, "qwen3.8-max") ||
			glm5Minor(m) >= 2 ||
			strings.HasPrefix(m, "deepseek-v4-pro") ||
			strings.HasPrefix(m, "deepseek-v4-flash")
	case schemas.DeepSeek:
		// Fail-open for every model name — the mount aliases non-current
		// names to deepseek-v4-flash upstream; see the DeepSeek bullet above.
		return true
	default:
		return true
	}
}

// SupportsProviderEffort is the provider-aware form of SupportsEffortParameter.
// Anthropic-family providers keep the model-gated Anthropic behavior; providers
// whose mount documents the field as a vendor extension (OutputConfigEffort
// flag) accept it for the vendor-documented model families instead.
func SupportsProviderEffort(provider schemas.ModelProvider, model string) bool {
	if features, ok := ProviderFeatures[provider]; ok && features.OutputConfigEffort {
		return providerSupportsEffortModel(provider, model)
	}
	caps := schemas.ResolveModelCaps(provider, model)
	return caps.SupportsNativeEffort(DefaultSupportsNativeEffort(caps.Model()))
}

// ResolveAnthropicMountProfile maps well-known third-party Anthropic-compatible
// hosts to the provider whose capability profile applies. Custom providers
// (base_provider_type: anthropic) can point at any Anthropic-shaped mount, and
// gating everything on schemas.Anthropic applies Anthropic's own model rules to
// vendors whose mounts differ: z.ai accepts output_config.effort (and requires
// thinking on GLM-5.3+), Model Studio accepts it on specific families, Kimi's
// mount takes neither. Host-matched (not URL-parsed) so scheme-less base URLs
// and workspace-dedicated hosts ({WorkspaceId}.{region}.maas.aliyuncs.com)
// resolve the same way.
//
// Verified 2026-08-16 against vendor docs and live upstream behavior; see
// docs/research 02 §8.4, 03 §6.3, 04 §7.4.
func ResolveAnthropicMountProfile(baseURL string) schemas.ModelProvider {
	u := strings.ToLower(baseURL)
	switch {
	case strings.Contains(u, "api.z.ai"), strings.Contains(u, "open.bigmodel.cn"):
		return schemas.Zhipu
	case strings.Contains(u, "aliyuncs.com"):
		return schemas.Alibaba
	case strings.Contains(u, "api.moonshot.ai"), strings.Contains(u, "api.moonshot.cn"), strings.Contains(u, "api.kimi.com"):
		return schemas.Kimi
	default:
		return schemas.Anthropic
	}
}

// forwardsEffortWithoutThinkingBudget reports providers whose Anthropic mount
// takes output_config.effort without a companion thinking.budget_tokens
// synthesized from the effort value:
//
//   - Alibaba: the mount rejects the pair ("'reasoning_effort' and
//     'thinking_budget' cannot be set simultaneously") and engages thinking
//     itself from the effort value, so the thinking field is dropped entirely
//     (see chat.go/responses.go; verified live 2026-08-23).
//   - DeepSeek: thinking.budget_tokens is documented-ignored
//     (https://api-docs.deepseek.com/guides/anthropic_api — "Supported
//     (budget_tokens is ignored)"), so a synthesized budget is dead weight on
//     the wire, and its derivation (effort ratio vs max_tokens) can reject
//     requests DeepSeek itself accepts (max_tokens below the minimum budget).
//     output_config.effort is the only effort control DeepSeek honors, and
//     thinking defaults to enabled, so the effort alone is the canonical shape.
//
// Caller-supplied budgets are unaffected — this only gates the synthesized one.
func forwardsEffortWithoutThinkingBudget(provider schemas.ModelProvider) bool {
	switch provider {
	case schemas.Alibaba, schemas.DeepSeek:
		return true
	}
	return false
}

// clampAlibabaMountEffortFor is the provider-gated form of
// clampAlibabaMountEffortForModel: only the alibaba profile remaps the value.
func clampAlibabaMountEffortFor(provider schemas.ModelProvider, model, effort string) string {
	if provider == schemas.Alibaba {
		return clampAlibabaMountEffortForModel(model, effort)
	}
	return effort
}

// conversionProvider returns the capability profile used for request conversion
// and feature gating. The stock provider keeps schemas.Anthropic; custom
// providers (base_provider_type: anthropic) resolve theirs from the configured
// base URL host (see ResolveAnthropicMountProfile), so a "zai-anthropic" mount
// pointed at api.z.ai gets Zhipu's profile — output_config.effort passthrough
// and GLM forced-thinking handling — instead of Anthropic's own model gates.
func (provider *AnthropicProvider) conversionProvider() schemas.ModelProvider {
	if provider.customProviderConfig == nil {
		return schemas.Anthropic
	}
	return ResolveAnthropicMountProfile(provider.networkConfig.BaseURL)
}

// normalizeChatRequestForConversion returns the request unchanged unless the
// resolved mount profile differs from schemas.Anthropic — then it returns a
// shallow copy with Provider set to the profile so converter-level gates (which
// key on bifrostReq.Provider) see the same profile the builder strips with.
// The caller's request is never mutated. Mirrors Mistral's
// normalizeChatRequestForConversion.
func (provider *AnthropicProvider) normalizeChatRequestForConversion(request *schemas.BifrostChatRequest) *schemas.BifrostChatRequest {
	if request == nil {
		return request
	}
	profile := provider.conversionProvider()
	if profile == schemas.Anthropic || request.Provider == profile {
		return request
	}
	normalized := *request
	normalized.Provider = profile
	return &normalized
}

// normalizeResponsesRequestForConversion is the Responses-API analogue of
// normalizeChatRequestForConversion.
func (provider *AnthropicProvider) normalizeResponsesRequestForConversion(request *schemas.BifrostResponsesRequest) *schemas.BifrostResponsesRequest {
	if request == nil {
		return request
	}
	profile := provider.conversionProvider()
	if profile == schemas.Anthropic || request.Provider == profile {
		return request
	}
	normalized := *request
	normalized.Provider = profile
	return &normalized
}
