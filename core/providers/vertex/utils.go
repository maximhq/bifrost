package vertex

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"unsafe"

	"github.com/tidwall/gjson"

	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
)

// resolveVertexProjectID returns the GCP project ID for the current attempt.
// Priority: alias-level VertexAliasCfg.ProjectID > key-level
// VertexKeyConfig.ProjectID. Per-alias override lets one Vertex credential
// span deployments across distinct GCP projects (e.g. Anthropic models in
// one project, Gemini in another).
func resolveVertexProjectID(ctx *schemas.BifrostContext, key schemas.Key) string {
	if ra := schemas.GetResolvedAlias(ctx); ra != nil && ra.Config != nil {
		// Shared top-level override (how project_id now arrives from JSON/UI).
		if ra.Config.ProjectID != nil {
			if v := ra.Config.ProjectID.GetValue(); v != "" {
				return v
			}
		}
		// Back-compat for Go-constructed VertexAliasCfg (e.g. tests); the JSON
		// path always populates the top-level field above.
		if ra.Config.VertexAliasCfg != nil && ra.Config.VertexAliasCfg.ProjectID != nil {
			if v := ra.Config.VertexAliasCfg.ProjectID.GetValue(); v != "" {
				return v
			}
		}
	}
	if key.VertexKeyConfig != nil {
		return key.VertexKeyConfig.ProjectID.GetValue()
	}
	return ""
}

// resolveVertexProjectNumber returns the GCP project number for the current
// attempt. Same precedence as resolveVertexProjectID.
func resolveVertexProjectNumber(ctx *schemas.BifrostContext, key schemas.Key) string {
	if ra := schemas.GetResolvedAlias(ctx); ra != nil && ra.Config != nil && ra.Config.VertexAliasCfg != nil && ra.Config.VertexAliasCfg.ProjectNumber != nil {
		if v := ra.Config.VertexAliasCfg.ProjectNumber.GetValue(); v != "" {
			return v
		}
	}
	if key.VertexKeyConfig != nil {
		return key.VertexKeyConfig.ProjectNumber.GetValue()
	}
	return ""
}

// resolveVertexRegion returns the Vertex region for the current attempt.
// Priority: alias-level AliasConfig.Region (top-level, shared with other
// providers) > key-level VertexKeyConfig.Region. Different Vertex model
// families publish in different regions (Anthropic on us-east5, Gemini on
// us-central1, …), so per-alias overrides let one credential reach all of
// them.
func resolveVertexRegion(ctx *schemas.BifrostContext, key schemas.Key) string {
	if ra := schemas.GetResolvedAlias(ctx); ra != nil && ra.Config != nil && ra.Config.Region != nil {
		if v := ra.Config.Region.GetValue(); v != "" {
			return v
		}
	}
	if key.VertexKeyConfig != nil {
		return key.VertexKeyConfig.Region.GetValue()
	}
	return ""
}

// resolveVertexForceSingleRegion reports whether Bifrost must use the configured
// region as-is and skip promoting multi-region-only models to a multi-region pool
// endpoint. Priority: per-alias VertexAliasCfg.ForceSingleRegion (when set) >
// key-level VertexKeyConfig.ForceSingleRegion. Used by provisioned-throughput
// customers who can serve multi-region-only models (e.g. Opus 4.7/4.8) from a
// single region.
func resolveVertexForceSingleRegion(ctx *schemas.BifrostContext, key schemas.Key) bool {
	if ra := schemas.GetResolvedAlias(ctx); ra != nil && ra.Config != nil && ra.Config.VertexAliasCfg != nil && ra.Config.VertexAliasCfg.ForceSingleRegion != nil {
		return *ra.Config.VertexAliasCfg.ForceSingleRegion
	}
	return key.VertexKeyConfig != nil && key.VertexKeyConfig.ForceSingleRegion
}

// isVertexMultiRegionEndpoint reports whether the Vertex location uses Google's
// partner-model multi-region pool endpoint host instead of the single-region host.
func isVertexMultiRegionEndpoint(region string) bool {
	return region == "us" || region == "eu"
}

var vertexRegionRe = regexp.MustCompile(`^[a-z0-9-]+$`)

