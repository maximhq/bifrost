package bedrock

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"mime"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/cespare/xxhash/v2"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	openai "github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
)

// AWSRegionRegex matches valid AWS region identifiers (e.g. "us-east-1", "eu-north-1", "us-gov-east-1").
// (?:-[a-z]+)+ allows multi-segment directional parts so GovCloud regions (us-gov-east-1) are
// recognised alongside standard single-segment ones (eu-north-1, ap-southeast-2).
var (
	AWSRegionRegex                 = regexp.MustCompile(`^[a-z]{2,3}(?:-[a-z]+)+-\d+$`)
	bedrockUnsafeToolNameCharRegex = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
)

// bedrockUnsafeToolUseIDCharRegex matches characters outside Bedrock's toolUseId charset
// (^[a-zA-Z0-9_.:-]+$), which is wider than the tool-name charset above.
var bedrockUnsafeToolUseIDCharRegex = regexp.MustCompile(`[^A-Za-z0-9_.:-]+`)

// bedrockToolNameAliasKey stores Bedrock wire-name aliases on the request context.
type bedrockToolNameAliasKey struct{}

// resolveMantleProjectID returns the Bedrock project configured for the mantle sub-surface of the
// Bedrock provider, or "" when none is set (AWS then routes to the account's default project).
// Priority: per-alias AliasConfig.ProjectID > key-level BedrockKeyConfig.ProjectID. The per-alias
// override lets one Bedrock credential scope different aliased models to different projects.
func resolveMantleProjectID(ctx *schemas.BifrostContext, key schemas.Key) string {
	if ra := schemas.GetResolvedAlias(ctx); ra != nil && ra.Config != nil && ra.Config.ProjectID != nil {
		if v := ra.Config.ProjectID.GetValue(); v != "" {
			return v
		}
	}
	if key.BedrockKeyConfig != nil && key.BedrockKeyConfig.ProjectID != nil {
		return key.BedrockKeyConfig.ProjectID.GetValue()
	}
	return ""
}

// parseBedrockRegionAndModel splits a model string that optionally carries an AWS region prefix
// into its region and bare model ID components.
// If no region prefix is present the returned region is empty and bareModel equals model.
func parseBedrockRegionAndModel(model string) (region, bareModel string) {
	if idx := strings.IndexByte(model, '/'); idx > 0 {
		prefix := model[:idx]
		if AWSRegionRegex.MatchString(prefix) {
			return prefix, model[idx+1:]
		}
	}
	return "", model
}

// resolveBedrockRegion returns the AWS region to use for a request.
// Priority: model-string region prefix > alias-level Region > key-level
// BedrockKeyConfig.Region > DefaultBedrockRegion. The model-string prefix
// stays highest since it's the most explicit signal — when an admin types a
// region into their model ID they expect that to win.
// The resolved region is stamped on ctx (BifrostContextKeyBedrockRegion) for
// non-default regions so the pricing path prices the same region the request
// actually went to — without it, a GovCloud request would price against the
// US rate card. Default-region requests are left unstamped.
func resolveBedrockRegion(ctx *schemas.BifrostContext, key schemas.Key, model string) string {
	region := DefaultBedrockRegion
	explicit := false
	if modelRegion, _ := parseBedrockRegionAndModel(model); modelRegion != "" {
		region = modelRegion
		explicit = true
	} else if ra := schemas.GetResolvedAlias(ctx); ra != nil && ra.Config != nil && ra.Config.Region != nil {
		if v := ra.Config.Region.GetValue(); v != "" {
			region = v
			explicit = true
		} else if key.BedrockKeyConfig != nil && key.BedrockKeyConfig.Region != nil && key.BedrockKeyConfig.Region.GetValue() != "" {
			region = key.BedrockKeyConfig.Region.GetValue()
			explicit = true
		}
	} else if key.BedrockKeyConfig != nil && key.BedrockKeyConfig.Region != nil && key.BedrockKeyConfig.Region.GetValue() != "" {
		region = key.BedrockKeyConfig.Region.GetValue()
		explicit = true
	}
	// Stamp the resolved region on ctx so the pricing path resolves the same
	// region the request went to. An explicitly configured default region
	// (us-east-1) is still stamped: the request was made with an explicit
	// region, so the pricing lookup must use the same regional row. Default-
	// region requests left unstamped (no explicit source) keep the bare lookup
	// exactly as before. A stale stamp from an earlier resolve on the same
	// context is cleared for the default region so a non-default run cannot
	// leak into a later default-region one.
	if ctx != nil {
		if explicit || region != DefaultBedrockRegion {
			ctx.SetValue(schemas.BifrostContextKeyBedrockRegion, region)
		} else {
			ctx.ClearValue(schemas.BifrostContextKeyBedrockRegion)
		}
	}
	return region
}

// awsPartitionForRegion returns the ARN partition a region belongs to. AWS defines
// exactly three: "aws", "aws-cn" (China) and "aws-us-gov" (GovCloud US) -- see
// https://docs.aws.amazon.com/IAM/latest/UserGuide/reference-arns.html. Defaulting
// to "aws" for everything would build an ARN that is well-formed but wrong in the
// two partitions where it matters, and the failure would only surface at runtime.
func awsPartitionForRegion(region string) string {
	switch {
	case strings.HasPrefix(region, "us-gov-"):
		return "aws-us-gov"
	case strings.HasPrefix(region, "cn-"):
		return "aws-cn"
	default:
		return "aws"
	}
}

// resolveBedrockHost returns the host to dial for an AWS endpoint service: the configured VPC
// endpoint override when set, otherwise the public regional host built from the region. The
// returned value is a bare host, so callers keep ownership of the scheme and path — including
// the bucket prefix S3's virtual-hosted URLs carry.
func resolveBedrockHost(endpoints *schemas.BedrockEndpoints, service bedrockService, region string) string {
	return resolveBedrockHostWithRuntimeDefault(endpoints, service, region, "")
}

// resolveBedrockHostWithRuntimeDefault is resolveBedrockHost with a provider-wide host for the
// bedrock-runtime service, taken from network_config.base_url. Precedence for bedrock-runtime is
// the per-key endpoints.runtime override, then runtimeDefault, then the public regional host.
// The other services ignore runtimeDefault: one base URL cannot serve the control plane, mantle,
// agent-runtime and S3 as well, so those keep their per-key overrides or public hosts.
func resolveBedrockHostWithRuntimeDefault(endpoints *schemas.BedrockEndpoints, service bedrockService, region, runtimeDefault string) string {
	if endpoints != nil {
		var override *schemas.SecretVar
		switch service {
		case bedrockServiceRuntime:
			override = endpoints.Runtime
		case bedrockServiceControlPlane:
			override = endpoints.ControlPlane
		case bedrockServiceMantle:
			override = endpoints.Mantle
		case bedrockServiceAgentRuntime:
			override = endpoints.AgentRuntime
		case bedrockServiceS3:
			override = endpoints.S3
		}
		if host := schemas.NormalizeEndpointHost(override); host != "" {
			return host
		}
	}
	if service == bedrockServiceRuntime && runtimeDefault != "" {
		return runtimeDefault
	}
	// Mantle is the odd one out: its public host lives under api.aws, not amazonaws.com.
	if service == bedrockServiceMantle {
		return fmt.Sprintf("%s.%s.api.aws", service, region)
	}
	return fmt.Sprintf("%s.%s.amazonaws.com", service, region)
}

// serviceHost resolves the host for an AWS endpoint service, applying network_config.base_url as
// the provider-wide bedrock-runtime host when the key carries no endpoints.runtime override.
func (provider *BedrockProvider) serviceHost(endpoints *schemas.BedrockEndpoints, service bedrockService, region string) string {
	return resolveBedrockHostWithRuntimeDefault(endpoints, service, region, provider.runtimeHost)
}

// bedrockEndpoints returns the endpoint overrides on a key config, tolerating a nil config so
// callers on the API-key auth path (where BedrockKeyConfig may be absent) need no guard.
func bedrockEndpoints(cfg *schemas.BedrockKeyConfig) *schemas.BedrockEndpoints {
	if cfg == nil {
		return nil
	}
	return cfg.Endpoints
}

// resolveBedrockARN returns the inference-profile / resource ARN prepended
// to the Bedrock URL path. Priority: alias-level BedrockAliasCfg
// InferenceProfileARN > key-level BedrockKeyConfig.ARN. Returns empty when
// neither is set, in which case getModelPathAndRegion emits the bare model
// path.
func resolveBedrockARN(ctx *schemas.BifrostContext, key schemas.Key) string {
	if ra := schemas.GetResolvedAlias(ctx); ra != nil && ra.Config != nil && ra.Config.BedrockAliasCfg != nil && ra.Config.BedrockAliasCfg.InferenceProfileARN != nil {
		if v := ra.Config.BedrockAliasCfg.InferenceProfileARN.GetValue(); v != "" {
			return v
		}
	}
	if key.BedrockKeyConfig != nil && key.BedrockKeyConfig.ARN != nil {
		return key.BedrockKeyConfig.ARN.GetValue()
	}
	return ""
}

// resolveBedrockBatchModelID returns the modelId for CreateModelInvocationJob.
// It joins the configured ARN prefix as getModelPathAndRegion does, because the
// batch API rejects a bare inference profile ID as an invalid model identifier,
// but sends a model that is already an ARN as is.
func resolveBedrockBatchModelID(ctx *schemas.BifrostContext, key schemas.Key, model *string) *string {
	arn := resolveBedrockARN(ctx, key)
	if arn == "" || strings.HasPrefix(*model, "arn:") {
		return model
	}
	_, bareModel := parseBedrockRegionAndModel(*model)
	modelID := arn + "/" + bareModel
	return &modelID
}

var (
	invalidCharRegex = regexp.MustCompile(`[^a-zA-Z0-9\s\-\(\)\[\]]`)
	multiSpaceRegex  = regexp.MustCompile(`\s{2,}`)

	// bedrockFinishReasonToBifrost maps Bedrock Converse API stop reasons to Bifrost format.
	// Unmappable reasons (e.g. guardrail_intervened) are passed through as-is.
	bedrockFinishReasonToBifrost = map[string]string{
		"end_turn":         "stop",
		"max_tokens":       "length",
		"stop_sequence":    "stop",
		"tool_use":         "tool_calls",
		"content_filtered": "content_filter",
	}

	// bifrostToBedrockStopReason is the reverse of bedrockFinishReasonToBifrost.
	bifrostToBedrockStopReason = map[string]string{
		"stop":           "end_turn",
		"length":         "max_tokens",
		"tool_calls":     "tool_use",
		"content_filter": "content_filtered",
		"refusal":        "content_filtered", // Anthropic refusal; not a valid Converse stopReason
	}
)

// Bifrost-format stop reasons (post-convertBedrockStopReason) that map to a
// content-filtered outcome: "content_filtered" is remapped to "content_filter",
// while "guardrail_intervened" has no Bifrost equivalent and passes through as-is.
const (
	bedrockStopReasonContentFilter       = "content_filter"
	bedrockStopReasonGuardrailIntervened = "guardrail_intervened"
)

// convertBedrockStopReason converts a Bedrock stop reason to Bifrost format.
func convertBedrockStopReason(stopReason string) string {
	if reason, ok := bedrockFinishReasonToBifrost[stopReason]; ok {
		return reason
	}
	return stopReason
}

// bedrockStopReasonFromIncompleteDetails maps a Responses incomplete reason to the
// Converse stop reason, for terminal events that carry no explicit stop reason. ok is
// false for a reason with no Converse equivalent, which must not reach messageStop.
func bedrockStopReasonFromIncompleteDetails(details *schemas.ResponsesResponseIncompleteDetails) (reason string, ok bool) {
	switch details.Reason {
	case schemas.ResponsesResponseIncompleteReasonMaxOutputTokens:
		return "max_tokens", true
	case schemas.ResponsesResponseIncompleteReasonContentFilter:
		return "content_filtered", true
	}
	return "", false
}

// convertBifrostToBedrockStopReason converts a Bifrost stop reason back to Bedrock format.
func convertBifrostToBedrockStopReason(bifrostReason string) string {
	if reason, ok := bifrostToBedrockStopReason[bifrostReason]; ok {
		return reason
	}
	return bifrostReason
}

// mapBifrostServiceTierToBedrock maps a BifrostServiceTier to a BedrockServiceTierType.
func mapBifrostServiceTierToBedrock(tier schemas.BifrostServiceTier) BedrockServiceTierType {
	switch tier {
	case schemas.BifrostServiceTierPriority:
		return BedrockServiceTierTypePriority
	case schemas.BifrostServiceTierFlex:
		return BedrockServiceTierTypeFlex
	case schemas.BifrostServiceTierDefault, schemas.BifrostServiceTierAuto:
		return BedrockServiceTierTypeDefault
	default:
		return BedrockServiceTierType(tier)
	}
}

// bedrockServiceTierForModel returns a non-default tier only when the model
// catalog explicitly advertises it. Omitting default/auto selects Bedrock's
// Standard tier without requiring capability metadata for every model.
func bedrockServiceTierForModel(caps schemas.ModelCaps, tier *schemas.BifrostServiceTier) *BedrockServiceTier {
	if tier == nil || *tier == schemas.BifrostServiceTierDefault || *tier == schemas.BifrostServiceTierAuto {
		return nil
	}
	if !caps.ServiceTierSupported(*tier, false) {
		return nil
	}
	return &BedrockServiceTier{Type: mapBifrostServiceTierToBedrock(*tier)}
}

// mapBedrockServiceTierToBifrost maps a BedrockServiceTierType to a BifrostServiceTier.
// "reserved" maps to priority as it represents pre-purchased priority capacity.
func mapBedrockServiceTierToBifrost(tier BedrockServiceTierType) schemas.BifrostServiceTier {
	switch tier {
	case BedrockServiceTierTypePriority:
		return schemas.BifrostServiceTierPriority
	case BedrockServiceTierTypeFlex:
		return schemas.BifrostServiceTierFlex
	case BedrockServiceTierTypeDefault:
		return schemas.BifrostServiceTierDefault
	default:
		return schemas.BifrostServiceTier(tier)
	}
}

// normalizeBedrockFilename normalizes a filename to meet Bedrock's requirements:
// - Only alphanumeric characters, whitespace, hyphens, parentheses, and square brackets
// - No more than one consecutive whitespace character
// - Trims leading and trailing whitespace and limits names to 200 characters
func normalizeBedrockFilename(filename string) string {
	if filename == "" {
		return "document"
	}

	// Replace invalid characters with an allowed hyphen.
	normalized := invalidCharRegex.ReplaceAllString(filename, "-")

	// Replace multiple consecutive whitespace with a single space
	normalized = multiSpaceRegex.ReplaceAllString(normalized, " ")

	// Trim leading and trailing whitespace
	normalized = strings.TrimSpace(normalized)

	// If the result is empty after normalization, return a default name
	if normalized == "" {
		return "document"
	}

	if len(normalized) > bedrockMaxDocumentNameLen {
		normalized = strings.TrimSpace(normalized[:bedrockMaxDocumentNameLen])
	}
	return normalized
}

// bedrockMaxDocumentNameLen is the Converse API's limit on
// DocumentBlock.name. Suffixes must fit inside it, so the base name is
// trimmed before a suffix is appended.
const bedrockMaxDocumentNameLen = 200

// bedrockDocNamer assigns unique document names within a single Bedrock
// request: the Converse API rejects duplicate document names, so untitled
// documents (which all normalize to the same default) get numbered suffixes.
type bedrockDocNamer struct {
	used map[string]int
}

func newBedrockDocNamer() *bedrockDocNamer {
	return &bedrockDocNamer{used: make(map[string]int)}
}

// name returns the normalized filename, or the default "document", made
// unique within the request ("document", "document-2", "document-3", ...).
// Emitted names are tracked, so a later explicit "document-2" cannot
// collide with a generated one.
func (n *bedrockDocNamer) name(filename string) string {
	base := normalizeBedrockFilename(filename)
	if n.used[base] == 0 {
		n.used[base] = 1
		return base
	}
	for count := n.used[base] + 1; ; count++ {
		suffix := fmt.Sprintf("-%d", count)
		trimmed := base
		if len(trimmed)+len(suffix) > bedrockMaxDocumentNameLen {
			trimmed = strings.TrimRight(trimmed[:bedrockMaxDocumentNameLen-len(suffix)], " ")
		}
		candidate := trimmed + suffix
		if _, taken := n.used[candidate]; taken {
			continue
		}
		n.used[base] = count
		n.used[candidate] = 1
		return candidate
	}
}

func normalizeBedrockDocumentType(fileType string) string {
	fileType = strings.ToLower(strings.TrimSpace(fileType))
	if mediaType, _, err := mime.ParseMediaType(fileType); err == nil {
		fileType = mediaType
	} else if idx := strings.Index(fileType, ";"); idx >= 0 {
		fileType = strings.TrimSpace(fileType[:idx])
	}
	return strings.TrimPrefix(fileType, ".")
}

// bedrockDocumentFormat maps a MIME type or bare file extension to a Bedrock Converse
// document format. Media type parameters (e.g. "; charset=utf-8") are ignored. ok is
// false when the input maps to no format Bedrock supports, so callers can fall through
// to the next available hint.
func bedrockDocumentFormat(fileType string) (format string, isText bool, ok bool) {
	fileType = normalizeBedrockDocumentType(fileType)

	switch fileType {
	case "text/plain", "txt":
		return "txt", true, true
	case "text/markdown", "md":
		return "md", true, true
	case "text/html", "html", "htm":
		return "html", true, true
	case "text/csv", "csv":
		return "csv", true, true
	case "application/msword", "doc":
		return "doc", false, true
	case "application/vnd.ms-excel", "xls":
		return "xls", false, true
	}

	switch {
	case strings.Contains(fileType, "wordprocessingml") || fileType == "docx":
		return "docx", false, true
	case strings.Contains(fileType, "spreadsheetml") || fileType == "xlsx":
		return "xlsx", false, true
	case strings.Contains(fileType, "pdf"):
		return "pdf", false, true
	case strings.HasPrefix(fileType, "text/"):
		return "txt", true, true
	}

	return "", false, false
}

func isOpaqueBedrockDocumentType(fileType string) bool {
	switch normalizeBedrockDocumentType(fileType) {
	case "", "application/octet-stream", "binary/octet-stream", "octet-stream":
		return true
	default:
		return false
	}
}

type bedrockDocumentSourceRequirement uint8

const (
	bedrockDocumentSourceRequired bedrockDocumentSourceRequirement = iota
	// Chat file blocks can carry a provider-native file ID without inline data.
	// Preserve the historical document placeholder for that path until Bedrock
	// has a native representation for the ID.
	bedrockDocumentSourceOptional
)

// materializeBedrockDocument converts Bifrost's canonical file fields into the
// document shape required by Bedrock Converse. All callers use this
// boundary so chat files, Responses files, and tool-result files share format
// inference, data-URL parsing, and bounded URL fetching behavior.
func materializeBedrockDocument(
	ctx context.Context,
	model string,
	fileData *string,
	fileURL *string,
	filename *string,
	fileType *string,
	fileContent json.RawMessage,
	citations *schemas.Citations,
	sourceRequirement bedrockDocumentSourceRequirement,
) (*BedrockDocumentSource, error) {
	document := &BedrockDocumentSource{
		Name:   "document",
		Format: "pdf",
		Source: &BedrockDocumentSourceData{},
	}
	if citations != nil && citations.Enabled != nil {
		document.Citations = &BedrockCitationsConfig{Enabled: *citations.Enabled}
	}
	if filename != nil {
		document.Name = normalizeBedrockFilename(*filename)
	}

	if len(fileContent) > 0 {
		if (fileData != nil && *fileData != "") || (fileURL != nil && *fileURL != "") {
			return nil, providerUtils.InvalidRequestErrorf("document file_content cannot be combined with file_data or file_url")
		}
		if document.Citations == nil || !document.Citations.Enabled {
			return nil, providerUtils.InvalidRequestErrorf("Bedrock custom document file_content requires citations.enabled=true")
		}
		content := bytes.TrimSpace(fileContent)
		if len(content) > 0 && content[0] == '"' {
			var text string
			if err := sonic.Unmarshal(content, &text); err != nil {
				return nil, providerUtils.InvalidRequestErrorf("invalid document file_content: %v", err)
			}
			document.Source.Content = []BedrockDocumentContentBlock{{Text: &text}}
		} else {
			var blocks []struct {
				Type string  `json:"type"`
				Text *string `json:"text"`
			}
			if err := sonic.Unmarshal(content, &blocks); err != nil || len(blocks) == 0 {
				return nil, providerUtils.InvalidRequestErrorf("document file_content must be a string or a non-empty array of text blocks")
			}
			document.Source.Content = make([]BedrockDocumentContentBlock, 0, len(blocks))
			for _, block := range blocks {
				if block.Type != "text" || block.Text == nil {
					return nil, providerUtils.InvalidRequestErrorf("Bedrock custom document file_content supports only text blocks")
				}
				document.Source.Content = append(document.Source.Content, BedrockDocumentContentBlock{Text: block.Text})
			}
		}
		document.Format = ""
		return document, nil
	}

	dataURLMediaType, dataURLPayload := "", ""
	dataURLIsBase64, isDataURL := false, false
	if fileData != nil && len(*fileData) >= len("data:") && strings.EqualFold((*fileData)[:len("data:")], "data:") {
		normalizedDataURL := "data:" + (*fileData)[len("data:"):]
		dataURLMediaType, dataURLIsBase64, dataURLPayload, isDataURL = schemas.ParseDataURL(normalizedDataURL)
		if !isDataURL {
			return nil, fmt.Errorf("invalid document data URL")
		}
	}

	// Resolve the document format from the most authoritative available hint.
	// An unidentifiable document retains Bedrock's historical PDF default.
	format, isText := "", false
	if fileType != nil && strings.TrimSpace(*fileType) != "" {
		var matched bool
		format, isText, matched = bedrockDocumentFormat(*fileType)
		if !matched && !isOpaqueBedrockDocumentType(*fileType) {
			return nil, fmt.Errorf("unsupported Bedrock document format %q", *fileType)
		}
	}
	if isDataURL {
		dataURLFormat, sourceIsText, matched := bedrockDocumentFormat(dataURLMediaType)
		if !matched && !isOpaqueBedrockDocumentType(dataURLMediaType) {
			return nil, fmt.Errorf("unsupported Bedrock document format %q", dataURLMediaType)
		}
		if format == "" && matched {
			format, isText = dataURLFormat, sourceIsText
		}
	}
	if format == "" && filename != nil {
		if dot := strings.LastIndex(*filename, "."); dot >= 0 {
			format, isText, _ = bedrockDocumentFormat((*filename)[dot+1:])
		}
	}
	if format != "" {
		document.Format = format
	}

	if fileURL != nil && *fileURL != "" {
		if s3Location, ok := bedrockS3LocationFromURL(*fileURL); ok {
			if !schemas.BedrockModelSupportsS3Location(model) {
				return nil, bedrockS3LocationUnsupportedError(model, "document", *fileURL, "as base64 file_data")
			}
			if format == "" {
				if resolvedFormat, resolved := bedrockDocumentFormatFromPath(*fileURL); resolved {
					format = resolvedFormat
					document.Format = resolvedFormat
				}
			}
			if format == "" {
				return nil, providerUtils.InvalidRequestErrorf("cannot determine document format for %q: set file_type or give the object a file extension", *fileURL)
			}
			document.Source.S3Location = s3Location
			return document, nil
		}
		if strings.HasPrefix(*fileURL, "s3://") {
			return nil, providerUtils.InvalidRequestErrorf("invalid s3:// document reference %q: expected s3://bucket/key", *fileURL)
		}

		if ctx == nil {
			ctx = context.Background()
		}
		if ctx.Value(remoteMediaSkipKey{}) != nil {
			document.Source.Bytes = new(string)
			return document, nil
		}
		fetchedMediaType, fetchedBase64, err := providerUtils.FetchAndEncodeURL(ctx, *fileURL)
		if err != nil {
			return nil, err
		}
		if fetchedFormat, _, ok := bedrockDocumentFormat(fetchedMediaType); ok {
			document.Format = fetchedFormat
		} else if !isOpaqueBedrockDocumentType(fetchedMediaType) {
			return nil, fmt.Errorf("unsupported Bedrock document format %q", fetchedMediaType)
		}
		document.Source.Bytes = &fetchedBase64
		return document, nil
	}

	if fileData == nil {
		if sourceRequirement == bedrockDocumentSourceOptional {
			return document, nil
		}
		return nil, providerUtils.InvalidRequestErrorf("bedrock document requires file_data, file_url or file_content")
	}

	if isDataURL {
		if dataURLIsBase64 {
			document.Source.Bytes = &dataURLPayload
			return document, nil
		}

		decoded, err := url.PathUnescape(dataURLPayload)
		if err != nil {
			return nil, fmt.Errorf("invalid percent-encoded document data URL payload: %w", err)
		}
		encoded := base64.StdEncoding.EncodeToString([]byte(decoded))
		document.Source.Bytes = &encoded
		return document, nil
	}

	// Text file_data arrives as literal text; binary file_data is already base64.
	if isText {
		encoded := base64.StdEncoding.EncodeToString([]byte(*fileData))
		document.Source.Bytes = &encoded
	} else {
		document.Source.Bytes = fileData
	}
	return document, nil
}

// bedrockAliasToolName returns a Bedrock-safe tool name and records a reverse mapping.
func bedrockAliasToolName(ctx context.Context, name string) string {
	if len(name) <= 64 && !bedrockUnsafeToolNameCharRegex.MatchString(name) {
		return name
	}

	semanticName := name
	if parts := strings.Split(name, "__"); len(parts) > 1 {
		semanticName = parts[len(parts)-1]
	}
	semanticName = strings.Trim(bedrockUnsafeToolNameCharRegex.ReplaceAllString(semanticName, "_"), "_")
	if semanticName == "" {
		semanticName = "tool"
	}

	// The "t" keeps the alias letter-first: a bare hex hash starts with a digit 10
	// times in 16, and moonshotai.kimi-k3 answers any digit-leading tool name with
	// HTTP 200 and an empty stream.
	hash := fmt.Sprintf("t%08x", uint32(xxhash.Sum64String(name)))
	maxSemanticLen := 64 - len(hash) - 1
	if len(semanticName) > maxSemanticLen {
		semanticName = semanticName[:maxSemanticLen]
	}
	alias := hash + "_" + semanticName

	if bifrostCtx, ok := ctx.(*schemas.BifrostContext); ok && bifrostCtx != nil && alias != name {
		aliases, _ := bifrostCtx.Value(bedrockToolNameAliasKey{}).(map[string]string)
		if aliases == nil {
			aliases = make(map[string]string)
			bifrostCtx.SetValue(bedrockToolNameAliasKey{}, aliases)
		}
		aliases[alias] = name
	}
	return alias
}

// bedrockRestoreToolName maps a Bedrock wire-name alias back to the caller's tool name.
func bedrockRestoreToolName(ctx context.Context, name string) string {
	if bifrostCtx, ok := ctx.(*schemas.BifrostContext); ok && bifrostCtx != nil {
		if aliases, _ := bifrostCtx.Value(bedrockToolNameAliasKey{}).(map[string]string); aliases != nil {
			if original, ok := aliases[name]; ok {
				return original
			}
		}
	}
	return name
}

