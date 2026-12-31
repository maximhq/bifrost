package bedrock

import (
	"regexp"
	"slices"
	"strings"

	schemas "github.com/maximhq/bifrost/core/schemas"
)

// AWS serves Bedrock models from two endpoints with mutually exclusive model
// identifiers, so picking the wrong one fails outright rather than degrading:
// a bare id ("openai.gpt-5.6-luna") 400s on bedrock-runtime asking for an
// inference profile, while a cross-region id ("global.openai.gpt-5.6-luna") or
// any ARN 404s on bedrock-mantle. The identifier therefore decides the
// endpoint; the model family never did, even though isMantleModel routes on it.
//
// resolveBedrockSurface layers the rules so the narrowest signal wins and the
// broadest — today's family match — stays the fallback, which is what keeps
// existing configurations byte-identical.

// bedrockApplicationInferenceProfileResource is the ARN resource type of an
// application inference profile. Compared exactly, never as a substring:
// "inference-profile" is a prefix of it, so a Contains check would also match
// the system-defined cross-region profiles and divert them wrongly.
const bedrockApplicationInferenceProfileResource = "application-inference-profile"

// bedrockCrossRegionPrefixes are the geographic and global inference-profile
// prefixes AWS puts in front of a model id. These identifiers exist only on
// bedrock-runtime. None collides with a vendor segment (openai, xai, anthropic,
// …), so matching the first dotted segment is unambiguous.
var bedrockCrossRegionPrefixes = []string{"us-gov", "us", "eu", "apac", "au", "jp", "in", "global"}

// bedrockAIPResourceIDPattern matches an application inference profile resource
// id — the bare alphanumeric token AWS generates, e.g. "3dnkdwuaalc7". Every
// Bedrock model id is vendor-qualified or version-suffixed and so always carries
// a separator ("openai.gpt-5.6-luna", "gemma-4-31b", "qwen.qwen3-32b-v1:0");
// a profile id never does.
var bedrockAIPResourceIDPattern = regexp.MustCompile(`^[a-zA-Z0-9]+$`)

// isAIPResourceID reports whether model is shaped like an application inference
// profile resource id rather than a real model id.
//
// This decides whether a profile ARN actually belongs to a deployment. The ARN
// is a prefix that gets joined as {arn}/{model_id}, which only forms a valid
// profile ARN when model_id is the profile's resource id — so a deployment
// naming a real model proves the ARN is not its own. That matters most for the
// key-level ARN, which applies to every model on the credential: without this,
// a key holding one profile would drag its plain-model deployments onto
// bedrock-runtime, where AWS rejects the concatenated identifier outright.
func isAIPResourceID(model string) bool {
	_, bare := parseBedrockRegionAndModel(model)
	return bare != "" && bedrockAIPResourceIDPattern.MatchString(bare)
}

// bedrockSurfaceReason names the rule that chose a surface. Carried into the
// debug log because a misrouted request is otherwise undiagnosable in the field:
// every wrong answer looks like the same upstream 404.
type bedrockSurfaceReason string

const (
	reasonApplicationProfile    bedrockSurfaceReason = "application_inference_profile"
	reasonCrossRegionIdentifier bedrockSurfaceReason = "cross_region_identifier"
	reasonDatasheetRuntimeOnly  bedrockSurfaceReason = "datasheet_runtime_only"
	reasonDatasheetMantleOnly   bedrockSurfaceReason = "datasheet_mantle_only"
	reasonModelFamilyFallback   bedrockSurfaceReason = "model_family_fallback"
)

// bedrockSurface is the endpoint one attempt targets, with the rule that chose
// it. Only the endpoint is acted on today: which wire API to use on it is
// already settled downstream by the request type (chat vs responses on mantle)
// and by the existing Converse/Invoke/Messages selection on runtime.
type bedrockSurface struct {
	host   bedrockService
	reason bedrockSurfaceReason
}

// isMantle reports whether the attempt targets the Bedrock Mantle endpoint.
func (s bedrockSurface) isMantle() bool { return s.host == bedrockServiceMantle }

// bedrockARNResourceType returns the resource-type segment of an AWS ARN
// ("application-inference-profile" for
// "arn:aws:bedrock:us-east-1:123:application-inference-profile/abc12xyz"), or ""
// when the value is not an ARN. Both the bare prefix form Bifrost documents and
// the full form carrying a resource id parse to the same type.
func bedrockARNResourceType(arn string) string {
	if !strings.HasPrefix(arn, "arn:") {
		return ""
	}
	// arn:partition:service:region:account-id:resource-type[/:]resource-id
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 {
		return ""
	}
	resource := parts[5]
	if idx := strings.IndexAny(resource, "/:"); idx >= 0 {
		resource = resource[:idx]
	}
	return resource
}