// parseVertexResourceName matches a full resource name against shape ("" marks a caller-supplied segment) and returns its escaped segments.
func parseVertexResourceName(name, field string, shape ...string) ([]string, *schemas.BifrostError) {
	parts := strings.Split(name, "/")
	if len(parts) != len(shape) {
		return nil, providerUtils.NewBifrostBadRequestError(fmt.Sprintf("invalid %s: unexpected resource name", field))
	}
	for i, want := range shape {
		if want != "" {
			if parts[i] != want {
				return nil, providerUtils.NewBifrostBadRequestError(fmt.Sprintf("invalid %s: unexpected resource name", field))
			}
			continue
		}
		// The region also selects the API host, so it gets a stricter charset.
		if i > 0 && shape[i-1] == "locations" && !vertexRegionRe.MatchString(parts[i]) {
			return nil, providerUtils.NewBifrostBadRequestError(fmt.Sprintf("invalid %s: unexpected region", field))
		}
		escaped, bifrostErr := providerUtils.EscapeResourceID(parts[i], field)
		if bifrostErr != nil {
			return nil, bifrostErr
		}
		parts[i] = escaped
	}
	return parts, nil
}

// getVertexAPIHost returns the Vertex API host used for prediction requests.
// For multi-region pool locations (us/eu), returns the rep.googleapis.com host
// unconditionally. Use getVertexModelAwareAPIHost when model-level gating is needed.
func getVertexAPIHost(region string) string {
	if region == "global" {
		return "aiplatform.googleapis.com"
	}
	if isVertexMultiRegionEndpoint(region) {
		return fmt.Sprintf("aiplatform.%s.rep.googleapis.com", region)
	}
	return fmt.Sprintf("%s-aiplatform.googleapis.com", region)
}

// getVertexModelAwareAPIHost returns the Vertex API host for prediction requests,
// consulting the model catalog when the region is a standard single-region location.
//
// For multi-region pool locations ("us", "eu") the rep.googleapis.com host is
// always returned because it is the only valid host for those locations.
//
// For single-region locations (e.g. "us-central1"), models flagged with
// vertex_multi_region_only in the datasheet are automatically promoted to
// the corresponding multi-region pool endpoint — but only for US (us-*) and
// Europe (europe-*) regions that have multi-region pools. Other regions
// (asia-*, me-*, etc.) stay on the single-region host.
//
// When forceSingleRegion is set the promotion is skipped and the configured
// single-region host is used as-is (e.g. provisioned-throughput deployments).
func getVertexModelAwareAPIHost(region string, model string, forceSingleRegion bool, logger schemas.Logger) string {
	if region == "global" {
		return "aiplatform.googleapis.com"
	}
	if isVertexMultiRegionEndpoint(region) {
		// rep.googleapis.com is the only valid host for "us"/"eu" locations
		return fmt.Sprintf("aiplatform.%s.rep.googleapis.com", region)
	}
	// Single-region: promote to multi-region pool if the model requires it
	// and the region belongs to a pool that supports multi-region.
	if providerUtils.IsVertexMultiRegionOnlyModel(model) {
		if forceSingleRegion {
			if logger != nil {
				logger.Debug("[vertex] force_single_region set: keeping requested region %q for multi-region-only model %q; skipping multi-region pool promotion", region, model)
			}
			return fmt.Sprintf("%s-aiplatform.googleapis.com", region)
		}
		if pool, ok := vertexRegionToPool(region); ok {
			if logger != nil {
				logger.Debug("[vertex] promoting multi-region-only model %q from region %q to multi-region pool %q (host aiplatform.%s.rep.googleapis.com)", model, region, pool, pool)
			}
			return fmt.Sprintf("aiplatform.%s.rep.googleapis.com", pool)
		}
	}
	return fmt.Sprintf("%s-aiplatform.googleapis.com", region)
}

// vertexRegionToPool maps a single GCP region to its multi-region pool ("us" or "eu").
// Returns (pool, true) for regions that belong to a known pool, or ("", false)
// for regions that have no multi-region pool (asia-*, me-*, etc.).
func vertexRegionToPool(region string) (string, bool) {
	if strings.HasPrefix(region, "us-") {
		return "us", true
	}
	if strings.HasPrefix(region, "europe-") {
		return "eu", true
	}
	return "", false
}

func getVertexAPIBaseURL(region string, apiVersion string) string {
	return fmt.Sprintf("https://%s/%s", getVertexAPIHost(region), apiVersion)
}

