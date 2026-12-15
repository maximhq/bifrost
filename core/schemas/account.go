// Package schemas defines the core schemas and types used by the Bifrost system.
package schemas

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/bytedance/sonic"
)

type KeyStatusType string

const (
	KeyStatusSuccess          KeyStatusType = "success"
	KeyStatusListModelsFailed KeyStatusType = "list_models_failed"
)

// WhiteList is a list of values that are allowed to be used.
// Semantics:
//   - "*" (alone) means all values are allowed.
//   - "regex:<pattern>" entries match any value the RE2 pattern fully matches (see MatchEntry).
//   - Empty list means nothing is allowed.
//   - Non-empty list (without "*") means only the listed values are allowed.
//
// This type is used generically for any field that needs whitelist behavior
// (e.g., allowed models, allowed tools).
type WhiteList []string

// Contains reports whether value is in the whitelist.
// Returns true if value is in the list.
func (wl WhiteList) Contains(value string) bool {
	return slices.ContainsFunc(wl, func(s string) bool {
		return MatchEntry(s, value)
	})
}

// IsAllowed reports whether value is in the whitelist.
// Returns true if value is in the list.
func (wl WhiteList) IsAllowed(value string) bool {
	return wl.IsUnrestricted() || wl.Contains(value)
}

// IsEmpty reports whether the whitelist has no entries.
func (wl WhiteList) IsEmpty() bool {
	return len(wl) == 0
}

// IsUnrestricted reports whether the whitelist contains only "*",
// meaning all values are allowed.
func (wl WhiteList) IsUnrestricted() bool {
	return len(wl) == 1 && wl[0] == "*"
}

// IsRestricted reports whether the whitelist contains entries other than "*",
// meaning only the listed values are allowed.
func (wl WhiteList) IsRestricted() bool {
	return !wl.IsUnrestricted()
}

// Validate checks that the whitelist is well-formed.
// Returns an error if "*" is present alongside other values, if there are duplicate entries,
// or if a regex: entry does not compile.
func (wl WhiteList) Validate() error {
	if err := ValidateRegexEntries(wl); err != nil {
		return err
	}
	if slices.Contains(wl, "*") && len(wl) > 1 {
		return fmt.Errorf("wildcard '*' cannot be used with other values in the whitelist")
	}
	seen := make(map[string]struct{}, len(wl))
	for _, v := range wl {
		normalized := strings.ToLower(v)
		if _, ok := seen[normalized]; ok {
			return fmt.Errorf("duplicate value '%s' in whitelist", v)
		}
		seen[normalized] = struct{}{}
	}
	return nil
}

// BlackList is a list of values that are denied.
// Semantics:
//   - "*" (alone) means all values are blocked.
//   - "regex:<pattern>" entries block any value the RE2 pattern fully matches (see MatchEntry).
//   - Empty list means nothing is blocked.
//   - Non-empty list (without "*") means only the listed values are blocked.
type BlackList []string

func (bl BlackList) Contains(value string) bool {
	return slices.ContainsFunc(bl, func(s string) bool {
		return MatchEntry(s, value)
	})
}

// IsBlocked reports whether value is blocked.
func (bl BlackList) IsBlocked(value string) bool {
	return bl.IsBlockAll() || bl.Contains(value)
}

// IsEmpty reports whether the blacklist has no entries (nothing is blocked).
func (bl BlackList) IsEmpty() bool {
	return len(bl) == 0
}

// IsBlockAll reports whether the blacklist contains "*", meaning all values are blocked.
func (bl BlackList) IsBlockAll() bool {
	return len(bl) == 1 && bl[0] == "*"
}

// Validate checks that the blacklist is well-formed.
func (bl BlackList) Validate() error {
	if err := ValidateRegexEntries(bl); err != nil {
		return err
	}
	if slices.Contains(bl, "*") && len(bl) > 1 {
		return fmt.Errorf("wildcard '*' cannot be used with other values in the blacklist")
	}
	seen := make(map[string]struct{}, len(bl))
	for _, v := range bl {
		normalized := strings.ToLower(v)
		if _, ok := seen[normalized]; ok {
			return fmt.Errorf("duplicate value '%s' in blacklist", v)
		}
		seen[normalized] = struct{}{}
	}
	return nil
}

// Key represents an API key and its associated configuration for a provider.
// It contains the key value, supported models, and a weight for load balancing.
type Key struct {
	ID                     string                  `json:"id"`                                  // The unique identifier for the key (used by bifrost to identify the key)
	Name                   string                  `json:"name"`                                // The name of the key (used by users to identify the key, not used by bifrost)
	Value                  SecretVar               `json:"value"`                               // The actual API key value
	Models                 WhiteList               `json:"models"`                              // List of models this key can access
	BlacklistedModels      BlackList               `json:"blacklisted_models"`                  // List of models this key cannot access
	Weight                 float64                 `json:"weight"`                              // Weight for load balancing between multiple keys
	Aliases                KeyAliases              `json:"aliases,omitempty"`                   // Mapping of model identifiers to inference profiles
	AzureKeyConfig         *AzureKeyConfig         `json:"azure_key_config,omitempty"`          // Azure-specific key configuration
	VertexKeyConfig        *VertexKeyConfig        `json:"vertex_key_config,omitempty"`         // Vertex-specific key configuration
	BedrockKeyConfig       *BedrockKeyConfig       `json:"bedrock_key_config,omitempty"`        // AWS Bedrock-specific key configuration
	BedrockMantleKeyConfig *BedrockMantleKeyConfig `json:"bedrock_mantle_key_config,omitempty"` // Bedrock Mantle-specific key configuration
	SageMakerKeyConfig     *SageMakerKeyConfig     `json:"sagemaker_key_config,omitempty"`      // AWS SageMaker-specific key configuration
	VLLMKeyConfig          *VLLMKeyConfig          `json:"vllm_key_config,omitempty"`           // vLLM-specific key configuration
	ReplicateKeyConfig     *ReplicateKeyConfig     `json:"replicate_key_config,omitempty"`      // Replicate-specific key configuration
	OllamaKeyConfig        *OllamaKeyConfig        `json:"ollama_key_config,omitempty"`         // Ollama-specific key configuration
	SGLKeyConfig           *SGLKeyConfig           `json:"sgl_key_config,omitempty"`            // SGLang-specific key configuration
	DatabricksKeyConfig    *DatabricksKeyConfig    `json:"databricks_key_config,omitempty"`     // Databricks-specific key configuration
	CloudflareKeyConfig    *CloudflareKeyConfig    `json:"cloudflare_key_config,omitempty"`     // Cloudflare Workers AI-specific key configuration
	AnthropicKeyConfig     *AnthropicKeyConfig     `json:"anthropic_key_config,omitempty"`      // Anthropic-specific key configuration
	OAuthKeyConfig         *OAuthKeyConfig         `json:"oauth_key_config,omitempty"`          // OAuth-minted bearer for OpenAI-compatible providers; used when Value is empty
	Enabled                *bool                   `json:"enabled,omitempty"`                   // Whether the key is active (default:true)
	UseForBatchAPI         *bool                   `json:"use_for_batch_api,omitempty"`         // Whether this key can be used for batch API operations (default:false for new keys, migrated keys default to true)
	UseAnthropicEndpoints  *bool                   `json:"use_anthropic_endpoints,omitempty"`   // Whether to use anthropic endpoints for this key
	UseOpenAIEndpoints     *bool                   `json:"use_openai_endpoints,omitempty"`      // Whether to use OpenAI-compatible endpoints for this key
	// DisableContentLogging is the key's own content-logging decision: nil inherits, true turns
	// content off and false turns it on, each subject to the tier order. It sits in the credential
	// tier with the virtual key and access profile, below every org layer, so a business unit, team
	// or user that decides outranks either value; inside the tier any true wins, so false holds only
	// when no peer says true. It is stamped when core selects the key.
	DisableContentLogging *bool               `json:"disable_content_logging,omitempty"`
	ServiceTier           *BifrostServiceTier `json:"service_tier,omitempty"` // Tier enforced on chat and responses requests over the request's own; an alias's service_tier wins
	ConfigHash             string                  `json:"config_hash,omitempty"`               // Hash of config.json version, used for change detection
	Status                 KeyStatusType           `json:"status,omitempty"`                    // Status of key
	Description            string                  `json:"description,omitempty"`               // Description of key
}

// ModelFamily is a typed enum identifying the underlying model family of an alias target.
// It enables provider routing decisions (request shape, response parsing, auth headers,
// URL construction) without substring-sniffing the wire model ID.
type ModelFamily string

const (
	ModelFamilyAnthropic ModelFamily = "anthropic"
	ModelFamilyOpenAI    ModelFamily = "openai"
	ModelFamilyMistral   ModelFamily = "mistral"
	ModelFamilyCohere    ModelFamily = "cohere"
	ModelFamilyGemini    ModelFamily = "gemini"
	ModelFamilyGemma     ModelFamily = "gemma"
	ModelFamilyLlama     ModelFamily = "llama"
	ModelFamilyImagen    ModelFamily = "imagen"
	ModelFamilyVeo       ModelFamily = "veo"
	ModelFamilyNova      ModelFamily = "nova"
	ModelFamilyTitan     ModelFamily = "titan"
)

// IsValid reports whether mf is a recognized model family.
func (mf *ModelFamily) IsValid() bool {
	if mf == nil {
		return false
	}
	switch *mf {
	case ModelFamilyAnthropic, ModelFamilyOpenAI, ModelFamilyMistral,
		ModelFamilyCohere, ModelFamilyGemini, ModelFamilyGemma,
		ModelFamilyLlama, ModelFamilyImagen, ModelFamilyVeo,
		ModelFamilyNova, ModelFamilyTitan:
		return true
	}
	return false
}

// AzureAliasCfg holds Azure-specific overrides that apply to a single alias.
// Each field, when non-nil, overrides the corresponding key-level default.
type AzureAliasCfg struct {
	APIVersion         *string    `json:"api_version,omitempty"`          // overrides the Azure OpenAI api-version query param for this alias
	AnthropicVersion   *string    `json:"anthropic_version,omitempty"`    // overrides the anthropic-version header for Claude-on-Azure deployments
	Endpoint           *SecretVar `json:"endpoint,omitempty"`             // overrides AzureKeyConfig.Endpoint for this alias — lets one credential span deployments on multiple Azure resources
	UseSpeechEndpoints *bool      `json:"use_speech_endpoints,omitempty"` // overrides AzureKeyConfig.UseSpeechEndpoints for this alias

	UseVoiceLiveEndpoints *bool `json:"use_voice_live_endpoints,omitempty"` // overrides AzureKeyConfig.UseVoiceLiveEndpoints for this alias
}