// isApplicationInferenceProfileARN reports whether arn names an application
// inference profile, as opposed to a system-defined cross-region profile.
func isApplicationInferenceProfileARN(arn string) bool {
	return bedrockARNResourceType(arn) == bedrockApplicationInferenceProfileResource
}

// hasBedrockCrossRegionPrefix reports whether model carries a geographic or
// global inference-profile prefix. Any region prefix ("us-gov-west-1/…") is
// stripped first, since that is Bifrost's own routing syntax rather than part of
// the AWS identifier.
func hasBedrockCrossRegionPrefix(model string) bool {
	_, bare := parseBedrockRegionAndModel(model)
	for _, prefix := range bedrockCrossRegionPrefixes {
		if strings.HasPrefix(bare, prefix+".") {
			return true
		}
	}
	return false
}

// bedrockFoundationModelID strips a cross-region inference-profile prefix, leaving the
// foundation-model id the profile routes to ("global.anthropic.claude-sonnet-4-6" becomes
// "anthropic.claude-sonnet-4-6"). A region prefix is kept; any other id is returned as is.
func bedrockFoundationModelID(model string) string {
	region, bare := parseBedrockRegionAndModel(model)
	for _, prefix := range bedrockCrossRegionPrefixes {
		if foundation, ok := strings.CutPrefix(bare, prefix+"."); ok {
			if region != "" {
				return region + "/" + foundation
			}
			return foundation
		}
	}
	return model
}

// bedrockDatasheetAPIs returns the APIs the datasheet publishes for the model on
// each endpoint. Rows are provider-scoped, so the mantle row and the runtime row
// are separate lookups and either may be absent.
func bedrockDatasheetAPIs(ctx *schemas.BifrostContext, model string) (runtime, mantle []schemas.BedrockAPI) {
	canonical := schemas.ResolveCanonicalModel(ctx, model)
	return schemas.ResolveModelCaps(schemas.Bedrock, canonical).BedrockAPIs(),
		schemas.ResolveModelCaps(schemas.BedrockMantle, canonical).BedrockAPIs()
}

// resolveBedrockSurface picks the endpoint for one attempt.
//
// Mantle stays the default for the families the transition-phase divert covers;
// a request only leaves it when the identifier says it must. The checks run
// narrowest first, and every one of them fires only on a configuration that is
// broken today, which is what keeps existing setups byte-identical.
func resolveBedrockSurface(ctx *schemas.BifrostContext, key schemas.Key, model string) bedrockSurface {
	// An application inference profile is a bedrock-runtime construct: AWS
	// rejects it on the Responses and Chat Completions APIs on both endpoints,
	// so Converse is the only surface that can serve it. Alias-level ARNs take
	// precedence over the key-level default, which resolveBedrockARN already
	// handles. The id must look like a profile resource id: a deployment naming
	// a real model is not covered by the profile ARN, and diverting it would
	// break a configuration that works today.
	if isApplicationInferenceProfileARN(resolveBedrockARN(ctx, key)) && isAIPResourceID(model) {
		return bedrockSurface{host: bedrockServiceRuntime, reason: reasonApplicationProfile}
	}

	// Cross-region ids exist only on bedrock-runtime; mantle 404s them.
	if hasBedrockCrossRegionPrefix(model) {
		return bedrockSurface{host: bedrockServiceRuntime, reason: reasonCrossRegionIdentifier}
	}

	// The datasheet decides only when it names exactly one endpoint. Seventeen
	// models (Claude among them) carry rows under both providers, so "both" is
	// not a signal and falls through rather than guessing.
	runtimeAPIs, mantleAPIs := bedrockDatasheetAPIs(ctx, model)
	switch {
	case len(runtimeAPIs) > 0 && len(mantleAPIs) == 0:
		return bedrockSurface{host: bedrockServiceRuntime, reason: reasonDatasheetRuntimeOnly}
	case len(mantleAPIs) > 0 && len(runtimeAPIs) == 0:
		return bedrockSurface{host: bedrockServiceMantle, reason: reasonDatasheetMantleOnly}
	}

	// Otherwise today's family match, unchanged.
	if isMantleModel(ctx, model) {
		return bedrockSurface{host: bedrockServiceMantle, reason: reasonModelFamilyFallback}
	}
	return bedrockSurface{host: bedrockServiceRuntime, reason: reasonModelFamilyFallback}
}

// ResolveUseOpenAIEndpoints reports whether this key or alias routes Bedrock inference
// through the OpenAI-compatible endpoints instead of Converse. Opt-in, and an alias value
// wins over the key, mirroring ResolveUseAnthropicEndpoints.
//
// Opt-in rather than automatic because the two surfaces are not interchangeable. Converse
// carries Bedrock Guardrails, performanceConfig and requestMetadata, all of which the
// OpenAI-compatible endpoints accept and silently ignore, so diverting on Bifrost's own
// initiative could stop a guardrail being enforced with no error anywhere.
func ResolveUseOpenAIEndpoints(ctx *schemas.BifrostContext, key schemas.Key) bool {
	if ra := schemas.GetResolvedAlias(ctx); ra != nil && ra.Config != nil && ra.Config.UseOpenAIEndpoints != nil {
		return *ra.Config.UseOpenAIEndpoints
	}
	return key.UseOpenAIEndpoints != nil && *key.UseOpenAIEndpoints
}