// bedrockAliasToolUseID returns a Bedrock-safe toolUseId (<=64 chars, [a-zA-Z0-9_.:-]).
// Deterministic, so a tool_use id and its tool_result id always alias to the same value.
func bedrockAliasToolUseID(id string) string {
	if id != "" && len(id) <= 64 && !bedrockUnsafeToolUseIDCharRegex.MatchString(id) {
		return id
	}

	// Hash the full id (all 64 bits, not just a uint32-truncated slice) so two ids
	// sharing a truncated head can't collide within a feasible search space.
	hash := fmt.Sprintf("%016x", xxhash.Sum64String(id))
	semantic := bedrockUnsafeToolUseIDCharRegex.ReplaceAllString(id, "_")
	if maxSemanticLen := 64 - len(hash) - 1; len(semantic) > maxSemanticLen {
		semantic = semantic[:maxSemanticLen]
	}
	if semantic == "" {
		return hash
	}
	return hash + "_" + semantic
}

// convertParameters handles parameter conversion
func convertChatParameters(ctx *schemas.BifrostContext, bifrostReq *schemas.BifrostChatRequest, bedrockReq *BedrockConverseRequest, caps schemas.ModelCaps) error {
	if bifrostReq.Params == nil {
		if maxTokens := providerUtils.GetMaxOutputTokensOrDefault(caps.Provider(), caps.Model(), 0); maxTokens > 0 {
			bedrockReq.InferenceConfig = &BedrockInferenceConfig{MaxTokens: schemas.Ptr(maxTokens)}
		}
		return nil
	}

	// Convert inference config
	if inferenceConfig := convertInferenceConfig(bifrostReq.Params, caps); inferenceConfig != nil {
		if inferenceConfig.MaxTokens == nil {
			if maxTokens := providerUtils.GetMaxOutputTokensOrDefault(caps.Provider(), caps.Model(), 0); maxTokens > 0 {
				inferenceConfig.MaxTokens = schemas.Ptr(maxTokens)
			}
		}
		inferenceConfig.MaxTokens = clampMaxTokens(ctx, inferenceConfig.MaxTokens, caps)
		bedrockReq.InferenceConfig = inferenceConfig
	}

	// Structured output goes natively through outputConfig.textFormat when the model and schema
	// allow it, otherwise through the synthetic `bf_so_*` tool.
	var responseFormatTool *BedrockTool
	if outputConfig := chatNativeOutputConfig(ctx, caps, bifrostReq.Model, bifrostReq.Params, bedrockReq.Messages); outputConfig != nil {
		bedrockReq.OutputConfig = outputConfig
	} else {
		responseFormatTool, _ = convertResponseFormatToTool(ctx, bifrostReq.Model, bifrostReq.Params)
	}

	// Filter provider-unsupported server tools once; both convertToolConfig and
	// collectBedrockServerTools consume the same filtered set, and
	// buildBedrockServerToolChoice resolves pinned names against it.
	filteredTools, providerDropped := anthropic.ValidateChatToolsForProvider(bifrostReq.Params.Tools, caps)

	// Convert tool config (function/custom tools → Converse toolConfig.tools).
	// caps.Model() (not bifrostReq.Model) — convertToolConfigFromFiltered's IsNova2Model
	// check needs the canonical model, or a Nova2 alias whose raw string doesn't
	// literally contain "nova-2" fails the check and drops web_search/code_execution
	// instead of converting them. Mirrors ToBedrockResponsesRequest, which already
	// passes the canonical model to the same check.
	toolConfig, modelDropped, err := convertToolConfigFromFiltered(ctx, caps.Model(), caps, bifrostReq.Params, filteredTools)
	if err != nil {
		return err
	}
	if toolConfig != nil {
		bedrockReq.ToolConfig = toolConfig
	}
	if dropped := append(append([]string{}, providerDropped...), modelDropped...); len(dropped) > 0 {
		ctx.SetValue(schemas.BifrostContextKeyDroppedUnsupportedTools, dropped)
	}

	// Tunnel Bedrock-supported Anthropic server tools through Converse's
	// additionalModelRequestFields (model-specific passthrough) since Converse's
	// typed toolSpec shape can't express server tools like bash_*, computer_*,
	// memory_*, text_editor_*, tool_search_tool_*. Fields injected:
	//   - tools:          array of server tools in Anthropic-native shape, which
	//                     Bedrock merges into the underlying Messages request.
	//   - anthropic_beta: activation header(s) for the relevant server tool, in
	//                     addition to whatever the existing anthropic-beta HTTP
	//                     header path in bedrock.go:214/447 already forwards.
	//   - tool_choice:    Anthropic-native pin for a kept server tool OR an
	//                     any/required contract when only server tools are
	//                     present. Emitted only when Converse's typed
	//                     toolConfig.toolChoice path can't express the intent
	//                     (see buildBedrockServerToolChoice).
	if serverTools, betaHeaders := collectBedrockServerToolsFromFiltered(filteredTools); len(serverTools) > 0 {
		if bedrockReq.AdditionalModelRequestFields == nil {
			bedrockReq.AdditionalModelRequestFields = schemas.NewOrderedMap()
		}
		bedrockReq.AdditionalModelRequestFields.Set("tools", serverTools)
		for _, h := range betaHeaders {
			appendAnthropicBetaToFields(bedrockReq.AdditionalModelRequestFields, h)
		}
		// Skip the tunneled tool_choice when response_format forces the synthetic
		// bf_so_* tool at lines 263-275 below; otherwise Bedrock receives two
		// conflicting tool-choice directives and the structured-output contract
		// can silently break.
		if responseFormatTool == nil {
			if choice, ok := buildBedrockServerToolChoice(bifrostReq.Params, filteredTools); ok {
				bedrockReq.AdditionalModelRequestFields.Set("tool_choice", choice)
			}
		}
	}

	// Anthropic rejects the fine-grained-tool-streaming beta beside a tunneled computer or browser toolset.
	var eagerFlags []*bool
	besideToolset := false
	for _, tool := range filteredTools {
		if tool.Function != nil {
			eagerFlags = append(eagerFlags, tool.EagerInputStreaming)
		}
		besideToolset = besideToolset || string(tool.Type) == string(anthropic.AnthropicToolTypeComputerToolset20260801) ||
			string(tool.Type) == string(anthropic.AnthropicToolTypeBrowserToolset20260801)
	}
	if !besideToolset {
		applyBedrockFineGrainedToolStreaming(ctx, bedrockReq, bifrostReq.Model, caps, eagerFlags)
	}

	// Convert reasoning config
	if bifrostReq.Params.Reasoning != nil {
		if bedrockReq.AdditionalModelRequestFields == nil {
			bedrockReq.AdditionalModelRequestFields = schemas.NewOrderedMap()
		}
		if bifrostReq.Params.Reasoning.Type != nil && *bifrostReq.Params.Reasoning.Type == "between_tools" &&
			schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) {
			// A thinking type, independent of effort: the caller's effort is forwarded as-is.
			if thinking := anthropic.BetweenToolsThinking(caps, bifrostReq.Params.Reasoning.Effort); thinking != nil {
				bedrockReq.AdditionalModelRequestFields.Set("thinking", map[string]any{"type": thinking.Type})
			}
			if bifrostReq.Params.Reasoning.Effort != nil && *bifrostReq.Params.Reasoning.Effort != "none" &&
				caps.SupportsNativeEffort(anthropic.DefaultSupportsNativeEffort(caps.Model())) {
				setOutputConfigField(bedrockReq.AdditionalModelRequestFields, "effort", anthropic.MapBifrostEffortToAnthropic(*bifrostReq.Params.Reasoning.Effort))
			}
		} else if bifrostReq.Params.Reasoning.MaxTokens != nil {
			tokenBudget := *bifrostReq.Params.Reasoning.MaxTokens
			if *bifrostReq.Params.Reasoning.MaxTokens == -1 {
				// bedrock does not support dynamic reasoning budget like gemini
				// setting it to default max tokens
				tokenBudget = anthropic.MinimumReasoningMaxTokens
			}
			if schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) {
				if caps.AdaptiveOnlyThinking(anthropic.DefaultAdaptiveOnlyThinking(caps.Model())) {
					thinkingConfig := map[string]any{
						"type": "adaptive",
					}
					// Mirror the effort arm below: without an explicit display these
					// models emit no visible thinking blocks, so a caller who asked
					// for a reasoning budget would get a 200 carrying no reasoning.
					if bifrostReq.Params.Reasoning.Display != nil {
						thinkingConfig["display"] = *bifrostReq.Params.Reasoning.Display
					} else {
						thinkingConfig["display"] = "summarized"
					}
					applyBedrockThinkingDisplayUpdates(bedrockReq, caps, thinkingConfig)
					bedrockReq.AdditionalModelRequestFields.Set("thinking", thinkingConfig)
					// Preserve a co-present effort — these models support effort,
					// and the budget is otherwise dropped.
					if bifrostReq.Params.Reasoning.Effort != nil && *bifrostReq.Params.Reasoning.Effort != "none" {
						setOutputConfigField(bedrockReq.AdditionalModelRequestFields, "effort", anthropic.MapBifrostEffortToAnthropic(*bifrostReq.Params.Reasoning.Effort))
					}
				} else {
					if tokenBudget < anthropic.MinimumReasoningMaxTokens {
						return fmt.Errorf("reasoning.max_tokens must be >= %d for anthropic", anthropic.MinimumReasoningMaxTokens)
					}
					thinkingConfig := map[string]any{
						"type":          "enabled",
						"budget_tokens": tokenBudget,
					}
					if bifrostReq.Params.Reasoning.Display != nil {
						thinkingConfig["display"] = *bifrostReq.Params.Reasoning.Display
					}
					applyBedrockThinkingDisplayUpdates(bedrockReq, caps, thinkingConfig)
					bedrockReq.AdditionalModelRequestFields.Set("thinking", thinkingConfig)
				}
			} else if schemas.IsNovaModelFamily(ctx, bifrostReq.Model) {
				minBudgetTokens := MinimumReasoningMaxTokens
				modelDefaultMaxTokens := providerUtils.GetMaxOutputTokensOrDefault(bifrostReq.Provider, bifrostReq.Model, DefaultCompletionMaxTokens)
				defaultMaxTokens := modelDefaultMaxTokens
				if bedrockReq.InferenceConfig != nil && bedrockReq.InferenceConfig.MaxTokens != nil {
					defaultMaxTokens = *bedrockReq.InferenceConfig.MaxTokens
				} else if bedrockReq.InferenceConfig != nil {
					bedrockReq.InferenceConfig.MaxTokens = schemas.Ptr(modelDefaultMaxTokens)
				} else {
					bedrockReq.InferenceConfig = &BedrockInferenceConfig{
						MaxTokens: schemas.Ptr(modelDefaultMaxTokens),
					}
				}

				maxReasoningEffort := providerUtils.GetReasoningEffortFromBudgetTokens(tokenBudget, minBudgetTokens, defaultMaxTokens)
				typeStr := "enabled"
				switch maxReasoningEffort {
				case "high":
					if bedrockReq.InferenceConfig != nil {
						bedrockReq.InferenceConfig.MaxTokens = nil
						bedrockReq.InferenceConfig.Temperature = nil
						bedrockReq.InferenceConfig.TopP = nil
					}
				case "minimal":
					maxReasoningEffort = "low"
				case "none":
					typeStr = "disabled"
				}

				config := map[string]any{
					"type": typeStr,
				}
				if typeStr != "disabled" {
					config["maxReasoningEffort"] = maxReasoningEffort
				}

				bedrockReq.AdditionalModelRequestFields.Set("reasoningConfig", config)
			} else if config := resolveConverseReasoningEffort(ctx, caps); config.field != "" {
				effort := bifrostReq.Params.Reasoning.Effort
				if config.field == schemas.FieldReasoningEffort && effort != nil && *effort == schemas.ReasoningEffortNone {
					// An explicit "none" must not be replaced by a budget-derived effort.
					config.set(bedrockReq.AdditionalModelRequestFields, caps, effort)
				} else {
					// Converse exposes no token budget for these models, so express the
					// budget as the effort it corresponds to.
					maxTokens := providerUtils.GetMaxOutputTokensOrDefault(bifrostReq.Provider, bifrostReq.Model, DefaultCompletionMaxTokens)
					if bedrockReq.InferenceConfig != nil && bedrockReq.InferenceConfig.MaxTokens != nil {
						maxTokens = *bedrockReq.InferenceConfig.MaxTokens
					}
					effort := providerUtils.GetReasoningEffortFromBudgetTokens(tokenBudget, MinimumReasoningMaxTokens, maxTokens)
					config.set(bedrockReq.AdditionalModelRequestFields, caps, &effort)
				}
			}
		} else if bifrostReq.Params.Reasoning.Effort != nil && *bifrostReq.Params.Reasoning.Effort != "none" {
			modelDefaultMaxTokens := providerUtils.GetMaxOutputTokensOrDefault(bifrostReq.Provider, bifrostReq.Model, DefaultCompletionMaxTokens)
			maxTokens := modelDefaultMaxTokens
			if bedrockReq.InferenceConfig != nil && bedrockReq.InferenceConfig.MaxTokens != nil {
				maxTokens = *bedrockReq.InferenceConfig.MaxTokens
			} else {
				if bedrockReq.InferenceConfig != nil {
					bedrockReq.InferenceConfig.MaxTokens = schemas.Ptr(modelDefaultMaxTokens)
				} else {
					bedrockReq.InferenceConfig = &BedrockInferenceConfig{
						MaxTokens: schemas.Ptr(modelDefaultMaxTokens),
					}
				}
			}
			if schemas.IsNovaModelFamily(ctx, bifrostReq.Model) {
				effort := *bifrostReq.Params.Reasoning.Effort
				typeStr := "enabled"
				switch effort {
				case "high", "xhigh", "max":
					// Nova's maxReasoningEffort enum tops out at "high"; clamp xhigh/max.
					effort = "high"
					if bedrockReq.InferenceConfig != nil {
						bedrockReq.InferenceConfig.MaxTokens = nil
						bedrockReq.InferenceConfig.Temperature = nil
						bedrockReq.InferenceConfig.TopP = nil
					}
				case "minimal":
					effort = "low"
				case "none":
					typeStr = "disabled"
				}

				config := map[string]any{
					"type": typeStr,
				}
				if typeStr != "disabled" {
					config["maxReasoningEffort"] = effort
				}

				bedrockReq.AdditionalModelRequestFields.Set("reasoningConfig", config)
			} else if schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) {
				if caps.SupportsAdaptiveThinking(anthropic.DefaultSupportsAdaptiveThinking(caps.Model())) {
					// Opus 4.6+: adaptive thinking + output_config.effort
					effort := anthropic.MapBifrostEffortToAnthropic(*bifrostReq.Params.Reasoning.Effort)
					thinkingConfig := map[string]any{
						"type": "adaptive",
					}
					if bifrostReq.Params.Reasoning.Display != nil {
						thinkingConfig["display"] = *bifrostReq.Params.Reasoning.Display
					} else if caps.AdaptiveOnlyThinking(anthropic.DefaultAdaptiveOnlyThinking(caps.Model())) {
						thinkingConfig["display"] = "summarized"
					}
					applyBedrockThinkingDisplayUpdates(bedrockReq, caps, thinkingConfig)
					bedrockReq.AdditionalModelRequestFields.Set("thinking", thinkingConfig)
					setOutputConfigField(bedrockReq.AdditionalModelRequestFields, "effort", effort)
				} else {
					// Opus 4.5 and older models: budget_tokens thinking
					budgetTokens, err := providerUtils.GetBudgetTokensFromReasoningEffort(*bifrostReq.Params.Reasoning.Effort, anthropic.MinimumReasoningMaxTokens, maxTokens)
					if err != nil {
						return err
					}
					thinkingConfig := map[string]any{
						"type":          "enabled",
						"budget_tokens": budgetTokens,
					}
					if bifrostReq.Params.Reasoning.Display != nil {
						thinkingConfig["display"] = *bifrostReq.Params.Reasoning.Display
					}
					applyBedrockThinkingDisplayUpdates(bedrockReq, caps, thinkingConfig)
					bedrockReq.AdditionalModelRequestFields.Set("thinking", thinkingConfig)
				}
			} else if config := resolveConverseReasoningEffort(ctx, caps); config.field != "" {
				config.set(bedrockReq.AdditionalModelRequestFields, caps, bifrostReq.Params.Reasoning.Effort)
			}
		} else {
			if schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) {
				if caps.CanDisableReasoning(anthropic.DefaultCanDisableReasoning(caps.Model())) {
					bedrockReq.AdditionalModelRequestFields.Set("thinking", map[string]any{
						"type": "disabled",
					})
				}
			} else if schemas.IsNovaModelFamily(ctx, bifrostReq.Model) {
				bedrockReq.AdditionalModelRequestFields.Set("reasoningConfig", map[string]any{
					"type": "disabled",
				})
			} else if config := resolveConverseReasoningEffort(ctx, caps); config.field != "" {
				config.set(bedrockReq.AdditionalModelRequestFields, caps, bifrostReq.Params.Reasoning.Effort)
			}
		}
	}

	// If response_format was converted to a tool, add it to the tool config
	if responseFormatTool != nil {
		if bedrockReq.ToolConfig == nil {
			bedrockReq.ToolConfig = &BedrockToolConfig{}
		}
		// Add the response format tool to the beginning of the tools list
		bedrockReq.ToolConfig.Tools = append([]BedrockTool{*responseFormatTool}, bedrockReq.ToolConfig.Tools...)
		// Force the model to use this specific tool, EXCEPT on Meta Llama where
		// Bedrock Converse rejects toolConfig.toolChoice.tool with HTTP 400
		// ("This model doesn't support the toolConfig.toolChoice.tool field").
		// With only the synthetic bf_so_* tool bound, omitting tool_choice
		// (Bedrock default = "auto") yields the same outcome on Llama because
		// there's exactly one tool the model can call. See the per-model
		// support matrix at
		// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ToolChoice.html
		// and the langchain-aws ChatBedrockConverse implementation at
		// https://github.com/langchain-ai/langchain-aws/blob/main/libs/aws/langchain_aws/chat_models/bedrock_converse.py
		// (supports_tool_choice_values), which ships the same model-family gate.
		thinkingEnabled := bifrostReq.Params.Reasoning != nil &&
			(bifrostReq.Params.Reasoning.MaxTokens != nil ||
				(bifrostReq.Params.Reasoning.Effort != nil && *bifrostReq.Params.Reasoning.Effort != "none"))
		// Fable 5.1+ rejects a forced tool_choice outright, so the synthetic tool
		// is left unpinned there too and reached under Converse's default "auto".
		if shouldPinStructuredOutput(ctx, caps, bifrostReq.Model, thinkingEnabled, chatChoiceNone(bifrostReq.Params.ToolChoice)) {
			bedrockReq.ToolConfig.ToolChoice = &BedrockToolChoice{
				Tool: &BedrockToolChoiceTool{
					Name: responseFormatTool.ToolSpec.Name,
				},
			}
		}
	}
	bedrockReq.ServiceTier = bedrockServiceTierForModel(caps, bifrostReq.Params.ServiceTier)
	// Add extra parameters
	if len(bifrostReq.Params.ExtraParams) > 0 {
		bedrockReq.ExtraParams = withoutConverseOnlyParams(bifrostReq.Params.ExtraParams)
		if err := applyBedrockExtraParams(bedrockReq.ExtraParams, bedrockReq); err != nil {
			return err
		}
		if len(bedrockReq.ExtraParams) == 0 {
			bedrockReq.ExtraParams = nil
		}
	}
	if bedrockReq.OutputConfig != nil {
		setNativeStructuredOutputStrict(ctx, bifrostReq.Model, bedrockReq)
	}
	return nil
}

// bedrockGuardTagPrefix is the reserved prefix of the InvokeModel input-tagging XML tag; the
// caller-chosen suffix is appended to it (see guardrails-tagging in the AWS user guide).
const bedrockGuardTagPrefix = "amazon-bedrock-guardrails-guardContent_"

// The contextual-grounding tags, which work like guardContent but name the grounding source and
// the query (see guardrails-contextual-grounding-check in the AWS user guide).
const (
	bedrockGroundingSourceTagPrefix = "amazon-bedrock-guardrails-groundingSource_"
	bedrockQueryTagPrefix           = "amazon-bedrock-guardrails-query_"
)

// bedrockGuardTagSuffixLength is the longest suffix AWS accepts (1-20 alphanumeric chars).
const bedrockGuardTagSuffixLength = 20

// bedrockGuardTags returns the opening and closing input-tagging tags for suffix.
func bedrockGuardTags(suffix string) (string, string) {
	return bedrockTags(bedrockGuardTagPrefix, suffix)
}

func bedrockTags(prefix, suffix string) (string, string) {
	return "<" + prefix + suffix + ">", "</" + prefix + suffix + ">"
}

// bedrockTagGuardedText renders a guard-marked text block as InvokeModel input tags, carrying
// the Converse qualifiers across. grounding_source and query become their own tags, which AWS
// excludes from every policy but contextual grounding, as a Converse block with only that
// qualifier is. guard_content, or no contextual-grounding qualifier at all, adds the guardContent
// tag, wrapped outside so the other policies evaluate the text too.
func bedrockTagGuardedText(text string, qualifiers []string, suffix string) string {
	var grounding, query, guard bool
	for _, qualifier := range qualifiers {
		switch BedrockContentQualifier(qualifier) {
		case ContentQualifierGrounding:
			grounding = true
		case ContentQualifierQuery:
			query = true
		default:
			guard = true // guard_content, and anything unrecognised, stays plain guarded text
		}
	}
	wrap := func(prefix string) {
		open, closing := bedrockTags(prefix, suffix)
		text = open + text + closing
	}
	if grounding {
		wrap(bedrockGroundingSourceTagPrefix)
	}
	if query {
		wrap(bedrockQueryTagPrefix)
	}
	if guard || (!grounding && !query) {
		wrap(bedrockGuardTagPrefix)
	}
	return text
}

// newBedrockGuardContent builds the Converse guardContent entry for a guard-marked text block.
func newBedrockGuardContent(text string, qualifiers []string) *BedrockGuardContent {
	guard := &BedrockGuardContent{Text: &BedrockGuardContentText{Text: text}}
	for _, qualifier := range qualifiers {
		guard.Text.Qualifiers = append(guard.Text.Qualifiers, BedrockContentQualifier(qualifier))
	}
	return guard
}

// newBedrockGuardImage builds the Converse guardContent image entry for a guard-marked image
// block. AWS assesses only inline png/jpeg bytes, so anything else is an explicit error rather
// than a silently unguarded image.
func newBedrockGuardImage(image *BedrockImageSource) (*BedrockGuardContent, error) {
	if image == nil || image.Source.Bytes == nil {
		return nil, fmt.Errorf("guard_content image requires inline image bytes (s3Location is not assessable)")
	}
	if image.Format != "png" && image.Format != "jpeg" {
		return nil, fmt.Errorf("guard_content image format %q is not assessable: Bedrock guardrails accept png or jpeg", image.Format)
	}
	return &BedrockGuardContent{Image: &BedrockGuardContentImage{
		Format: image.Format,
		Source: BedrockGuardContentImageSource{Bytes: image.Source.Bytes},
	}}, nil
}

// bedrockImageDataURL renders Converse image bytes as the data URL canonical image blocks carry.
func bedrockImageDataURL(format, data string) string {
	if strings.HasPrefix(data, "data:") {
		return data
	}
	mediaType := "image/jpeg"
	switch format {
	case "png":
		mediaType = "image/png"
	case "gif":
		mediaType = "image/gif"
	case "webp":
		mediaType = "image/webp"
	}
	return fmt.Sprintf("data:%s;base64,%s", mediaType, data)
}

// guardContentMarker is the canonical marker for a Converse guardContent entry.
func guardContentMarker(guard *BedrockGuardContent) *schemas.GuardContent {
	marker := &schemas.GuardContent{}
	if guard != nil && guard.Text != nil {
		for _, qualifier := range guard.Text.Qualifiers {
			marker.Qualifiers = append(marker.Qualifiers, string(qualifier))
		}
	}
	return marker
}

// guardTagSpan is one segment of a text split on input tags.
type guardTagSpan struct {
	text    string
	guarded bool
}

// splitInlineGuardTags splits text on well-formed <amazon-bedrock-guardrails-guardContent_suffix>
// pairs into guarded and unguarded spans. It returns nil when the text has no complete pair, so
// an unterminated tag stays literal exactly as AWS would treat it. Blank spans are dropped
// because Converse rejects blank text blocks.
func splitInlineGuardTags(text, suffix string) []guardTagSpan {
	open, closing := bedrockGuardTags(suffix)
	if !strings.Contains(text, open) {
		return nil
	}
	var spans []guardTagSpan
	rest := text
	found := false
	for {
		start := strings.Index(rest, open)
		if start < 0 {
			break
		}
		end := strings.Index(rest[start+len(open):], closing)
		if end < 0 {
			break
		}
		found = true
		spans = appendGuardTagSpan(spans, rest[:start], false)
		spans = appendGuardTagSpan(spans, rest[start+len(open):start+len(open)+end], true)
		rest = rest[start+len(open)+end+len(closing):]
	}
	if !found {
		return nil
	}
	return appendGuardTagSpan(spans, rest, false)
}

func appendGuardTagSpan(spans []guardTagSpan, text string, guarded bool) []guardTagSpan {
	if strings.TrimSpace(text) == "" {
		return spans
	}
	return append(spans, guardTagSpan{text: text, guarded: guarded})
}

// applyInlineGuardTags translates InvokeModel-style input tagging into Converse guardContent
// entries. A client that speaks the InvokeModel dialect scopes its guardrail with inline
// <amazon-bedrock-guardrails-guardContent_{suffix}> tags plus guardrailConfig.tagSuffix; Converse
// has no tagSuffix (its GuardrailConfiguration carries only identifier, version and trace) and
// would otherwise receive the tags as model-visible text (#7696). Every text block and system
// entry holding a complete tag pair is split into alternating text / guardContent entries, and
// TagSuffix is cleared so it is never marshalled into a Converse body.
func applyInlineGuardTags(req *BedrockConverseRequest) {
	if req == nil || req.GuardrailConfig == nil || req.GuardrailConfig.TagSuffix == "" {
		return
	}
	suffix := req.GuardrailConfig.TagSuffix
	req.GuardrailConfig.TagSuffix = ""

	system := make([]BedrockSystemMessage, 0, len(req.System))
	for _, sys := range req.System {
		if sys.Text == nil {
			system = append(system, sys)
			continue
		}
		spans := splitInlineGuardTags(*sys.Text, suffix)
		if spans == nil {
			system = append(system, sys)
			continue
		}
		for _, span := range spans {
			if span.guarded {
				system = append(system, BedrockSystemMessage{GuardContent: newBedrockGuardContent(span.text, nil)})
			} else {
				text := span.text
				system = append(system, BedrockSystemMessage{Text: &text})
			}
		}
	}
	if len(req.System) > 0 {
		req.System = system
	}

	for i := range req.Messages {
		content := make([]BedrockContentBlock, 0, len(req.Messages[i].Content))
		for _, block := range req.Messages[i].Content {
			if block.Text == nil {
				content = append(content, block)
				continue
			}
			spans := splitInlineGuardTags(*block.Text, suffix)
			if spans == nil {
				content = append(content, block)
				continue
			}
			for _, span := range spans {
				if span.guarded {
					content = append(content, BedrockContentBlock{GuardContent: newBedrockGuardContent(span.text, nil)})
				} else {
					text := span.text
					content = append(content, BedrockContentBlock{Text: &text})
				}
			}
		}
		req.Messages[i].Content = content
	}
}