// VertexAliasCfg holds Vertex-specific overrides that apply to a single alias.
//
// Deprecated for ProjectID: the per-alias project override now lives on the
// shared top-level AliasConfig.ProjectID field (see below), so one alias key can
// scope any provider (Vertex, Bedrock, Bedrock Mantle) to a project without a
// JSON field-name collision between the embedded sub-configs. ProjectID is kept
// here only so Go code that constructs VertexAliasCfg directly keeps compiling;
// the Vertex resolver reads AliasConfig.ProjectID first and falls back to this.
type VertexAliasCfg struct {
	ProjectID         *SecretVar      `json:"-"` // superseded by AliasConfig.ProjectID; not (de)serialized to avoid colliding with the top-level project_id
	ProjectNumber     *SecretVar      `json:"project_number,omitempty"`
	ForceSingleRegion *bool           `json:"force_single_region,omitempty"`
	VertexEndpoint    *VertexEndpoint `json:"vertex_endpoint,omitempty"`
}

// VertexEndpoint routes an alias to a custom Vertex endpoint. Format is the body
// the deployment accepts and Method the Vertex route that carries it, so the wire
// shape never depends on the model name. AliasConfig.ModelID is the served model
// name, not the endpoint ID. An omitted Method uses the format's default (raw
// prediction for openai_chat). Project and region inherit from the key.
type VertexEndpoint struct {
	EndpointID string               `json:"endpoint_id"`
	Format     VertexEndpointFormat `json:"format"`
	Method     VertexEndpointMethod `json:"method,omitempty"`
}

type VertexEndpointFormat string

const (
	VertexEndpointOpenAIChat VertexEndpointFormat = "openai_chat"
)

type VertexEndpointMethod string

const (
	VertexEndpointRawPredict      VertexEndpointMethod = "raw_predict"
	VertexEndpointChatCompletions VertexEndpointMethod = "chat_completions"
)

// Validate rejects unknown formats, methods the format cannot use, and endpoint
// IDs that could alter the URL.
func (e *VertexEndpoint) Validate() error {
	if e == nil {
		return nil
	}
	if e.EndpointID == "" || strings.IndexFunc(e.EndpointID, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-')
	}) >= 0 {
		return fmt.Errorf("vertex_endpoint.endpoint_id must contain only letters, digits, underscores or hyphens")
	}
	switch e.Format {
	case VertexEndpointOpenAIChat:
		switch e.Method {
		case "", VertexEndpointRawPredict, VertexEndpointChatCompletions:
			return nil
		default:
			return fmt.Errorf("invalid vertex_endpoint.method %q for format %q: expected raw_predict or chat_completions", e.Method, e.Format)
		}
	default:
		return fmt.Errorf("invalid vertex_endpoint.format %q: expected openai_chat", e.Format)
	}
}

// Validate requires an absolute https URL with a host when a literal deployment_url
// is set. Env and vault references and redacted placeholders are skipped: their value
// is not known here.
func (c *BasetenAliasCfg) Validate() error {
	if c == nil || c.DeploymentURL == nil || c.DeploymentURL.IsFromSecret() || c.DeploymentURL.IsRedacted() {
		return nil
	}
	raw := strings.TrimSpace(c.DeploymentURL.GetValue())
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return fmt.Errorf("baseten deployment_url must be an absolute https URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("baseten deployment_url must not carry userinfo, a query, or a fragment")
	}
	return nil
}

// BedrockAliasCfg holds Bedrock-specific overrides that apply to a single alias.
type BedrockAliasCfg struct {
	InferenceProfileARN *SecretVar `json:"inference_profile_arn,omitempty"`
}

// ReplicateAliasCfg holds Replicate-specific overrides that apply to a single alias.
type ReplicateAliasCfg struct {
	UseDeploymentsEndpoint *bool `json:"use_deployments_endpoint,omitempty"`
}

// BasetenAliasCfg routes a Baseten alias to a dedicated deployment instead of the
// shared Model APIs host. The JSON name differs from AzureAliasCfg's "endpoint" so
// the two embedded sub-configs never share a key at the same depth.
type BasetenAliasCfg struct {
	DeploymentURL *SecretVar `json:"deployment_url,omitempty"` // OpenAI-compatible base, e.g. https://model-<id>.api.baseten.co/environments/production/sync/v1
}

// AliasConfig is the rich value type held by KeyAliases. It carries everything
// needed to call a provider for an aliased model: the wire model identifier
// (ModelID), the canonical model name used for pricing/logging (ModelName), the
// family used for provider routing decisions (ModelFamily), and optional
// provider-specific overrides that override the key-level defaults.
type AliasConfig struct {
	ModelID     string       `json:"model_id"`               // wire model identifier sent to the provider
	ModelName   *string      `json:"model_name,omitempty"`   // canonical model name used for pricing, logging, and 2nd-tier family routing
	ModelFamily *ModelFamily `json:"model_family,omitempty"` // 1st-tier family routing enum
	Description string       `json:"description,omitempty"`  // description of the alias for users to understand its purpose (not used by bifrost)
	Region      *SecretVar   `json:"region,omitempty"`
	// ProjectID is a per-alias project override shared across providers (like Region).
	// Vertex uses it as the GCP project; Bedrock and Bedrock Mantle use it as the
	// AWS project sent via the OpenAI-Project / anthropic-workspace-id header. Kept
	// top-level (rather than inside each provider sub-config) so the flat "project_id"
	// JSON key does not collide between embedded sub-configs — Go/sonic silently drop
	// a field name shared by multiple same-depth anonymous structs.
	ProjectID             *SecretVar `json:"project_id,omitempty"`
	UseAnthropicEndpoints *bool      `json:"use_anthropic_endpoints,omitempty"` // Whether to use anthropic endpoints for this alias
	UseOpenAIEndpoints    *bool      `json:"use_openai_endpoints,omitempty"`    // Whether to use OpenAI-compatible endpoints for this alias

	ServiceTier *BifrostServiceTier `json:"service_tier,omitempty"` // Overrides the key's service_tier for this alias

	*AzureAliasCfg
	*VertexAliasCfg
	*BedrockAliasCfg
	*ReplicateAliasCfg
	*BasetenAliasCfg
}

// Redacted copies the alias and its secret-bearing sub-configs, masking resolved
// env/vault values while preserving literal identifiers and secret references.
func (ac AliasConfig) Redacted() AliasConfig {
	ac.Region = ac.Region.RedactedIfSecret()
	ac.ProjectID = ac.ProjectID.RedactedIfSecret()
	if ac.AzureAliasCfg != nil {
		azure := *ac.AzureAliasCfg
		azure.Endpoint = azure.Endpoint.RedactedIfSecret()
		ac.AzureAliasCfg = &azure
	}
	if ac.VertexAliasCfg != nil {
		vertex := *ac.VertexAliasCfg
		// MarshalJSON promotes the deprecated ProjectID to the shared field.
		vertex.ProjectID = vertex.ProjectID.RedactedIfSecret()
		vertex.ProjectNumber = vertex.ProjectNumber.RedactedIfSecret()
		if vertex.VertexEndpoint != nil {
			endpoint := *vertex.VertexEndpoint
			vertex.VertexEndpoint = &endpoint
		}
		ac.VertexAliasCfg = &vertex
	}
	if ac.BedrockAliasCfg != nil {
		bedrock := *ac.BedrockAliasCfg
		bedrock.InferenceProfileARN = bedrock.InferenceProfileARN.RedactedIfSecret()
		ac.BedrockAliasCfg = &bedrock
	}
	if ac.BasetenAliasCfg != nil {
		baseten := *ac.BasetenAliasCfg
		baseten.DeploymentURL = baseten.DeploymentURL.RedactedIfSecret()
		ac.BasetenAliasCfg = &baseten
	}
	return ac
}

// isLegacyShape reports whether this AliasConfig carries only ModelID and no
// other fields. Used by MarshalJSON to emit the legacy string-valued wire
// shape so older consumers that expect map[string]string keep working.
func (ac AliasConfig) isLegacyShape() bool {
	return ac.ModelID != "" &&
		ac.ModelName == nil &&
		ac.ModelFamily == nil &&
		ac.Description == "" &&
		ac.Region == nil &&
		ac.ProjectID == nil &&
		ac.UseAnthropicEndpoints == nil &&
		ac.UseOpenAIEndpoints == nil &&
		ac.ServiceTier == nil &&
		ac.AzureAliasCfg == nil &&
		ac.VertexAliasCfg == nil &&
		ac.BedrockAliasCfg == nil &&
		ac.ReplicateAliasCfg == nil &&
		ac.BasetenAliasCfg == nil
}

// MarshalJSON emits the legacy string wire shape when only ModelID is set, so
// callers that haven't opted into the rich AliasConfig see no observable
// change on the wire. When any other field is populated, the full object is
// emitted.
func (ac AliasConfig) MarshalJSON() ([]byte, error) {
	// The deprecated VertexAliasCfg.ProjectID is json:"-" (it would otherwise collide
	// with the top-level project_id on the wire). Promote it to the shared top-level
	// ProjectID before serializing so Go-constructed aliases that set only the legacy
	// field don't lose their project on a save/export round-trip (or drop it from the
	// config hash). Value receiver: this mutates only the local copy, not the caller's.
	if ac.ProjectID == nil && ac.VertexAliasCfg != nil && ac.VertexAliasCfg.ProjectID != nil {
		ac.ProjectID = ac.VertexAliasCfg.ProjectID
	}
	if ac.isLegacyShape() {
		return Marshal(ac.ModelID)
	}
	type aliasConfigJSON AliasConfig
	return Marshal(aliasConfigJSON(ac))
}

// KeyAliases maps a user-facing model name to its AliasConfig.
//
// Both the input (UnmarshalJSON) and the output (AliasConfig.MarshalJSON)
// transparently accept and emit two JSON wire shapes:
//   - Legacy: {"my-model": "provider-model-id"}                              — value is a string
//   - New:    {"my-model": {"model_id": "provider-model-id", ... }}          — value is an object
//
// Legacy entries deserialize to AliasConfig{ModelID: <string>}; an AliasConfig
// that only has ModelID set serializes back to a plain string. This keeps the
// wire format byte-for-byte compatible with the pre-refactor flow until
// ModelName / ModelFamily / provider sub-configs are populated explicitly.
type KeyAliases map[string]AliasConfig

// keyServiceTiers lists the service_tier values a key or alias may set, by base provider.
// Each provider's converter sends or maps these; a provider not listed takes no key tier.
var keyServiceTiers = map[ModelProvider][]BifrostServiceTier{
	OpenAI:    {BifrostServiceTierAuto, BifrostServiceTierDefault, BifrostServiceTierFlex, BifrostServiceTierPriority, BifrostServiceTierFast, BifrostServiceTierUltrafast},
	Azure:     {BifrostServiceTierAuto, BifrostServiceTierDefault, BifrostServiceTierFlex, BifrostServiceTierPriority},
	Anthropic: {BifrostServiceTierAuto, BifrostServiceTierDefault},
	Vertex:    {BifrostServiceTierDefault, BifrostServiceTierFlex, BifrostServiceTierPriority},
	Gemini:    {BifrostServiceTierDefault, BifrostServiceTierFlex, BifrostServiceTierPriority},
}