// runtimeServesOpenAIAPI reports whether a runtime-bound request should use
// bedrock-runtime's OpenAI-compatible surface for the given wire API.
//
// What the opt-in buys: Converse holds no conversation state and has no
// previous_response_id, so it silently drops the reference. A stateful client sends only
// the new turn and the model never sees the rest; with tools that fails outright, since
// the tool result arrives with its toolUse left behind in state.
//
// The datasheet decides support when it publishes a runtime row; otherwise family
// detection, since AWS 404s every other family here ("doesn't support this API"). Support
// is a separate question from the flag: opting in never forces a surface the model cannot
// serve.
func runtimeServesOpenAIAPI(ctx *schemas.BifrostContext, key schemas.Key, surface bedrockSurface, model string, api schemas.BedrockAPI) bool {
	if !ResolveUseOpenAIEndpoints(ctx, key) {
		return false
	}
	// An application inference profile is Converse-only, so it must never divert.
	if surface.isMantle() || surface.reason == reasonApplicationProfile {
		return false
	}
	canonical := schemas.ResolveCanonicalModel(ctx, model)
	if apis := schemas.ResolveModelCaps(schemas.Bedrock, canonical).BedrockAPIs(); len(apis) > 0 {
		return slices.Contains(apis, api)
	}
	return schemas.IsOpenAIModelFamily(ctx, canonical) || schemas.IsGrokModel(canonical)
}

// resolveSurface resolves the surface and logs the deciding rule.
func (provider *BedrockProvider) resolveSurface(ctx *schemas.BifrostContext, key schemas.Key, model string) bedrockSurface {
	surface := resolveBedrockSurface(ctx, key, model)
	if provider.logger != nil {
		provider.logger.Debug("bedrock: model %q routed to %s (%s)", model, surface.host, surface.reason)
	}
	return surface
}

// SupportsCustomTools mirrors dispatch. Converse requires a toolSpec even for
// models that support freeform inputs on the OpenAI-compatible endpoints.
// CountTokens uses Converse for OpenAI models.
func (*BedrockProvider) SupportsCustomTools(ctx *schemas.BifrostContext, key schemas.Key, model string, requestType schemas.RequestType) bool {
	var api schemas.BedrockAPI
	switch requestType {
	case schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest:
		api = schemas.BedrockAPIChatCompletions
	case schemas.ResponsesRequest, schemas.ResponsesStreamRequest:
		api = schemas.BedrockAPIResponses
	default:
		return false
	}
	surface := resolveBedrockSurface(ctx, key, model)
	if surface.isMantle() {
		return !schemas.IsAnthropicModelFamily(ctx, model)
	}
	return runtimeServesOpenAIAPI(ctx, key, surface, model, api)
}

// SupportsResponsesNamespaceTools implements schemas.ResponsesNamespaceToolProvider.
// Only the Mantle OpenAI-compatible endpoint understands the Responses `namespace`
// tool type. Converse does not, and neither does the native Anthropic Messages
// surface Claude takes on Mantle, so core flattens namespaces for both.
//
// The surface is routing (identifier form, key ARN) and stays code; it decides what
// the wire can structurally carry, and the datasheet row can only narrow within
// that. Reads the surface directly rather than through routesToMantle to avoid a
// second debug log line per attempt.
func (provider *BedrockProvider) SupportsResponsesNamespaceTools(ctx *schemas.BifrostContext, key schemas.Key, model string) bool {
	surface := resolveBedrockSurface(ctx, key, model)
	// Converse has no namespace container, and neither does the Anthropic Messages
	// surface Claude takes on Mantle, so no datasheet row can enable them: a row
	// saying "supported" there would send the container to a wire that rejects it.
	if !surface.isMantle() || schemas.IsAnthropicModelFamily(ctx, model) {
		return false
	}
	// Mantle's OpenAI-compatible path accepts namespaces; a bedrock_mantle row may
	// still switch it off for a model that turns out not to.
	caps := schemas.ResolveModelCaps(schemas.BedrockMantle, schemas.ResolveCanonicalModel(ctx, model))
	return caps.SupportsNamespaceTools(true)
}

// routesToMantle resolves the surface and logs the deciding rule.
func (provider *BedrockProvider) routesToMantle(ctx *schemas.BifrostContext, key schemas.Key, model string) bool {
	return provider.resolveSurface(ctx, key, model).isMantle()
}