// getVertexModelAwareAPIBaseURL is like getVertexAPIBaseURL but uses model-aware
// host selection for multi-region endpoints.
func getVertexModelAwareAPIBaseURL(region string, apiVersion string, model string, forceSingleRegion bool, logger schemas.Logger) string {
	return fmt.Sprintf("https://%s/%s", getVertexModelAwareAPIHost(region, model, forceSingleRegion, logger), apiVersion)
}

func getVertexProjectLocationURL(region string, apiVersion string, projectID string) string {
	return fmt.Sprintf("%s/projects/%s/locations/%s", getVertexAPIBaseURL(region, apiVersion), projectID, region)
}

func getVertexPublisherModelURL(region string, apiVersion string, projectID string, publisher string, model string, method string) string {
	return fmt.Sprintf("%s/publishers/%s/models/%s%s", getVertexProjectLocationURL(region, apiVersion, projectID), publisher, model, method)
}

// getVertexModelAwarePublisherModelURL is like getVertexPublisherModelURL but
// uses model-aware host selection. Use this for partner model (Anthropic, Mistral)
// inference endpoints that may need multi-region pool hosts.
// When a single-region is promoted to multi-region, both the host AND the
// locations/ path segment are updated to the pool region.
func getVertexModelAwarePublisherModelURL(region string, apiVersion string, projectID string, publisher string, model string, method string, forceSingleRegion bool, logger schemas.Logger) string {
	effectiveRegion := getVertexEffectiveRegion(region, model, forceSingleRegion)
	baseURL := fmt.Sprintf("https://%s/%s", getVertexModelAwareAPIHost(region, model, forceSingleRegion, logger), apiVersion)
	return fmt.Sprintf("%s/projects/%s/locations/%s/publishers/%s/models/%s%s", baseURL, projectID, effectiveRegion, publisher, model, method)
}

// getVertexEffectiveRegion returns the region to use in URL path segments.
// For multi-region locations it returns the region as-is. For single-region
// locations it returns the multi-region pool if the model is flagged, otherwise
// the original region. When forceSingleRegion is set the region is returned
// as-is (no pool promotion).
func getVertexEffectiveRegion(region string, model string, forceSingleRegion bool) string {
	if isVertexMultiRegionEndpoint(region) || region == "global" {
		return region
	}
	if !forceSingleRegion && providerUtils.IsVertexMultiRegionOnlyModel(model) {
		if pool, ok := vertexRegionToPool(region); ok {
			return pool
		}
	}
	return region
}

func getVertexEndpointURL(region string, apiVersion string, projectID string, endpoint string, method string) string {
	return fmt.Sprintf("%s/endpoints/%s%s", getVertexProjectLocationURL(region, apiVersion, projectID), endpoint, method)
}

// getCompleteURLForGeminiEndpoint constructs the complete URL for the Gemini endpoint, for both streaming and non-streaming requests
// for custom/fine-tuned models, it uses the projectNumber
// for gemini models, it uses the projectID
func getCompleteURLForGeminiEndpoint(deployment string, region string, projectID string, projectNumber string, method string) string {
	deployment = gemini.NormalizeModelName(deployment)
	if schemas.IsAllDigitsASCII(deployment) {
		// Custom/fine-tuned models use projectNumber
		return getVertexEndpointURL(region, "v1beta1", projectNumber, deployment, method)
	}

	// Gemini models use projectID
	return getVertexPublisherModelURL(region, "v1", projectID, "google", deployment, method)
}

// vertexPriorityModels lists model name prefixes that support Priority PayGo on Vertex.
// Source: https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/priority-paygo
var vertexPriorityModels = []string{
	"gemini-4-hydrogen",
	"gemini-4-carbon",
	"gemini-4-carbon-cyber-permissive",
	"gemini-4-argon",
	"gemini-4-argon-cyber-permissive",
	"gemini-3.8-flash-cyber",
	"gemini-3.8-flash",
	"gemini-3.7-flash",
	"gemini-3.6-flash",
	"gemini-3.5-flash-lite",
	"gemini-3.1-flash-lite-image",
	"gemini-3-pro-image",
	"gemini-nano-banana-2.1",
	"gemini-3.1-flash-image",
	"gemini-3.5-flash",
	"gemini-3.1-flash-lite",
	"gemini-3.1-pro-preview",
	"gemini-3-flash-preview",
	"gemini-2.5-pro",
	"gemini-2.5-flash",
	"gemini-2.5-flash-lite",
}

