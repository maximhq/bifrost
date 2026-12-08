// Reasoning controls of alibaba, kimi and zhipu (GLM), whose accepted effort
// values differ from OpenAI's.

package openai

import (
	"strconv"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

// applyKimiReasoning routes ingress reasoning.effort to Kimi's top-level
// reasoning_effort field. Only K3-class models (kimi-k3 and the Kimi Code aliases
// k3 / k3-256k) accept the field (low/high/max); every other Kimi model rejects
// it outright (K2.x thinking is controlled via the `thinking` extra param instead).
// Runs after filterOpenAISpecificParameters, so effort values are already
// normalized (minimal→low; max preserved for kimi-k3 via supportsMaxReasoningEffort;
// xhigh→high — a safe downgrade for K3, which 400s on xhigh).
func (req *OpenAIChatRequest) applyKimiReasoning(capModel string) {
	if req.ChatParameters.Reasoning == nil {
		return
	}
	if !isKimiK3Model(capModel) {
		req.ChatParameters.Reasoning = nil
		return
	}
	if req.ChatParameters.Reasoning.Effort == nil {
		return
	}
	switch *req.ChatParameters.Reasoning.Effort {
	case "none":
		// K3 always thinks and 400s on "none" — drop the field so the model
		// default applies instead of surfacing a vendor error.
		req.ChatParameters.Reasoning = nil
	case "medium":
		req.ChatParameters.Reasoning.Effort = schemas.Ptr("high")
	}
}

// isKimiK3Model reports whether the model accepts top-level reasoning_effort
// (kimi-k3 plus the Kimi Code stable aliases k3 / k3-256k).
func isKimiK3Model(model string) bool {
	_, parsedModel := schemas.ParseModelString(model, schemas.Kimi)
	if parsedModel != "" {
		model = parsedModel
	}
	modelLower := strings.ToLower(model)
	return strings.HasPrefix(modelLower, "kimi-k3") ||
		modelLower == "k3" ||
		strings.HasPrefix(modelLower, "k3-")
}

// applyZhipuReasoning keeps reasoning_effort only for GLM-5.2+ — the Zhipu
// series that honors it. GLM-5.2 accepts the full legacy enum and maps the
// extra tiers itself (low/medium→high, xhigh→max). GLM-5.3 narrowed the enum
// to exactly max/high/low and rejects every other value on the General API,
// so for GLM-5.3+ the wider tiers are mapped onto the nearest supported one,
// mirroring the Coding Plan's own coercion table (xhigh→max, medium→high,
// minimal/none→low). GLM-4.x ignore or 400 the field; their thinking is
// controlled via the `thinking` extra param instead.
func (req *OpenAIChatRequest) applyZhipuReasoning(capModel string) {
	if req.ChatParameters.Reasoning == nil {
		return
	}
	_, parsedModel := schemas.ParseModelString(capModel, schemas.Zhipu)
	if parsedModel != "" {
		capModel = parsedModel
	}
	modelLower := strings.ToLower(capModel)
	if !isGLM52OrLater(modelLower) {
		req.ChatParameters.Reasoning = nil
		return
	}
	effort := req.ChatParameters.Reasoning.Effort
	if effort == nil || !isGLM53OrLater(modelLower) {
		return
	}
	switch *effort {
	case "max", "high", "low":
		// Already in GLM-5.3's accepted set.
	case "xhigh":
		req.ChatParameters.Reasoning.Effort = schemas.Ptr("max")
	case "medium":
		req.ChatParameters.Reasoning.Effort = schemas.Ptr("high")
	default:
		// "minimal", "none", and anything else legacy — the mildest tier.
		req.ChatParameters.Reasoning.Effort = schemas.Ptr("low")
	}
}

// applyAlibabaReasoning keeps reasoning_effort only for the Model Studio models
// that honor it: qwen3.8-max and hosted DeepSeek-V4 / GLM-5 series. On the
// OpenAI-compatible mount qwen3.8-max's native enum tops out at xhigh
// (none/minimal/low/medium/high/xhigh — the vendor 400'd "max" until ~2026-08-22),
// so the shared normalizer (which runs before this pass) forwards xhigh verbatim,
// clamps max down to xhigh, and maps minimal→low; it does not rely on any
// vendor-side auto-mapping. Every other model rejects the field — thinking there
// is controlled via the enable_thinking / thinking_budget extra params instead.
func (req *OpenAIChatRequest) applyAlibabaReasoning(capModel string) {
	if req.ChatParameters.Reasoning == nil {
		return
	}
	if !isAlibabaReasoningEffortModel(capModel) {
		req.ChatParameters.Reasoning = nil
	}
}

// isAlibabaReasoningEffortModel reports whether the model accepts reasoning_effort
// on the Model Studio OpenAI-compatible mount.
func isAlibabaReasoningEffortModel(model string) bool {
	_, parsedModel := schemas.ParseModelString(model, schemas.Alibaba)
	if parsedModel != "" {
		model = parsedModel
	}
	modelLower := strings.ToLower(model)
	return strings.HasPrefix(modelLower, "qwen3.8-max") ||
		strings.HasPrefix(modelLower, "deepseek-v4") ||
		// Hosted GLM-5 series (glm-5, glm-5.1, glm-5.2, and later revisions).
		strings.HasPrefix(modelLower, "glm-5")
}

// glm5Minor returns the GLM-5.x minor revision of a (lowercased) model name,
// or -1 when the model is not a glm-5.<digit>... shape. Covers the Coding Plan
// aliases (glm-5.2[1m]) and -air/-flash style variants via the leading-digit
// parse. Substring-anchored so multi-segment catalog IDs
// ("vendor/region/glm-5.3") match as well.
func glm5Minor(modelLower string) int {
	i := strings.Index(modelLower, "glm-5.")
	if i < 0 {
		return -1
	}
	rest := modelLower[i+len("glm-5."):]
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

// isGLM52OrLater reports whether the (lowercased) model is a GLM-5.x revision
// from 5.2 onward — the first Zhipu series whose OpenAI-compatible surface
// accepts top-level reasoning_effort with the full enum including "max".
// GLM-4.x and GLM-5.0/5.1 ignore or 400 the field (their thinking is controlled
// via the `thinking` extra param), so the floor stays at 5.2. Matching the
// family by version floor instead of listing each revision keeps future GLM
// releases (glm-5.3, glm-5.5, ...) working without a gateway patch.
func isGLM52OrLater(modelLower string) bool {
	return glm5Minor(modelLower) >= 2
}

// isGLM53OrLater reports whether the (lowercased) model is a GLM-5.x revision
// from 5.3 onward — the revision that narrowed reasoning_effort to exactly
// max/high/low and made thinking non-disableable.
func isGLM53OrLater(modelLower string) bool {
	return glm5Minor(modelLower) >= 3
}

// isGLM53OrLaterModel reports whether the (possibly provider-prefixed) model is
// a GLM-5.x revision from 5.3 onward — the revision that narrowed
// reasoning_effort to exactly max/high/low.
func isGLM53OrLaterModel(model string) bool {
	modelLower := bareModelLower(model)
	return isGLM53OrLater(modelLower)
}
