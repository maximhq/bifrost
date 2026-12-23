package bedrockmantle

import (
	"maps"
	"regexp"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/bedrock"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
)

// awsRegionRegex matches valid AWS region identifiers (e.g. "us-east-1", "eu-north-1", "us-gov-east-1").
// (?:-[a-z]+)+ allows multi-segment directional parts so GovCloud regions (us-gov-east-1) are
// recognised alongside standard single-segment ones (eu-north-1, ap-southeast-2).
var awsRegionRegex = regexp.MustCompile(`^[a-z]{2,3}(?:-[a-z]+)+-\d+$`)

// addAnthropicHeaders returns a copy of the given extra headers with the native-Anthropic
// mantle anthropic-version header added. It clones the input first so it never mutates the
// shared networkConfig.ExtraHeaders map (which would leak anthropic-version onto the
// OpenAI-compatible requests and race across concurrent requests).
func addAnthropicHeaders(headers map[string]schemas.SecretVar) map[string]schemas.SecretVar {
	out := maps.Clone(headers)
	if out == nil {
		out = make(map[string]schemas.SecretVar, 1)
	}
	out["anthropic-version"] = *schemas.NewSecretVar(mantleAnthropicVersion)
	return out
}

// resolveProjectID returns the Bedrock project configured for this attempt, or "" when none is set
// (AWS then routes to the account's default project). The value is sent as the OpenAI-Project or
// anthropic-workspace-id header depending on the request surface.
// Priority: per-alias AliasConfig.ProjectID > key-level BedrockMantleKeyConfig.ProjectID. The
// per-alias override lets one credential scope different aliased models to different projects.
func resolveProjectID(ctx *schemas.BifrostContext, key schemas.Key) string {
	if ra := schemas.GetResolvedAlias(ctx); ra != nil && ra.Config != nil && ra.Config.ProjectID != nil {
		if v := ra.Config.ProjectID.GetValue(); v != "" {
			return v
		}
	}
	if key.BedrockMantleKeyConfig != nil && key.BedrockMantleKeyConfig.ProjectID != nil {
		return key.BedrockMantleKeyConfig.ProjectID.GetValue()
	}
	return ""
}

// parseBedrockRegionAndModel splits a model string that optionally carries an AWS region prefix
// into its region and bare model ID components.
// If no region prefix is present the returned region is empty and bareModel equals model.
func parseBedrockRegionAndModel(model string) (region, bareModel string) {
	if idx := strings.IndexByte(model, '/'); idx > 0 {
		prefix := model[:idx]
		if awsRegionRegex.MatchString(prefix) {
			return prefix, model[idx+1:]
		}
	}
	return "", model
}

// resolveRegion returns the AWS region to use for a request.
// Priority: model-string region prefix > alias-level Region > key-level
// BedrockMantleKeyConfig.Region > defaultMantleRegion. The model-string prefix
// stays highest since it's the most explicit signal — when an admin types a
// region into their model ID they expect that to win.
func (provider *BedrockMantleProvider) resolveRegion(ctx *schemas.BifrostContext, key schemas.Key, model string) string {
	region := ""
	explicit := false
	if r, _ := parseBedrockRegionAndModel(model); r != "" {
		region = r
		explicit = true
	} else if ra := schemas.GetResolvedAlias(ctx); ra != nil && ra.Config != nil && ra.Config.Region != nil {
		if v := ra.Config.Region.GetValue(); v != "" {
			region = v
			explicit = true
		}
	}
	if region == "" {
		if key.BedrockMantleKeyConfig != nil && key.BedrockMantleKeyConfig.Region != nil && key.BedrockMantleKeyConfig.Region.GetValue() != "" {
			region = key.BedrockMantleKeyConfig.Region.GetValue()
			explicit = true
		} else {
			region = defaultMantleRegion
		}
	}
	// Stamp the resolved region on ctx so the pricing path resolves the same
	// region the request went to. An explicitly configured default region
	// (us-east-1) is still stamped: the request was made with an explicit
	// region, so the pricing lookup must use the same regional row. Default-
	// region requests left unstamped (no explicit source) keep the bare
	// lookup exactly as before. A stale stamp from an earlier resolve on the
	// same context is cleared for the default region so a non-default run
	// cannot leak into a later default-region one.
	if ctx != nil {
		if explicit || region != defaultMantleRegion {
			ctx.SetValue(schemas.BifrostContextKeyBedrockRegion, region)
		} else {
			ctx.ClearValue(schemas.BifrostContextKeyBedrockRegion)
		}
	}
	return region
}

// dsmlChunkDecoder decodes a chat stream chunk and runs it through f; nil when f is nil.
func dsmlChunkDecoder(f *bedrock.DSMLStreamFilter) func([]byte, *schemas.BifrostChatResponse, []byte, bool, bool) (interface{}, interface{}, *schemas.BifrostError) {
	if f == nil {
		return nil
	}
	return func(body []byte, resp *schemas.BifrostChatResponse, _ []byte, _, _ bool) (interface{}, interface{}, *schemas.BifrostError) {
		if err := sonic.Unmarshal(body, resp); err != nil {
			return nil, nil, providerUtils.NewBifrostOperationError("failed to parse stream response", err)
		}
		f.FilterChatChunk(resp)
		return nil, nil, nil
	}
}