// vertexFlexModels lists model name prefixes that support Flex PayGo on Vertex.
// Source: https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/flex-paygo
var vertexFlexModels = []string{
	"gemini-3.8-flash-cyber",
	"gemini-3.8-flash",
	"gemini-3.7-flash",
	"gemini-3.6-flash",
	"gemini-3.5-flash-lite",
	"gemini-3.1-flash-lite-image",
	"gemini-3-pro-image",
	"gemini-3.1-flash-image",
	"gemini-3.5-flash",
	"gemini-3.1-flash-lite",
	"gemini-3.1-pro-preview",
	"gemini-3-flash-preview",
}

// isVertexModelSupportedForTier reports whether a model supports the given service tier.
// Prefers the datasheet's service_tiers list, falling back to the published model
// prefixes above. Custom/fine-tuned models (all-digits IDs) are passed through without
// restriction since their base model cannot be determined from the ID alone.
func isVertexModelSupportedForTier(model string, tier schemas.BifrostServiceTier) bool {
	if schemas.IsAllDigitsASCII(model) {
		return true
	}
	normalized := gemini.NormalizeModelName(model)
	caps := schemas.ResolveModelCaps(schemas.Vertex, normalized)
	return caps.ServiceTierSupported(tier, vertexTierPrefixMatch(normalized, tier))
}

// vertexTierPrefixMatch is the name-based fallback for tier support, from Google's
// published Priority/Flex PayGo model lists. Tiers Vertex does not offer are false.
func vertexTierPrefixMatch(normalized string, tier schemas.BifrostServiceTier) bool {
	var prefixes []string
	switch tier {
	case schemas.BifrostServiceTierPriority:
		prefixes = vertexPriorityModels
	case schemas.BifrostServiceTierFlex:
		prefixes = vertexFlexModels
	default:
		return false
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(normalized, prefix) {
			return true
		}
	}
	return false
}

// vertexServiceTierHeaderValue returns the value for the X-Vertex-AI-LLM-Shared-Request-Type header,
// or "" if no header should be set. Priority PayGo is served on the global and us/eu multi-region
// endpoints, Flex PayGo on global only; neither on a single region.
func vertexServiceTierHeaderValue(region string, model string, tier schemas.BifrostServiceTier) string {
	switch tier {
	case schemas.BifrostServiceTierPriority:
		if region != "global" && !isVertexMultiRegionEndpoint(region) {
			return ""
		}
	case schemas.BifrostServiceTierFlex:
		if region != "global" {
			return ""
		}
	default:
		return ""
	}
	if !isVertexModelSupportedForTier(model, tier) {
		return ""
	}
	return string(tier)
}

// vertexKeyUsesAPIKeyOnly reports whether key authenticates with an API key alone, with no service
// account or workload identity to mint the OAuth token that Model Garden listing requires.
func vertexKeyUsesAPIKeyOnly(key schemas.Key) bool {
	if key.Value.GetValue() == "" {
		return false
	}
	cfg := key.VertexKeyConfig
	return cfg == nil || (cfg.AuthCredentials.GetValue() == "" && !cfg.AWSWorkloadIdentity.IsSet())
}