// ValidateKeyServiceTier rejects a key or alias service_tier that provider does not take.
func ValidateKeyServiceTier(provider ModelProvider, tier *BifrostServiceTier) error {
	if tier == nil || slices.Contains(keyServiceTiers[provider], *tier) {
		return nil
	}
	return fmt.Errorf("service_tier %q is not supported for %s keys", *tier, provider)
}

// Validate checks that every entry in the alias map is well-formed and that
// any provider-specific sub-configs (AzureAliasCfg, VertexAliasCfg,
// BedrockAliasCfg, ReplicateAliasCfg) are only set when the owning Key
// actually belongs to that provider. Catches misconfigurations like an
// AzureAliasCfg attached to a Bedrock key.
//
// providerKey is the provider this Key is registered under (e.g. schemas.Azure
// for keys in the azure provider config).
func (ka KeyAliases) Validate(providerKey ModelProvider) error {
	seen := make(map[string]struct{}, len(ka))
	for from, ac := range ka {
		if strings.TrimSpace(from) == "" {
			return fmt.Errorf("alias source cannot be empty")
		}
		if strings.TrimSpace(ac.ModelID) == "" {
			return fmt.Errorf("alias %q: model_id cannot be empty", from)
		}
		if strings.TrimSpace(from) != from {
			return fmt.Errorf("alias source %q cannot have leading or trailing whitespace", from)
		}
		if strings.TrimSpace(ac.ModelID) != ac.ModelID {
			return fmt.Errorf("alias %q: model_id cannot have leading or trailing whitespace", from)
		}
		if ac.ModelName != nil && strings.TrimSpace(*ac.ModelName) != *ac.ModelName {
			return fmt.Errorf("alias %q: model_name cannot have leading or trailing whitespace", from)
		}
		if ac.ModelFamily != nil && !ac.ModelFamily.IsValid() {
			return fmt.Errorf("alias %q: invalid model_family %q", from, *ac.ModelFamily)
		}
		if err := ValidateKeyServiceTier(providerKey, ac.ServiceTier); err != nil {
			return fmt.Errorf("alias %q: %w", from, err)
		}
		if IsRegexEntry(from) {
			if err := ValidateRegexTemplate(from, ac.ModelID); err != nil {
				return fmt.Errorf("alias %q: model_id: %w", from, err)
			}
			if ac.ModelName != nil {
				if err := ValidateRegexTemplate(from, *ac.ModelName); err != nil {
					return fmt.Errorf("alias %q: model_name: %w", from, err)
				}
			}
		}
		if ac.AzureAliasCfg != nil && providerKey != Azure {
			return fmt.Errorf("alias %q: azure sub-config is only valid on Azure keys (got provider %q)", from, providerKey)
		}
		if ac.VertexAliasCfg != nil && providerKey != Vertex {
			return fmt.Errorf("alias %q: vertex sub-config is only valid on Vertex keys (got provider %q)", from, providerKey)
		}
		if ac.VertexAliasCfg != nil {
			if err := ac.VertexEndpoint.Validate(); err != nil {
				return fmt.Errorf("alias %q: %w", from, err)
			}
		}
		if ac.BedrockAliasCfg != nil && providerKey != Bedrock {
			return fmt.Errorf("alias %q: bedrock sub-config is only valid on Bedrock keys (got provider %q)", from, providerKey)
		}
		if ac.ReplicateAliasCfg != nil && providerKey != Replicate {
			return fmt.Errorf("alias %q: replicate sub-config is only valid on Replicate keys (got provider %q)", from, providerKey)
		}
		if ac.BasetenAliasCfg != nil && providerKey != Baseten {
			return fmt.Errorf("alias %q: baseten sub-config is only valid on Baseten keys (got provider %q)", from, providerKey)
		}
		if ac.BasetenAliasCfg != nil {
			if err := ac.BasetenAliasCfg.Validate(); err != nil {
				return fmt.Errorf("alias %q: %w", from, err)
			}
		}
		normalized := strings.ToLower(from)
		if _, ok := seen[normalized]; ok {
			return fmt.Errorf("duplicate alias source %q (case-insensitive)", from)
		}
		seen[normalized] = struct{}{}
	}
	return nil
}

// Resolve returns the wire model identifier for the given user-facing model name.
// If no alias matches, the input is returned unchanged. Case-insensitive fallback
// matches the prior behavior.
//
// This signature is preserved for backward compatibility with existing callers
// that only need the wire model string. For access to the full AliasConfig
// (ModelName, ModelFamily, provider overrides), use ResolveConfig.
func (ka KeyAliases) Resolve(model string) string {
	if ac := ka.ResolveConfig(model); ac != nil {
		return ac.ModelID
	}
	return model
}

// ResolvedAlias is what core stashes in BifrostContext after key-level alias
// resolution. Key is the user-facing model name the client sent (LHS of the
// alias map). Config is the matched AliasConfig.
//
// Carrying the alias key alongside the config lets providers consult it as
// the lowest-precedence tier for family detection — common case: an admin
// names their alias "best-claude" but the wire ModelID is an opaque Azure
// deployment ID, so neither the config fields nor request.Model carry the
// "claude" substring; the alias key does.
type ResolvedAlias struct {
	Key    string
	Config *AliasConfig
}

// GetResolvedAlias returns the ResolvedAlias that core stashed in ctx after
// key-level alias resolution, or nil if no alias matched or ctx is nil.
//
// This is set by bifrost.go alongside req.SetModel(resolved). Plugins must
// not write to this key directly.
func GetResolvedAlias(ctx *BifrostContext) *ResolvedAlias {
	if ctx == nil {
		return nil
	}
	v := ctx.Value(BifrostContextKeyResolvedAlias)
	if v == nil {
		return nil
	}
	ra, _ := v.(*ResolvedAlias)
	return ra
}

// GetVertexEndpoint returns the explicit serving configuration for this
// attempt. It describes the wire format independently of the underlying family.
func GetVertexEndpoint(ctx *BifrostContext) *VertexEndpoint {
	if ra := GetResolvedAlias(ctx); ra != nil && ra.Config != nil && ra.Config.VertexAliasCfg != nil {
		return ra.Config.VertexEndpoint
	}
	return nil
}

// ResolveFamily returns the model family for the current attempt, walking
// the precedence: explicit alias ModelFamily → alias ModelName → alias
// ModelID → alias Key. When no alias matched, falls back to substring
// matching against fallbackModel (typically request.Model), preserving
// pre-refactor behavior.
//
// Returns an empty ModelFamily if nothing matches.
func ResolveFamily(ctx *BifrostContext, fallbackModel string) ModelFamily {
	ra := GetResolvedAlias(ctx)
	var candidates []string
	if ra != nil && ra.Config != nil {
		if ra.Config.ModelFamily != nil && *ra.Config.ModelFamily != "" {
			return *ra.Config.ModelFamily
		}
		if ra.Config.ModelName != nil {
			candidates = append(candidates, *ra.Config.ModelName)
		}
		candidates = append(candidates, ra.Config.ModelID, ra.Key)
	} else {
		candidates = append(candidates, fallbackModel)
	}
	for _, s := range candidates {
		switch {
		case IsAnthropicModel(s):
			return ModelFamilyAnthropic
		case IsOpenAIModel(s):
			return ModelFamilyOpenAI
		case IsMistralModel(s):
			return ModelFamilyMistral
		// Imagen and Veo are checked before Gemini as a defensive ordering:
		// they are distinct Google model families whose names do not contain
		// "gemini", so they could never be mis-classified here, but keeping
		// them first makes the intent explicit.
		case IsImagenModel(s):
			return ModelFamilyImagen
		case IsVeoModel(s):
			return ModelFamilyVeo
		case IsGeminiModel(s):
			return ModelFamilyGemini
		case IsGemmaModel(s):
			return ModelFamilyGemma
		case IsLlamaModel(s):
			return ModelFamilyLlama
		case IsNovaModel(s):
			return ModelFamilyNova
		case IsTitanModel(s):
			return ModelFamilyTitan
		case IsCohereModel(s):
			return ModelFamilyCohere
		}
	}
	return ""
}

// ResolveCanonicalModel returns the model string that capability/version gating
// should run against for the current attempt, walking the alias hierarchy:
// canonical ModelName → wire ModelID → fallbackModel.
//
// Precedence here means "first present tier wins" — a present ModelName is
// authoritative and we do not fall through to ModelID on it. The ModelName tier
// is what makes Claude-on-Azure work: there the wire ModelID is an opaque
// deployment id, but the admin-configured ModelName carries the real
// "claude-opus-4-8" string the substring checks need.
//
// When no alias is resolved in ctx, fallbackModel (typically request.Model) is
// returned unchanged, preserving pre-refactor behavior.
func ResolveCanonicalModel(ctx *BifrostContext, fallbackModel string) string {
	if ra := GetResolvedAlias(ctx); ra != nil && ra.Config != nil {
		if ra.Config.ModelName != nil && *ra.Config.ModelName != "" {
			return *ra.Config.ModelName
		}
		if ra.Config.ModelID != "" {
			return ra.Config.ModelID
		}
	}
	return fallbackModel
}

// ResolveBaseProvider returns the built-in provider that actually served this
// attempt. Custom providers surface their own key (e.g. "my-openai") wherever a
// ModelProvider is reported, so provider-family gating must resolve through the
// base type Bifrost records on the context. Falls back to provider when the
// context carries none (direct converter calls, tests).
func ResolveBaseProvider(ctx *BifrostContext, provider ModelProvider) ModelProvider {
	if ctx != nil {
		if base, ok := ctx.Value(BifrostContextKeyBaseProviderType).(ModelProvider); ok && base != "" {
			return base
		}
	}
	return provider
}

// ChatReasoningModeRequiresResponses reports whether a chat request that sets
// reasoning.mode is served on base by converting it to the Responses API. OpenAI
// documents mode as Responses-only (developers.openai.com/api/docs/guides/reasoning#reasoning-mode),
// and Azure serves the same models; no other wire carries it.
func ChatReasoningModeRequiresResponses(base ModelProvider) bool {
	return base == OpenAI || base == Azure
}