// validateGuardTagSuffix enforces AWS's constraint on a caller-supplied tagSuffix: 1 to 20
// alphanumeric characters. Anything else is rejected up front rather than spliced into a tag
// name (InvokeModel) or used to split text (Converse), where it would silently misfire.
func validateGuardTagSuffix(suffix string) error {
	// InvalidRequestErrorf marks this as caller input: the Converse converters run under
	// CheckContextAndGetRequestBody, which promotes it to a 400, and the InvokeModel and
	// count-tokens paths map it with AsBifrostBadRequestError.
	if suffix == "" || len(suffix) > bedrockGuardTagSuffixLength {
		return providerUtils.InvalidRequestErrorf("guardrailConfig.tagSuffix %q is invalid: Bedrock accepts 1 to %d alphanumeric characters", suffix, bedrockGuardTagSuffixLength)
	}
	for _, r := range suffix {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return providerUtils.InvalidRequestErrorf("guardrailConfig.tagSuffix %q is invalid: Bedrock accepts 1 to %d alphanumeric characters", suffix, bedrockGuardTagSuffixLength)
		}
	}
	return nil
}

// invokeGuardrailBodyConfig returns the InvokeModel amazon-bedrock-guardrailConfig body field
// for the request's guardrailConfig extra param, or nil when the caller set neither a tagSuffix
// nor a streamProcessingMode. A malformed tagSuffix is an error the caller surfaces as an
// invalid request. The two ride in the same AWS object, so each is sent on its own merit.
func invokeGuardrailBodyConfig(extraParams map[string]any) (map[string]any, error) {
	config, _ := extraParams["guardrailConfig"].(map[string]any)
	suffix, _ := config["tagSuffix"].(string)
	mode, _ := config["streamProcessingMode"].(string)
	if suffix == "" && mode == "" {
		return nil, nil
	}
	body := make(map[string]any, 2)
	if suffix != "" {
		if err := validateGuardTagSuffix(suffix); err != nil {
			return nil, err
		}
		body["tagSuffix"] = suffix
	}
	if mode != "" {
		body["streamProcessingMode"] = mode
	}
	return body, nil
}

// ensureGuardTagSuffix gives a body that has no tagSuffix a fresh random one and returns it,
// creating the body when the caller set nothing.
func ensureGuardTagSuffix(body map[string]any) (map[string]any, string) {
	if body == nil {
		body = make(map[string]any, 1)
	}
	suffix, _ := body["tagSuffix"].(string)
	if suffix == "" {
		suffix = schemas.GetRandomString(bedrockGuardTagSuffixLength)
		body["tagSuffix"] = suffix
	}
	return body, suffix
}

// invokeGuardTagging renders guard markers as InvokeModel input tags. It returns the request
// to build the body from and the amazon-bedrock-guardrailConfig field to inject, or the
// request unchanged and nil when nothing is marked and no tagSuffix was supplied. Marked
// blocks are rewritten on a copy so the shared (possibly pooled) request is never mutated;
// the suffix is the caller's tagSuffix or a fresh random one, as AWS recommends for
// injection hardening. Only text blocks can be tagged, so a marked non-text block degrades
// to its untagged form.
func invokeGuardTagging(request *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesRequest, map[string]any, error) {
	var extraParams map[string]any
	if request.Params != nil {
		extraParams = request.Params.ExtraParams
	}
	body, err := invokeGuardrailBodyConfig(extraParams)
	if err != nil {
		return nil, nil, err
	}

	marked := false
	for _, msg := range request.Input {
		if msg.Content == nil {
			continue
		}
		for _, block := range msg.Content.ContentBlocks {
			if block.GuardContent != nil && block.Text != nil {
				marked = true
				break
			}
		}
		if marked {
			break
		}
	}
	if !marked {
		return request, body, nil
	}
	body, suffix := ensureGuardTagSuffix(body)

	input := make([]schemas.ResponsesMessage, len(request.Input))
	for i, msg := range request.Input {
		input[i] = msg
		if msg.Content == nil {
			continue
		}
		hasMarker := false
		for _, block := range msg.Content.ContentBlocks {
			if block.GuardContent != nil && block.Text != nil {
				hasMarker = true
				break
			}
		}
		if !hasMarker {
			continue
		}
		copied := schemas.DeepCopyResponsesMessage(msg)
		for j := range copied.Content.ContentBlocks {
			block := &copied.Content.ContentBlocks[j]
			if block.GuardContent == nil || block.Text == nil {
				continue
			}
			tagged := bedrockTagGuardedText(*block.Text, block.GuardContent.Qualifiers, suffix)
			block.Text = &tagged
			block.GuardContent = nil
		}
		input[i] = copied
	}
	reqCopy := *request
	reqCopy.Input = input
	return &reqCopy, body, nil
}

// invokeChatGuardTagging is invokeGuardTagging for the Chat path: guard-marked text blocks
// are wrapped in input tags on a copy of the request, and the amazon-bedrock-guardrailConfig
// field is returned. Marked image blocks cannot be tagged and degrade to plain images.
func invokeChatGuardTagging(request *schemas.BifrostChatRequest) (*schemas.BifrostChatRequest, map[string]any, error) {
	var extraParams map[string]any
	if request.Params != nil {
		extraParams = request.Params.ExtraParams
	}
	body, err := invokeGuardrailBodyConfig(extraParams)
	if err != nil {
		return nil, nil, err
	}

	chatBlockMarked := func(msg schemas.ChatMessage) bool {
		if msg.Content == nil {
			return false
		}
		for _, block := range msg.Content.ContentBlocks {
			if block.GuardContent != nil && block.Text != nil {
				return true
			}
		}
		return false
	}
	marked := false
	for _, msg := range request.Input {
		if chatBlockMarked(msg) {
			marked = true
			break
		}
	}
	if !marked {
		return request, body, nil
	}
	body, suffix := ensureGuardTagSuffix(body)

	input := make([]schemas.ChatMessage, len(request.Input))
	for i, msg := range request.Input {
		input[i] = msg
		if !chatBlockMarked(msg) {
			continue
		}
		copied := schemas.DeepCopyChatMessage(msg)
		for j := range copied.Content.ContentBlocks {
			block := &copied.Content.ContentBlocks[j]
			if block.GuardContent == nil || block.Text == nil {
				continue
			}
			tagged := bedrockTagGuardedText(*block.Text, block.GuardContent.Qualifiers, suffix)
			block.Text = &tagged
			block.GuardContent = nil
		}
		input[i] = copied
	}
	reqCopy := *request
	reqCopy.Input = input
	return &reqCopy, body, nil
}

// applyBedrockExtraParams lifts the Bedrock-specific extra params into the typed request.
// The only error is a malformed guardrailConfig.tagSuffix, which the converters return as-is.
func applyBedrockExtraParams(extraParams map[string]interface{}, bedrockReq *BedrockConverseRequest) error {
	if guardrailConfig, exists := extraParams["guardrailConfig"]; exists {
		if gc, ok := guardrailConfig.(map[string]interface{}); ok {
			config := &BedrockGuardrailConfig{}
			if identifier, ok := gc["guardrailIdentifier"].(string); ok {
				config.GuardrailIdentifier = identifier
			}
			if version, ok := gc["guardrailVersion"].(string); ok {
				config.GuardrailVersion = version
			}
			if trace, ok := gc["trace"].(string); ok {
				config.Trace = &trace
			}
			if mode, ok := gc["streamProcessingMode"].(string); ok {
				config.StreamProcessingMode = &mode
			}
			if suffix, ok := gc["tagSuffix"].(string); ok && suffix != "" {
				if err := validateGuardTagSuffix(suffix); err != nil {
					return err
				}
				config.TagSuffix = suffix
			}
			delete(extraParams, "guardrailConfig")
			// A config naming no guardrail (e.g. only a tagSuffix lifted from an InvokeModel
			// body whose identifier travelled in headers) applies nothing, so the tags stay
			// literal rather than becoming guardContent entries for a guardrail AWS never sees.
			if config.GuardrailIdentifier != "" || config.GuardrailVersion != "" {
				bedrockReq.GuardrailConfig = config
				applyInlineGuardTags(bedrockReq)
			}
		}
	}

	if requestFields, exists := extraParams["additionalModelRequestFieldPaths"]; exists {
		if orderedFields, ok := schemas.SafeExtractOrderedMap(requestFields); ok {
			delete(extraParams, "additionalModelRequestFieldPaths")
			bedrockReq.AdditionalModelRequestFields = mergeAdditionalModelRequestFields(
				bedrockReq.AdditionalModelRequestFields,
				orderedFields,
			)
		}
	}

	if responseFields, exists := extraParams["additionalModelResponseFieldPaths"]; exists {
		if fields, ok := responseFields.([]string); ok {
			delete(extraParams, "additionalModelResponseFieldPaths")
			bedrockReq.AdditionalModelResponseFieldPaths = fields
		} else if fieldsInterface, ok := responseFields.([]interface{}); ok {
			stringFields := make([]string, 0, len(fieldsInterface))
			for _, field := range fieldsInterface {
				if fieldStr, ok := field.(string); ok {
					stringFields = append(stringFields, fieldStr)
				}
			}
			if len(stringFields) > 0 {
				delete(extraParams, "additionalModelResponseFieldPaths")
				bedrockReq.AdditionalModelResponseFieldPaths = stringFields
			}
		}
	}

	if perfConfig, exists := extraParams["performanceConfig"]; exists {
		if pc, ok := perfConfig.(map[string]interface{}); ok {
			config := &BedrockPerformanceConfig{}
			if latency, ok := pc["latency"].(string); ok {
				config.Latency = &latency
			}
			delete(extraParams, "performanceConfig")
			bedrockReq.PerformanceConfig = config
		}
	}

	if promptVars, exists := extraParams["promptVariables"]; exists {
		if vars, ok := promptVars.(map[string]interface{}); ok {
			delete(extraParams, "promptVariables")
			variables := make(map[string]BedrockPromptVariable)
			for k, v := range vars {
				if valueMap, ok := v.(map[string]interface{}); ok {
					variable := BedrockPromptVariable{}
					if text, ok := valueMap["text"].(string); ok {
						variable.Text = &text
					}
					variables[k] = variable
				}
			}
			if len(variables) > 0 {
				bedrockReq.PromptVariables = variables
			}
		}
	}

	if reqMetadata, exists := extraParams["requestMetadata"]; exists {
		if metadata, ok := schemas.SafeExtractStringMap(reqMetadata); ok {
			delete(extraParams, "requestMetadata")
			bedrockReq.RequestMetadata = metadata
		}
	}
	return nil
}

func setOutputConfigField(fields *schemas.OrderedMap, key string, value any) {
	if fields == nil {
		return
	}
	current := schemas.NewOrderedMap()
	if existing, ok := fields.Get("output_config"); ok {
		if om, ok := toOrderedMap(existing); ok && om != nil {
			current = om
		}
	}
	current.Set(key, value)
	fields.Set("output_config", current)
}

func mergeAdditionalModelRequestFields(existing, incoming *schemas.OrderedMap) *schemas.OrderedMap {
	if existing == nil {
		if incoming == nil {
			return nil
		}
		return incoming.Clone()
	}
	if incoming == nil {
		return existing
	}

	merged := existing.Clone()
	incoming.Range(func(key string, value interface{}) bool {
		if key == "anthropic_beta" {
			// Union with the betas the gateway already derived (server tools,
			// fine-grained tool streaming, thinking display): replacing the list
			// would strip a beta the request body depends on. The caller's
			// values lead; a value that is not a string or string list passes
			// through as before.
			incomingBetas, ok := anthropicBetaValues(value)
			if !ok {
				merged.Set(key, value)
				return true
			}
			var derived []string
			if existingValue, has := merged.Get(key); has {
				derived, _ = anthropicBetaValues(existingValue)
			}
			merged.Delete(key)
			for _, beta := range append(incomingBetas, derived...) {
				appendAnthropicBetaToFields(merged, beta)
			}
			return true
		}
		if key == "output_config" {
			current := schemas.NewOrderedMap()
			if existingValue, ok := merged.Get(key); ok {
				if om, ok := toOrderedMap(existingValue); ok && om != nil {
					current = om
				}
			}
			if incomingMap, ok := toOrderedMap(value); ok && incomingMap != nil {
				mergeOrderedMapInto(current, incomingMap)
				merged.Set(key, current)
			} else {
				merged.Set(key, value)
			}
			return true
		}
		merged.Set(key, value)
		return true
	})
	return merged
}

func toOrderedMap(v any) (*schemas.OrderedMap, bool) {
	switch m := v.(type) {
	case *schemas.OrderedMap:
		if m == nil {
			return nil, false
		}
		return m.Clone(), true
	case schemas.OrderedMap:
		return m.Clone(), true
	case map[string]interface{}:
		// Fallback for callers that still provide a plain map. Order cannot be
		// reconstructed here, but keeping this path preserves compatibility.
		return schemas.OrderedMapFromMap(m), true
	default:
		return nil, false
	}
}

// mergeOrderedMapInto deep-merges src into dst. Nested OrderedMap values are
// merged recursively; non-map values from src overwrite dst. Existing key order
// is preserved and newly introduced keys are appended in source order.
func mergeOrderedMapInto(dst, src *schemas.OrderedMap) {
	if dst == nil || src == nil {
		return
	}
	src.Range(func(key string, srcVal interface{}) bool {
		if srcMap, ok := toOrderedMap(srcVal); ok && srcMap != nil {
			if dstVal, exists := dst.Get(key); exists {
				if dstMap, ok := toOrderedMap(dstVal); ok && dstMap != nil {
					mergeOrderedMapInto(dstMap, srcMap)
					dst.Set(key, dstMap)
					return true
				}
			}
		}
		dst.Set(key, srcVal)
		return true
	})
}

func newAnthropicOutputFormatOrderedMap(schemaObj any) *schemas.OrderedMap {
	// Normalize multi-type arrays (["string","null"], ["string","integer"]) into anyOf branches
	// so Bedrock's schema validator accepts them. Map inputs use the in-memory normalizer;
	// json.RawMessage / []byte inputs use the sjson-based normalizer to avoid map round-trips.
	// OrderedMap schemas are passed through unchanged.
	switch v := schemaObj.(type) {
	case map[string]interface{}:
		schemaObj = anthropic.NormalizeSchemaForAnthropic(v)
	case json.RawMessage:
		schemaObj = anthropic.NormalizeSchemaForAnthropicRaw(v)
	case []byte:
		schemaObj = anthropic.NormalizeSchemaForAnthropicRaw(json.RawMessage(v))
	}
	return schemas.NewOrderedMapFromPairs(
		schemas.KV("type", "json_schema"),
		schemas.KV("schema", schemaObj),
	)
}

// appendAnthropicBetaToFields merges a single beta header value into
// additionalModelRequestFields.anthropic_beta without creating duplicates.
// This is needed for Bedrock: the outer HTTP anthropic-beta header is consumed
// by Bedrock's edge and NOT forwarded to the underlying Claude model; the value
// must live in additionalModelRequestFields so Bedrock passes it through.
func appendAnthropicBetaToFields(fields *schemas.OrderedMap, header string) {
	if fields == nil || header == "" {
		return
	}
	var existing []string
	if raw, ok := fields.Get("anthropic_beta"); ok {
		existing, _ = anthropicBetaValues(raw)
	}
	for _, h := range existing {
		if h == header {
			return
		}
	}
	fields.Set("anthropic_beta", append(existing, header))
}

// anthropicBetaValues reads an anthropic_beta value as a fresh string slice.
// ok is false when the value is neither a string nor a list of strings; the
// string entries of a mixed list are still returned.
func anthropicBetaValues(raw any) (values []string, ok bool) {
	switch v := raw.(type) {
	case []string:
		return append([]string(nil), v...), true
	case []interface{}:
		ok = true
		for _, item := range v {
			if s, isString := item.(string); isString {
				values = append(values, s)
			} else {
				ok = false
			}
		}
		return values, ok
	case string:
		if v == "" {
			return nil, true
		}
		return []string{v}, true
	}
	return nil, false
}

// applyBedrockThinkingDisplayUpdates settles thinking.display:"updates" on a Converse thinking
// config. A model that takes it gets the beta in additionalModelRequestFields, where Bedrock's edge
// leaves it for the model; any other model gets "omitted", which Bedrock accepts everywhere and which
// is what "updates" returns on a model that writes no progress updates.
func applyBedrockThinkingDisplayUpdates(bedrockReq *BedrockConverseRequest, caps schemas.ModelCaps, thinkingConfig map[string]any) {
	if thinkingConfig["display"] != anthropic.AnthropicThinkingDisplayUpdates {
		return
	}
	if anthropic.SupportsThinkingDisplayUpdates(caps) {
		appendAnthropicBetaToFields(bedrockReq.AdditionalModelRequestFields, anthropic.AnthropicThinkingDisplayUpdatesBetaHeader)
		return
	}
	thinkingConfig["display"] = "omitted"
}

// applyBedrockThinkingBlockBinding attaches the caller's thinking.block_binding to a Converse
// thinking config that can carry it (adaptive or enabled), with its beta in
// additionalModelRequestFields.anthropic_beta, where Bedrock's edge leaves it for the model.
// Converse honors the setting but returns no input_transformations.
func applyBedrockThinkingBlockBinding(fields *schemas.OrderedMap, binding *schemas.ReasoningBlockBinding) {
	if fields == nil || binding == nil || binding.PrefixMismatchBehavior == nil || !anthropic.ProviderFeatures[schemas.Bedrock].ThinkingBinding {
		return
	}
	raw, ok := fields.Get("thinking")
	if !ok {
		return
	}
	if thinkingType, _ := converseThinkingFields(raw); thinkingType != "adaptive" && thinkingType != "enabled" {
		return
	}
	value := map[string]any{"prefix_mismatch_behavior": *binding.PrefixMismatchBehavior}
	// The merge copies only the top level, so write into a copy, never the caller's object.
	switch thinking := raw.(type) {
	case map[string]any:
		thinking = maps.Clone(thinking)
		thinking["block_binding"] = value
		fields.Set("thinking", thinking)
	case *schemas.OrderedMap:
		thinking = thinking.Clone()
		thinking.Set("block_binding", value)
		fields.Set("thinking", thinking)
	}
	appendAnthropicBetaToFields(fields, anthropic.AnthropicThinkingBindingControlsBetaHeader)
}

// converseThinkingFields reads a Converse thinking object's type and whether it carries
// block_binding. It is a plain map when built here or sent as HTTP extra params, and an
// *OrderedMap when a Go SDK caller passes one in additionalModelRequestFieldPaths.
func converseThinkingFields(raw any) (thinkingType any, hasBinding bool) {
	switch thinking := raw.(type) {
	case map[string]any:
		_, hasBinding = thinking["block_binding"]
		return thinking["type"], hasBinding
	case *schemas.OrderedMap:
		thinkingType, _ = thinking.Get("type")
		_, hasBinding = thinking.Get("block_binding")
		return thinkingType, hasBinding
	}
	return nil, false
}

// converseThinkingBlockBinding reads a Converse thinking.block_binding, which arrives as an
// *OrderedMap (HTTP unmarshal) or a map (in-process). Nil when absent or not an object.
func converseThinkingBlockBinding(value interface{}) *schemas.ReasoningBlockBinding {
	binding, ok := schemas.SafeExtractOrderedMap(value)
	if !ok || binding == nil {
		return nil
	}
	out := &schemas.ReasoningBlockBinding{}
	if behavior, set := binding.Get("prefix_mismatch_behavior"); set {
		if s, ok := schemas.SafeExtractString(behavior); ok {
			out.PrefixMismatchBehavior = &s
		}
	}
	return out
}

// applyBedrockDropBlockRetry gives a Converse request, on the retry after a "bound to a
// different conversation" 400, the "drop_block" binding so the host drops only the bad block.
// A model that thinks with no thinking config (Fable, Mythos) gets the adaptive default it
// already ran, since Converse refuses the binding without thinking.type. A caller's own
// binding is never replaced. The first attempt records whether that retry could change it:
// applyBedrockThinkingBlockBinding binds only an adaptive or enabled thinking config.
func applyBedrockDropBlockRetry(ctx *schemas.BifrostContext, req *BedrockConverseRequest, model string) {
	if req == nil {
		return
	}
	if !anthropic.ThinkingDropBlockRetry(ctx) {
		noBindingSlot := false
		if req.AdditionalModelRequestFields != nil {
			if raw, ok := req.AdditionalModelRequestFields.Get("thinking"); ok {
				thinkingType, _ := converseThinkingFields(raw)
				noBindingSlot = thinkingType != "adaptive" && thinkingType != "enabled"
			}
		}
		anthropic.MarkThinkingDropBlockNoop(ctx, noBindingSlot)
		return
	}
	if !schemas.IsAnthropicModelFamily(ctx, model) {
		return
	}
	if req.AdditionalModelRequestFields == nil {
		req.AdditionalModelRequestFields = schemas.NewOrderedMap()
	}
	raw, ok := req.AdditionalModelRequestFields.Get("thinking")
	if !ok {
		req.AdditionalModelRequestFields.Set("thinking", map[string]any{"type": "adaptive"})
	} else if _, set := converseThinkingFields(raw); set {
		return
	}
	applyBedrockThinkingBlockBinding(req.AdditionalModelRequestFields, dropBlockThinkingBinding)
}

var dropBlockThinkingBinding = &schemas.ReasoningBlockBinding{PrefixMismatchBehavior: new(anthropic.AnthropicPrefixMismatchDropBlock)}

// applyBedrockFineGrainedToolStreaming opts a Claude Converse request into
// fine-grained tool streaming. Without it Claude emits tool input one complete
// JSON value at a time, so a long argument arrives as one burst after a long
// silence. Converse has no slot for the per-tool eager_input_streaming flag
// and Bedrock's edge consumes the outer anthropic-beta header, so the beta
// must ride in additionalModelRequestFields.anthropic_beta.
//
// eagerFlags holds each custom function tool's eager_input_streaming value.
// The beta is added when a tool sets it to true, the caller's anthropic-beta
// asks for it, or a tool leaves it unset and
// anthropic.ShouldDefaultEagerInputStreaming holds for the model. A request
// whose custom tools all set it to false is left alone.
func applyBedrockFineGrainedToolStreaming(ctx *schemas.BifrostContext, bedrockReq *BedrockConverseRequest, model string, caps schemas.ModelCaps, eagerFlags []*bool) {
	if len(eagerFlags) == 0 || !schemas.IsAnthropicModelFamily(ctx, model) {
		return
	}
	if !caps.SupportsEagerInputStreaming(anthropic.ProviderFeatures[schemas.Bedrock].EagerInputStreaming) {
		return
	}
	want, hasUnset := false, false
	for _, flag := range eagerFlags {
		if flag == nil {
			hasUnset = true
		} else if *flag {
			want = true
		}
	}
	if !want {
		for _, beta := range anthropic.MergeBetaHeaders(ctx, nil) {
			if strings.HasPrefix(beta, anthropic.AnthropicEagerInputStreamingBetaHeaderPrefix) {
				want = true
				break
			}
		}
	}
	if !want && hasUnset {
		want = anthropic.ShouldDefaultEagerInputStreaming(schemas.Bedrock, caps.Model())
	}
	if !want {
		return
	}
	if bedrockReq.AdditionalModelRequestFields == nil {
		bedrockReq.AdditionalModelRequestFields = schemas.NewOrderedMap()
	}
	appendAnthropicBetaToFields(bedrockReq.AdditionalModelRequestFields, anthropic.AnthropicEagerInputStreamingBetaHeader)
}

// ensureChatToolConfigForConversation ensures toolConfig is present when tool content exists
func ensureChatToolConfigForConversation(ctx context.Context, bifrostReq *schemas.BifrostChatRequest, bedrockReq *BedrockConverseRequest) {
	if bedrockReq.ToolConfig != nil {
		return // Already has tool config
	}

	hasToolContent, tools := extractToolsFromConversationHistory(ctx, bifrostReq.Input)
	if hasToolContent && len(tools) > 0 {
		bedrockReq.ToolConfig = &BedrockToolConfig{Tools: tools}
	}
}