// buildResponseFromConfig builds a list models response from configured deployments and allowedModels.
// This is used for API-key-only keys, which cannot list the Model Garden catalog.
func buildResponseFromConfig(deployments schemas.KeyAliases, allowedModels schemas.WhiteList, blacklistedModels schemas.BlackList) *schemas.BifrostListModelsResponse {
	response := &schemas.BifrostListModelsResponse{
		Data: make([]schemas.Model, 0),
	}

	if blacklistedModels.IsBlockAll() {
		return response
	}

	addedModelIDs := make(map[string]bool)

	restrictAllowed := allowedModels.IsRestricted()

	// First add models from deployments (filtered by allowedModels when set)
	for alias, deploymentValue := range deployments {
		if restrictAllowed && !allowedModels.Contains(alias) {
			continue
		}
		if blacklistedModels.IsBlocked(alias) {
			continue
		}
		modelID := string(schemas.Vertex) + "/" + alias
		if addedModelIDs[modelID] {
			continue
		}

		modelName := providerUtils.ToDisplayName(alias)
		modelEntry := schemas.Model{
			ID:    modelID,
			Name:  schemas.Ptr(modelName),
			Alias: schemas.Ptr(deploymentValue.ModelID),
		}

		response.Data = append(response.Data, modelEntry)
		addedModelIDs[modelID] = true
	}

	// Then add models from allowedModels that aren't already in deployments (only when restricted)
	if !restrictAllowed {
		return response
	}
	for _, allowedModel := range allowedModels {
		if schemas.IsRegexEntry(allowedModel) {
			continue
		}
		modelID := string(schemas.Vertex) + "/" + allowedModel
		if addedModelIDs[modelID] {
			continue
		}
		if blacklistedModels.IsBlocked(allowedModel) {
			continue
		}

		modelName := providerUtils.ToDisplayName(allowedModel)
		modelEntry := schemas.Model{
			ID:   modelID,
			Name: schemas.Ptr(modelName),
		}

		response.Data = append(response.Data, modelEntry)
		addedModelIDs[modelID] = true
	}

	return response
}

// extractModelIDFromName extracts the model ID from a full resource name.
// Format: "publishers/google/models/gemini-1.5-pro" -> "gemini-1.5-pro"
func extractModelIDFromName(name string) string {
	parts := strings.Split(name, "/")
	if len(parts) >= 4 && parts[2] == "models" {
		return parts[3]
	}
	// Fallback: return last segment
	if len(parts) > 0 {
		return parts[len(parts)-1]
	}
	return ""
}

// isAnthropicPassthroughPath reports whether a Vertex passthrough path targets an Anthropic
// model. Anthropic on Vertex is served from the anthropic publisher via :rawPredict /
// :streamRawPredict, whose payloads are Anthropic Messages shapes — not Gemini ones — so usage
// must be parsed by the Anthropic parsers.
func isAnthropicPassthroughPath(path string) bool {
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		path = path[:idx]
	}
	return strings.Contains(strings.ToLower(path), "/publishers/anthropic/")
}

// isMistralPassthroughPath reports whether a Vertex passthrough path targets a Mistral model.
// Mistral on Vertex serves OpenAI chat-completion shapes via :rawPredict / :streamRawPredict,
// so usage must be parsed by the OpenAI parsers.
func isMistralPassthroughPath(path string) bool {
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		path = path[:idx]
	}
	return strings.Contains(strings.ToLower(path), "/publishers/mistralai/")
}

// isOpenAICompatPassthroughPath reports whether a Vertex passthrough path targets an
// OpenAI-compatible endpoint. Vertex serves MaaS partner models (Llama, Grok, Qwen, DeepSeek,
// gpt-oss) from /endpoints/openapi/*, and Muse and GPT-6 from the meta and openai publishers'
// Responses API at /publishers/{meta,openai}/v1/*. All speak OpenAI shapes, so usage must be
// parsed by the OpenAI parsers rather than the Gemini ones.
func isOpenAICompatPassthroughPath(path string) bool {
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		path = path[:idx]
	}
	path = strings.ToLower(path)
	return strings.Contains(path, "/endpoints/openapi/") ||
		strings.Contains(path, "/publishers/meta/v1/") ||
		strings.Contains(path, "/publishers/openai/v1/")
}

// isPublisherOpenAIPassthroughPath reports whether a Vertex passthrough path targets a publisher's
// OpenAI-compatible API (/publishers/{openai|meta}/v1/responses), which speaks OpenAI Responses shapes.
func isPublisherOpenAIPassthroughPath(path string) bool {
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		path = path[:idx]
	}
	path = strings.ToLower(path)
	idx := strings.Index(path, "/publishers/")
	if idx < 0 {
		return false
	}
	rest := path[idx+len("/publishers/"):]
	slash := strings.IndexByte(rest, '/')
	return slash > 0 && strings.HasPrefix(rest[slash:], "/v1/")
}