// IsAnthropicModelFamily reports whether the current attempt resolves to the
// Anthropic model family. Thin wrapper over ResolveFamily so provider code
// reads uniformly at the many call sites that branch on Anthropic vs
// non-Anthropic (request shape, response parsing, anthropic-version header,
// URL path construction). model is passed as the substring-match fallback
// used when no alias is resolved in ctx — typically request.Model.
func IsAnthropicModelFamily(ctx *BifrostContext, model string) bool {
	return ResolveFamily(ctx, model) == ModelFamilyAnthropic
}

func IsOpenAIModelFamily(ctx *BifrostContext, model string) bool {
	return ResolveFamily(ctx, model) == ModelFamilyOpenAI
}

// IsElevenlabsSoundModelFamily reports whether the current attempt resolves to
// an ElevenLabs sound-effects (text-to-sound) model. It honors aliases by
// resolving the canonical model name first, so an alias whose ModelName/ModelID
// is a sound model is detected the same as a raw model id. See
// IsAnthropicModelFamily for usage notes.
func IsElevenlabsSoundModelFamily(ctx *BifrostContext, model string) bool {
	return IsElevenlabsSoundModel(ResolveCanonicalModel(ctx, model))
}

// IsMistralModelFamily reports whether the current attempt resolves to the
// Mistral model family. See IsAnthropicModelFamily for usage notes.
func IsMistralModelFamily(ctx *BifrostContext, model string) bool {
	return ResolveFamily(ctx, model) == ModelFamilyMistral
}

// IsLlamaModelFamily reports whether the current attempt resolves to the
// Llama model family. Used by Bedrock to gate tool_choice handling — AWS
// Bedrock Converse rejects toolConfig.toolChoice.tool on Meta Llama variants.
func IsLlamaModelFamily(ctx *BifrostContext, model string) bool {
	return ResolveFamily(ctx, model) == ModelFamilyLlama
}

// IsNovaModelFamily reports whether the current attempt resolves to the
// Amazon Nova model family. Used by Bedrock to gate cache-point insertion
// and tool shaping that differs from Anthropic.
func IsNovaModelFamily(ctx *BifrostContext, model string) bool {
	return ResolveFamily(ctx, model) == ModelFamilyNova
}

// IsCohereModelFamily reports whether the current attempt resolves to the
// Cohere model family. Used by Bedrock to pick the Cohere request/response
// shape for embeddings (vs. the Titan envelope).
func IsCohereModelFamily(ctx *BifrostContext, model string) bool {
	return ResolveFamily(ctx, model) == ModelFamilyCohere
}

// IsTitanModelFamily reports whether the current attempt resolves to the
// Amazon Titan model family. Used by Bedrock to pick the Titan embedding
// request/response envelope.
func IsTitanModelFamily(ctx *BifrostContext, model string) bool {
	return ResolveFamily(ctx, model) == ModelFamilyTitan
}

// IsGeminiModelFamily reports whether the current attempt resolves to the
// Google Gemini model family. Used by Vertex to pick Gemini-shaped request
// transforms and the publishers/google URL prefix.
func IsGeminiModelFamily(ctx *BifrostContext, model string) bool {
	return ResolveFamily(ctx, model) == ModelFamilyGemini
}

// IsGemmaModelFamily reports whether the current attempt resolves to the
// Gemma model family. Vertex routes Gemma via the publishers/google path
// alongside Gemini.
func IsGemmaModelFamily(ctx *BifrostContext, model string) bool {
	return ResolveFamily(ctx, model) == ModelFamilyGemma
}

// IsImagenModelFamily reports whether the current attempt resolves to the
// Imagen model family. Used by Vertex for the :predict endpoint and Imagen-
// specific request shaping.
func IsImagenModelFamily(ctx *BifrostContext, model string) bool {
	return ResolveFamily(ctx, model) == ModelFamilyImagen
}

// IsVeoModelFamily reports whether the current attempt resolves to the Veo
// model family. Used by Vertex for video-generation request shaping.
func IsVeoModelFamily(ctx *BifrostContext, model string) bool {
	return ResolveFamily(ctx, model) == ModelFamilyVeo
}

// BuildRoutingInfo constructs a RoutingInfo for the current attempt from this
// attempt's chosen provider/model/key and the resolved alias stashed in ctx.
//
// Populates only the per-attempt fields (Provider, Model, Key,
// ResolvedKeyAlias). IsFallback and PrimaryProvider/PrimaryModel are layered
// on later by the orchestrator (handleRequest / handleStreamRequest) via
// SetFallbackRoutingInfo on the final response/error, since those signals
// belong to the orchestrator scope rather than the per-attempt one.
//
// ResolvedKeyAlias.ModelFamily reflects the family explicitly configured on
// the alias (nil when the admin didn't set one) — not the substring-resolved
// family used for routing.
//
// RequestedProvider/RequestedModel come from ctx via ApplyRequestRouting.
func BuildRoutingInfo(ctx *BifrostContext, attemptProvider ModelProvider, attemptModel string, attemptKey Key) RoutingInfo {
	info := RoutingInfo{
		Provider: attemptProvider,
		Model:    attemptModel,
		Key:      attemptKey.Name,
	}
	info.ApplyRequestRouting(ctx)
	if ra := GetResolvedAlias(ctx); ra != nil && ra.Config != nil {
		rka := &ResolvedKeyAlias{
			ModelID: ra.Config.ModelID,
		}
		if ra.Config.ModelName != nil {
			mn := *ra.Config.ModelName
			rka.ModelName = &mn
		}
		if ra.Config.ModelFamily != nil {
			f := *ra.Config.ModelFamily
			rka.ModelFamily = &f
		}
		info.ResolvedKeyAlias = rka
	}
	return info
}

// ApplyRequestRouting copies the provider/model the caller sent, before any
// PreRequestHook rewrote them, from ctx onto ri. Unlike the per-attempt fields
// these are the same on every attempt of a request, fallbacks included.
func (ri *RoutingInfo) ApplyRequestRouting(ctx *BifrostContext) {
	if ri == nil || ctx == nil {
		return
	}
	if provider, ok := ctx.Value(BifrostContextKeyRequestedProvider).(ModelProvider); ok {
		ri.RequestedProvider = provider
	}
	if model, ok := ctx.Value(BifrostContextKeyRequestedModel).(string); ok {
		ri.RequestedModel = model
	}
}

// ResolveConfig returns the AliasConfig for the given user-facing model name,
// or nil if no alias matches. Case-insensitive fallback matches Resolve.
func (ka KeyAliases) ResolveConfig(model string) *AliasConfig {
	if ka == nil {
		return nil
	}
	if IsRegexEntry(model) {
		return nil
	}
	if v, ok := ka[model]; ok {
		ac := v
		return &ac
	}
	// One pass: a case-insensitive exact name wins outright, otherwise the first-ordered matching pattern.
	best := ""
	for k := range ka {
		if !IsRegexEntry(k) {
			if strings.EqualFold(k, model) {
				ac := ka[k]
				return &ac
			}
			continue
		}
		if patternOrderedBefore(k, best) && MatchEntry(k, model) {
			best = k
		}
	}
	if best == "" {
		return nil
	}
	if ac, ok := ExpandPatternAlias(best, ka[best], model); ok {
		return &ac
	}
	// Rare: the first-ordered pattern expanded to nothing, so the rest are tried in order.
	for _, k := range ka.PatternKeys() {
		if k == best {
			continue
		}
		if ac, ok := ExpandPatternAlias(k, ka[k], model); ok {
			return &ac
		}
	}
	return nil
}

// PatternKeys returns the regex: alias names in match order: longest pattern first, then lexical.
func (ka KeyAliases) PatternKeys() []string {
	var keys []string
	for k := range ka {
		if IsRegexEntry(k) {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return patternOrderedBefore(keys[i], keys[j]) })
	return keys
}

// patternOrderedBefore orders pattern aliases longest first, then lexically; an empty b sorts last.
func patternOrderedBefore(a, b string) bool {
	if b == "" {
		return true
	}
	if len(a) != len(b) {
		return len(a) > len(b)
	}
	return a < b
}

// ExpandPatternAlias resolves a regex: alias for model, expanding ModelID and ModelName from its capture groups.
// An unset ModelName stays unset, so pricing tries the expanded ModelID first, as an exact alias does.
// A template that expands to an empty ModelID, such as $1 over an unmatched optional group, is no match.
func ExpandPatternAlias(pattern string, ac AliasConfig, model string) (AliasConfig, bool) {
	modelID, ok := ExpandRegexEntry(pattern, model, ac.ModelID)
	if !ok || modelID == "" {
		return AliasConfig{}, false
	}
	ac.ModelID = modelID
	if ac.ModelName != nil && *ac.ModelName != "" {
		name, _ := ExpandRegexEntry(pattern, model, *ac.ModelName)
		ac.ModelName = &name
	}
	return ac, true
}

// UnmarshalJSON accepts both the legacy {"k":"v"} and new {"k":{...}} wire
// shapes for KeyAliases. Legacy string values are promoted to
// AliasConfig{ModelID: <string>}.
func (ka *KeyAliases) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		*ka = nil
		return nil
	}
	var raw map[string]json.RawMessage
	if err := sonic.Unmarshal(data, &raw); err != nil {
		return err
	}
	result := make(KeyAliases, len(raw))
	for k, entry := range raw {
		entryTrim := bytes.TrimSpace(entry)
		if len(entryTrim) == 0 {
			return fmt.Errorf("alias %q: empty value", k)
		}
		switch entryTrim[0] {
		case '"':
			// Legacy string value — promote to AliasConfig{ModelID: ...}.
			var modelID string
			if err := sonic.Unmarshal(entry, &modelID); err != nil {
				return fmt.Errorf("alias %q: %w", k, err)
			}
			result[k] = AliasConfig{ModelID: modelID}
		case '{':
			var ac AliasConfig
			if err := sonic.Unmarshal(entry, &ac); err != nil {
				return fmt.Errorf("alias %q: %w", k, err)
			}
			result[k] = ac
		default:
			return fmt.Errorf("alias %q: value must be a string (legacy) or object", k)
		}
	}
	*ka = result
	return nil
}

type AzureAuthType string

const (
	AzureAuthTypeClientSecret    AzureAuthType = "client_secret"
	AzureAuthTypeManagedIdentity AzureAuthType = "managed_identity"
)

// AzureKeyConfig represents the Azure-specific configuration.
// It contains Azure-specific settings required for service access and deployment management.
type AzureKeyConfig struct {
	Endpoint SecretVar `json:"endpoint"` // Azure service endpoint URL

	ClientID     *SecretVar `json:"client_id,omitempty"`     // Azure client ID for authentication
	ClientSecret *SecretVar `json:"client_secret,omitempty"` // Azure client secret for authentication
	TenantID     *SecretVar `json:"tenant_id,omitempty"`     // Azure tenant ID for authentication
	Scopes       []string   `json:"scopes,omitempty"`

	UseSpeechEndpoints bool `json:"use_speech_endpoints,omitempty"` // sends speech and transcription requests to Azure AI Speech instead of Azure OpenAI

	UseVoiceLiveEndpoints bool `json:"use_voice_live_endpoints,omitempty"` // sends realtime sessions to Azure Voice Live instead of Azure OpenAI
}