// convertMessages converts Bifrost messages to Bedrock format
// Returns regular messages and system messages separately.
// The ctx is propagated to URL fetches inside individual messages.
//
// model is the canonical model id, carried down to the content-block converters because
// two source unions are model-dependent: see schemas.BedrockModelSupportsS3Location.
func convertMessages(ctx context.Context, model string, bifrostMessages []schemas.ChatMessage) ([]BedrockMessage, []BedrockSystemMessage, error) {
	docNamer := newBedrockDocNamer()
	var messages []BedrockMessage
	var systemMessages []BedrockSystemMessage

	// Set once the leading system prompt ends (first non-system message). A system/developer
	// message after that point is a mid-conversation reminder and is inlined in place as a
	// user turn, folded into the preceding user turn when there is one (Converse requires
	// alternating roles). Hoisting it into `system` grows the prompt front on every turn and
	// invalidates Bedrock's prefix cache for the whole conversation behind it; same rule as
	// the Responses path (ConvertBifrostMessagesToBedrockMessages with inlineSystemReminders).
	seenNonSystemMessage := false

	// Reminder blocks with no preceding user turn to fold back into, held until the next user turn
	// arrives. Giving them a turn of their own instead would read as assistant, user, user once
	// that turn lands, and Converse turns have to alternate.
	var pendingReminderBlocks []BedrockContentBlock
	trimInlineJoin := schemas.ResolveModelCaps(schemas.Bedrock, model).StripsUserTurnTrailingWhitespace(anthropic.DefaultStripsUserTurnTrailingWhitespace(model))

	// if only system / developer message is there, convert it to user message (since openai allows it)
	if len(bifrostMessages) == 1 && (bifrostMessages[0].Role == schemas.ChatMessageRoleSystem || bifrostMessages[0].Role == schemas.ChatMessageRoleDeveloper) {
		msg := bifrostMessages[0]
		msg.Role = schemas.ChatMessageRoleUser
		bedrockMsg, err := convertMessage(ctx, model, msg, docNamer)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to convert message: %w", err)
		}
		if len(bedrockMsg.Content) > 0 {
			return []BedrockMessage{bedrockMsg}, nil, nil
		}
	}

	for i := 0; i < len(bifrostMessages); i++ {
		msg := bifrostMessages[i]
		switch msg.Role {
		case schemas.ChatMessageRoleSystem, schemas.ChatMessageRoleDeveloper:
			if seenNonSystemMessage {
				// Mid-conversation reminder: inline in place (see seenNonSystemMessage).
				if reminder := convertChatSystemReminderToBedrockUserMessage(msg); reminder != nil {
					if n := len(messages); n > 0 && messages[n-1].Role == BedrockMessageRoleUser {
						if trimInlineJoin {
							trimUserTurnTail(messages[n-1].Content)
						}
						messages[n-1].Content = append(messages[n-1].Content, reminder.Content...)
					} else {
						pendingReminderBlocks = append(pendingReminderBlocks, reminder.Content...)
					}
				}
				continue
			}
			// Leading system prompt: hoist into `system`.
			systemMsgs, err := convertSystemMessages(msg)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to convert system message: %w", err)
			}
			systemMessages = append(systemMessages, systemMsgs...)

		case schemas.ChatMessageRoleUser, schemas.ChatMessageRoleAssistant:
			seenNonSystemMessage = true
			// Convert regular message
			bedrockMsg, err := convertMessage(ctx, model, msg, docNamer)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to convert message: %w", err)
			}
			if len(pendingReminderBlocks) > 0 {
				if bedrockMsg.Role == BedrockMessageRoleUser {
					// The reminder came before this turn in the input, so it leads the content and
					// its cachePoint closes the cacheable prefix just ahead of the fresh user text.
					bedrockMsg.Content = append(pendingReminderBlocks, bedrockMsg.Content...)
				} else {
					// assistant, reminder, assistant: the reminder still needs a user turn of its
					// own, and putting it here is what keeps the roles alternating.
					messages = append(messages, BedrockMessage{Role: BedrockMessageRoleUser, Content: pendingReminderBlocks})
				}
				pendingReminderBlocks = nil
			}
			messages = append(messages, bedrockMsg)

		case schemas.ChatMessageRoleTool:
			seenNonSystemMessage = true
			// Collect all consecutive tool messages and group them into a single user message
			var toolMessages []schemas.ChatMessage
			toolMessages = append(toolMessages, msg)

			// Look ahead for more consecutive tool messages
			for j := i + 1; j < len(bifrostMessages) && bifrostMessages[j].Role == schemas.ChatMessageRoleTool; j++ {
				toolMessages = append(toolMessages, bifrostMessages[j])
				i = j
			}

			// Convert all collected tool messages into a single Bedrock message
			bedrockMsg, err := convertToolMessages(ctx, model, toolMessages)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to convert tool messages: %w", err)
			}
			if len(pendingReminderBlocks) > 0 {
				// Tool results carry the user role, so the reminder folds into this turn rather than
				// opening a second one. It trails the toolResult blocks, which stay at the front of
				// the turn they answer.
				bedrockMsg.Content = append(bedrockMsg.Content, pendingReminderBlocks...)
				pendingReminderBlocks = nil
			}
			messages = append(messages, bedrockMsg)

		default:
			return nil, nil, fmt.Errorf("unsupported message role: %s", msg.Role)
		}
	}

	// A reminder that ends the conversation has no later turn to fold into. It becomes the final
	// user turn, which is the shape Converse wants at the tail anyway.
	if len(pendingReminderBlocks) > 0 {
		messages = append(messages, BedrockMessage{Role: BedrockMessageRoleUser, Content: pendingReminderBlocks})
	}

	return messages, systemMessages, nil
}

// reasoningSignatureForBedrock returns sig only when it is a non-empty string.
// A valid reasoning signature is a non-empty crypto token (Anthropic always emits
// one, and Bedrock requires it on those reasoning blocks). Other families emit an
// empty signature (MiniMax sends "") or none (Nova); echoing
// reasoningContent.reasoningText.signature:"" back 400s with "This model doesn't
// support the reasoningContent.reasoningText.signature field". Returning nil lets
// omitempty drop the field (a non-nil *string to "" would still serialize as "").
func reasoningSignatureForBedrock(sig *string) *string {
	if sig == nil || *sig == "" {
		return nil
	}
	return sig
}

// extraParamStringSlice reads a string-array extra param. Over HTTP,
// BedrockConverseRequest.UnmarshalJSON keeps unknown fields as json.RawMessage,
// which schemas.SafeExtractStringSlice does not decode; in-process callers pass
// Go values, which it does. A JSON null is absent, as a nil Go value would be.
func extraParamStringSlice(value any) ([]string, bool) {
	if raw, ok := value.(json.RawMessage); ok {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return nil, false
		}
		var out []string
		if err := sonic.Unmarshal(raw, &out); err != nil {
			return nil, false
		}
		return out, true
	}
	return schemas.SafeExtractStringSlice(value)
}

// extraParamStringPointer is extraParamStringSlice for a string extra param. A
// JSON null decodes into a string without error, so it is checked first: a
// pointer to "" would read as an explicit setting and suppress a caller's default.
func extraParamStringPointer(value any) (*string, bool) {
	if raw, ok := value.(json.RawMessage); ok {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return nil, false
		}
		var out string
		if err := sonic.Unmarshal(raw, &out); err != nil {
			return nil, false
		}
		return &out, true
	}
	return schemas.SafeExtractStringPointer(value)
}

// foreignRedactedContentPrefix marks a redactedContent blob Bifrost wrapped for a
// Converse client. Converse types redactedContent as a blob, so strict SDKs
// base64-decode it; a non-Bedrock upstream's token (an OpenAI Fernet token) is not
// standard base64 and fails that decode (#7514). The prefix lets the next turn
// unwrap it back to the exact token the upstream minted.
const foreignRedactedContentPrefix = "bifrost:redacted:v1:"

// encodeRedactedContentForConverse leaves a canonical base64 blob (every native
// Bedrock blob) untouched and wraps anything else. Canonical, not merely decodable:
// SDKs replay the decoded bytes re-encoded, so only a canonical blob comes back
// byte-identical.
//
// A wrapped token also carries the reasoning item id it was issued under
// (providerUtils.EmbedReasoningItemID). OpenAI and Azure bind encrypted reasoning
// to that id and reject a replay under any other, and Converse has no field for it
// (#7729). No provider gate is needed: the wrapper is Bifrost's own and is always
// unwrapped on ingress, so the id never reaches an upstream inside a payload.
//
// The canonical check only guesses at origin from the token's characters. A caller
// that knows a non-Bedrock upstream served the token wraps it with
// wrapRedactedContentForConverse instead, since a foreign token can be canonical too.
func encodeRedactedContentForConverse(id *string, token string) string {
	if decoded, err := base64.StdEncoding.DecodeString(token); err == nil && base64.StdEncoding.EncodeToString(decoded) == token {
		return token
	}
	return wrapRedactedContentForConverse(id, token)
}

// isConverseBlob reports whether token can be sent upstream as Converse redactedContent.
// The field is a blob, so a token that is not canonical base64 cannot even deserialize:
// Bedrock answers 400 SerializationException with an empty message, which names no
// reasoning token and so never triggers the strip-and-retry fail-soft. Such a token was
// minted by another host (Mantle hands back the bare rsn_ token Bedrock base64-wraps)
// and could not verify here anyway, so the replay drops it instead.
func isConverseBlob(token string) bool {
	decoded, err := base64.StdEncoding.DecodeString(token)
	return err == nil && token != "" && base64.StdEncoding.EncodeToString(decoded) == token
}

// wrapRedactedContentForConverse wraps token unconditionally, embedding id.
func wrapRedactedContentForConverse(id *string, token string) string {
	return base64.StdEncoding.EncodeToString([]byte(foreignRedactedContentPrefix + providerUtils.EmbedReasoningItemID(id, token)))
}

// decodeRedactedContentFromConverse unwraps a blob encodeRedactedContentForConverse
// wrapped, returning the reasoning item id it carried (nil if none) and the
// upstream's token. Every other blob comes back unchanged with a nil id.
func decodeRedactedContentFromConverse(blob string) (*string, string) {
	decoded, err := base64.StdEncoding.DecodeString(blob)
	if err != nil {
		return nil, blob
	}
	token, ok := strings.CutPrefix(string(decoded), foreignRedactedContentPrefix)
	if !ok {
		return nil, blob
	}
	if id, rest, found := providerUtils.ExtractReasoningItemID(token); found {
		return id, rest
	}
	return nil, token
}

// bedrockTopLevelCacheControl reads Anthropic's request-level cache_control (automatic caching)
// out of ExtraParams. The value arrives as *schemas.CacheControl from the Anthropic ingress, as
// json.RawMessage from the InvokeModel ingress and as a decoded map from the /v1 routes. Returns
// nil when the field is absent, unparseable or not an ephemeral marker.
func bedrockTopLevelCacheControl(extraParams map[string]interface{}) *schemas.CacheControl {
	raw, ok := extraParams["cache_control"]
	if !ok || raw == nil {
		return nil
	}
	var cc *schemas.CacheControl
	switch v := raw.(type) {
	case *schemas.CacheControl:
		cc = v
	case schemas.CacheControl:
		cc = &v
	default:
		var data []byte
		switch b := v.(type) {
		case json.RawMessage:
			data = b
		case []byte:
			data = b
		default:
			var err error
			if data, err = providerUtils.MarshalSorted(v); err != nil {
				return nil
			}
		}
		var parsed schemas.CacheControl
		if sonic.Unmarshal(data, &parsed) != nil {
			return nil
		}
		cc = &parsed
	}
	if cc == nil || cc.Type != schemas.CacheControlTypeEphemeral {
		return nil
	}
	return cc
}

// converseLiftedParams are the extra params the Converse converters move into typed request
// fields (stop, applyBedrockExtraParams) and then delete from the extra params they merge.
var converseLiftedParams = [...]string{"stop", "guardrailConfig", "additionalModelRequestFieldPaths",
	"additionalModelResponseFieldPaths", "performanceConfig", "promptVariables", "requestMetadata"}

// withoutConverseOnlyParams returns extraParams minus the keys Converse has no slot for:
// "cache_control" (turned into a cachePoint by the caller) and "safeguards" (a request that
// reaches Converse was gated off InvokeModel, and Bedrock rejects the field there). It clones
// when one of them, or a key the converters lift and delete (converseLiftedParams), is present:
// the map belongs to the Bifrost request, which retries, fallbacks and key selection convert
// again, so it is never written.
func withoutConverseOnlyParams(extraParams map[string]interface{}) map[string]interface{} {
	_, hasCacheControl := extraParams["cache_control"]
	_, hasSafeguards := extraParams["safeguards"]
	lifted := false
	for i := 0; !lifted && i < len(converseLiftedParams); i++ {
		_, lifted = extraParams[converseLiftedParams[i]]
	}
	if !hasCacheControl && !hasSafeguards && !lifted {
		return extraParams
	}
	out := maps.Clone(extraParams)
	delete(out, "cache_control")
	delete(out, "safeguards")
	return out
}

// applyBedrockAutomaticCachePoint translates Anthropic automatic caching (a top-level
// cache_control) into the Converse cachePoint Bedrock understands. Converse has no request-level
// marker, so the breakpoint goes where the Claude API puts it: after the last cacheable block,
// walking backward past blocks that cannot carry one (reasoning, empty text, existing markers),
// across messages and then the system prompt. When that block already ends in an explicit marker,
// a matching TTL is a no-op and a different one is a caller error, matching the Claude API (which
// answers both with a 400 rather than silently picking one retention). Runs before the
// cache-point gate and clamp so unsupported models still have it stripped and the 4-marker cap
// still applies.
func applyBedrockAutomaticCachePoint(req *BedrockConverseRequest, cc *schemas.CacheControl) error {
	if req == nil || cc == nil {
		return nil
	}
	// Unlike block-level markers, which newBedrockCachePoint normalizes to the default, an
	// automatic marker with a TTL Bedrock cannot honour is rejected, as on the Claude API.
	if cc.TTL != nil && *cc.TTL != "" && *cc.TTL != "5m" && *cc.TTL != "1h" {
		return providerUtils.InvalidRequestErrorf("top-level cache_control ttl %q is not supported: Bedrock accepts \"5m\" or \"1h\"", *cc.TTL)
	}
	marker := newBedrockCachePoint(cc.TTL)
	for i := len(req.Messages) - 1; i >= 0; i-- {
		content := req.Messages[i].Content
		for j := len(content) - 1; j >= 0; j-- {
			if !isBedrockCacheableBlock(&content[j]) {
				continue
			}
			if j+1 < len(content) && content[j+1].CachePoint != nil {
				return checkAutomaticCachePointTTL(content[j+1].CachePoint, marker)
			}
			if tr := content[j].ToolResult; tr != nil && len(tr.Content) > 0 && tr.Content[len(tr.Content)-1].CachePoint != nil {
				return checkAutomaticCachePointTTL(tr.Content[len(tr.Content)-1].CachePoint, marker)
			}
			req.Messages[i].Content = slices.Insert(content, j+1, BedrockContentBlock{CachePoint: marker})
			return nil
		}
	}
	for i := len(req.System) - 1; i >= 0; i-- {
		if req.System[i].Text == nil || *req.System[i].Text == "" {
			continue
		}
		if req.System[i].CachePoint != nil {
			return checkAutomaticCachePointTTL(req.System[i].CachePoint, marker)
		}
		if i+1 < len(req.System) && req.System[i+1].CachePoint != nil {
			return checkAutomaticCachePointTTL(req.System[i+1].CachePoint, marker)
		}
		req.System = slices.Insert(req.System, i+1, BedrockSystemMessage{CachePoint: marker})
		return nil
	}
	return nil
}

// checkAutomaticCachePointTTL compares an explicit marker with the automatic one that would have
// landed on the same block. An absent TTL is Bedrock's 5m default on both sides.
func checkAutomaticCachePointTTL(explicit, automatic *BedrockCachePoint) error {
	explicitTTL, automaticTTL := bedrockCachePointTTL(explicit), bedrockCachePointTTL(automatic)
	if explicitTTL == automaticTTL {
		return nil
	}
	return providerUtils.InvalidRequestErrorf("top-level cache_control ttl %q conflicts with the explicit cache_control ttl %q on the last cacheable block", automaticTTL, explicitTTL)
}

func bedrockCachePointTTL(cp *BedrockCachePoint) string {
	if cp.TTL == nil {
		return "5m"
	}
	return *cp.TTL
}

// isBedrockCacheableBlock reports whether a cachePoint may follow this message block.
func isBedrockCacheableBlock(block *BedrockContentBlock) bool {
	switch {
	case block.CachePoint != nil, block.ReasoningContent != nil:
		return false
	case block.Text != nil:
		return *block.Text != ""
	}
	return true
}

// newBedrockCachePoint builds a default cache point, attaching the TTL only for the values
// Bedrock accepts ("5m" | "1h"); anything else (e.g. Anthropic's "1m") is dropped to the default.
func newBedrockCachePoint(ttl *string) *BedrockCachePoint {
	cp := &BedrockCachePoint{Type: BedrockCachePointTypeDefault}
	if ttl != nil && (*ttl == "5m" || *ttl == "1h") {
		cp.TTL = ttl
	}
	return cp
}

// trimUserTurnTail strips trailing whitespace from the text that ends a user turn (a trailing
// cachePoint aside), called before an inlined reminder joins that turn on a model that strips it at
// the end of a turn (ModelCaps.StripsUserTurnTrailingWhitespace). Applied whether or not a
// cachePoint follows: see the anthropic twin.
func trimUserTurnTail(content []BedrockContentBlock) {
	k := len(content) - 1
	if k >= 0 && content[k].CachePoint != nil {
		k--
	}
	if k < 0 || content[k].Text == nil {
		return
	}
	// The pointer is replaced, not written through: it can alias the caller's request.
	if trimmed := strings.TrimRight(*content[k].Text, " \n\r\t"); trimmed != "" && len(trimmed) < len(*content[k].Text) {
		content[k].Text = new(trimmed)
	}
}

// convertChatSystemReminderToBedrockUserMessage is the Chat Completions twin of
// convertBifrostSystemReminderToBedrockUserMessage: a mid-conversation role:"system" chat message
// rendered as a user turn, each text wrapped in the <system-reminder> envelope (no trailing newline,
// see convertBifrostSystemReminderToBedrockUserMessage), with only the LAST breakpoint kept, as a
// cachePoint right after the text it closes over (an intermediate marker inside one message closes
// over nothing the final one does not, and would burn one of the four checkpoints). The breakpoint
// is taken from either dialect: a cache_control on a text block, or a standalone cachePoint block.
// Text-only, like the `system` branch it replaces. Returns nil when the message yields no text.
func convertChatSystemReminderToBedrockUserMessage(msg schemas.ChatMessage) *BedrockMessage {
	if msg.Content == nil {
		return nil
	}
	var contentBlocks []BedrockContentBlock
	wrap := func(text string) {
		wrapped := "<system-reminder>\n" + text + "\n</system-reminder>"
		contentBlocks = append(contentBlocks, BedrockContentBlock{Text: &wrapped})
	}
	// Whichever breakpoint comes last wins, in whichever dialect it arrived: a cache_control on a
	// text block (Anthropic) or a standalone cachePoint block after the content it closes over
	// (Converse-native, and the form convertSystemMessages preserves on the hoisted path). Reading
	// only the first kind drops the boundary a Converse-native client asked for.
	var lastBreakpointTTL *string
	breakpointAt := -1
	if msg.Content.ContentStr != nil {
		if *msg.Content.ContentStr != "" {
			wrap(*msg.Content.ContentStr)
		}
	} else if msg.Content.ContentBlocks != nil {
		for _, block := range msg.Content.ContentBlocks {
			if block.Text != nil && *block.Text != "" {
				wrap(*block.Text)
				if block.CacheControl != nil {
					lastBreakpointTTL, breakpointAt = block.CacheControl.TTL, len(contentBlocks)
				}
				continue
			}
			if block.CachePoint != nil {
				lastBreakpointTTL, breakpointAt = block.CachePoint.TTL, len(contentBlocks)
			}
		}
	}
	if len(contentBlocks) == 0 {
		return nil
	}
	if breakpointAt >= 0 {
		// A cachePoint ahead of every text still follows at least the first one, so the message
		// never opens with a cachePoint.
		contentBlocks = slices.Insert(contentBlocks, max(breakpointAt, 1), BedrockContentBlock{CachePoint: newBedrockCachePoint(lastBreakpointTTL)})
	}
	return &BedrockMessage{Role: BedrockMessageRoleUser, Content: contentBlocks}
}

// convertSystemMessages converts a Bifrost system message to Bedrock format
func convertSystemMessages(msg schemas.ChatMessage) ([]BedrockSystemMessage, error) {
	systemMsgs := []BedrockSystemMessage{}

	// Convert content
	if msg.Content.ContentStr != nil {
		systemMsgs = append(systemMsgs, BedrockSystemMessage{
			Text: msg.Content.ContentStr,
		})
	} else if msg.Content.ContentBlocks != nil {
		for _, block := range msg.Content.ContentBlocks {
			// Handle Bedrock native format where type may be empty but text is set directly
			blockType := block.Type
			if blockType == "" && block.Text != nil {
				blockType = schemas.ChatContentBlockTypeText
			}

			if blockType == schemas.ChatContentBlockTypeText && block.Text != nil {
				if block.GuardContent != nil {
					systemMsgs = append(systemMsgs, BedrockSystemMessage{
						GuardContent: newBedrockGuardContent(*block.Text, block.GuardContent.Qualifiers),
					})
				} else {
					systemMsgs = append(systemMsgs, BedrockSystemMessage{
						Text: block.Text,
					})
				}
				if block.CacheControl != nil {
					systemMsgs = append(systemMsgs, BedrockSystemMessage{
						CachePoint: newBedrockCachePoint(block.CacheControl.TTL),
					})
				}
			} else if block.CachePoint != nil {
				// Handle standalone cache point blocks
				systemMsgs = append(systemMsgs, BedrockSystemMessage{
					CachePoint: newBedrockCachePoint(block.CachePoint.TTL),
				})
			}
		}
	}

	return systemMsgs, nil
}

// bedrockDocumentPlaceholderText is inserted into a message whose content holds
// document blocks but no text block. Bedrock's Converse API requires a text block
// alongside documents ("A text block must be included when using documents"), and
// convertContentBlock separately strips empty/whitespace-only text blocks, so the
// placeholder has to be non-whitespace to survive both.
const bedrockDocumentPlaceholderText = "."

// hasBedrockDocumentBlock reports whether any of the content blocks is a document
// block, i.e. whether the message needs an accompanying text block.
func hasBedrockDocumentBlock(blocks []BedrockContentBlock) bool {
	for _, b := range blocks {
		if b.Document != nil {
			return true
		}
	}
	return false
}

// leadingBedrockReasoningBlockCount returns the number of reasoning content blocks
// at the head of the content slice, so an injected placeholder can be placed after
// them rather than before.
func leadingBedrockReasoningBlockCount(blocks []BedrockContentBlock) int {
	count := 0
	for _, b := range blocks {
		if b.ReasoningContent == nil {
			break
		}
		count++
	}
	return count
}

// convertMessage converts a Bifrost message to Bedrock format.
// The ctx is propagated to URL fetches inside content blocks.
func convertMessage(ctx context.Context, model string, msg schemas.ChatMessage, docNamer *bedrockDocNamer) (BedrockMessage, error) {
	bedrockMsg := BedrockMessage{
		Role: BedrockMessageRole(msg.Role),
	}

	var contentBlocks []BedrockContentBlock

	// Add reasoning content first
	if msg.ChatAssistantMessage != nil && len(msg.ChatAssistantMessage.ReasoningDetails) > 0 {
		shape := converseReasoningShape(model)
		for _, detail := range msg.ChatAssistantMessage.ReasoningDetails {
			// A labelled Claude token says which block it is. Redacted thinking goes back as
			// the redactedContent block it arrived as, whatever the model's shape (#10177).
			// A signature (a Bedrock stream's, bridged from Responses) signs an empty
			// reasoningText for Claude; any other model gets the bare token, as before.
			if detail.Type == schemas.BifrostReasoningDetailsTypeEncrypted && detail.Data != nil {
				if kind, payload, ok := schemas.ClaudeReasoningToken(*detail.Data); ok {
					if kind == schemas.ReasoningTokenKindRedacted {
						contentBlocks = append(contentBlocks, BedrockContentBlock{
							ReasoningContent: &BedrockReasoningContent{RedactedContent: new(providerUtils.ConverseRedactedContentFromClaudeData(payload))},
						})
						continue
					}
					if shape == schemas.BedrockReasoningShapeText && converseKeepsReasoningSignature(ctx, model, converseRequiresSignedReasoning(ctx, model)) {
						contentBlocks = append(contentBlocks, BedrockContentBlock{
							ReasoningContent: &BedrockReasoningContent{ReasoningText: &BedrockReasoningContentText{Text: new(""), Signature: new(payload)}},
						})
						continue
					}
					detail.Data = new(payload)
				}
			}
			if shape == schemas.BedrockReasoningShapeRedacted {
				// The encrypted blob replays as redactedContent. A model that also
				// verifies signatures (Grok) answers with signed reasoningText too, which
				// takes the text path below; the rest replays nothing.
				if detail.Type == schemas.BifrostReasoningDetailsTypeEncrypted && detail.Data != nil && isConverseBlob(*detail.Data) {
					contentBlocks = append(contentBlocks, BedrockContentBlock{
						ReasoningContent: &BedrockReasoningContent{RedactedContent: detail.Data},
					})
					continue
				}
				if !converseRequiresSignedReasoning(ctx, model) {
					continue
				}
			}
			if detail.Type == schemas.BifrostReasoningDetailsTypeText {
				// Claude verifies the signature on every thinking block it is
				// handed back and rejects an unsigned one in every serialisation
				// (#6624), so the block cannot be replayed at all; the turn's
				// text and tool calls still go through. Nova keeps receiving
				// unsigned blocks with the field omitted, as before.
				if reasoningSignatureForBedrock(detail.Signature) == nil && converseRequiresSignedReasoning(ctx, model) {
					continue
				}
				// Text must never reach Bedrock as nil. It is
				// `*string json:"text,omitempty"`, so a nil pointer drops the key
				// from the request rather than sending an explicit null, and
				// Converse rejects that with "reasoningContent.reasoningText.text
				// ... Member must not be null".
				//
				// This is reachable from Bifrost's own output: the streaming
				// ingress emits a reasoning detail carrying only a Signature on a
				// signature delta, and a client replaying that assistant turn
				// sends it straight back. Same defect as the Responses converter
				// (convertBifrostReasoningToBedrockReasoning), different entry
				// point.
				text := detail.Text
				if text == nil {
					text = schemas.Ptr("")
				}
				contentBlocks = append(contentBlocks, BedrockContentBlock{
					ReasoningContent: &BedrockReasoningContent{
						ReasoningText: &BedrockReasoningContentText{
							Text:      text,
							Signature: reasoningSignatureForBedrock(detail.Signature),
						},
					},
				})
			}
		}
	}

	// Convert text/image content
	if msg.Content != nil {
		textBlocks, err := convertContent(ctx, model, *msg.Content, docNamer)
		if err != nil {
			return BedrockMessage{}, fmt.Errorf("failed to convert content: %w", err)
		}
		contentBlocks = append(contentBlocks, textBlocks...)
	}

	// Add tool calls last (for assistant messages)
	if msg.ChatAssistantMessage != nil && msg.ChatAssistantMessage.ToolCalls != nil {
		for _, toolCall := range msg.ChatAssistantMessage.ToolCalls {
			contentBlocks = append(contentBlocks, convertToolCallToContentBlock(ctx, toolCall))
			if toolCall.CacheControl != nil {
				contentBlocks = append(contentBlocks, BedrockContentBlock{
					CachePoint: newBedrockCachePoint(toolCall.CacheControl.TTL),
				})
			}
		}
	}

	// Bedrock rejects a message whose content contains a document block with no
	// accompanying text block ("A text block must be included when using
	// documents"). Insert a placeholder so document-only messages still validate.
	if hasBedrockDocumentBlock(contentBlocks) {
		filtered := contentBlocks[:0]
		hasUsableText := false
		for _, b := range contentBlocks {
			if b.Text != nil {
				if strings.TrimSpace(*b.Text) == "" {
					continue
				}
				hasUsableText = true
			}
			filtered = append(filtered, b)
		}
		contentBlocks = filtered
		if !hasUsableText {
			at := leadingBedrockReasoningBlockCount(contentBlocks)
			withPlaceholder := make([]BedrockContentBlock, 0, len(contentBlocks)+1)
			withPlaceholder = append(withPlaceholder, contentBlocks[:at]...)
			withPlaceholder = append(withPlaceholder, BedrockContentBlock{
				Text: schemas.Ptr(bedrockDocumentPlaceholderText),
			})
			withPlaceholder = append(withPlaceholder, contentBlocks[at:]...)
			contentBlocks = withPlaceholder
		}
	}

	// BedrockMessage.Content has no `omitempty`, so a nil/empty slice here would
	// serialize as content:null and Bedrock rejects that outright (#2765).
	if len(contentBlocks) == 0 {
		contentBlocks = []BedrockContentBlock{{Text: schemas.Ptr(bedrockDocumentPlaceholderText)}}
	}

	bedrockMsg.Content = contentBlocks
	return bedrockMsg, nil
}