// vertexPassthroughStreamBody returns the body to send upstream for a streamed Vertex passthrough
// call, with stream_options.include_usage asked for where the partner surface reports usage only when
// asked. The typed routes always ask on these surfaces (see ChatCompletionStream), so the passthrough
// route gets the same metering:
//   - the OpenAI-compatible MaaS endpoint (/endpoints/openapi/chat/completions and /completions),
//     by the same route rule as OpenAI; the publishers' /v1/responses API reports usage on its own;
//   - the Mistral publisher (:streamRawPredict and :rawPredict) when the body is a chat
//     (it has "messages"), the body the typed route sends there.
//
// Anthropic and Gemini paths report usage without asking and are returned unchanged, as is any
// non-POST. The method and path are checked before the body is read. changed reports whether the
// body differs from the input; the input slice is never modified.
func vertexPassthroughStreamBody(method, path string, body []byte) (updated []byte, changed bool) {
	if !strings.EqualFold(method, "POST") || len(body) == 0 {
		return body, false
	}
	switch PassthroughWireFormat(path) {
	case schemas.OpenAI:
		return openai.EnsurePassthroughStreamUsage(method, path, body)
	case schemas.Mistral:
		if idx := strings.IndexByte(path, '?'); idx >= 0 {
			path = path[:idx]
		}
		if !strings.HasSuffix(path, ":streamRawPredict") && !strings.HasSuffix(path, ":rawPredict") {
			return body, false
		}
		// Usage is decided first; only then is a top-level messages array looked for.
		if !openai.ChatStreamUsageMissing(body) || !topLevelArray(body, "messages") {
			return body, false
		}
		return openai.AddChatStreamUsage(body)
	}
	return body, false
}

// topLevelArray reports whether body's top-level field key is an array, following the last
// occurrence of a repeated field as JSON decoders do. It walks the fields in place: no allocation.
func topLevelArray(body []byte, key string) bool {
	found := false
	gjson.Parse(unsafe.String(unsafe.SliceData(body), len(body))).ForEach(func(name, value gjson.Result) bool {
		if name.Str == key {
			found = value.IsArray()
		}
		return true
	})
	return found
}

// PassthroughWireFormat reports which provider's wire shape a Vertex passthrough path speaks:
// Anthropic for /publishers/anthropic/, Mistral (OpenAI chat shapes) for /publishers/mistralai/,
// OpenAI for the /endpoints/openapi/ MaaS endpoint and the meta and openai publishers' /v1/ API,
// and Gemini for everything else. Usage extraction and passthrough log parsing both dispatch on this.
func PassthroughWireFormat(path string) schemas.ModelProvider {
	switch {
	case isAnthropicPassthroughPath(path):
		return schemas.Anthropic
	case isMistralPassthroughPath(path):
		return schemas.Mistral
	case isOpenAICompatPassthroughPath(path), isPublisherOpenAIPassthroughPath(path):
		return schemas.OpenAI
	}
	return schemas.Gemini
}

var (
	vertexBodyProjectsLit = []byte("projects/")
	vertexLocationsLit    = []byte("/locations/")
	vertexShortModelLit   = []byte(`"models/`)
)

// vertexPassthroughResourceFields are the top-level body fields the google-genai SDK fills with the client's
// project and location. Only these are rewritten; prompt text and every other field pass through untouched.
var vertexPassthroughResourceFields = []string{"model", "cachedContent", "operationName"}

// rewritePassthroughBody points a JSON passthrough body at the key's project and region: the project and
// location segments of vertexPassthroughResourceFields are replaced and a short-form "models/X" is expanded
// to a full resource path. Returns the original slice with changed=false when there is nothing to rewrite.
func rewritePassthroughBody(body []byte, projectID, region string) (out []byte, changed bool) {
	out = body
	if !bytes.Contains(body, vertexBodyProjectsLit) && !bytes.Contains(body, vertexLocationsLit) && !bytes.Contains(body, vertexShortModelLit) {
		return out, false
	}
	for _, field := range vertexPassthroughResourceFields {
		value := providerUtils.GetJSONField(out, field)
		if value.Type != gjson.String {
			continue
		}
		name := vertexBodyProjectsRe.ReplaceAllString(value.Str, "${1}projects/"+projectID)
		name = vertexLocationsPathRe.ReplaceAllString(name, "/locations/"+region)
		if strings.HasPrefix(name, "models/") && strings.Count(name, "/") == 1 {
			name = "projects/" + projectID + "/locations/" + region + "/publishers/google/" + name
		}
		if name == value.Str {
			continue
		}
		if rewritten, err := providerUtils.SetJSONField(out, field, name); err == nil {
			out, changed = rewritten, true
		}
	}
	return out, changed
}