// VertexKeyConfig represents the Vertex-specific configuration.
// It contains Vertex-specific settings required for authentication and service access.
//
// Three OAuth modes are selected by which fields are set, in this precedence order:
//  1. AWSWorkloadIdentity set: the workload's AWS identity (EKS IRSA / Pod Identity, instance
//     profile, static AWS env keys) is federated into a GCP token via Workload Identity Federation.
//  2. AuthCredentials set: the credentials JSON (service account, external_account, ...) is used as-is.
//  3. Neither set: Application Default Credentials (GKE Workload Identity, GCE metadata, gcloud ADC).
type VertexKeyConfig struct {
	ProjectID       SecretVar `json:"project_id"`
	ProjectNumber   SecretVar `json:"project_number"`
	Region          SecretVar `json:"region"`
	AuthCredentials SecretVar `json:"auth_credentials"`
	// ForceSingleRegion pins requests to the configured region and disables automatic promotion of
	// multi-region-only models to a multi-region pool endpoint (e.g. for provisioned throughput).
	ForceSingleRegion bool `json:"force_single_region,omitempty"`
	// UseSessionRouting sends prompt_cache_key to Gemini models as session_id, so Vertex reuses one replica's implicit cache.
	UseSessionRouting bool `json:"use_session_routing,omitempty"`
	// AWSWorkloadIdentity federates the workload's AWS identity into GCP; see VertexAWSWorkloadIdentityConfig.
	AWSWorkloadIdentity *VertexAWSWorkloadIdentityConfig `json:"aws_workload_identity,omitempty"`
	// BatchGCSConfig lists the Cloud Storage buckets this key serves for file and batch operations.
	BatchGCSConfig *BatchGCSConfig `json:"batch_gcs_config,omitempty"`
}

// GCSBucketConfig represents a single Cloud Storage bucket configuration for file and batch operations.
type GCSBucketConfig struct {
	BucketName string `json:"bucket_name"`      // GCS bucket name
	Prefix     string `json:"prefix,omitempty"` // GCS object name prefix for file and batch operations
}

// BatchGCSConfig holds Cloud Storage bucket configurations for Vertex file and batch operations.
// A key that lists buckets serves only those buckets, and only objects inside an entry's prefix
// when one is set. A key that lists none accepts whichever bucket the request names.
type BatchGCSConfig struct {
	Buckets []GCSBucketConfig `json:"buckets,omitempty"` // List of GCS bucket configurations
}

// VertexAWSWorkloadIdentityConfig configures GCP Workload Identity Federation from an AWS identity.
//
// Bifrost resolves AWS credentials through the AWS SDK default chain (so EKS IRSA, EKS Pod Identity,
// ECS task roles, EC2 instance profiles and AWS_* env vars all work), signs an STS GetCallerIdentity
// request with them, and exchanges that signature at the GCP Security Token Service for a federated
// token scoped to the Workload Identity Pool provider named by Audience. When ServiceAccountEmail is
// set, the federated token is then exchanged for a service-account access token via IAM Credentials;
// otherwise the federated principal must be granted Vertex AI access directly.
type VertexAWSWorkloadIdentityConfig struct {
	Audience             SecretVar  `json:"audience"`                         // //iam.googleapis.com/projects/N/locations/global/workloadIdentityPools/P/providers/X
	ServiceAccountEmail  *SecretVar `json:"service_account_email,omitempty"`  // optional service account to impersonate
	TokenLifetimeSeconds int        `json:"token_lifetime_seconds,omitempty"` // impersonated token lifetime, default 3600
	AWSRegion            *SecretVar `json:"aws_region,omitempty"`             // overrides the SDK-resolved region for the STS signature
	AWSRoleARN           *SecretVar `json:"aws_role_arn,omitempty"`           // optional STS AssumeRole hop before the GCP exchange
}

// IsSet reports whether the config carries a usable audience, which is the trigger for federation.
func (c *VertexAWSWorkloadIdentityConfig) IsSet() bool {
	return c != nil && c.Audience.IsSet()
}

// Redacted returns a copy safe to send to clients: identifiers stay readable unless they come from
// a secret reference, while the role ARN is always masked like Bedrock's role_arn.
func (c *VertexAWSWorkloadIdentityConfig) Redacted() *VertexAWSWorkloadIdentityConfig {
	if c == nil {
		return nil
	}
	out := &VertexAWSWorkloadIdentityConfig{
		Audience:             *c.Audience.RedactedIfSecret(),
		TokenLifetimeSeconds: c.TokenLifetimeSeconds,
	}
	if c.ServiceAccountEmail != nil {
		out.ServiceAccountEmail = c.ServiceAccountEmail.RedactedIfSecret()
	}
	if c.AWSRegion != nil {
		out.AWSRegion = c.AWSRegion.RedactedIfSecret()
	}
	if c.AWSRoleARN != nil {
		out.AWSRoleARN = c.AWSRoleARN.Redacted()
	}
	return out
}

// NOTE: To use Vertex IAM role authentication, set AuthCredentials to empty string and leave
// AWSWorkloadIdentity nil.

// AnthropicKeyConfig represents the Anthropic-specific key configuration.
type AnthropicKeyConfig struct {
	WorkloadIdentity *AnthropicWorkloadIdentityConfig `json:"workload_identity,omitempty"` // Workload Identity Federation; used when Value is empty
}

// AnthropicWorkloadIdentityConfig configures Anthropic Workload Identity Federation. Bifrost
// exchanges an OIDC identity token issued to the workload (a Kubernetes projected service
// account token, a CI OIDC token, ...) at the Anthropic token endpoint for a short-lived
// access token that acts as ServiceAccountID, and sends that token as an OAuth bearer.
//
// IdentitySource says where the identity token comes from.
type AnthropicWorkloadIdentityConfig struct {
	FederationRuleID SecretVar       `json:"federation_rule_id"`     // fdrl_... rule the exchange is evaluated against
	OrganizationID   SecretVar       `json:"organization_id"`        // Anthropic organization UUID
	ServiceAccountID SecretVar       `json:"service_account_id"`     // svac_... service account the minted token acts as
	WorkspaceID      *SecretVar      `json:"workspace_id,omitempty"` // wrkspc_...; required when the rule spans several workspaces
	IdentitySource   *IdentitySource `json:"identity_source"`        // where the identity token comes from
}

// IdentitySourceType names where a federated key gets its identity token.
type IdentitySourceType string

const (
	IdentitySourceFile   IdentitySourceType = "file"   // read from Path on every exchange, so a token the platform rotates on disk is picked up
	IdentitySourceInline IdentitySourceType = "inline" // Token, fixed for the life of the config
)

// IdentitySource is where a federated key gets the identity token it exchanges for a provider
// credential. It is shared by every provider that federates, so a new source type works for all
// of them.
type IdentitySource struct {
	Type  IdentitySourceType `json:"type"`
	Path  *SecretVar         `json:"path,omitempty"`  // file: path of the identity token
	Token *SecretVar         `json:"token,omitempty"` // inline: the identity token itself, usually an env. reference
}

// Redacted returns a copy safe to send to clients: the path stays readable unless it comes from a
// secret reference, while the token is always masked.
func (s *IdentitySource) Redacted() *IdentitySource {
	if s == nil {
		return nil
	}
	return &IdentitySource{Type: s.Type, Path: s.Path.RedactedIfSecret(), Token: s.Token.Redacted()}
}

// Validate checks that the source names a known type and sets exactly that type's field. field is
// the config path reported in errors.
func (s *IdentitySource) Validate(field string) error {
	has := func(v *SecretVar) bool {
		return v != nil && (v.IsFromSecret() || strings.TrimSpace(v.GetValue()) != "")
	}
	if s == nil {
		return fmt.Errorf("%s is required", field)
	}
	switch s.Type {
	case IdentitySourceFile:
		if !has(s.Path) || s.Token != nil {
			return fmt.Errorf("%s of type file needs path and no token", field)
		}
	case IdentitySourceInline:
		if !has(s.Token) || s.Path != nil {
			return fmt.Errorf("%s of type inline needs token and no path", field)
		}
	default:
		return fmt.Errorf("%s.type must be file or inline", field)
	}
	return nil
}

// HasWorkloadIdentity reports whether the key federates its credential instead of carrying one.
func (c *AnthropicKeyConfig) HasWorkloadIdentity() bool {
	return c != nil && c.WorkloadIdentity != nil
}

// Redacted returns a copy safe to send to clients: the identifiers and the identity source's path
// stay readable unless they come from a secret reference, while an inline token is always masked.
func (c *AnthropicKeyConfig) Redacted() *AnthropicKeyConfig {
	if c == nil {
		return nil
	}
	out := &AnthropicKeyConfig{}
	if wif := c.WorkloadIdentity; wif != nil {
		out.WorkloadIdentity = &AnthropicWorkloadIdentityConfig{
			FederationRuleID: *wif.FederationRuleID.RedactedIfSecret(),
			OrganizationID:   *wif.OrganizationID.RedactedIfSecret(),
			ServiceAccountID: *wif.ServiceAccountID.RedactedIfSecret(),
			WorkspaceID:      wif.WorkspaceID.RedactedIfSecret(),
			IdentitySource:   wif.IdentitySource.Redacted(),
		}
	}
	return out
}

// Validate checks the config at setup time, so a half-configured key is refused where the
// operator can act on it rather than failing at the first inference call.
func (c *AnthropicWorkloadIdentityConfig) Validate() error {
	has := func(v *SecretVar) bool {
		return v != nil && (v.IsFromSecret() || strings.TrimSpace(v.GetValue()) != "")
	}
	if !has(&c.FederationRuleID) {
		return fmt.Errorf("anthropic_key_config.workload_identity.federation_rule_id is required")
	}
	if !has(&c.OrganizationID) {
		return fmt.Errorf("anthropic_key_config.workload_identity.organization_id is required")
	}
	if !has(&c.ServiceAccountID) {
		return fmt.Errorf("anthropic_key_config.workload_identity.service_account_id is required")
	}
	return c.IdentitySource.Validate("anthropic_key_config.workload_identity.identity_source")
}

// S3BucketConfig represents a single S3 bucket configuration for batch operations.
type S3BucketConfig struct {
	BucketName string `json:"bucket_name"`          // S3 bucket name
	Prefix     string `json:"prefix,omitempty"`     // S3 key prefix for batch files
	IsDefault  bool   `json:"is_default,omitempty"` // Whether this is the default bucket for batch operations
}