// convertToolMessages converts multiple consecutive Bifrost tool messages to a single Bedrock message.
// The ctx is propagated to URL fetches inside tool result image blocks.
func convertToolMessages(ctx context.Context, model string, msgs []schemas.ChatMessage) (BedrockMessage, error) {
	if len(msgs) == 0 {
		return BedrockMessage{}, fmt.Errorf("no tool messages provided")
	}

	bedrockMsg := BedrockMessage{
		Role: "user",
	}

	var contentBlocks []BedrockContentBlock

	for _, msg := range msgs {
		var toolResultContent []BedrockContentBlock
		// Converse ignores a cachePoint inside toolResult content, so the last marker trails the block.
		var cacheControl *schemas.CacheControl
		if content := schemas.FlattenToolResultMedia(msg.Content, schemas.IsImageBlock); content != msg.Content {
			flattened := msg
			flattened.Content = content
			msg = flattened
		}
		if msg.Content.ContentStr != nil {
			// Bedrock expects JSON to be a parsed object, not a string. The helper
			// validates, compacts, wraps arrays and primitives, falls back to a text
			// block for non-JSON, and refuses json documents Converse rejects (such
			// as objects carrying an empty-string key).
			toolResultContent = append(toolResultContent, tryParseJSONIntoContentBlock(*msg.Content.ContentStr))
		} else if msg.Content.ContentBlocks != nil {
			// A lone text block renders exactly like the equivalent string. Clients that
			// put cache_control on the last message send it as one block on that turn and
			// as a string afterwards, so a text/json flip would break the cached prefix.
			singleText := len(msg.Content.ContentBlocks) == 1
			for _, block := range msg.Content.ContentBlocks {
				switch block.Type {
				case schemas.ChatContentBlockTypeText:
					if block.Text != nil {
						if singleText {
							toolResultContent = append(toolResultContent, tryParseJSONIntoContentBlock(*block.Text))
						} else {
							toolResultContent = append(toolResultContent, BedrockContentBlock{
								Text: block.Text,
							})
						}
						if block.CacheControl != nil {
							cacheControl = block.CacheControl
						}
					}
				case schemas.ChatContentBlockTypeImage:
					if block.ImageURLStruct != nil {
						imageSource, err := convertImageToBedrockSource(ctx, model, block.ImageURLStruct.URL)
						if err != nil {
							return BedrockMessage{}, fmt.Errorf("failed to convert image in tool result: %w", err)
						}
						toolResultContent = append(toolResultContent, BedrockContentBlock{
							Image: imageSource,
						})
						if block.CacheControl != nil {
							cacheControl = block.CacheControl
						}
					}
				}
			}
		}

		if msg.ChatToolMessage == nil {
			return BedrockMessage{}, fmt.Errorf("tool message missing required ChatToolMessage")
		}

		if msg.ChatToolMessage.ToolCallID == nil {
			return BedrockMessage{}, fmt.Errorf("tool message missing required ToolCallID")
		}

		// Create tool result content block for this tool message
		status := "success"
		if msg.ChatToolMessage.IsError != nil && *msg.ChatToolMessage.IsError {
			status = "error"
		}
		toolResultBlock := BedrockContentBlock{
			ToolResult: &BedrockToolResult{
				ToolUseID: bedrockAliasToolUseID(*msg.ChatToolMessage.ToolCallID),
				Content:   toolResultContent,
				Status:    schemas.Ptr(status),
			},
		}

		contentBlocks = append(contentBlocks, toolResultBlock)
		if cacheControl != nil {
			contentBlocks = append(contentBlocks, BedrockContentBlock{
				CachePoint: newBedrockCachePoint(cacheControl.TTL),
			})
		}
	}

	bedrockMsg.Content = contentBlocks
	return bedrockMsg, nil
}

// convertContent converts Bifrost message content to Bedrock content blocks.
// The ctx is propagated to URL fetches inside individual content blocks; model reaches the
// per-block converter for the model-dependent s3Location source union.
func convertContent(ctx context.Context, model string, content schemas.ChatMessageContent, docNamer *bedrockDocNamer) ([]BedrockContentBlock, error) {
	var contentBlocks []BedrockContentBlock
	if content.ContentStr != nil && *content.ContentStr != "" {
		// Simple text content (skip empty strings as Bedrock rejects blank text)
		contentBlocks = append(contentBlocks, BedrockContentBlock{
			Text: content.ContentStr,
		})
	} else if content.ContentBlocks != nil {
		// Multi-modal content
		for _, block := range content.ContentBlocks {
			bedrockBlocks, err := convertContentBlock(ctx, model, block, docNamer)
			if err != nil {
				return nil, fmt.Errorf("failed to convert content block: %w", err)
			}
			contentBlocks = append(contentBlocks, bedrockBlocks...)
		}
	}

	return contentBlocks, nil
}

// convertContentBlock converts a Bifrost content block to Bedrock format.
// The ctx is propagated to URL fetches for image and document blocks; model gates the
// s3Location source union, which only some Converse backends resolve.
func convertContentBlock(ctx context.Context, model string, block schemas.ChatContentBlock, docNamer *bedrockDocNamer) ([]BedrockContentBlock, error) {
	// Handle Bedrock native format where type may be empty but text is set directly
	// This occurs when requests are sent in Bedrock's native format (e.g., from Claude Code)
	// In Bedrock format: {"text": "hello"} vs OpenAI format: {"type": "text", "text": "hello"}
	if block.Type == "" && block.Text != nil {
		block.Type = schemas.ChatContentBlockTypeText
	}

	switch block.Type {
	case schemas.ChatContentBlockTypeText:
		// NOTE: we are doing this because LiteLLM does this for empty text blocks.
		// Ideally we should not play with the payload - we should let the provider handle it.
		// But for now, we are doing this to avoid the API error.
		// Once the world onboards on Bifrost - we should remove these shitty patterns.
		if block.Text == nil || *block.Text == "" {
			// Skip nil or empty text as Bedrock rejects blank text content blocks
			return []BedrockContentBlock{}, nil
		}
		blocks := []BedrockContentBlock{
			{
				Text: block.Text,
			},
		}
		if block.GuardContent != nil {
			// Selectively-guarded text renders as a guardContent entry, not a text block.
			blocks[0] = BedrockContentBlock{GuardContent: newBedrockGuardContent(*block.Text, block.GuardContent.Qualifiers)}
		}
		// Cache point must be in a separate block
		if block.CacheControl != nil {
			blocks = append(blocks, BedrockContentBlock{
				CachePoint: newBedrockCachePoint(block.CacheControl.TTL),
			})
		}
		return blocks, nil

	case schemas.ChatContentBlockTypeImage:
		if block.ImageURLStruct == nil {
			return nil, fmt.Errorf("image_url block missing image_url field")
		}

		imageSource, err := convertImageToBedrockSource(ctx, model, block.ImageURLStruct.URL)
		if err != nil {
			return nil, fmt.Errorf("failed to convert image: %w", err)
		}
		blocks := []BedrockContentBlock{
			{
				Image: imageSource,
			},
		}
		if block.GuardContent != nil {
			guard, err := newBedrockGuardImage(imageSource)
			if err != nil {
				return nil, err
			}
			blocks[0] = BedrockContentBlock{GuardContent: guard}
		}
		// Cache point must be in a separate block
		if block.CacheControl != nil {
			blocks = append(blocks, BedrockContentBlock{
				CachePoint: newBedrockCachePoint(block.CacheControl.TTL),
			})
		}
		return blocks, nil

	case schemas.ChatContentBlockTypeFile:
		if block.File == nil {
			return nil, fmt.Errorf("file block missing file field")
		}

		document, err := materializeBedrockDocument(
			ctx,
			model,
			block.File.FileData,
			block.File.FileURL,
			block.File.Filename,
			block.File.FileType,
			block.File.FileContent,
			block.Citations,
			bedrockDocumentSourceOptional,
		)
		if err != nil {
			return nil, err
		}
		// The Converse API rejects duplicate document names within a
		// request (#7003): disambiguate via the request-scoped namer.
		document.Name = docNamer.name(document.Name)
		blocks := []BedrockContentBlock{{Document: document}}
		// Cache point must be in a separate block (#7613)
		if block.CacheControl != nil {
			blocks = append(blocks, BedrockContentBlock{
				CachePoint: newBedrockCachePoint(block.CacheControl.TTL),
			})
		}
		return blocks, nil
	case schemas.ChatContentBlockTypeInputAudio:
		// Bedrock doesn't support audio input in Converse API
		return nil, fmt.Errorf("audio input not supported in Bedrock Converse API")

	default:
		// Handle cache-point-only blocks (Type is empty but CachePoint is set)
		if block.Type == "" && block.CachePoint != nil {
			return []BedrockContentBlock{
				{
					CachePoint: newBedrockCachePoint(block.CachePoint.TTL),
				},
			}, nil
		}
		return nil, fmt.Errorf("unsupported content block type: %s", block.Type)
	}
}

// bedrockDocumentFormatFromPath resolves a Converse document format from a URL's
// object key, which is the only signal left for an s3:// reference: nothing is
// downloaded, so there is no Content-Type and no bytes to sniff.
//
// The extension is handed to bedrockDocumentFormat rather than matched here, so the
// two paths cannot disagree about which formats Converse accepts -- that function
// already takes a bare extension and owns the vocabulary.
func bedrockDocumentFormatFromPath(rawURL string) (string, bool) {
	path := rawURL
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	ext := strings.TrimPrefix(filepath.Ext(path), ".")
	if ext == "" {
		return "", false
	}
	format, _, ok := bedrockDocumentFormat(ext)
	return format, ok
}

// bedrockImageFormatFromPath derives a Converse image format from a URI's extension.
// Only needed on the s3Location path: nothing is downloaded there, so there is no
// Content-Type to read the format from, and Converse requires one on every image block.
// The four names are the formats Converse accepts.
func bedrockImageFormatFromPath(rawURL string) (string, error) {
	path := rawURL
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	switch strings.ToLower(strings.TrimPrefix(filepath.Ext(path), ".")) {
	case "png":
		return "png", nil
	case "gif":
		return "gif", nil
	case "webp":
		return "webp", nil
	case "jpg", "jpeg":
		return "jpeg", nil
	default:
		return "", providerUtils.InvalidRequestErrorf("cannot determine image format for %q: bedrock requires png, jpeg, gif or webp, and an s3:// reference carries no content type", rawURL)
	}
}

// convertImageToBedrockSource converts a Bifrost image URL to Bedrock image source.
// Converse has no url member on ImageSource, so an http(s) reference must travel as
// bytes: data: URLs are used directly, http(s) URLs are fetched and inlined. s3:// is
// the exception -- Converse resolves those itself via the s3Location union member. The
// ctx is propagated to the fetch so request cancellation/deadlines abort in-flight
// downloads.
func convertImageToBedrockSource(ctx context.Context, model, imageURL string) (*BedrockImageSource, error) {
	// Checked before sanitizing: SanitizeImageURL runs the default http/https allowlist
	// and would reject s3:// outright.
	if s3Loc, ok := bedrockS3LocationFromURL(imageURL); ok {
		if !schemas.BedrockModelSupportsS3Location(model) {
			return nil, bedrockS3LocationUnsupportedError(model, "image", imageURL, "as a data: URL")
		}
		format, err := bedrockImageFormatFromPath(imageURL)
		if err != nil {
			return nil, err
		}
		return &BedrockImageSource{
			Format: format,
			Source: BedrockImageSourceData{S3Location: s3Loc},
		}, nil
	} else if strings.HasPrefix(imageURL, "s3://") {
		// Same guard the document path carries, for the same reason: bedrockS3LocationFromURL
		// rejects a bucket with no object key, and falling through hands the reference to the
		// http(s) fetch path, whose "scheme s3 is not allowed" refusal is both a 500 and untrue
		// on a model that reads s3Location. The caller mistyped a URI; tell them that.
		return nil, providerUtils.InvalidRequestErrorf("invalid s3:// image reference %q: expected s3://bucket/key", imageURL)
	}

	sanitizedURL, err := schemas.SanitizeImageURL(imageURL)
	if err != nil {
		return nil, fmt.Errorf("failed to sanitize image URL: %w", err)
	}
	urlTypeInfo := schemas.ExtractURLTypeInfo(sanitizedURL)

	var encoded *string
	var mediaType string
	if urlTypeInfo.MediaType != nil {
		mediaType = *urlTypeInfo.MediaType
	}

	if urlTypeInfo.Type == schemas.ImageContentTypeBase64 && urlTypeInfo.DataURLWithoutPrefix != nil {
		encoded = urlTypeInfo.DataURLWithoutPrefix
	} else if ctx.Value(remoteMediaSkipKey{}) != nil {
		encoded = new(string)
	} else {
		fetchedMediaType, fetchedB64, fetchErr := providerUtils.FetchAndEncodeURL(ctx, sanitizedURL)
		if fetchErr != nil {
			return nil, fetchErr
		}
		// Prefer the response Content-Type over an extension-inferred media type.
		if fetchedMediaType != "" {
			mediaType = fetchedMediaType
		}
		encoded = &fetchedB64
	}

	if mt, _, err := mime.ParseMediaType(mediaType); err == nil {
		mediaType = mt
	}
	format := "jpeg"
	switch mediaType {
	case "image/png":
		format = "png"
	case "image/gif":
		format = "gif"
	case "image/webp":
		format = "webp"
	case "image/jpeg", "image/jpg":
		format = "jpeg"
	}

	return &BedrockImageSource{
		Format: format,
		Source: BedrockImageSourceData{
			Bytes: encoded,
		},
	}, nil
}

// chatNativeOutputConfig returns the native outputConfig for a json_schema response_format, or nil
// when the request keeps the synthetic bf_so_* tool.
func chatNativeOutputConfig(ctx *schemas.BifrostContext, caps schemas.ModelCaps, model string, params *schemas.ChatParameters, messages []BedrockMessage) json.RawMessage {
	if params == nil || params.ResponseFormat == nil || !supportsNativeStructuredOutput(caps) || claudePrefill(ctx, model, messages) {
		return nil
	}
	// Converse has no "none" choice: only the pinned bf_so_* tool keeps the model off the caller's tools.
	if len(params.Tools) > 0 && chatChoiceNone(params.ToolChoice) {
		return nil
	}
	rf, ok := schemas.ParseChatResponseFormat(params.ResponseFormat)
	if !ok || rf.Type != "json_schema" || !rf.HasJSONSchema() {
		return nil
	}
	name, _ := rf.Name()
	description, _ := rf.Description()
	var load claudeSchemaLoad
	for i := range params.Tools {
		if f := params.Tools[i].Function; f != nil && f.Strict != nil && *f.Strict {
			load.add(f.Parameters)
		}
	}
	return nativeOutputConfig(ctx, model, rf.RawSchema(), name, description, load)
}

func responsesNativeOutputConfig(ctx *schemas.BifrostContext, caps schemas.ModelCaps, model string, params *schemas.ResponsesParameters, messages []BedrockMessage) json.RawMessage {
	textConfig, tools := params.Text, params.Tools
	if textConfig == nil || textConfig.Format == nil || textConfig.Format.Type != "json_schema" || textConfig.Format.JSONSchema == nil ||
		!supportsNativeStructuredOutput(caps) || claudePrefill(ctx, model, messages) {
		return nil
	}
	// Converse has no "none" choice: only the pinned bf_so_* tool keeps the model off the caller's tools.
	if len(tools) > 0 && responsesChoiceNone(params.ToolChoice) {
		return nil
	}
	if _, acceptAll, err := textConfig.Format.JSONSchema.CompositeSchema(); err != nil || acceptAll {
		return nil
	}
	var name, description string
	if textConfig.Format.Name != nil {
		name = strings.TrimSpace(*textConfig.Format.Name)
	}
	if textConfig.Format.JSONSchema.Description != nil {
		description = *textConfig.Format.JSONSchema.Description
	}
	var load claudeSchemaLoad
	for i := range tools {
		if f := tools[i].ResponsesToolFunction; f != nil && f.Strict != nil && *f.Strict {
			load.add(f.Parameters)
		}
	}
	return nativeOutputConfig(ctx, model, extractJSONSchemaObject(textConfig.Format.JSONSchema), name, description, load)
}

// claudePrefill reports a trailing assistant message on Claude, which 400s beside an output format
// while the forced tool accepts it.
func claudePrefill(ctx *schemas.BifrostContext, model string, messages []BedrockMessage) bool {
	return len(messages) > 0 && messages[len(messages)-1].Role == BedrockMessageRoleAssistant && schemas.IsAnthropicModelFamily(ctx, model)
}

// claudeSchemaLoad counts the optional and union-typed properties of strict caller tools, which share
// Claude's structured-output limits with the output schema (verified live).
type claudeSchemaLoad struct {
	optional, unions int
}

func (l *claudeSchemaLoad) add(params *schemas.ToolFunctionParameters) {
	if params == nil {
		return
	}
	raw, err := providerUtils.MarshalSorted(params)
	if err != nil {
		return
	}
	walk := claudeSchemaWalk{schema: raw}
	walk.node(gjson.ParseBytes(raw), false)
	l.optional += walk.optional
	l.unions += walk.unions
}

// setNativeStructuredOutputStrict sets additionalModelRequestFields.text.format.strict for GPT, which
// otherwise treats outputConfig's schema as a hint (verified live); Claude 400s on the field.
func setNativeStructuredOutputStrict(ctx *schemas.BifrostContext, model string, req *BedrockConverseRequest) {
	if !schemas.IsOpenAIModelFamily(ctx, model) {
		return
	}
	if req.AdditionalModelRequestFields == nil {
		req.AdditionalModelRequestFields = schemas.NewOrderedMap()
	}
	existingText, hasText := req.AdditionalModelRequestFields.Get("text")
	if !hasText {
		req.AdditionalModelRequestFields.Set("text", map[string]any{"format": map[string]any{"strict": true}})
		return
	}
	text, format := schemas.NewOrderedMap(), schemas.NewOrderedMap()
	if om, ok := toOrderedMap(existingText); ok && om != nil {
		text = om
	}
	if existing, ok := text.Get("format"); ok {
		if om, ok := toOrderedMap(existing); ok && om != nil {
			format = om
		}
	}
	format.Set("strict", true)
	text.Set("format", format)
	req.AdditionalModelRequestFields.Set("text", text)
}

// GPT accepts a pin even with reasoning enabled. When caller tools are
// disabled, only the synthetic tool may run to produce the requested schema.
func shouldPinStructuredOutput(ctx *schemas.BifrostContext, caps schemas.ModelCaps, model string, thinking, none bool) bool {
	return (!thinking || (none && schemas.IsOpenAIModelFamily(ctx, model))) &&
		!caps.SyntheticSOToolChoiceOmitted(schemas.IsLlamaModelFamily(ctx, model)) &&
		caps.SupportsForcedToolChoice(schemas.DefaultSupportsForcedToolChoice(caps.Model()))
}

// supportsNativeStructuredOutput reports whether the model takes outputConfig.textFormat.
func supportsNativeStructuredOutput(caps schemas.ModelCaps) bool {
	model := caps.Model()
	fallback := anthropic.IsOpus47Plus(model) || anthropic.IsOpus5Plus(model) || anthropic.IsSonnet5Plus(model) ||
		anthropic.IsHaiku5Plus(model) || (schemas.IsAnthropicModel(model) && (strings.Contains(model, "-4-5") || strings.Contains(model, "-4-6"))) ||
		(schemas.IsOpenAIModel(model) && !strings.Contains(model, "gpt-oss"))
	return caps.SupportsNativeStructuredOutput(fallback)
}

// nativeOutputConfig builds Converse outputConfig.textFormat for schema, or returns nil when
// Claude would reject the schema. Callers check supportsNativeStructuredOutput first.
func nativeOutputConfig(ctx *schemas.BifrostContext, model string, schema json.RawMessage, name, description string, load claudeSchemaLoad) json.RawMessage {
	if len(schema) == 0 {
		return nil
	}
	// Core re-sends once with the synthetic tool after a grammar-limit rejection.
	if ctx != nil && ctx.Value(schemas.BifrostContextKeyStructuredOutputGrammarRetry) == schemas.StructuredOutputForceTool {
		return nil
	}
	if schemas.IsAnthropicModelFamily(ctx, model) {
		prepared, ok := prepareClaudeNativeSchema(schema, load)
		if !ok {
			return nil
		}
		schema = prepared
	} else if gjson.GetBytes(schema, "type").String() != "object" {
		// Non-Claude models answer a non-object schema with unconstrained text.
		return nil
	} else if !localRefsResolve(gjson.ParseBytes(schema)) {
		return nil
	} else if schemas.IsOpenAIModelFamily(ctx, model) && !gptStrictSchemaAccepted(gjson.ParseBytes(schema)) {
		return nil
	}
	// GPT answers a name outside [A-Za-z0-9_-] with 200 and no text.
	if bedrockUnsafeToolNameCharRegex.MatchString(name) {
		name = strings.Trim(bedrockUnsafeToolNameCharRegex.ReplaceAllString(name, "_"), "_")
	}
	if name == "" {
		name = "json_response"
	}
	config := BedrockOutputConfig{TextFormat: &BedrockOutputTextFormat{
		Type:      "json_schema",
		Structure: BedrockOutputTextStructure{JSONSchema: BedrockOutputJSONSchema{Schema: string(schema), Name: name}},
	}}
	if description != "" {
		config.TextFormat.Structure.JSONSchema.Description = &description
	}
	out, err := providerUtils.MarshalSorted(config)
	if err != nil {
		return nil
	}
	if ctx != nil {
		if _, stale := ctx.Value(schemas.BifrostContextKeyStructuredOutputToolName).(string); stale {
			ctx.ClearValue(schemas.BifrostContextKeyStructuredOutputToolName)
		}
	}
	return out
}

// gptStrictRejectedSchemaKeys are keywords Bedrock's GPT answers with a 400 or 500 under
// text.format.strict.
var gptStrictRejectedSchemaKeys = map[string]bool{
	"contains": true, "minContains": true, "maxContains": true, "unevaluatedItems": true, "not": true,
	"if": true, "then": true, "else": true,
	"propertyNames": true, "dependentRequired": true, "dependentSchemas": true, "unevaluatedProperties": true,
}

var gptStrictSchemaFormats = map[string]bool{
	"date-time": true, "time": true, "date": true, "duration": true, "email": true,
	"hostname": true, "ipv4": true, "ipv6": true, "uuid": true,
}

// gptStrictSchemaAccepted reports whether Bedrock's GPT takes the schema under text.format.strict.
func gptStrictSchemaAccepted(n gjson.Result) bool {
	if !n.IsObject() {
		return true
	}
	var typ, enum, properties, required gjson.Result
	ok := true
	each := func(v gjson.Result) {
		v.ForEach(func(_, sub gjson.Result) bool {
			ok = gptStrictSchemaAccepted(sub)
			return ok
		})
	}
	n.ForEach(func(k, v gjson.Result) bool {
		switch key := k.String(); {
		case gptStrictRejectedSchemaKeys[key]:
			ok = false
		case key == "uniqueItems":
			ok = v.Type != gjson.True
		case key == "format":
			ok = gptStrictSchemaFormats[v.String()]
		case key == "pattern":
			p := v.String()
			ok = !patternHasLookaroundOrBackref(p) && !strings.Contains(p, `\b`)
		case key == "type":
			typ = v
		case key == "enum":
			enum = v
		case key == "required":
			required = v
		case key == "properties":
			properties = v
			each(v)
		case key == "$defs", key == "definitions", key == "patternProperties", key == "prefixItems",
			key == "anyOf", key == "oneOf", key == "allOf":
			each(v)
		case key == "items", key == "additionalProperties":
			if v.IsArray() {
				each(v)
			} else {
				ok = gptStrictSchemaAccepted(v)
			}
		}
		return ok
	})
	if !ok {
		return false
	}
	if enum.Exists() && (len(enum.Array()) == 0 || typ.Type == gjson.String && !enumMatchesType(typ.Str, enum)) {
		return false
	}
	// A required name missing from properties answers 500.
	accepted := true
	required.ForEach(func(_, name gjson.Result) bool {
		accepted = properties.Get(gjson.Escape(name.String())).Exists()
		return accepted
	})
	return accepted
}

var claudeRejectedSchemaKeys = map[string]bool{
	"oneOf": true, "not": true,
	"minimum": true, "maximum": true, "exclusiveMinimum": true, "exclusiveMaximum": true, "multipleOf": true,
	"maxItems": true, "uniqueItems": true, "prefixItems": true, "contains": true, "minContains": true, "maxContains": true, "unevaluatedItems": true,
	"patternProperties": true, "propertyNames": true, "minProperties": true, "maxProperties": true,
	"dependentRequired": true, "dependentSchemas": true, "unevaluatedProperties": true,
}

var claudeSchemaFormats = map[string]bool{
	"date-time": true, "time": true, "date": true, "duration": true, "email": true,
	"hostname": true, "uri": true, "ipv4": true, "ipv6": true, "uuid": true,
}

const (
	claudeSchemaMaxOptionalProperties = 10
	claudeSchemaMaxUnionProperties    = 16
)

var regexBackreferenceRe = regexp.MustCompile(`\\[1-9]|\\k<`)

// prepareClaudeNativeSchema closes every object that leaves additionalProperties unset, which
// Claude requires, and reports false when the schema uses anything Claude structured output
// rejects so the caller keeps the synthetic tool. An unchanged schema is returned as-is.
func prepareClaudeNativeSchema(schema []byte, load claudeSchemaLoad) ([]byte, bool) {
	root := gjson.ParseBytes(schema)
	if !root.IsObject() {
		return nil, false
	}
	walk := claudeSchemaWalk{schema: schema}
	if !walk.node(root, root.Get("properties").Exists()) || walk.optional+load.optional > claudeSchemaMaxOptionalProperties ||
		walk.unions+load.unions > claudeSchemaMaxUnionProperties || schemaRefsRejected(root) {
		return nil, false
	}
	if len(walk.closeAt) == 0 {
		return schema, true
	}
	// One pass: insert the key before each recorded closing brace.
	const closing = `,"additionalProperties":false`
	slices.Sort(walk.closeAt)
	out := make([]byte, 0, len(schema)+len(walk.closeAt)*len(closing))
	prev := 0
	for _, at := range walk.closeAt {
		out = append(out, schema[prev:at]...)
		out = append(out, closing...)
		prev = at
	}
	return append(out, schema[prev:]...), true
}

// claudeSchemaWalk collects the closing-brace offsets of objects to close and the counts Bedrock limits.
type claudeSchemaWalk struct {
	schema   []byte
	closeAt  []int
	optional int
	unions   int
}

// claudeSchemaAnnotations are keys Claude accepts on every node.
var claudeSchemaAnnotations = map[string]bool{
	"title": true, "description": true, "default": true, "examples": true, "deprecated": true,
	"readOnly": true, "writeOnly": true, "$schema": true, "$id": true,
}

// claudeSchemaObjectKeys are the only other keys Claude accepts on an object node.
var claudeSchemaObjectKeys = map[string]bool{
	"type": true, "properties": true, "required": true, "additionalProperties": true, "$defs": true, "definitions": true,
}