// BatchS3Config holds S3 bucket configurations for Bedrock batch operations.
// Supports multiple buckets to allow flexible batch job routing.
//
// A virtual-key caller may name only the S3 locations a key allows: a listed bucket (inside its
// prefix when one is set). A key that lists no buckets allows none of them unless AllowAnyBucket
// is set, which restores the old behavior of accepting any bucket the key's credentials reach.
// AllowAnyBucket never widens a key that lists buckets.
type BatchS3Config struct {
	Buckets        []S3BucketConfig `json:"buckets,omitempty"`          // List of S3 bucket configurations
	AllowAnyBucket bool             `json:"allow_any_bucket,omitempty"` // With no buckets listed, let virtual-key callers name any bucket
}

// BedrockEndpoints overrides the host Bifrost dials for each AWS endpoint service, so Bedrock
// traffic can be routed through interface VPC endpoints (AWS PrivateLink) when private DNS is
// not in effect. Each value is the endpoint's DNS name as listed in the VPC console, e.g.
// "vpce-0abc123-x1y2z3.bedrock-runtime.eu-west-2.vpce.amazonaws.com". The endpoint ID alone is
// not enough: AWS appends a random string to it that cannot be derived. Zonal names and custom
// Route 53 aliases for the endpoint work here too. Region stays required either way, since it
// sets the SigV4 credential scope independently of which host is dialled.
//
// S3 is the exception to the naming shape: its endpoint DNS is a wildcard whose leading label
// selects the API surface, so the value must carry the literal "bucket." prefix. Bifrost prepends
// the bucket name to whatever is set here, matching the virtual-hosted URL the AWS SDKs build.
// An S3 Gateway endpoint needs no value at all — it routes via the route table under the public
// S3 hostname and has no DNS name to configure.
type BedrockEndpoints struct {
	Runtime      *SecretVar `json:"runtime,omitempty"`       // com.amazonaws.{region}.bedrock-runtime — all inference
	ControlPlane *SecretVar `json:"control_plane,omitempty"` // com.amazonaws.{region}.bedrock — model listing, batch jobs
	Mantle       *SecretVar `json:"mantle,omitempty"`        // com.amazonaws.{region}.bedrock-mantle — mantle-routed models
	AgentRuntime *SecretVar `json:"agent_runtime,omitempty"` // com.amazonaws.{region}.bedrock-agent-runtime — rerank
	S3           *SecretVar `json:"s3,omitempty"`            // com.amazonaws.{region}.s3 — batch file I/O, "bucket."-prefixed
}

// Redacted copies the endpoints, preserving literal hosts while masking resolved
// env/vault values. A nil endpoint configuration stays nil.
func (e *BedrockEndpoints) Redacted() *BedrockEndpoints {
	if e == nil {
		return nil
	}
	return &BedrockEndpoints{
		Runtime:      e.Runtime.RedactedIfSecret(),
		ControlPlane: e.ControlPlane.RedactedIfSecret(),
		Mantle:       e.Mantle.RedactedIfSecret(),
		AgentRuntime: e.AgentRuntime.RedactedIfSecret(),
		S3:           e.S3.RedactedIfSecret(),
	}
}

// NormalizeEndpointHost returns a configured endpoint value as a bare host, or "" when unset.
// A value may be pasted with a scheme or a trailing path; both are stripped so callers can slot
// the result straight into a URL template.
func NormalizeEndpointHost(v *SecretVar) string {
	if v == nil {
		return ""
	}
	host := strings.TrimSpace(v.GetValue())
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	if i := strings.IndexByte(host, '/'); i >= 0 {
		host = host[:i]
	}
	return host
}

// BedrockKeyConfig represents the AWS Bedrock-specific configuration.
// It contains AWS-specific settings required for authentication and service access.
type BedrockKeyConfig struct {
	AccessKey    SecretVar  `json:"access_key,omitempty"`    // AWS access key for authentication
	SecretKey    SecretVar  `json:"secret_key,omitempty"`    // AWS secret access key for authentication
	SessionToken *SecretVar `json:"session_token,omitempty"` // AWS session token for temporary credentials
	Region       *SecretVar `json:"region,omitempty"`        // AWS region for service access
	ARN          *SecretVar `json:"arn,omitempty"`           // Amazon Resource Name for resource identification
	// IAM role for STS AssumeRole
	RoleARN         *SecretVar `json:"role_arn,omitempty"`
	ExternalID      *SecretVar `json:"external_id,omitempty"`
	RoleSessionName *SecretVar `json:"session_name,omitempty"`

	// BatchRoleARN is the service role passed to Bedrock batch jobs for S3 access.
	// When set, it takes priority over any role_arn sent in the request.
	BatchRoleARN *SecretVar `json:"batch_role_arn,omitempty"`

	// ProjectID scopes the Bedrock Mantle sub-surface (OpenAI-compatible gpt-*/Gemma routing and the
	// mantle catalog merge in ListModels) to a specific Bedrock project via the "OpenAI-Project"
	// header. When empty, AWS routes to the account's default project. It has no effect on the
	// Converse/bedrock-runtime paths, which are not project-scoped.
	ProjectID *SecretVar `json:"project_id,omitempty"`

	BatchS3Config *BatchS3Config `json:"batch_s3_config,omitempty"` // S3 bucket configuration for batch operations

	// Endpoints routes each AWS endpoint service through an interface VPC endpoint. See BedrockEndpoints.
	Endpoints *BedrockEndpoints `json:"endpoints,omitempty"`
}

// NOTE: To use Bedrock IAM role authentication, set both AccessKey and SecretKey to empty strings.
// To use Bedrock API Key authentication, set Value in Key struct instead.

// BedrockMantleKeyConfig represents the Bedrock Mantle-specific configuration. Mantle serves
// Claude (native-Anthropic Messages), OpenAI-compatible, and Gemma models on the
// bedrock-mantle.{region}.api.aws host. It carries only the credentials and region the mantle
// endpoints use; it intentionally omits the inference-profile ARN and batch S3 config, which
// apply only to the Converse/bedrock-runtime surface.
type BedrockMantleKeyConfig struct {
	AccessKey    SecretVar  `json:"access_key,omitempty"`    // AWS access key for SigV4 authentication
	SecretKey    SecretVar  `json:"secret_key,omitempty"`    // AWS secret access key for SigV4 authentication
	SessionToken *SecretVar `json:"session_token,omitempty"` // AWS session token for temporary credentials
	Region       *SecretVar `json:"region,omitempty"`        // AWS region used to build the bedrock-mantle endpoint host
	// IAM role for STS AssumeRole
	RoleARN         *SecretVar `json:"role_arn,omitempty"`
	ExternalID      *SecretVar `json:"external_id,omitempty"`
	RoleSessionName *SecretVar `json:"session_name,omitempty"`

	// ProjectID scopes inference and model listing to a specific Bedrock project. It is sent as the
	// "OpenAI-Project" header on the OpenAI-compatible surface and the "anthropic-workspace-id"
	// header on the native-Anthropic (Claude) surface. When empty, AWS routes to the account's
	// default project.
	ProjectID *SecretVar `json:"project_id,omitempty"`

	// Endpoints routes each AWS endpoint service through an interface VPC endpoint. See BedrockEndpoints.
	Endpoints *BedrockEndpoints `json:"endpoints,omitempty"`
}

// NOTE: To use Bedrock Mantle IAM role authentication, set both AccessKey and SecretKey to empty
// strings. To use Bedrock Mantle API Key authentication, set Value in the Key struct instead.

// SageMakerKeyConfig holds the AWS credentials and routing options for SageMaker real-time
// endpoints. Empty AccessKey and SecretKey use the default AWS credential chain.
type SageMakerKeyConfig struct {
	AccessKey       SecretVar  `json:"access_key,omitempty"`    // AWS access key used to mint bearer tokens
	SecretKey       SecretVar  `json:"secret_key,omitempty"`    // AWS secret access key
	SessionToken    *SecretVar `json:"session_token,omitempty"` // AWS session token for temporary credentials
	Region          *SecretVar `json:"region,omitempty"`        // Endpoint region (required); a model id region prefix overrides it per request
	RoleARN         *SecretVar `json:"role_arn,omitempty"`      // IAM role for STS AssumeRole
	ExternalID      *SecretVar `json:"external_id,omitempty"`
	RoleSessionName *SecretVar `json:"session_name,omitempty"`

	Endpoints *SageMakerEndpoints `json:"endpoints,omitempty"` // Runtime host override (VPC endpoint, FIPS, dual-stack)
}

// SageMakerEndpoints overrides the SageMaker runtime host.
type SageMakerEndpoints struct {
	Runtime *SecretVar `json:"runtime,omitempty"` // e.g. vpce-....runtime.sagemaker.{region}.vpce.amazonaws.com
}

// Redacted copies the endpoints, preserving a literal host while masking a resolved env/vault
// value. A nil endpoint configuration stays nil.
func (e *SageMakerEndpoints) Redacted() *SageMakerEndpoints {
	if e == nil {
		return nil
	}
	return &SageMakerEndpoints{Runtime: e.Runtime.RedactedIfSecret()}
}

// VLLMKeyConfig represents the vLLM-specific key configuration.
// It allows each key to target a different vLLM server URL and model name,
// enabling per-key routing and round-robin load balancing across multiple vLLM instances.
type VLLMKeyConfig struct {
	URL       SecretVar `json:"url"`        // VLLM server base URL (required, supports env. prefix)
	ModelName string    `json:"model_name"` // Exact model name served on this VLLM instance (used for key selection)
}

// ReplicateKeyConfig represents the Replicate-specific key configuration.
// It contains Replicate-specific settings required for authentication and service access.
type ReplicateKeyConfig struct {
	UseDeploymentsEndpoint bool `json:"use_deployments_endpoint"` // Whether to use the deployments endpoint instead of the models endpoint
}

// OllamaKeyConfig represents the Ollama-specific key configuration.
// It allows each key to target a different Ollama server URL,
// enabling per-key routing and round-robin load balancing across multiple Ollama instances.
type OllamaKeyConfig struct {
	URL SecretVar `json:"url"` // Ollama server base URL (required, supports env. prefix)
}

// SGLKeyConfig represents the SGLang-specific key configuration.
// It allows each key to target a different SGLang server URL,
// enabling per-key routing and round-robin load balancing across multiple SGLang instances.
type SGLKeyConfig struct {
	URL SecretVar `json:"url"` // SGLang server base URL (required, supports env. prefix)
}

// CloudflareKeyConfig represents the Cloudflare Workers AI-specific key configuration.
// It allows each key to target a different Cloudflare account.
type CloudflareKeyConfig struct {
	AccountID SecretVar `json:"account_id"` // Cloudflare account ID (required, supports env. prefix)
}