// node checks one sub-schema, reporting false when Claude would reject it; needType requires a
// type or a combinator, which Claude asks of property, $defs, anyOf and items schemas.
func (w *claudeSchemaWalk) node(n gjson.Result, needType bool) bool {
	if !n.IsObject() {
		return false
	}
	var typ, properties, required, enum gjson.Result
	ok, closed, hasAllOf, conditional := true, false, false, false
	// structural counts anyOf/allOf/$ref; objectExtra counts keys an object node may not carry;
	// other counts non-annotation keys a combinator node may not carry.
	structural, objectExtra, other, typed := 0, 0, 0, false
	n.ForEach(func(k, v gjson.Result) bool {
		key := k.String()
		switch {
		case claudeSchemaAnnotations[key]:
		case key == "anyOf", key == "allOf", key == "$ref":
			structural++
			objectExtra++
			typed = true
		case claudeSchemaObjectKeys[key]:
			other++
		default:
			objectExtra++
			other++
		}
		switch {
		case claudeRejectedSchemaKeys[key]:
			ok = false
		case key == "type":
			typ, typed = v, true
		case key == "required":
			required = v
		case key == "minItems":
			ok = v.Int() <= 1
		case key == "format":
			ok = claudeSchemaFormats[v.String()]
		case key == "pattern":
			ok = !patternHasLookaroundOrBackref(v.String())
		case key == "enum":
			enum, typed = v, true
			ok = v.IsArray()
			v.ForEach(func(_, e gjson.Result) bool {
				ok = !e.IsObject() && !e.IsArray()
				return ok
			})
		case key == "const":
			typed = true
			ok = !v.IsObject() && !v.IsArray()
		case key == "additionalProperties":
			ok, closed = v.Type == gjson.False, true
		case key == "items":
			// Claude accepts an empty items schema.
			ok = w.node(v, !isEmptyJSONObject(v))
		case key == "if", key == "then", key == "else":
			conditional = true
			ok = w.node(v, false)
		case key == "anyOf", key == "allOf":
			hasAllOf = hasAllOf || key == "allOf"
			ok = v.IsArray()
			branches, refBranch := 0, false
			v.ForEach(func(_, branch gjson.Result) bool {
				branches++
				refBranch = refBranch || strings.Contains(branch.Raw, `"$ref"`)
				ok = w.node(branch, key == "anyOf")
				return ok
			})
			if ok && key == "allOf" && branches > 1 && refBranch {
				ok = false
			}
		case key == "properties", key == "$defs", key == "definitions":
			ok = v.IsObject()
			if key == "properties" {
				properties = v
			}
			v.ForEach(func(_, sub gjson.Result) bool {
				if key == "properties" && isUnionSchema(sub) {
					w.unions++
				}
				ok = w.node(sub, true)
				return ok
			})
		}
		return ok
	})
	if !ok || needType && !typed {
		return false
	}
	isObject := isObjectSchema(typ, properties)
	if isObject && objectExtra > 0 || structural > 1 || structural == 1 && other > 0 {
		return false
	}
	if enum.Exists() && !claudeEnumAccepted(typ, enum) {
		return false
	}
	// Live: Claude cannot merge allOf beside the node's own properties, and rejects if/then/else on objects.
	if hasAllOf && properties.Exists() || conditional && isObject {
		return false
	}
	if !isObject {
		return true
	}
	hasProperties, requiredNames := false, required.Array()
	properties.ForEach(func(name, _ gjson.Result) bool {
		hasProperties = true
		if !slices.ContainsFunc(requiredNames, func(r gjson.Result) bool { return r.Str == name.Str }) {
			w.optional++
		}
		return true
	})
	if !closed {
		// Closing an object that declares no properties would only allow {}.
		at := n.Index + len(n.Raw) - 1
		if !hasProperties || at <= 0 || at >= len(w.schema) || w.schema[at] != '}' {
			return false
		}
		w.closeAt = append(w.closeAt, at)
	}
	return true
}

// isEmptyJSONObject reports whether v is {}.
func isEmptyJSONObject(v gjson.Result) bool {
	empty := v.IsObject()
	v.ForEach(func(_, _ gjson.Result) bool {
		empty = false
		return false
	})
	return empty
}

// claudeEnumAccepted reports whether Claude takes this enum beside typ: non-empty, no type array,
// and every value matching a single type.
func claudeEnumAccepted(typ, enum gjson.Result) bool {
	if len(enum.Array()) == 0 || typ.IsArray() {
		return false
	}
	return !typ.Exists() || enumMatchesType(typ.String(), enum)
}

// enumMatchesType reports whether every enum value is an instance of the JSON Schema type name typ.
func enumMatchesType(typ string, enum gjson.Result) bool {
	matches := true
	enum.ForEach(func(_, e gjson.Result) bool {
		switch typ {
		case "string":
			matches = e.Type == gjson.String
		case "integer":
			matches = e.Type == gjson.Number && e.Num == math.Trunc(e.Num)
		case "number":
			matches = e.Type == gjson.Number
		case "boolean":
			matches = e.Type == gjson.True || e.Type == gjson.False
		case "null":
			matches = e.Type == gjson.Null
		}
		return matches
	})
	return matches
}

// patternHasLookaroundOrBackref reports a lookahead, lookbehind or backreference in a regex.
func patternHasLookaroundOrBackref(p string) bool {
	return strings.Contains(p, "(?=") || strings.Contains(p, "(?!") || strings.Contains(p, "(?<") || regexBackreferenceRe.MatchString(p)
}

// isUnionSchema reports whether a property uses a type array or anyOf, which Bedrock counts.
func isUnionSchema(sub gjson.Result) bool {
	union := false
	sub.ForEach(func(k, v gjson.Result) bool {
		union = (k.Str == "type" && v.IsArray() && len(v.Array()) > 1) || k.Str == "anyOf"
		return !union
	})
	return union
}

// isObjectSchema reports whether a subschema with this type and properties describes an object.
func isObjectSchema(typ, properties gjson.Result) bool {
	if !typ.Exists() {
		return properties.Exists()
	}
	if typ.IsArray() {
		for _, item := range typ.Array() {
			if item.Str == "object" {
				return true
			}
		}
		return false
	}
	return typ.Str == "object"
}

// schemaRefsRejected reports whether a $ref is one Claude rejects: anything but a literal
// #/$defs/<name> or #/definitions/<name> entry (verified live), or a recursive one.
func schemaRefsRejected(root gjson.Result) bool {
	if !strings.Contains(root.Raw, `"$ref"`) {
		return false
	}
	defs := map[string]gjson.Result{}
	for _, container := range []string{"$defs", "definitions"} {
		root.Get(gjson.Escape(container)).ForEach(func(name, def gjson.Result) bool {
			// A name needing JSON Pointer escapes is left out, so a ref to it is rejected.
			if !strings.ContainsAny(name.String(), "/~") {
				defs["#/"+container+"/"+name.String()] = def
			}
			return true
		})
	}
	for _, ref := range schemas.CollectToolSchemaReferences(root) {
		if _, known := defs[ref]; !known {
			return true
		}
	}
	edges := make(map[string][]string, len(defs))
	for ref, def := range defs {
		edges[ref] = schemas.CollectToolSchemaReferences(def)
	}
	return schemas.ToolSchemaReferenceGraphHasCycle(edges)
}

// localRefsResolve reports whether every $ref is a local JSON Pointer that resolves within root.
func localRefsResolve(root gjson.Result) bool {
	if !strings.Contains(root.Raw, `"$ref"`) {
		return true
	}
	for _, ref := range schemas.CollectToolSchemaReferences(root) {
		if ref == "#" {
			continue
		}
		if !strings.HasPrefix(ref, "#/") {
			return false
		}
		tokens := strings.Split(ref[2:], "/")
		for i, token := range tokens {
			tokens[i] = gjson.Escape(strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~"))
		}
		if !root.Get(strings.Join(tokens, ".")).Exists() {
			return false
		}
	}
	return true
}

// convertResponseFormatToTool converts a response_format parameter to a Bedrock tool
// Returns nil if no response_format is present or if it's not a json_schema type
// Ref: https://aws.amazon.com/blogs/machine-learning/structured-data-response-with-amazon-bedrock-prompt-engineering-and-tool-use/
func convertResponseFormatToTool(
	ctx *schemas.BifrostContext,
	model string,
	params *schemas.ChatParameters,
) (*BedrockTool, any) {
	if params == nil || params.ResponseFormat == nil {
		return nil, nil
	}

	rf, ok := schemas.ParseChatResponseFormat(params.ResponseFormat)
	if !ok || rf.Type != "json_schema" || !rf.HasJSONSchema() {
		return nil, nil
	}

	// Bedrock carries a tool's input schema as raw JSON, so the client's schema
	// bytes go through untouched: no re-encoding, no key reordering, no numeric
	// precision loss.
	schemaBytes := rf.RawSchema()
	if len(schemaBytes) == 0 {
		return nil, nil
	}

	// All Bedrock models (including Anthropic) use the synthetic `bf_so_*` tool
	// path; native `output_config.format` is intentionally avoided due to
	// Converse's inconsistent support across Claude variants.

	// Extract name and schema
	toolName, ok := rf.Name()
	if !ok || toolName == "" {
		toolName = "json_response"
	}

	// Extract description from schema if available
	description := "Returns structured JSON output"
	if desc := gjson.GetBytes(schemaBytes, "description"); desc.Type == gjson.String && desc.String() != "" {
		description = desc.String()
	}

	// set bifrost context key structured output tool name
	toolName = fmt.Sprintf("bf_so_%s", toolName)
	ctx.SetValue(schemas.BifrostContextKeyStructuredOutputToolName, toolName)

	// Create the Bedrock tool
	return &BedrockTool{
		ToolSpec: &BedrockToolSpec{
			Name:        toolName,
			Description: schemas.Ptr(description),
			InputSchema: BedrockToolInputSchema{
				JSON: schemaBytes,
			},
		},
	}, nil
}

// extractJSONSchemaObject returns a JSON Schema object from either the composite
// Schema field or the decomposed Type/Properties/Required/AdditionalProperties
// fields at the JSONSchema struct level. OpenAI-compat callers typically use the
// decomposed shape (matches OpenAI's flat `format.schema.{type, properties, ...}`
// wire format); explicit-composite callers use the Schema field.
//
// Returns json.RawMessage so downstream Anthropic normalization can operate on
// bytes (via NormalizeSchemaForAnthropicRaw) without a map round-trip, and so
// MarshalSorted on the result is a passthrough.
func extractJSONSchemaObject(s *schemas.ResponsesTextConfigFormatJSONSchema) json.RawMessage {
	if s == nil {
		return nil
	}
	if s.Schema != nil {
		b, err := providerUtils.MarshalSorted(*s.Schema)
		if err != nil {
			return nil
		}
		return json.RawMessage(b)
	}

	body := []byte(`{}`)
	var err error

	if s.Type != nil {
		body, err = sjson.SetBytes(body, "type", *s.Type)
		if err != nil {
			return nil
		}
	}
	if s.Properties != nil {
		propsB, mErr := providerUtils.MarshalSorted(*s.Properties)
		if mErr != nil {
			return nil
		}
		body, err = sjson.SetRawBytes(body, "properties", propsB)
		if err != nil {
			return nil
		}
	}
	if len(s.Required) > 0 {
		body, err = sjson.SetBytes(body, "required", s.Required)
		if err != nil {
			return nil
		}
	}
	if s.AdditionalProperties != nil {
		b, mErr := providerUtils.MarshalSorted(s.AdditionalProperties)
		if mErr != nil {
			return nil
		}
		body, err = sjson.SetRawBytes(body, "additionalProperties", b)
		if err != nil {
			return nil
		}
	}
	if s.Defs != nil {
		defsB, mErr := providerUtils.MarshalSorted(*s.Defs)
		if mErr != nil {
			return nil
		}
		body, err = sjson.SetRawBytes(body, "$defs", defsB)
		if err != nil {
			return nil
		}
	}
	if s.Definitions != nil {
		defsB, mErr := providerUtils.MarshalSorted(*s.Definitions)
		if mErr != nil {
			return nil
		}
		body, err = sjson.SetRawBytes(body, "definitions", defsB)
		if err != nil {
			return nil
		}
	}
	if s.Ref != nil {
		body, err = sjson.SetBytes(body, "$ref", *s.Ref)
		if err != nil {
			return nil
		}
	}
	if string(body) == `{}` {
		return nil
	}
	return json.RawMessage(body)
}

// convertTextFormatToTool converts a Responses text.format config to either a
// synthetic Bedrock tool or an Anthropic-native output_config.format value.
func convertTextFormatToTool(ctx *schemas.BifrostContext, model string, textConfig *schemas.ResponsesTextConfig) (*BedrockTool, any, error) {
	if textConfig == nil || textConfig.Format == nil {
		return nil, nil, nil
	}

	format := textConfig.Format
	if format.Type != "json_schema" {
		return nil, nil, nil
	}

	toolName := "json_response"
	if format.Name != nil && strings.TrimSpace(*format.Name) != "" {
		toolName = strings.TrimSpace(*format.Name)
	}

	description := "Returns structured JSON output"
	if format.JSONSchema == nil {
		return nil, nil, nil
	}
	_, acceptAll, err := format.JSONSchema.CompositeSchema()
	if err != nil {
		return nil, nil, err
	}
	var schemaObj json.RawMessage
	if acceptAll {
		// Boolean schema `true` accepts any value. Tool input schemas must be
		// JSON Schema objects, so the widest representable form is an
		// unconstrained object.
		schemaObj = json.RawMessage(`{"type":"object"}`)
	} else {
		// Composite object schemas are handled inside extractJSONSchemaObject.
		schemaObj = extractJSONSchemaObject(format.JSONSchema)
	}
	if schemaObj == nil {
		return nil, nil, nil // No schema info — neither composite Schema nor decomposed fields set
	}
	if format.JSONSchema.Description != nil && *format.JSONSchema.Description != "" {
		description = *format.JSONSchema.Description
	}

	// All Bedrock models use the synthetic `bf_so_*` tool path here as well.
	// See convertResponseFormatToTool for the rationale.

	toolName = fmt.Sprintf("bf_so_%s", toolName)
	ctx.SetValue(schemas.BifrostContextKeyStructuredOutputToolName, toolName)

	schemaObjBytes2, err := providerUtils.MarshalSorted(schemaObj)
	if err != nil {
		return nil, nil, nil
	}
	return &BedrockTool{
		ToolSpec: &BedrockToolSpec{
			Name:        toolName,
			Description: schemas.Ptr(description),
			InputSchema: BedrockToolInputSchema{
				JSON: json.RawMessage(schemaObjBytes2),
			},
		},
	}, nil, nil
}

type converseEffortConfig struct {
	field      string
	levels     *schemas.EffortControl
	canDisable bool
}

// Default effort ladders for Converse. Datasheet levels and renames take
// precedence. Kimi and GLM use "low" for "minimal" across the family.
// NormalizeReasoningEffort snaps an unsupported label onto the nearest rung, so
// "minimal" resolves to "low" and Grok's "max" to "xhigh" with no explicit renames.
var (
	bedrockConverseOpenAIEffortLevels = &schemas.EffortControl{
		Levels: []string{"none", "low", "medium", "high", "xhigh", "max"},
	}
	bedrockConverseGrokEffortLevels = &schemas.EffortControl{
		Levels: []string{"none", "low", "medium", "high", "xhigh"},
	}
	bedrockConverseKimiEffortLevels = &schemas.EffortControl{
		Levels: []string{"none", "low", "medium", "high", "xhigh", "max"},
	}
	// Omit "none" for GLM; always-on models such as GLM 5.3 reject it.
	bedrockConverseGLMEffortLevels = &schemas.EffortControl{
		Levels: []string{"low", "medium", "high", "xhigh", "max"},
	}
	// Amazon Ergo cannot turn reasoning off and rejects "minimal".
	bedrockConverseErgoEffortLevels = &schemas.EffortControl{
		Levels: []string{"low", "medium", "high", "xhigh", "max"},
	}
)

// resolveConverseReasoningEffort resolves the field shape and effort policy for
// Converse using the canonical model family. Datasheet effort levels and
// renames override the family defaults when the value is normalized.
//
// Verified against bedrock-runtime: gpt-5.6 accepts the nested reasoning.effort
// field and rejects Nova's reasoningConfig outright. Grok accepts both shapes
// but honors only the nested field, so Nova's shape cannot disable reasoning.
// Amazon Ergo takes the nested field too.
// GLM ignores the nested field but honors flat reasoning_effort, as do Kimi
// K3.1 and K2.5.
// DeepSeek R1 fails on any additionalModelRequestFields, and DeepSeek V3.2,
// Qwen and Gemma accept the nested field and ignore it.
// Takes ModelCaps rather than the wire model: callers hold the raw request
// value, which for an alias or an application inference profile is an opaque id
// carrying no family. IsOpenAIModelFamily walks the alias chain on its own, but
// IsGrokModel is a bare substring match, so a Grok alias would fall through and
// silently lose reasoning entirely. caps.Model() is the canonical name.
func resolveConverseReasoningEffort(ctx *schemas.BifrostContext, caps schemas.ModelCaps) converseEffortConfig {
	switch {
	case schemas.IsGrokModel(caps.Model()):
		return converseEffortConfig{field: "reasoning", levels: bedrockConverseGrokEffortLevels, canDisable: true}
	case schemas.IsMoonshotModel(caps.Model()):
		// K2 Thinking effort support is unverified; keep its Converse request unchanged.
		if strings.Contains(strings.ToLower(caps.Model()), "kimi-k2-thinking") {
			return converseEffortConfig{}
		}
		return converseEffortConfig{field: schemas.FieldReasoningEffort, levels: bedrockConverseKimiEffortLevels, canDisable: true}
	case schemas.IsGLMModel(caps.Model()):
		return converseEffortConfig{field: schemas.FieldReasoningEffort, levels: bedrockConverseGLMEffortLevels}
	// Match canonical families first: an OpenAI-looking alias key must not override its target.
	case schemas.IsOpenAIModelFamily(ctx, caps.Model()):
		return converseEffortConfig{field: "reasoning", levels: bedrockConverseOpenAIEffortLevels, canDisable: true}
	case schemas.IsAmazonErgoModel(caps.Model()):
		return converseEffortConfig{field: "reasoning", levels: bedrockConverseErgoEffortLevels}
	default:
		return converseEffortConfig{}
	}
}

// converseReasoningShape reports which reasoning content variant the model uses
// on Converse, preferring the datasheet and falling back to family detection.
//
// Verified against bedrock-runtime: gpt-5.6 and Grok return
// reasoningContent.redactedContent, an opaque blob; Anthropic (through 4.8
// adaptive thinking) and DeepSeek R1 return reasoningContent.reasoningText.
// Replaying the wrong variant is rejected either way — 400 on Anthropic, an
// opaque 500 on OpenAI and xAI.
//
// Takes the canonical model id rather than ModelCaps because the message
// converters that need it hold exactly that and no BifrostContext; they resolve
// caps inline the same way convertToolConfig does.
func converseReasoningShape(model string) schemas.BedrockReasoningShape {
	fallback := schemas.BedrockReasoningShapeText
	if schemas.IsGrokModel(model) || schemas.IsOpenAIModel(model) {
		fallback = schemas.BedrockReasoningShapeRedacted
	}
	return schemas.ResolveModelCaps(schemas.Bedrock, model).BedrockReasoningShape(fallback)
}

// converseLabelsReasoningTokens reports whether model's Converse reasoning tokens are
// Claude's, which Bifrost labels (schemas.ReasoningTokenLabelPrefix) wherever it
// carries them in a field with no block type. The reasoningText models are the ones that
// return Claude's signature and redacted thinking; the redactedContent models (OpenAI, xAI)
// mint their own tokens, which stay as they are.
func converseLabelsReasoningTokens(model string) bool {
	return model != "" && converseReasoningShape(model) == schemas.BedrockReasoningShapeText
}

// converseRedactedThinkingItemBlob returns the redactedContent blob of a reasoning item
// that carries labelled Claude redacted thinking.
func converseRedactedThinkingItemBlob(item *schemas.ResponsesMessage) (string, bool) {
	if item == nil || item.Type == nil || *item.Type != schemas.ResponsesMessageTypeReasoning ||
		item.ResponsesReasoning == nil || item.ResponsesReasoning.EncryptedContent == nil {
		return "", false
	}
	kind, payload, ok := schemas.ClaudeReasoningToken(*item.ResponsesReasoning.EncryptedContent)
	if !ok || kind != schemas.ReasoningTokenKindRedacted {
		return "", false
	}
	return providerUtils.ConverseRedactedContentFromClaudeData(payload), true
}

// converseRedactedThinkingToken returns how a redactedContent blob from model is carried:
// Claude's labelled as the redacted_thinking data it encodes, every other blob as it is.
func converseRedactedThinkingToken(model string, blob string) string {
	if converseLabelsReasoningTokens(model) {
		if data, ok := providerUtils.ClaudeRedactedDataFromConverse(blob); ok {
			return schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindRedacted, data)
		}
	}
	return blob
}

// converseSignatureToken returns how a reasoningText signature from model is carried in
// a field with no block type: Claude's labelled, every other signature as it is.
func converseSignatureToken(model string, signature string) string {
	if converseLabelsReasoningTokens(model) {
		return schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, signature)
	}
	return signature
}

// converseWireToken returns a carried token as Converse takes it: labelled Claude redacted
// thinking as its redactedContent blob (redacted is true), a labelled signature as the bare
// signature, and any other value as the token it carries.
func converseWireToken(value string) (token string, redacted bool) {
	if kind, payload, ok := schemas.ClaudeReasoningToken(value); ok {
		if kind == schemas.ReasoningTokenKindRedacted {
			return providerUtils.ConverseRedactedContentFromClaudeData(payload), true
		}
		return payload, false
	}
	return schemas.ReasoningTokenPayload(value), false
}

// converseRequiresSignedReasoning reports whether the model verifies reasoning
// signatures on Converse, in which case a reasoningText block with no signature
// must be dropped from the replay rather than sent (#6624). Claude does. Grok
// (4.6, 4.7) verifies a signature when present, since it carries the encrypted
// reasoning (a tampered one is a 400 "invalid encrypted reasoning"); unsigned text
// adds nothing it can verify, so it is dropped as it always was. Nova, MiniMax and
// DeepSeek accept an unsigned block with the field omitted, and Bedrock's OpenAI
// models accept unsigned text.
//
// The datasheet row wins when it says anything, the model family answers otherwise. The
// family resolves through the request's alias (schemas.ResolveFamily) when one matched, so
// Claude behind an inference profile ARN counts as Claude when its alias names the family
// or the model; without an alias the name alone decides, as it always has.
func converseRequiresSignedReasoning(ctx context.Context, model string) bool {
	claude := schemas.IsAnthropicModel(model)
	if !claude {
		if bifrostCtx, ok := ctx.(*schemas.BifrostContext); ok && schemas.GetResolvedAlias(bifrostCtx) != nil {
			claude = schemas.ResolveFamily(bifrostCtx, model) == schemas.ModelFamilyAnthropic
		}
	}
	return schemas.ResolveModelCaps(schemas.Bedrock, model).BedrockRequiresSignedReasoning(claude || schemas.IsGrokModel(model))
}

// converseKeepsReasoningSignature reports whether a replayed reasoning signature goes back
// to model, given whether model verifies signatures (converseRequiresSignedReasoning): when
// it does, and when model is opaque and nothing says what it is. On Converse only Claude
// and Grok return signed reasoning, so a signature in an opaque model's history is theirs,
// replayed to what is most often Claude behind an inference profile. A model that turns it
// down answers 400, and the fail-soft retry replays the turn without it.
func converseKeepsReasoningSignature(ctx context.Context, model string, requireSigned bool) bool {
	if requireSigned {
		return true
	}
	if !converseModelIsOpaque(model) {
		return false
	}
	bifrostCtx, _ := ctx.(*schemas.BifrostContext)
	return schemas.ResolveFamily(bifrostCtx, model) == ""
}

// converseModelIsOpaque reports whether model names no model: an application inference
// profile, by ARN or by its bare resource id, or the ARN of a provisioned, custom, imported
// or routed model. Only an alias can say what such a model is.
func converseModelIsOpaque(model string) bool {
	switch bedrockARNResourceType(model) {
	case bedrockApplicationInferenceProfileResource, "provisioned-model", "custom-model", "custom-model-deployment", "imported-model", "prompt-router", "default-prompt-router":
		return true
	case "":
		return isAIPResourceID(model)
	}
	return false
}

// converseAcceptsStopSequences reports whether Converse accepts inferenceConfig.stopSequences for model
// most newer families 400 on it, so unknown models default to omitting it.
func converseAcceptsStopSequences(model string) bool {
	m := strings.ToLower(model)
	switch {
	case schemas.IsAnthropicModel(m), schemas.IsNovaModel(m), schemas.IsTitanModel(m),
		schemas.IsLlamaModel(m), schemas.IsCohereModel(m):
		return true
	case strings.Contains(m, "deepseek.r1"), strings.Contains(m, "writer.palmyra-x"):
		return true
	}
	for _, legacy := range []string{"mistral-7b", "mixtral-8x7b", "mistral-large-2402", "mistral-large-2407", "mistral-small-2402", "pixtral-large-2502"} {
		if strings.Contains(m, legacy) {
			return true
		}
	}
	return false
}

// set writes the requested effort in the field shape the model reads. A reasoning
// object alone (for example, with only summary) does not request disabling reasoning.
// Omit effort when absent or empty so the model applies its own default. Models that
// cannot disable reasoning (GLM by default, or any model overridden via datasheet
// supports_reasoning_disable) omit "none"; other families preserve it. Callers
// convert an explicit token budget to an effort before calling set.
func (config converseEffortConfig) set(fields *schemas.OrderedMap, caps schemas.ModelCaps, requested *string) {
	if requested == nil || *requested == "" {
		return
	}
	if *requested == schemas.ReasoningEffortNone && !caps.CanDisableReasoning(config.canDisable) {
		return
	}
	effort := caps.NormalizeReasoningEffort(*requested, config.levels)
	switch config.field {
	case schemas.FieldReasoningEffort:
		fields.Set(config.field, effort)
	case "reasoning":
		fields.Set(config.field, map[string]any{"effort": effort})
	}
}

// clampMaxTokens raises maxTokens to the floor the model enforces on
// max_output_tokens, leaving it alone when the model has none.
//
// Bedrock serves the OpenAI family and xAI Grok from an OpenAI-compatible
// backend that rejects anything below 16, while Claude and Nova happily return a
// single token — so this is gated rather than applied to Converse as a whole.
// The mantle path gets the same clamp for free from the OpenAI request builder;
// Converse builds its own body and needs its own. The datasheet's
// min_output_tokens overrides the name-based guess.
func clampMaxTokens(ctx *schemas.BifrostContext, maxTokens *int, caps schemas.ModelCaps) *int {
	if maxTokens == nil {
		return nil
	}
	// IsOpenAIModelFamily walks the alias chain (canonical name → wire id → alias
	// key), so an application inference profile whose model_id is an opaque
	// resource id is still recognised. Grok has no ModelFamily of its own, so it
	// stays a name match on the canonical model.
	fallback := 0
	if schemas.IsOpenAIModelFamily(ctx, caps.Model()) || schemas.IsGrokModel(caps.Model()) {
		fallback = openai.MinMaxCompletionTokens
	}
	if floor := caps.MinOutputTokens(fallback); floor > 0 && *maxTokens < floor {
		return schemas.Ptr(floor)
	}
	return maxTokens
}

// convertInferenceConfig converts Bifrost parameters to Bedrock inference config
func convertInferenceConfig(params *schemas.ChatParameters, caps schemas.ModelCaps) *BedrockInferenceConfig {
	var config BedrockInferenceConfig
	if params.MaxCompletionTokens != nil {
		config.MaxTokens = params.MaxCompletionTokens
	}

	if params.Temperature != nil {
		config.Temperature = params.Temperature
	}

	if params.TopP != nil {
		config.TopP = params.TopP
	}

	if params.Stop != nil && !caps.FieldUnsupported(schemas.FieldStop, !converseAcceptsStopSequences(caps.Model())) {
		config.StopSequences = params.Stop
	}

	return &config
}

// collectBedrockServerTools partitions kept tools into the function/custom
// set (which convertToolConfig materializes into Converse's toolConfig.tools)
// and the kept-server-tool set (which cannot be expressed via Converse's
// typed toolSpec slot and must be tunneled via additionalModelRequestFields).
//
// Returns:
//   - serverTools:  each ChatTool serialized to its Anthropic-native JSON shape
//     (e.g. `{"type":"computer_20251124","name":"computer","display_width_px":1280}`)
//     ready to drop into additionalModelRequestFields.tools. Per the comment on
//     ChatTool in core/schemas/chatcompletions.go:340-351, the default marshaler
//     produces this shape directly — no custom codec needed.
//   - betaHeaders:  anthropic-beta header values derived from the server tool
//     Types, filtered through FilterBetaHeadersForProvider(schemas.Bedrock) so
//     only Bedrock-approved headers survive. Only high-confidence mappings are
//     derived here (computer_* and memory_*); callers relying on other betas
//     (e.g. text_editor-specific headers) should continue supplying them via
//     extra-headers / ctx — they flow through bedrock.go's existing
//     anthropic-beta HTTP header path.
//
// Unsupported server tools (e.g. web_search on Bedrock) are dropped upstream
// by ValidateChatToolsForProvider, so they never reach this helper.
func collectBedrockServerTools(model string, params *schemas.ChatParameters) (serverTools []json.RawMessage, betaHeaders []string) {
	if params == nil || len(params.Tools) == 0 {
		return nil, nil
	}
	filtered, _ := anthropic.ValidateChatToolsForProvider(params.Tools, schemas.ResolveModelCaps(schemas.Bedrock, model))
	return collectBedrockServerToolsFromFiltered(filtered)
}

// collectBedrockServerToolsFromFiltered is the inner variant that accepts a
// pre-filtered tool set (already run through ValidateChatToolsForProvider).
// convertChatParameters filters once and passes the result to both this helper
// and convertToolConfigFromFiltered to avoid re-filtering twice per request.
func collectBedrockServerToolsFromFiltered(filtered []schemas.ChatTool) (serverTools []json.RawMessage, betaHeaders []string) {
	if len(filtered) == 0 {
		return nil, nil
	}
	seenBeta := make(map[string]struct{})
	for _, tool := range filtered {
		if tool.Function != nil || tool.Custom != nil {
			continue
		}
		// web_search_*/code_execution_* survive ValidateChatToolsForProvider via
		// the WebSearchNova/CodeExecNova carve-out, but they're handled exclusively
		// by convertToolConfigFromFiltered's Nova system-tool conversion
		// (toolConfig.tools[].systemTool) — tunneling them here too would send
		// Bedrock two conflicting representations of the same tool.
		typeStr := string(tool.Type)
		if strings.HasPrefix(typeStr, "web_search_") || strings.HasPrefix(typeStr, "code_execution_") {
			continue
		}
		bytes, err := providerUtils.MarshalSorted(tool)
		if err != nil {
			continue
		}
		serverTools = append(serverTools, json.RawMessage(bytes))
		for _, h := range deriveBedrockBetaHeadersForToolType(string(tool.Type)) {
			if _, ok := seenBeta[h]; ok {
				continue
			}
			seenBeta[h] = struct{}{}
			betaHeaders = append(betaHeaders, h)
		}
	}
	if len(betaHeaders) > 0 {
		// Gate through the Bedrock-approved beta-header list.
		betaHeaders = anthropic.FilterBetaHeadersForProvider(betaHeaders, schemas.Bedrock)
	}
	return serverTools, betaHeaders
}

// buildBedrockServerToolChoice emits an Anthropic-native tool_choice value
// for tunneling through additionalModelRequestFields.tool_choice ONLY when
// Converse's typed toolConfig.toolChoice path cannot express the caller's
// intent:
//
//   - Named pin of a kept server tool: convertToolConfig builds toolConfig.tools
//     from function/custom tools only, and its reconciliation (around line
//     1274) drops any named pin that doesn't match an entry in that slice.
//     Server-tool names never appear there, so a legitimate pin like
//     tool_choice={type:"function", function:{name:"computer"}} gets silently
//     nuked. We tunnel {"type":"tool","name":"computer"} instead so the
//     forced-tool contract reaches Anthropic via Bedrock's merge.
//   - any/required with only server tools: convertToolConfig returns nil
//     entirely (empty-slice guard since bedrockTools is empty), so the typed
//     "any" contract is lost. We tunnel {"type":"any"} to preserve it.
//
// Returns (nil, false) when the typed Converse path is adequate (auto/none,
// function-tool pin, any with function tools present, or a pin whose name
// doesn't match any kept server tool).
//
// Anthropic tool_choice shape ref: platform.claude.com/docs/en/docs/agents-and-tools/tool-use/define-tools
// ("Controlling Claude's output / Forcing tool use" — four options:
// auto, any, tool, none; forced tool shape is {"type":"tool","name":"..."}).
func buildBedrockServerToolChoice(params *schemas.ChatParameters, filtered []schemas.ChatTool) (json.RawMessage, bool) {
	if params == nil || params.ToolChoice == nil {
		return nil, false
	}

	// Resolve effective type and optional pinned name from either the string
	// or struct representation of ChatToolChoice.
	var (
		choiceType schemas.ChatToolChoiceType
		pinnedName string
	)
	if params.ToolChoice.ChatToolChoiceStr != nil {
		choiceType = schemas.ChatToolChoiceType(*params.ToolChoice.ChatToolChoiceStr)
	} else if params.ToolChoice.ChatToolChoiceStruct != nil {
		s := params.ToolChoice.ChatToolChoiceStruct
		choiceType = s.Type
		if s.Function != nil {
			pinnedName = s.Function.Name
		} else if s.Custom != nil {
			pinnedName = s.Custom.Name
		}
	} else {
		return nil, false
	}

	// Partition kept tools: server-tool name set, plus whether any
	// function/custom tool is present.
	serverToolNames := make(map[string]struct{})
	hasFunctionOrCustom := false
	for _, tool := range filtered {
		if tool.Function != nil || tool.Custom != nil {
			hasFunctionOrCustom = true
			continue
		}
		if tool.Name != "" {
			serverToolNames[tool.Name] = struct{}{}
		}
	}

	var choice map[string]any
	switch choiceType {
	case schemas.ChatToolChoiceTypeFunction, schemas.ChatToolChoiceTypeCustom,
		schemas.ChatToolChoiceType("tool"):
		// Only tunnel when the pinned name matches a kept server tool.
		// Function/custom pins stay on the typed Converse path.
		if pinnedName == "" {
			return nil, false
		}
		if _, ok := serverToolNames[pinnedName]; !ok {
			return nil, false
		}
		choice = map[string]any{
			"type": "tool",
			"name": pinnedName,
		}

	case schemas.ChatToolChoiceTypeAny, schemas.ChatToolChoiceTypeRequired:
		// When function/custom tools are present, Converse's typed
		// toolChoice.any handles the any contract — don't double-emit.
		if hasFunctionOrCustom || len(serverToolNames) == 0 {
			return nil, false
		}
		choice = map[string]any{"type": "any"}

	default:
		// auto, none, allowed_tools, empty, unknown — no tunneling.
		return nil, false
	}

	// This choice is the only tool_choice Claude sees, so parallel_tool_calls rides on it.
	if params.ParallelToolCalls != nil && !*params.ParallelToolCalls {
		choice["disable_parallel_tool_use"] = true
	}
	bytes, err := providerUtils.MarshalSorted(choice)
	if err != nil {
		return nil, false
	}
	return json.RawMessage(bytes), true
}

// hasServerToolDefinitions reports whether additionalModelRequestFields.tools carries at least
// one tool definition. A present but empty list is not a definition, and Anthropic rejects
// tool_choice when the request has no tools.
func hasServerToolDefinitions(bedrockReq *BedrockConverseRequest) bool {
	if bedrockReq.AdditionalModelRequestFields == nil {
		return false
	}
	raw, ok := bedrockReq.AdditionalModelRequestFields.Get("tools")
	if !ok || raw == nil {
		return false
	}
	switch tools := raw.(type) {
	case []json.RawMessage:
		for _, tool := range tools {
			if len(bytes.TrimSpace(tool)) > 0 {
				return true
			}
		}
		return false
	case []interface{}:
		return len(tools) > 0
	case []string:
		return len(tools) > 0
	}
	return true
}

// Apply controls after rebuilding toolConfig from history. Keep Chat choices
// in their original form until GPT needs the Responses wire representation.
func applyConverseToolControls(ctx *schemas.BifrostContext, req *BedrockConverseRequest, historyOnly bool, chat *schemas.ChatParameters, responses *schemas.ResponsesParameters) {
	var parallel *bool
	var chatChoice *schemas.ChatToolChoice
	var choice *schemas.ResponsesToolChoice
	if chat != nil {
		parallel, chatChoice = chat.ParallelToolCalls, chat.ToolChoice
	}
	if responses != nil {
		parallel, choice = responses.ParallelToolCalls, responses.ToolChoice
	}
	serial := parallel != nil && !*parallel
	if !serial && (req.ToolConfig == nil || (!historyOnly && choice == nil && chatChoice == nil)) {
		return
	}
	switch schemas.ResolveFamily(ctx, req.ModelID) {
	case schemas.ModelFamilyAnthropic:
		if !serial {
			return
		}
		if !chatChoiceNone(chatChoice) && !responsesChoiceNone(choice) {
			applyBedrockParallelToolUse(req)
		}
	case schemas.ModelFamilyOpenAI:
		if req.ToolConfig == nil {
			return
		}
		if chatChoice != nil {
			choice = chatChoice.ToResponsesToolChoice()
		}
		applyGPTToolControls(ctx, req, historyOnly, choice, serial)
	}
}

func chatChoiceNone(choice *schemas.ChatToolChoice) bool {
	return choice != nil && ((choice.ChatToolChoiceStr != nil && *choice.ChatToolChoiceStr == "none") ||
		(choice.ChatToolChoiceStruct != nil && choice.ChatToolChoiceStruct.Type == schemas.ChatToolChoiceTypeNone))
}

func responsesChoiceNone(choice *schemas.ResponsesToolChoice) bool {
	return choice != nil && ((choice.ResponsesToolChoiceStr != nil && *choice.ResponsesToolChoiceStr == "none") ||
		(choice.ResponsesToolChoiceStruct != nil && choice.ResponsesToolChoiceStruct.Type == schemas.ResponsesToolChoiceTypeNone))
}

// Converse requires toolConfig to replay tool results. GPT accepts the
// Responses controls through additionalModelRequestFields, so historical
// definitions can stay on the wire without authorizing another call.
func applyGPTToolControls(ctx *schemas.BifrostContext, req *BedrockConverseRequest, historyOnly bool, choice *schemas.ResponsesToolChoice, serial bool) {
	var override any
	if historyOnly {
		override = "none"
	} else if choice != nil && req.ToolConfig.ToolChoice == nil {
		c := choice.ResponsesToolChoiceStruct
		switch {
		case responsesChoiceNone(choice):
			override = "none"
		case c != nil && c.Type == schemas.ResponsesToolChoiceTypeAllowedTools:
			// gpt-oss rejects the Responses allowed_tools object on Converse.
			// Leave tool selection at its default and keep independent controls.
			if strings.Contains(schemas.ResolveCanonicalModel(ctx, req.ModelID), "gpt-oss") {
				break
			}
			// Only functions (including rewritten custom tools) survive on GPT
			// Converse. Match their wire names after filtering and aliasing.
			available := make(map[string]struct{}, len(req.ToolConfig.Tools))
			for _, tool := range req.ToolConfig.Tools {
				if tool.ToolSpec != nil {
					available[tool.ToolSpec.Name] = struct{}{}
				}
			}
			allowed := *c
			allowed.Tools = make([]schemas.ResponsesToolChoiceAllowedToolDef, 0, len(c.Tools))
			for _, t := range c.Tools {
				if t.Type != string(schemas.ResponsesToolTypeFunction) || t.Name == nil {
					continue
				}
				name := bedrockAliasToolName(ctx, *t.Name)
				if _, ok := available[name]; ok {
					if name != *t.Name {
						t.Name = schemas.Ptr(name)
					}
					allowed.Tools = append(allowed.Tools, t)
				}
			}
			if len(allowed.Tools) == 0 {
				// Defaulting to auto would authorize tools outside the allowlist.
				override = "none"
			} else {
				override = &allowed
			}
		}
	}
	if override == nil && !serial {
		return
	}
	if req.AdditionalModelRequestFields == nil {
		req.AdditionalModelRequestFields = schemas.NewOrderedMap()
	}
	if override != nil {
		req.AdditionalModelRequestFields.Set("tool_choice", override)
	}
	if serial {
		req.AdditionalModelRequestFields.Set("parallel_tool_calls", false)
	}
}

// applyBedrockParallelToolUse carries parallel_tool_calls=false to Claude, which Converse can
// only express as additionalModelRequestFields.tool_choice.disable_parallel_tool_use.
func applyBedrockParallelToolUse(bedrockReq *BedrockConverseRequest) {
	// A tunneled server-tool choice already carries the flag, and a caller-supplied one wins.
	if _, ok := bedrockReq.AdditionalModelRequestFields.Get("tool_choice"); ok {
		return
	}
	hasServerTools := hasServerToolDefinitions(bedrockReq)
	hasTools := bedrockReq.ToolConfig != nil && len(bedrockReq.ToolConfig.Tools) > 0
	if !hasTools && !hasServerTools {
		return
	}
	choice := schemas.NewOrderedMap()
	if hasTools {
		// A type here conflicts with toolConfig.toolChoice (ValidationException), so the typed field holds it.
		if bedrockReq.ToolConfig.ToolChoice == nil {
			bedrockReq.ToolConfig.ToolChoice = &BedrockToolChoice{Auto: &BedrockToolChoiceAuto{}}
		}
	} else {
		choice.Set("type", "auto")
	}
	choice.Set("disable_parallel_tool_use", true)
	if bedrockReq.AdditionalModelRequestFields == nil {
		bedrockReq.AdditionalModelRequestFields = schemas.NewOrderedMap()
	}
	bedrockReq.AdditionalModelRequestFields.Set("tool_choice", choice)
}

// toolChoiceIsNone reports whether a Responses request asked for tool_choice "none",
// in either the string or the struct form.
func toolChoiceIsNone(tc *schemas.ResponsesToolChoice) bool {
	if tc == nil {
		return false
	}
	if tc.ResponsesToolChoiceStr != nil && *tc.ResponsesToolChoiceStr == string(schemas.ResponsesToolChoiceTypeNone) {
		return true
	}
	return tc.ResponsesToolChoiceStruct != nil && tc.ResponsesToolChoiceStruct.Type == schemas.ResponsesToolChoiceTypeNone
}

// applyBedrockToolChoiceNone carries an explicit tool_choice "none" to Claude on Bedrock
// Converse. toolConfig.toolChoice has no "none" member, and dropping toolConfig would drop
// the tool definitions that a replay of earlier toolUse/toolResult blocks needs, so the
// instruction goes through additionalModelRequestFields, which Converse forwards to Claude.
func applyBedrockToolChoiceNone(bedrockReq *BedrockConverseRequest) {
	// A caller-supplied tool_choice wins, and Anthropic rejects tool_choice when the
	// request carries no tool definitions, so neither case gets a synthesized one.
	if _, ok := bedrockReq.AdditionalModelRequestFields.Get("tool_choice"); ok {
		return
	}
	hasServerTools := hasServerToolDefinitions(bedrockReq)
	hasTools := bedrockReq.ToolConfig != nil && len(bedrockReq.ToolConfig.Tools) > 0
	if !hasTools && !hasServerTools {
		return
	}
	if bedrockReq.AdditionalModelRequestFields == nil {
		bedrockReq.AdditionalModelRequestFields = schemas.NewOrderedMap()
	}
	choice := schemas.NewOrderedMap()
	choice.Set("type", "none")
	bedrockReq.AdditionalModelRequestFields.Set("tool_choice", choice)
}

// deriveBedrockBetaHeadersForToolType maps an Anthropic server-tool Type string
// to the anthropic-beta header(s) Bedrock requires for the feature to activate.
// Only high-confidence mappings are encoded here — both are anchored in
// core/providers/anthropic/types.go (cite: B-header comments around lines 178-183).
// Unknown prefixes return nil; callers can still inject betas via extra-headers.
func deriveBedrockBetaHeadersForToolType(toolType string) []string {
	switch {
	case strings.HasPrefix(toolType, "computer_"):
		// computer_YYYYMMDD → computer-use-YYYY-MM-DD (Bedrock B-header).
		rest := strings.TrimPrefix(toolType, "computer_")
		if len(rest) == 8 {
			return []string{"computer-use-" + rest[0:4] + "-" + rest[4:6] + "-" + rest[6:8]}
		}
		return nil
	case strings.HasPrefix(toolType, "memory_"):
		// Memory activates via the context-management bundle on Bedrock
		// (see anthropic/types.go:179 — "context-management-2025-06-27 per
		// B-header (bundles memory)").
		return []string{"context-management-2025-06-27"}
	}
	return nil
}

// bedrockStrictGate decides whether a tool's strict flag reaches Converse
// toolSpec.strict for one request.
type bedrockStrictGate struct {
	ctx      *schemas.BifrostContext
	model    string
	resolved bool
	allowed  bool
}

// forward returns the client's tool strict flag for Converse toolSpec.strict
// ("Flag to enable structured output enforcement on a tool usage response",
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ToolSpecification.html).
// It is forwarded for Claude only: AWS documents strict tool use for Claude on
// Converse, while support for other families varies per model and is unverified,
// so they keep the prior behaviour of dropping it. Only true is forwarded: false
// is the default, and omitting it keeps clients that never asked for enforcement
// (Codex sends strict:false on every tool) on the pre-strict bytes even for
// profiles without structured outputs, such as in.anthropic Claude Haiku 4.5
// (https://docs.aws.amazon.com/bedrock/latest/userguide/structured-output.html).
// An explicit true is left for Bedrock to accept or reject rather than silently
// dropping the enforcement the client asked for. The family is resolved on the
// first true flag and reused, so requests without one pay nothing.
func (g *bedrockStrictGate) forward(strict *bool) *bool {
	if strict == nil || !*strict {
		return nil
	}
	if !g.resolved {
		g.allowed = schemas.IsAnthropicModelFamily(g.ctx, g.model)
		g.resolved = true
	}
	if !g.allowed {
		return nil
	}
	return strict
}

// convertToolConfig converts Bifrost tools to Bedrock tool config.
//
// Responsibilities (split from collectBedrockServerTools):
//   - Filters server tools the target provider doesn't support via
//     ValidateChatToolsForProvider (e.g. web_search on Bedrock per cited
//     docs — AWS user guide beta-header list, Anthropic overview feature
//     table). Silently stripped.
//   - Materializes function/custom tools into Converse's typed toolConfig.tools.
//     Kept server tools (bash_*, computer_*, memory_*, text_editor_*,
//     tool_search_tool_*) are NOT emitted here — they are handled separately
//     by collectBedrockServerTools → additionalModelRequestFields.tools, since
//     Converse's toolSpec slot has no shape for them.
//   - Returns nil instead of an empty-slice ToolConfig, since Bedrock's
//     Converse API rejects `"toolConfig": {"tools": []}` with a 400.
func convertToolConfig(model string, params *schemas.ChatParameters) *BedrockToolConfig {
	if params == nil || len(params.Tools) == 0 {
		return nil
	}
	// Strip unsupported server tools before the conversion loop.
	filtered, _ := anthropic.ValidateChatToolsForProvider(params.Tools, schemas.ResolveModelCaps(schemas.Bedrock, model))
	toolConfig, _, _ := convertToolConfigFromFiltered(nil, model, schemas.ResolveModelCaps(schemas.Bedrock, model), params, filtered)
	return toolConfig
}

// convertToolConfigFromFiltered is the inner variant that accepts a
// pre-filtered tool set. convertChatParameters uses this to avoid filtering
// twice (once here, once in collectBedrockServerTools). The public
// convertToolConfig entry point is a thin wrapper preserved for tests.
//
// ctx is the BifrostContext (not context.Context) so the family gates inside
// this function can consult the resolved alias and honor explicit
// AliasConfig.ModelFamily overrides. Test paths may pass nil — family
// detection then falls back to substring matching on model.
// convertToNovaSystemTool builds the Bedrock system-tool substitute for an
// Anthropic web_search/code_execution server tool — the only way either
// survives on Bedrock, and only for Nova2 models (nova_grounding /
// nova_code_interpreter). Returns nil when the model isn't Nova2, so the
// caller drops the tool instead. Shared by the Chat (convertToolConfigFromFiltered)
// and Responses (ToBedrockResponsesRequest) builders so there is one model-aware
// rule instead of two independently-maintained ones.
func convertToNovaSystemTool(systemToolName BedrockSystemToolType, isNova2 bool) *BedrockTool {
	if !isNova2 {
		return nil
	}
	return &BedrockTool{SystemTool: &BedrockSystemTool{Name: systemToolName}}
}

// convertToolConfigFromFiltered returns the built ToolConfig plus any tool type
// strings dropped here because the model isn't Nova2 (web_search/code_execution
// survive ValidateChatToolsForProvider via the Nova carve-out but only actually
// work on Nova2 models). Callers combine this with ValidateChatToolsForProvider's
// own dropped list for a complete picture.
func convertToolConfigFromFiltered(ctx *schemas.BifrostContext, model string, caps schemas.ModelCaps, params *schemas.ChatParameters, filtered []schemas.ChatTool) (*BedrockToolConfig, []string, error) {
	if params == nil {
		return nil, nil, nil
	}

	isNova2 := schemas.IsNova2Model(model)
	strictGate := bedrockStrictGate{ctx: ctx, model: model}
	var bedrockTools []BedrockTool
	var droppedForModel []string
	for _, tool := range filtered {
		if tool.Function != nil {
			// Serialize the parameters (or a default empty schema) to json.RawMessage
			var schemaObjectBytes []byte
			if parameters := tool.Function.Parameters; parameters != nil {
				var err error
				// Claude rejects oneOf/anyOf/allOf at the input_schema root.
				if (len(parameters.OneOf) > 0 || len(parameters.AnyOf) > 0 || len(parameters.AllOf) > 0) && schemas.IsAnthropicModelFamily(ctx, model) {
					if parameters, err = anthropic.NormalizeAnthropicToolInputSchema(parameters); err != nil {
						return nil, nil, err
					}
				} else {
					// Nova answers 424 and Kimi K2.5 invents arguments for a root union that carries
					// every parameter; a schema with root properties is sent as declared.
					parameters = schemas.FlattenRootCompositionIf(parameters, parameters.Properties.Len() == 0 &&
						!caps.SupportsRootSchemaComposition(schemas.ModelSupportsRootSchemaComposition(model)))
				}
				// ToolFunctionParameters.MarshalJSON handles all fields including
				// properties, required, enum, additionalProperties, $defs, etc.
				schemaObjectBytes, err = providerUtils.MarshalSorted(parameters)
				if err != nil {
					continue
				}
			} else {
				// Fallback to empty object schema if no parameters
				schemaObjectBytes = []byte(`{"type":"object","properties":{}}`)
			}

			// Use the tool description if available, otherwise use a generic description.
			// Converse rejects an empty one, so "" counts as missing.
			description := "Function tool"
			if tool.Function.Description != nil && *tool.Function.Description != "" {
				description = *tool.Function.Description
			}

			bedrockTool := BedrockTool{
				ToolSpec: &BedrockToolSpec{
					Name:        bedrockAliasToolName(ctx, tool.Function.Name),
					Description: new(description),
					InputSchema: BedrockToolInputSchema{
						JSON: json.RawMessage(schemaObjectBytes),
					},
					Strict: strictGate.forward(tool.Function.Strict),
				},
			}
			bedrockTools = append(bedrockTools, bedrockTool)

			if tool.CacheControl != nil && !schemas.IsNovaModelFamily(ctx, model) {
				bedrockTools = append(bedrockTools, BedrockTool{
					CachePoint: newBedrockCachePoint(tool.CacheControl.TTL),
				})
			}
		} else if typeStr := string(tool.Type); strings.HasPrefix(typeStr, "web_search_") || strings.HasPrefix(typeStr, "code_execution_") {
			// web_search/code_execution survive ValidateChatToolsForProvider only
			// via the WebSearchNova/CodeExecNova carve-out — the only Bedrock
			// models that actually support them are Nova2, via the nova_grounding /
			// nova_code_interpreter system tools. Anything else here (already
			// filtered by ValidateChatToolsForProvider) falls through and is
			// silently dropped, matching the pre-existing behavior for
			// unsupported server tools.
			systemToolName := BedrockSystemToolNovaGrounding
			if strings.HasPrefix(typeStr, "code_execution_") {
				systemToolName = BedrockSystemToolNovaCodeInterpreter
			}
			if bt := convertToNovaSystemTool(systemToolName, isNova2); bt != nil {
				bedrockTools = append(bedrockTools, *bt)
			} else {
				droppedForModel = append(droppedForModel, typeStr)
			}
		}
	}

	// Empty-guard: Bedrock's Converse API rejects {"toolConfig": {"tools": []}}
	// with a 400 "The provided request is not valid". If every incoming tool
	// was filtered out above (e.g. only server tools the target provider
	// doesn't support), omit ToolConfig entirely so the request is valid and
	// the model simply answers without tool access.
	if len(bedrockTools) == 0 {
		return nil, droppedForModel, nil
	}

	toolConfig := &BedrockToolConfig{
		Tools: bedrockTools,
	}

	// Convert tool choice
	if params.ToolChoice != nil {
		toolChoice := convertToolChoice(*params.ToolChoice)
		if toolChoice != nil {
			if toolChoice.Tool != nil && toolChoice.Tool.Name != "" {
				toolChoice.Tool.Name = bedrockAliasToolName(ctx, toolChoice.Tool.Name)
			}
			// Reconcile: if the choice forces a specific tool by name,
			// verify that name still exists in the filtered tool set.
			// Without this, a caller that pinned a server tool we just
			// stripped (e.g. web_search on Bedrock) would ship a
			// toolChoice.tool.name ∉ tools, and Bedrock's Converse API
			// rejects that with a 400 ValidationException — defeating
			// the silent-strip contract.
			if toolChoice.Tool != nil && toolChoice.Tool.Name != "" {
				found := false
				for _, bt := range bedrockTools {
					if bt.ToolSpec != nil && bt.ToolSpec.Name == toolChoice.Tool.Name {
						found = true
						break
					}
				}
				if !found {
					toolChoice = nil
				}
			}
			// Per-model gate: Bedrock Converse rejects toolConfig.toolChoice.tool
			// on Meta Llama variants ("This model doesn't support the
			// toolConfig.toolChoice.tool field"). Drop the forced specific-tool
			// pin on Llama; the bound tool list is unaffected so the model can
			// still call the intended tool under Bedrock's default "auto"
			// behavior. See per-model support matrix at
			// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ToolChoice.html
			// (mirrors the synthetic-tool gate in convertChatParameters).
			if toolChoice != nil && toolChoice.Tool != nil &&
				!caps.ToolChoiceStructSupported(!schemas.IsLlamaModelFamily(ctx, model)) {
				toolChoice = nil
			}
			// Fable 5.1+ rejects forced tool use outright; drop both spellings so
			// the model answers under Converse's default "auto".
			if toolChoice != nil && (toolChoice.Any != nil || toolChoice.Tool != nil) &&
				!caps.SupportsForcedToolChoice(schemas.DefaultSupportsForcedToolChoice(caps.Model())) {
				toolChoice = nil
			}
			if toolChoice != nil {
				toolConfig.ToolChoice = toolChoice
			}
		}
	}

	return toolConfig, droppedForModel, nil
}