// DatabricksAPIFormat selects which Databricks inference surface a key targets. Both surfaces
// speak the OpenAI wire format, so this only selects the base path under the workspace host.
type DatabricksAPIFormat string

const (
	// DatabricksAPIFormatAuto picks the surface from the model name: a catalog-qualified name
	// (system.ai.*, or a <catalog>.<schema>.<service> Unity Catalog model service) goes to the
	// Unity AI Gateway; a databricks-* name or an alias model_id is a Model Serving endpoint;
	// any other bare name is a short name for a system.ai model and goes to the Unity AI
	// Gateway with the system.ai. prefix added.
	DatabricksAPIFormatAuto DatabricksAPIFormat = "auto"
	// DatabricksAPIFormatModelServing targets /serving-endpoints — the Foundation Model APIs,
	// covering pay-per-token endpoints (databricks-*) and provisioned-throughput endpoints.
	DatabricksAPIFormatModelServing DatabricksAPIFormat = "model_serving"
	// DatabricksAPIFormatAIGateway targets /ai-gateway/mlflow/v1 — the Unity AI Gateway model
	// APIs (model services), governed through Unity Catalog.
	DatabricksAPIFormatAIGateway DatabricksAPIFormat = "ai_gateway"
)

// DatabricksKeyConfig represents the Databricks-specific key configuration.
// It allows each key to target a different Databricks workspace and inference surface, and
// carries the OAuth machine-to-machine service principal credentials when a personal access
// token is not used.
//
// NOTE: To use OAuth M2M authentication, leave Value in the Key struct empty and set both
// ClientID and ClientSecret. To use a personal access token, set Value instead.
type DatabricksKeyConfig struct {
	WorkspaceURL       SecretVar           `json:"workspace_url"`                  // Databricks workspace URL (required, supports env. prefix); a scheme and trailing path are tolerated
	APIFormat          DatabricksAPIFormat `json:"api_format,omitempty"`           // Which inference surface to target (default: auto)
	ClientID           *SecretVar          `json:"client_id,omitempty"`            // OAuth M2M service principal client ID
	ClientSecret       *SecretVar          `json:"client_secret,omitempty"`        // OAuth M2M service principal client secret
	ForwardGatewayTags bool                `json:"forward_gateway_tags,omitempty"` // Whether to forward Bifrost governance labels as Databricks-Ai-Gateway-Request-Tags
	Scopes             []string            `json:"scopes,omitempty"`               // OAuth M2M scopes to request (default: all-apis)
}

const (
	// DatabricksOAuthTokenPath is the workspace-level OAuth token endpoint for M2M service principals.
	DatabricksOAuthTokenPath = "/oidc/v1/token"
	// DatabricksOAuthScope is the scope requested for M2M client-credentials grants when the key
	// names none. It matches a service principal secret created without scopes.
	DatabricksOAuthScope = "all-apis"
)

// databricksOAuthScopes is the shared, read-only default scope list a derived config points at
// when the key names no scopes, so the per-request derivation does not allocate a slice.
var databricksOAuthScopes = []string{DatabricksOAuthScope}

// OAuthConfig maps the service-principal pair onto the common OAuth key config, filling in the
// workspace token endpoint and the key's scopes (all-apis when it names none). A secret
// created with scopes can only mint tokens within them, and Databricks refuses a token request
// that names any scope the secret lacks, so a scoped secret needs its scopes set. The wire shape of
// databricks_key_config is unchanged; this is how the provider hands its credentials to the
// shared token cache, so Databricks and custom OpenAI-compatible providers mint through one
// code path. host is the bare workspace host. It returns false when either half of the pair
// is missing, so a caller can report the half-configured case in its own words. The value is
// returned rather than a pointer so the per-request derivation stays on the stack.
func (c *DatabricksKeyConfig) OAuthConfig(host string) (OAuthKeyConfig, bool) {
	if c == nil || c.ClientID == nil || c.ClientSecret == nil {
		return OAuthKeyConfig{}, false
	}
	if c.ClientID.GetValue() == "" || c.ClientSecret.GetValue() == "" {
		return OAuthKeyConfig{}, false
	}
	return OAuthKeyConfig{
		GrantType:    OAuthGrantClientCredentials,
		TokenURL:     *NewSecretVar("https://" + host + DatabricksOAuthTokenPath),
		ClientID:     c.ClientID,
		ClientSecret: c.ClientSecret,
		Scopes:       c.oauthScopes(),
		AuthStyle:    OAuthAuthStyleHeader,
	}, true
}

// oauthScopes returns the configured scopes, or the shared all-apis default when none are set.
func (c *DatabricksKeyConfig) oauthScopes() []string {
	if len(c.Scopes) > 0 {
		return c.Scopes
	}
	return databricksOAuthScopes
}

// ValidateScopes rejects a blank or whitespace-bearing scope. Scopes are sent space-joined, so
// an entry such as "model-serving ai-functions" would silently request two scopes.
func (c *DatabricksKeyConfig) ValidateScopes() error {
	if c == nil {
		return nil
	}
	for i, scope := range c.Scopes {
		if scope == "" || strings.IndexFunc(scope, unicode.IsSpace) >= 0 {
			return fmt.Errorf("databricks_key_config.scopes[%d] must be a single scope with no whitespace, got %q", i, scope)
		}
	}
	return nil
}

// OAuthGrantType selects how an OAuthKeyConfig obtains an access token.
type OAuthGrantType string

const (
	// OAuthGrantClientCredentials is the OAuth 2.0 client_credentials grant (RFC 6749 §4.4).
	OAuthGrantClientCredentials OAuthGrantType = "client_credentials"
	// OAuthGrantJWTBearer is the JWT bearer assertion grant (RFC 7523): Bifrost signs an
	// assertion with the configured private key and exchanges it for an access token.
	OAuthGrantJWTBearer OAuthGrantType = "jwt_bearer"
	// OAuthGrantTokenExchange is the OAuth 2.0 token exchange grant (RFC 8693): Bifrost reads a
	// token the platform issued to the workload (for example a Kubernetes projected service
	// account token) from subject_token_file and exchanges it for an access token. This is how
	// OpenAI workload identity federation works.
	OAuthGrantTokenExchange OAuthGrantType = "token_exchange"
)

// Subject token types accepted by the token_exchange grant (RFC 8693 §3).
const (
	OAuthSubjectTokenTypeJWT     = "urn:ietf:params:oauth:token-type:jwt"
	OAuthSubjectTokenTypeIDToken = "urn:ietf:params:oauth:token-type:id_token"
)

// OAuthSubjectTokenTypes lists the subject_token_type values the token_exchange grant accepts.
// The subject is a workload identity token read from a file, so only identity token types apply.
var OAuthSubjectTokenTypes = []string{OAuthSubjectTokenTypeJWT, OAuthSubjectTokenTypeIDToken}

// OAuthRequestEncoding selects how the token_exchange grant encodes its request body.
type OAuthRequestEncoding string

const (
	// OAuthRequestEncodingForm sends application/x-www-form-urlencoded, as RFC 8693 specifies.
	OAuthRequestEncodingForm OAuthRequestEncoding = "form"
	// OAuthRequestEncodingJSON sends application/json, which OpenAI's token endpoint expects.
	OAuthRequestEncodingJSON OAuthRequestEncoding = "json"
)

// TokenExchangeURLsEnv lists, comma separated, the token endpoints the token_exchange grant may
// send a subject token to, replacing DefaultTokenExchangeURLs. It is read from the environment
// only, never from a key: the subject token is a host credential the key editor never saw, so
// whoever can edit a key must not be able to point it at an endpoint of their choosing.
const TokenExchangeURLsEnv = "BIFROST_TOKEN_EXCHANGE_URLS"

// DefaultTokenExchangeURLs are the token endpoints allowed when TokenExchangeURLsEnv is unset.
var DefaultTokenExchangeURLs = []string{"https://auth.openai.com/oauth/token"}

// TokenExchangeURLAllowed reports whether the token_exchange grant may post a subject token to
// tokenURL: an exact match, after trimming, against TokenExchangeURLsEnv or the defaults.
func TokenExchangeURLAllowed(tokenURL string) bool {
	tokenURL = strings.TrimSpace(tokenURL)
	if tokenURL == "" {
		return false
	}
	allowed := DefaultTokenExchangeURLs
	if raw := os.Getenv(TokenExchangeURLsEnv); strings.TrimSpace(raw) != "" {
		allowed = strings.Split(raw, ",")
	}
	for _, u := range allowed {
		if strings.TrimSpace(u) == tokenURL {
			return true
		}
	}
	return false
}

// OAuthAuthStyle selects where the client_credentials grant sends the client ID and secret.
type OAuthAuthStyle string

const (
	// OAuthAuthStyleHeader sends the credentials as HTTP Basic auth (the RFC 6749 default).
	OAuthAuthStyleHeader OAuthAuthStyle = "header"
	// OAuthAuthStyleBody sends client_id and client_secret as form fields in the request body.
	OAuthAuthStyleBody OAuthAuthStyle = "body"
)

// OAuthKeyConfig is the common shape every OAuth-minted key credential reduces to. A custom
// OpenAI-compatible provider carries it directly on the key as oauth_key_config; providers
// with their own key config (Databricks) derive one from their fields. The shared token
// cache in core/providers/utils/tokencache mints, caches and refreshes from this struct, so
// the grant handling, cache keying and error mapping exist once.
//
// Leave Key.Value empty to mint from this config; a non-empty Value always wins and is sent
// verbatim as the bearer token.
type OAuthKeyConfig struct {
	GrantType                OAuthGrantType    `json:"grant_type"`                           // client_credentials, jwt_bearer or token_exchange (required)
	TokenURL                 SecretVar         `json:"token_url"`                            // Token endpoint, absolute https URL (required, supports env. prefix)
	ClientID                 *SecretVar        `json:"client_id,omitempty"`                  // client_credentials: client ID (required for that grant)
	ClientSecret             *SecretVar        `json:"client_secret,omitempty"`              // client_credentials: client secret (required for that grant)
	PrivateKey               *SecretVar        `json:"private_key,omitempty"`                // jwt_bearer: RSA or EC private key, PEM (required for that grant)
	Scopes                   []string          `json:"scopes,omitempty"`                     // Scopes requested, sent space-joined
	Audience                 string            `json:"audience,omitempty"`                   // jwt_bearer: aud claim (required for that grant); client_credentials: optional audience form param
	Issuer                   string            `json:"issuer,omitempty"`                     // jwt_bearer: iss claim (required for that grant)
	Subject                  string            `json:"subject,omitempty"`                    // jwt_bearer: sub claim (defaults to issuer)
	KeyID                    string            `json:"key_id,omitempty"`                     // jwt_bearer: kid header
	SigningAlgorithm         string            `json:"signing_algorithm,omitempty"`          // jwt_bearer: RS256 (default), RS384, RS512, PS256, PS384, PS512, ES256, ES384, ES512
	AuthStyle                OAuthAuthStyle    `json:"auth_style,omitempty"`                 // client_credentials: header (default) or body
	ExtraParams              map[string]string `json:"extra_params,omitempty"`               // Extra form parameters sent on the token request
	AssertionLifetimeSeconds int               `json:"assertion_lifetime_seconds,omitempty"` // jwt_bearer: assertion exp - iat (default 300)
	// token_exchange: absolute path of the subject token, re-read on every exchange. It must sit
	// under an allowed credential directory (BIFROST_OIDC_ALLOWED_CREDENTIAL_DIRS).
	SubjectTokenFile string               `json:"subject_token_file,omitempty"`
	SubjectTokenType string               `json:"subject_token_type,omitempty"` // token_exchange: default urn:ietf:params:oauth:token-type:jwt
	RequestEncoding  OAuthRequestEncoding `json:"request_encoding,omitempty"`   // token_exchange: form (default) or json
}