// convertToolChoice converts Bifrost tool choice to Bedrock format
func convertToolChoice(toolChoice schemas.ChatToolChoice) *BedrockToolChoice {
	// String variant
	if toolChoice.ChatToolChoiceStr != nil {
		switch schemas.ChatToolChoiceType(*toolChoice.ChatToolChoiceStr) {
		case schemas.ChatToolChoiceTypeAuto:
			// Auto is Bedrock's default behavior - omit ToolChoice
			return nil
		case schemas.ChatToolChoiceTypeAny, schemas.ChatToolChoiceTypeRequired:
			return &BedrockToolChoice{Any: &BedrockToolChoiceAny{}}
		case schemas.ChatToolChoiceTypeNone:
			// Bedrock doesn't have explicit "none" - omit ToolChoice
			return nil
		case schemas.ChatToolChoiceTypeFunction:
			// Not representable without a name; expect struct form instead.
			return nil
		}
	}
	// Struct variant
	if toolChoice.ChatToolChoiceStruct != nil {
		switch toolChoice.ChatToolChoiceStruct.Type {
		case schemas.ChatToolChoiceTypeFunction:
			name := ""
			if toolChoice.ChatToolChoiceStruct.Function != nil {
				name = toolChoice.ChatToolChoiceStruct.Function.Name
			}
			if name != "" {
				return &BedrockToolChoice{
					Tool: &BedrockToolChoiceTool{Name: name},
				}
			}
			return nil
		case schemas.ChatToolChoiceTypeAny, schemas.ChatToolChoiceTypeRequired:
			return &BedrockToolChoice{Any: &BedrockToolChoiceAny{}}
		case schemas.ChatToolChoiceTypeNone:
			return nil
		}
	}
	return nil
}

// extractToolsFromConversationHistory analyzes conversation history for tool content
func extractToolsFromConversationHistory(ctx context.Context, messages []schemas.ChatMessage) (bool, []BedrockTool) {
	hasToolContent := false
	toolsMap := make(map[string]BedrockTool)
	var toolNames []string // Insertion-order tracking for toolsMap

	for _, msg := range messages {
		hasToolContent = checkMessageForToolContent(ctx, msg, toolsMap, &toolNames) || hasToolContent
	}

	tools := make([]BedrockTool, 0, len(toolsMap))
	for _, toolName := range toolNames {
		tools = append(tools, toolsMap[toolName])
	}

	return hasToolContent, tools
}

// checkMessageForToolContent checks a single message for tool content and updates the tools map
func checkMessageForToolContent(ctx context.Context, msg schemas.ChatMessage, toolsMap map[string]BedrockTool, toolNames *[]string) bool {
	hasContent := false

	// Check assistant tool calls
	if msg.ChatAssistantMessage != nil && msg.ChatAssistantMessage.ToolCalls != nil {
		hasContent = true
		for _, toolCall := range msg.ChatAssistantMessage.ToolCalls {
			if toolCall.Function.Name != nil {
				toolName := bedrockAliasToolName(ctx, *toolCall.Function.Name)
				if _, exists := toolsMap[toolName]; !exists {
					*toolNames = append(*toolNames, toolName)
					// Create a complete schema object for extracted tools
					schemaObject := map[string]interface{}{
						"type":       "object",
						"properties": map[string]interface{}{},
					}
					extractedSchemaBytes, _ := providerUtils.MarshalSorted(schemaObject)

					toolsMap[toolName] = BedrockTool{
						ToolSpec: &BedrockToolSpec{
							Name:        toolName,
							Description: schemas.Ptr("Tool extracted from conversation history"),
							InputSchema: BedrockToolInputSchema{
								JSON: json.RawMessage(extractedSchemaBytes),
							},
						},
					}
				}
			}
		}
	}

	// Check tool messages
	if msg.ChatToolMessage != nil && msg.ChatToolMessage.ToolCallID != nil {
		hasContent = true
	}

	// Check content blocks
	if msg.Content != nil && msg.Content.ContentBlocks != nil {
		for _, block := range msg.Content.ContentBlocks {
			if block.Type == "tool_use" || block.Type == "tool_result" {
				hasContent = true
			}
		}
	}

	return hasContent
}

// convertToolCallToContentBlock converts a Bifrost tool call to a Bedrock content block
func convertToolCallToContentBlock(ctx context.Context, toolCall schemas.ChatAssistantMessageToolCall) BedrockContentBlock {
	toolUseID := ""
	if toolCall.ID != nil {
		toolUseID = *toolCall.ID
	}

	toolName := ""
	if toolCall.Function.Name != nil {
		toolName = bedrockAliasToolName(ctx, *toolCall.Function.Name)
	}

	// Preserve original key ordering of tool arguments for prompt caching.
	// Using json.RawMessage avoids the map[string]interface{} round-trip
	// that would destroy key order.
	var input json.RawMessage
	args := strings.TrimSpace(toolCall.Function.Arguments)
	if args == "" {
		input = json.RawMessage("{}")
	} else {
		var buf bytes.Buffer
		if err := json.Compact(&buf, []byte(args)); err == nil {
			input = buf.Bytes()
		} else {
			// invalid json recieved
			input = json.RawMessage("{}")
		}
	}

	return BedrockContentBlock{
		ToolUse: &BedrockToolUse{
			ToolUseID: bedrockAliasToolUseID(toolUseID),
			Name:      toolName,
			Input:     input,
		},
	}
}

// ToBedrockError converts a BifrostError to BedrockError
// This is a standalone function similar to ToAnthropicChatCompletionError
func ToBedrockError(bifrostErr *schemas.BifrostError) *BedrockError {
	if bifrostErr == nil || bifrostErr.Error == nil {
		return &BedrockError{
			Type:    "InternalServerError",
			Message: "unknown error",
		}
	}

	// Safely extract message from nested error
	message := ""
	if bifrostErr.Error != nil {
		message = bifrostErr.Error.Message
	}

	bedrockErr := &BedrockError{
		Message: message,
	}

	// Map error type/code
	if bifrostErr.Error != nil && bifrostErr.Error.Code != nil {
		bedrockErr.Type = *bifrostErr.Error.Code
		bedrockErr.Code = bifrostErr.Error.Code
	} else if bifrostErr.Type != nil {
		bedrockErr.Type = *bifrostErr.Type
	} else {
		bedrockErr.Type = "InternalServerError"
	}

	return bedrockErr
}

// convertMapToToolFunctionParameters converts a map[string]interface{} to ToolFunctionParameters
// This handles the conversion from flexible parameter formats to Bifrost's structured format
func convertMapToToolFunctionParameters(paramsMap map[string]interface{}) *schemas.ToolFunctionParameters {
	if paramsMap == nil {
		return nil
	}

	params := &schemas.ToolFunctionParameters{}

	// Extract type
	if typeVal, ok := paramsMap["type"].(string); ok {
		params.Type = typeVal
	}

	// Extract description
	if descVal, ok := paramsMap["description"].(string); ok {
		params.Description = &descVal
	}

	// Extract properties
	if props, ok := schemas.SafeExtractOrderedMap(paramsMap["properties"]); ok {
		params.Properties = props
	}

	// Extract required
	if required, ok := paramsMap["required"].([]interface{}); ok {
		reqStrings := make([]string, 0, len(required))
		for _, r := range required {
			if rStr, ok := r.(string); ok {
				reqStrings = append(reqStrings, rStr)
			}
		}
		params.Required = reqStrings
	} else if required, ok := paramsMap["required"].([]string); ok {
		params.Required = required
	}

	// Extract enum
	if enumVal, ok := paramsMap["enum"].([]interface{}); ok {
		enum := make([]string, 0, len(enumVal))
		for _, v := range enumVal {
			if s, ok := v.(string); ok {
				enum = append(enum, s)
			}
		}
		params.Enum = enum
	}

	// Extract additionalProperties
	if addPropsVal, ok := paramsMap["additionalProperties"].(bool); ok {
		params.AdditionalProperties = &schemas.AdditionalPropertiesStruct{
			AdditionalPropertiesBool: &addPropsVal,
		}
	} else if addPropsVal, ok := schemas.SafeExtractOrderedMap(paramsMap["additionalProperties"]); ok {
		params.AdditionalProperties = &schemas.AdditionalPropertiesStruct{
			AdditionalPropertiesMap: addPropsVal,
		}
	}

	// Extract $defs (JSON Schema draft 2019-09+)
	if defsVal, ok := schemas.SafeExtractOrderedMap(paramsMap["$defs"]); ok {
		params.Defs = defsVal
	}

	// Extract definitions (legacy JSON Schema draft-07)
	if defsVal, ok := schemas.SafeExtractOrderedMap(paramsMap["definitions"]); ok {
		params.Definitions = defsVal
	}

	// Extract $ref
	if refVal, ok := paramsMap["$ref"].(string); ok {
		params.Ref = &refVal
	}

	// Extract items (array element schema)
	if itemsVal, ok := schemas.SafeExtractOrderedMap(paramsMap["items"]); ok {
		params.Items = itemsVal
	}

	// Extract minItems
	if minItemsVal, ok := bedrockExtractInt64(paramsMap["minItems"]); ok {
		params.MinItems = &minItemsVal
	}

	// Extract maxItems
	if maxItemsVal, ok := bedrockExtractInt64(paramsMap["maxItems"]); ok {
		params.MaxItems = &maxItemsVal
	}

	// Extract anyOf
	if anyOfVal, ok := paramsMap["anyOf"].([]interface{}); ok {
		anyOf := make([]schemas.OrderedMap, 0, len(anyOfVal))
		for _, v := range anyOfVal {
			if m, ok := schemas.SafeExtractOrderedMap(v); ok {
				anyOf = append(anyOf, *m)
			}
		}
		params.AnyOf = anyOf
	}

	// Extract oneOf
	if oneOfVal, ok := paramsMap["oneOf"].([]interface{}); ok {
		oneOf := make([]schemas.OrderedMap, 0, len(oneOfVal))
		for _, v := range oneOfVal {
			if m, ok := schemas.SafeExtractOrderedMap(v); ok {
				oneOf = append(oneOf, *m)
			}
		}
		params.OneOf = oneOf
	}

	// Extract allOf
	if allOfVal, ok := paramsMap["allOf"].([]interface{}); ok {
		allOf := make([]schemas.OrderedMap, 0, len(allOfVal))
		for _, v := range allOfVal {
			if m, ok := schemas.SafeExtractOrderedMap(v); ok {
				allOf = append(allOf, *m)
			}
		}
		params.AllOf = allOf
	}

	// Extract format
	if formatVal, ok := paramsMap["format"].(string); ok {
		params.Format = &formatVal
	}

	// Extract pattern
	if patternVal, ok := paramsMap["pattern"].(string); ok {
		params.Pattern = &patternVal
	}

	// Extract minLength
	if minLengthVal, ok := bedrockExtractInt64(paramsMap["minLength"]); ok {
		params.MinLength = &minLengthVal
	}

	// Extract maxLength
	if maxLengthVal, ok := bedrockExtractInt64(paramsMap["maxLength"]); ok {
		params.MaxLength = &maxLengthVal
	}

	// Extract minimum
	if minVal, ok := bedrockExtractFloat64(paramsMap["minimum"]); ok {
		params.Minimum = &minVal
	}

	// Extract maximum
	if maxVal, ok := bedrockExtractFloat64(paramsMap["maximum"]); ok {
		params.Maximum = &maxVal
	}

	// Extract title
	if titleVal, ok := paramsMap["title"].(string); ok {
		params.Title = &titleVal
	}

	// Extract default
	if defaultVal, exists := paramsMap["default"]; exists {
		params.Default = defaultVal
	}

	// Extract nullable
	if nullableVal, ok := paramsMap["nullable"].(bool); ok {
		params.Nullable = &nullableVal
	}

	return params
}

// bedrockExtractInt64 extracts an int64 from various numeric types
func bedrockExtractInt64(v interface{}) (int64, bool) {
	switch val := v.(type) {
	case int:
		return int64(val), true
	case int64:
		return val, true
	case float64:
		return int64(val), true
	case float32:
		return int64(val), true
	default:
		return 0, false
	}
}

// bedrockExtractFloat64 extracts a float64 from various numeric types
func bedrockExtractFloat64(v interface{}) (float64, bool) {
	switch val := v.(type) {
	case float64:
		return val, true
	case float32:
		return float64(val), true
	case int:
		return float64(val), true
	case int64:
		return float64(val), true
	default:
		return 0, false
	}
}

// bedrockToolResultEnvelopeKey marks a sentinel-wrapped JSON string that carries a full
// BedrockToolResult.Content array through Bifrost's intermediate format. Used when the
// content includes blocks (e.g. searchResult) that the intermediate cannot model natively,
// so they round-trip losslessly on the Bedrock-native passthrough endpoint.
const bedrockToolResultEnvelopeKey = "__bifrost_bedrock_tool_result_content__"

// encodeBedrockToolResultEnvelope serializes a BedrockToolResult.Content array into a
// sentinel-wrapped JSON object that decodeBedrockToolResultEnvelope can recover.
func encodeBedrockToolResultEnvelope(content []BedrockContentBlock) (string, error) {
	envelope := map[string]any{bedrockToolResultEnvelopeKey: content}
	b, err := sonic.Marshal(envelope)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// decodeBedrockToolResultEnvelope is the inverse of encodeBedrockToolResultEnvelope.
// Returns (blocks, true) if s is a sentinel-wrapped tool-result envelope; (nil, false) otherwise.
// Non-envelope strings are returned untouched so the caller can fall through to tryParseJSONIntoContentBlock.
func decodeBedrockToolResultEnvelope(s string) ([]BedrockContentBlock, bool) {
	if len(s) == 0 || s[0] != '{' || !strings.Contains(s, bedrockToolResultEnvelopeKey) {
		return nil, false
	}
	var envelope map[string]json.RawMessage
	if err := sonic.UnmarshalString(s, &envelope); err != nil {
		return nil, false
	}
	raw, ok := envelope[bedrockToolResultEnvelopeKey]
	if !ok || len(envelope) != 1 {
		return nil, false
	}
	var blocks []BedrockContentBlock
	if err := sonic.Unmarshal(raw, &blocks); err != nil {
		return nil, false
	}
	return blocks, true
}

// tryParseJSONIntoContentBlock try to parse input text into a JSON and returns a proper
// BedrockContentBlock based on the result.
func tryParseJSONIntoContentBlock(text string) BedrockContentBlock {
	// Validate and compact JSON without parsing into Go types (preserves key ordering)
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(text)); err != nil {
		return BedrockContentBlock{Text: schemas.Ptr(text)}
	}
	compacted := buf.Bytes()

	// Converse rejects a json document containing an empty-string object key with
	// "The format of the value at ...toolResult.content.N.json is invalid" (verified live
	// against us.anthropic.claude-haiku-4-5; Cursor's list_directory results carry such
	// keys for extensionless files). A text block holding the same JSON string reads
	// identically to the model, so fall back to text instead of mutating the payload.
	if len(compacted) > 0 && (compacted[0] == '{' || compacted[0] == '[') && jsonHasEmptyObjectKey(compacted) {
		return BedrockContentBlock{Text: schemas.Ptr(text)}
	}

	// Bedrock does not accept primitives or arrays directly in the json field
	if len(compacted) > 0 && compacted[0] == '{' {
		// Objects are valid as-is
		return BedrockContentBlock{JSON: json.RawMessage(compacted)}
	} else if len(compacted) > 0 && compacted[0] == '[' {
		// Arrays need to be wrapped
		wrapped := make([]byte, 0, len(compacted)+len(`{"results":}`))
		wrapped = append(wrapped, `{"results":`...)
		wrapped = append(wrapped, compacted...)
		wrapped = append(wrapped, '}')
		return BedrockContentBlock{JSON: json.RawMessage(wrapped)}
	} else {
		// Primitives (string, number, boolean, null) need to be wrapped
		wrapped := make([]byte, 0, len(compacted)+len(`{"value":}`))
		wrapped = append(wrapped, `{"value":`...)
		wrapped = append(wrapped, compacted...)
		wrapped = append(wrapped, '}')
		return BedrockContentBlock{JSON: json.RawMessage(wrapped)}
	}
}

// jsonHasEmptyObjectKey reports whether the given JSON document contains an object key
// that is the empty string, at any nesting depth. Callers only reach this after
// json.Compact succeeded, so the input is known-valid and gjson's lazy parse is safe.
// The empty-key check is gated on IsObject because ForEach over an array passes
// synthetic keys that must not be mistaken for object keys.
func jsonHasEmptyObjectKey(data []byte) bool {
	var walk func(v gjson.Result) bool
	walk = func(v gjson.Result) bool {
		found := false
		isObject := v.IsObject()
		v.ForEach(func(key, value gjson.Result) bool {
			if isObject && key.Str == "" {
				found = true
			} else if value.IsObject() || value.IsArray() {
				found = walk(value)
			}
			return !found
		})
		return found
	}
	return walk(gjson.ParseBytes(data))
}

// BedrockMaxCachePoints is the number of cache checkpoints Bedrock accepts in one Converse
// request. Exceeding it is a hard rejection, not a degradation: verified live against
// bedrock/global.anthropic.claude-haiku-4-5 with five markers, which returns
// "ValidationException: A maximum of 4 blocks with cache_control may be provided. Found 5."
// The same cap and message apply on the native Anthropic API and on Vertex.
const BedrockMaxCachePoints = 4

// clampBedrockCachePoints drops the EARLIEST cachePoint elements when a request carries more than
// Bedrock accepts, and returns how many it dropped.
//
// Which end to drop matters. Converse caches cumulatively up to each cachePoint, so a marker
// later in render order (toolConfig -> system -> messages) anchors a strictly longer prefix than
// an earlier one. Dropping the earliest therefore costs only an intermediate checkpoint, while
// dropping the latest would surrender the longest cached prefix outright — the exact failure this
// package's mid-conversation reminder fix exists to prevent.
//
// This is reachable in ordinary traffic, not just pathological input: a Claude Code request
// carries 2 system breakpoints, one per cache_control-bearing tool result, and one per inlined
// mid-conversation reminder. Two system + one tool result + one reminder is already exactly 4.
// Without this clamp the next marker turns a request that merely cached poorly into one that
// fails outright.
func clampBedrockCachePoints(req *BedrockConverseRequest) int {
	if req == nil {
		return 0
	}

	total := 0
	if req.ToolConfig != nil {
		for i := range req.ToolConfig.Tools {
			if req.ToolConfig.Tools[i].CachePoint != nil {
				total++
			}
		}
	}
	for i := range req.System {
		if req.System[i].CachePoint != nil {
			total++
		}
	}
	for i := range req.Messages {
		for j := range req.Messages[i].Content {
			if req.Messages[i].Content[j].CachePoint != nil {
				total++
			}
			// Nested tool-result markers count against the same per-request cap — AWS counts
			// checkpoints across `messages` as a whole, and injectContentBlockCachePoints (invoke.go) emits
			// a CachePoint inside ToolResult.Content whenever a client puts cache_control on a block
			// nested in a tool_result. Both sibling passes (stripCachePointsFromBedrockRequest,
			// downgradeExtendedCacheTTLInBedrockRequest) already recurse here; missing it would
			// let a request with 4 direct plus 1 nested marker reach Bedrock at 5 and be rejected
			// by the very limit this clamp exists to respect.
			if tr := req.Messages[i].Content[j].ToolResult; tr != nil {
				for k := range tr.Content {
					if tr.Content[k].CachePoint != nil {
						total++
					}
				}
			}
		}
	}

	excess := total - BedrockMaxCachePoints
	if excess <= 0 {
		return 0
	}

	dropped := 0
	// Walk in render order so the ones removed are the earliest.
	if req.ToolConfig != nil {
		nt := 0
		for i := range req.ToolConfig.Tools {
			tool := req.ToolConfig.Tools[i]
			if tool.CachePoint != nil && dropped < excess {
				dropped++
				tool.CachePoint = nil
				// A cache-point-only entry has nothing left to say; drop it rather than emit {}.
				if tool.ToolSpec == nil && tool.SystemTool == nil {
					continue
				}
			}
			req.ToolConfig.Tools[nt] = tool
			nt++
		}
		req.ToolConfig.Tools = req.ToolConfig.Tools[:nt]
	}
	ns := 0
	for i := range req.System {
		sys := req.System[i]
		if sys.CachePoint != nil && dropped < excess {
			dropped++
			sys.CachePoint = nil
			if sys.Text == nil && sys.GuardContent == nil {
				continue
			}
		}
		req.System[ns] = sys
		ns++
	}
	req.System = req.System[:ns]
	for i := range req.Messages {
		content := req.Messages[i].Content
		nc := 0
		for j := range content {
			block := content[j]
			// Nested tool-result markers render at their parent block's position, so they are
			// visited before the parent to keep the earliest-first removal order intact.
			// ToolResult is a pointer, so trimming through the local copy mutates the real one.
			if tr := block.ToolResult; tr != nil && dropped < excess {
				inner := tr.Content
				ni := 0
				for k := range inner {
					if inner[k].CachePoint != nil && dropped < excess {
						dropped++
						continue
					}
					inner[ni] = inner[k]
					ni++
				}
				tr.Content = inner[:ni]
			}
			if block.CachePoint != nil && dropped < excess {
				dropped++
				// cachePoint elements are standalone in Converse (same assumption
				// stripCachePointsFromBedrockRequest makes), so the block goes with the marker.
				continue
			}
			content[nc] = block
			nc++
		}
		req.Messages[i].Content = content[:nc]
	}

	return dropped
}

// toolResultImagePlaceholder fills a tool result emptied by hoistToolResultImages.
const toolResultImagePlaceholder = "Image attached below."

// hoistToolResultImages moves images out of tool results to follow the last toolResult
// in their message, for models that reject images inside a toolResult.
func hoistToolResultImages(req *BedrockConverseRequest) {
	for i := range req.Messages {
		content := req.Messages[i].Content
		var images []BedrockContentBlock
		last := -1
		for j := range content {
			toolResult := content[j].ToolResult
			if toolResult == nil {
				continue
			}
			last = j
			moved := len(images)
			kept := toolResult.Content[:0]
			for _, block := range toolResult.Content {
				if block.Image != nil {
					images = append(images, block)
					continue
				}
				kept = append(kept, block)
			}
			// An empty toolResult is rejected, so keep a stable placeholder behind.
			if len(kept) == 0 && len(images) > moved {
				kept = append(kept, BedrockContentBlock{Text: new(toolResultImagePlaceholder)})
			}
			toolResult.Content = kept
		}
		if len(images) > 0 {
			req.Messages[i].Content = slices.Insert(content, last+1, images...)
		}
	}
}

// stripCachePointsFromBedrockRequest removes all CachePoint blocks from a
// BedrockConverseRequest. Called for models that don't support prompt caching
// (e.g. GLM, Llama) so their requests don't get a 400 from the Converse API.
func stripCachePointsFromBedrockRequest(req *BedrockConverseRequest) {
	// Strip cache points from message content blocks (including nested tool results).
	for i := range req.Messages {
		content := req.Messages[i].Content
		n := 0
		for j := range content {
			if content[j].CachePoint != nil {
				continue
			}
			if content[j].ToolResult != nil {
				inner := content[j].ToolResult.Content
				m := 0
				for k := range inner {
					if inner[k].CachePoint == nil {
						inner[m] = inner[k]
						m++
					}
				}
				content[j].ToolResult.Content = inner[:m]
			}
			content[n] = content[j]
			n++
		}
		req.Messages[i].Content = content[:n]
	}
	// Strip cache points from system messages.
	// Filter out entries that were cache-point-only (would become empty objects).
	ns := 0
	for i := range req.System {
		req.System[i].CachePoint = nil
		if req.System[i].Text != nil || req.System[i].GuardContent != nil {
			req.System[ns] = req.System[i]
			ns++
		}
	}
	req.System = req.System[:ns]
	// Strip cache points from tools.
	if req.ToolConfig != nil {
		nt := 0
		for i := range req.ToolConfig.Tools {
			req.ToolConfig.Tools[i].CachePoint = nil
			if req.ToolConfig.Tools[i].ToolSpec != nil || req.ToolConfig.Tools[i].SystemTool != nil {
				req.ToolConfig.Tools[nt] = req.ToolConfig.Tools[i]
				nt++
			}
		}
		req.ToolConfig.Tools = req.ToolConfig.Tools[:nt]
	}
}

// stripNonTextCachePoints keeps a message cachePoint only directly after a text block, for
// Nova, which 400s on one after a toolResult or image ("extraneous key [cachePoint] is not
// permitted"). A cachePoint nested in a toolResult goes too.
func stripNonTextCachePoints(req *BedrockConverseRequest) {
	for i := range req.Messages {
		content := req.Messages[i].Content
		n := 0
		for j := range content {
			if content[j].CachePoint != nil && (n == 0 || content[n-1].Text == nil) {
				continue
			}
			if tr := content[j].ToolResult; tr != nil {
				tr.Content = slices.DeleteFunc(tr.Content, func(b BedrockContentBlock) bool { return b.CachePoint != nil })
			}
			content[n] = content[j]
			n++
		}
		req.Messages[i].Content = content[:n]
	}
}

// downgradeExtendedCacheTTLInBedrockRequest drops the 1h (extended) cache TTL to
// the default for models that support cache points but not extended TTL (e.g. Nova),
// which otherwise 400 with "Extended TTL prompt caching is only supported for
// Anthropic models". Only 1h TTLs are touched; cache points themselves are kept.
func downgradeExtendedCacheTTLInBedrockRequest(req *BedrockConverseRequest) {
	downgrade := func(cp *BedrockCachePoint) {
		if cp != nil && cp.TTL != nil && *cp.TTL == string(BedrockCacheWriteTTL1h) {
			cp.TTL = nil
		}
	}
	for i := range req.Messages {
		for j := range req.Messages[i].Content {
			downgrade(req.Messages[i].Content[j].CachePoint)
			if req.Messages[i].Content[j].ToolResult != nil {
				for k := range req.Messages[i].Content[j].ToolResult.Content {
					downgrade(req.Messages[i].Content[j].ToolResult.Content[k].CachePoint)
				}
			}
		}
	}
	for i := range req.System {
		downgrade(req.System[i].CachePoint)
	}
	if req.ToolConfig != nil {
		for i := range req.ToolConfig.Tools {
			downgrade(req.ToolConfig.Tools[i].CachePoint)
		}
	}
}