// Redacted returns a copy safe to return from a configuration read: the token URL stays
// readable unless it is secret-backed, the credential fields are masked, and every
// extra_params value is masked too, since that free-form map may carry a credential such as
// a client_assertion. The masks are recognised by IsMaskedPlaceholder, so an update that
// sends them back resolves to the stored values.
func (c *OAuthKeyConfig) Redacted() *OAuthKeyConfig {
	if c == nil {
		return nil
	}
	cfg := *c
	cfg.TokenURL = *cfg.TokenURL.RedactedIfSecret()
	cfg.ClientID = cfg.ClientID.Redacted()
	cfg.ClientSecret = cfg.ClientSecret.Redacted()
	cfg.PrivateKey = cfg.PrivateKey.Redacted()
	// extra_params values are sent to the token endpoint as the literal strings they are, so
	// they are masked as strings: parsing them as secret references would resolve an
	// "env."-looking value (a vault lookup on a GET) and mask an unset one to "", which an
	// update then saves, overwriting the stored parameter.
	if len(c.ExtraParams) > 0 {
		cfg.ExtraParams = make(map[string]string, len(c.ExtraParams))
		for k, v := range c.ExtraParams {
			cfg.ExtraParams[k] = (&SecretVar{Val: v}).Redacted().GetValue()
		}
	}
	return &cfg
}

// isLoopbackHost reports whether a URL hostname can only reach this machine.
func isLoopbackHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// OAuthSigningAlgorithms lists the JWT algorithms a jwt_bearer config may name.
var OAuthSigningAlgorithms = []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512"}

// Validate checks the config at setup time, before it is stored or a request can use it, so
// a half-configured key is refused where the operator can act on it rather than failing at
// the first inference call. The request path repeats only the cheap checks.
func (c *OAuthKeyConfig) Validate() error {
	if c == nil {
		return nil
	}
	// An env. or vault reference counts as present; a literal must be non-blank. The URL
	// shape is only checked for a literal, since a reference resolves elsewhere.
	has := func(v *SecretVar) bool {
		return v != nil && (v.IsFromSecret() || strings.TrimSpace(v.GetValue()) != "")
	}
	if !has(&c.TokenURL) {
		return fmt.Errorf("oauth_key_config.token_url is required")
	}
	if !c.TokenURL.IsFromSecret() {
		// The client secret or signed assertion travels on this request, so plain http is
		// accepted only towards a loopback host, where it never leaves the machine.
		u, err := url.Parse(strings.TrimSpace(c.TokenURL.GetValue()))
		if err != nil || !u.IsAbs() || u.Host == "" || !(u.Scheme == "https" || (u.Scheme == "http" && isLoopbackHost(u.Hostname()))) {
			return fmt.Errorf("oauth_key_config.token_url must be https (http is allowed for loopback hosts only)")
		}
		// The URL is shown in plain text wherever the key is read back, so it may not be a
		// place to hide a credential. A token endpoint needs neither; parameters go in extra_params.
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("oauth_key_config.token_url must not carry userinfo, a query, or a fragment; send extra parameters through extra_params")
		}
	}
	switch c.GrantType {
	case OAuthGrantClientCredentials:
		if !has(c.ClientID) || !has(c.ClientSecret) {
			return fmt.Errorf("oauth_key_config.client_id and oauth_key_config.client_secret are required for the client_credentials grant")
		}
		switch c.AuthStyle {
		case "", OAuthAuthStyleHeader, OAuthAuthStyleBody:
		default:
			return fmt.Errorf("oauth_key_config.auth_style must be header or body")
		}
	case OAuthGrantJWTBearer:
		if !has(c.PrivateKey) {
			return fmt.Errorf("oauth_key_config.private_key is required for the jwt_bearer grant")
		}
		if strings.TrimSpace(c.Issuer) == "" {
			return fmt.Errorf("oauth_key_config.issuer is required for the jwt_bearer grant")
		}
		if strings.TrimSpace(c.Audience) == "" {
			return fmt.Errorf("oauth_key_config.audience is required for the jwt_bearer grant")
		}
		if c.SigningAlgorithm != "" && !slices.Contains(OAuthSigningAlgorithms, c.SigningAlgorithm) {
			return fmt.Errorf("oauth_key_config.signing_algorithm must be one of %s", strings.Join(OAuthSigningAlgorithms, ", "))
		}
		if c.AssertionLifetimeSeconds < 0 || c.AssertionLifetimeSeconds > 3600 {
			return fmt.Errorf("oauth_key_config.assertion_lifetime_seconds must be between 0 (default) and 3600")
		}
	case OAuthGrantTokenExchange:
		file := strings.TrimSpace(c.SubjectTokenFile)
		if file == "" {
			return fmt.Errorf("oauth_key_config.subject_token_file is required for the token_exchange grant")
		}
		if !filepath.IsAbs(file) {
			return fmt.Errorf("oauth_key_config.subject_token_file must be an absolute path")
		}
		if t := strings.TrimSpace(c.SubjectTokenType); t != "" && !slices.Contains(OAuthSubjectTokenTypes, t) {
			return fmt.Errorf("oauth_key_config.subject_token_type must be one of %s", strings.Join(OAuthSubjectTokenTypes, ", "))
		}
		switch c.RequestEncoding {
		case "", OAuthRequestEncodingForm, OAuthRequestEncodingJSON:
		default:
			return fmt.Errorf("oauth_key_config.request_encoding must be form or json")
		}
		// A reference is checked after it resolves, when the exchange runs.
		if !c.TokenURL.IsFromSecret() && !TokenExchangeURLAllowed(c.TokenURL.GetValue()) {
			return fmt.Errorf("oauth_key_config.token_url is not an allowed token exchange endpoint; list it in %s (default %s)",
				TokenExchangeURLsEnv, strings.Join(DefaultTokenExchangeURLs, ","))
		}
	case "":
		return fmt.Errorf("oauth_key_config.grant_type is required")
	default:
		return fmt.Errorf("oauth_key_config.grant_type must be client_credentials, jwt_bearer or token_exchange")
	}
	// The token_exchange fields are refused elsewhere rather than ignored, so a key that names a
	// subject token never silently authenticates some other way.
	if c.GrantType != OAuthGrantTokenExchange && (c.SubjectTokenFile != "" || c.SubjectTokenType != "" || c.RequestEncoding != "") {
		return fmt.Errorf("oauth_key_config.subject_token_file, subject_token_type and request_encoding only apply to the token_exchange grant")
	}
	return nil
}

// Account defines the interface for managing provider accounts and their configurations.
// It provides methods to access provider-specific settings, API keys, and configurations.
type Account interface {
	// GetConfiguredProviders returns a list of providers that are configured
	// in the account. This is used to determine which providers are available for use.
	GetConfiguredProviders() ([]ModelProvider, error)

	// GetKeysForProvider returns the API keys configured for a specific provider.
	// The keys include their values, supported models, and weights for load balancing.
	// The context can carry data from any source that sets values before the Bifrost request,
	// including but not limited to plugin pre-hooks, application logic, or any in app middleware sharing the context.
	// This enables dynamic key selection based on any context values present during the request.
	GetKeysForProvider(ctx context.Context, providerKey ModelProvider) ([]Key, error)

	// GetConfigForProvider returns the configuration for a specific provider.
	// This includes network settings, authentication details, and other provider-specific
	// configurations.
	GetConfigForProvider(providerKey ModelProvider) (*ProviderConfig, error)

	// GetConfiguredMCPClients returns the IDs of the MCP clients configured in the account.
	// Bifrost dials them when ConnectConfiguredMCPClients runs.
	GetConfiguredMCPClients() ([]string, error)

	// GetConfigForMCPClient returns the configuration of the MCP client with this ID. Bifrost
	// keeps the returned value without copying it and compares it with the next one when the
	// client is updated, so the value must never be edited in place. To change a client's
	// configuration, serve the changed configuration as a new value, then call ReloadMCPClient.
	// An implementation may return the value it stores, as long as it replaces that value rather
	// than editing it.
	GetConfigForMCPClient(clientID string) (*MCPClientConfig, error)

	// GetConfigForMCPClientByName returns the configuration of the MCP client with this name, the
	// same value GetConfigForMCPClient returns and under the same rules: kept without copying,
	// never edited in place. Bifrost resolves a tool call's client by name with it.
	GetConfigForMCPClientByName(name string) (*MCPClientConfig, error)

	// GetConfiguredRelays returns the names of the relays configured in the account. The relay
	// runtime serves them when it is built and after the global proxy changes.
	GetConfiguredRelays() ([]string, error)

	// GetConfigForRelay returns the configuration of the relay with this name, under the rules
	// GetConfigForMCPClient follows: the relay runtime keeps the returned value without copying
	// it, so it must never be edited in place. To change a relay, serve the changed configuration
	// as a new value, then tell the runtime to rebuild it. An account with no such relay returns an
	// error or nil, and the runtime serves none under that name.
	GetConfigForRelay(name string) (*RelayConfig, error)

	// GetConfiguredAgents returns the names of the agent registrations configured in the account,
	// disabled ones included. An Agent Gateway builds its agents from them; an account that serves
	// no agents returns none.
	GetConfiguredAgents() ([]string, error)

	// GetConfigForAgent returns the agent registration with this name, with its credentials. Its
	// grants (VirtualKeyIDs) may be left out: the gateway does not read them. The gateway keeps the
	// returned value without copying it, so it must never be edited in place: to change a
	// registration, serve the changed registration as a new value. An implementation may return the
	// value it stores, as long as it replaces that value rather than editing it. An account with no
	// such agent returns an error or nil.
	GetConfigForAgent(name string) (*AgentRegistration, error)
}
