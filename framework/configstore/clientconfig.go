package configstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"maps"
	"math"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
)

type EnvKeyType string

const (
	EnvKeyTypeAPIKey        EnvKeyType = "api_key"
	EnvKeyTypeAzureConfig   EnvKeyType = "azure_config"
	EnvKeyTypeVertexConfig  EnvKeyType = "vertex_config"
	EnvKeyTypeBedrockConfig EnvKeyType = "bedrock_config"
	EnvKeyTypeConnection    EnvKeyType = "connection_string"
	EnvKeyTypeMCPHeader     EnvKeyType = "mcp_header"
)

// MaxVKRotationCooldown is the hard ceiling on the virtual key rotation grace
// period. Anything longer keeps a retired credential authenticating for over a
// month, which defeats the point of rotating it. Enforced at every config
// entry point (PUT /api/config and the config.json load path), mirroring
// MaxAuthCodeTTL, and matching the maximum published in config.schema.json.
const MaxVKRotationCooldown = 30 * 24 * time.Hour

// MaxMCPOpenAPISpecMB is the ceiling on mcp_openapi_max_spec_mb: parsing holds several times the
// spec's size in memory, so the setting may raise the limit but not without bound. Enforced at
// PUT /api/config and the config.json load path, matching the maximum in config.schema.json.
const MaxMCPOpenAPISpecMB = 256

// EnvKeyInfo stores information about a key sourced from environment
type EnvKeyInfo struct {
	SecretVar  string                // The environment variable name (without env. prefix)
	Provider   schemas.ModelProvider // The provider this key belongs to (empty for core/mcp configs)
	KeyType    EnvKeyType            // Type of key (e.g., "api_key", "azure_config", "vertex_config", "bedrock_config", "connection_string", "mcp_header")
	ConfigPath string                // Path in config where this env var is used
	KeyID      string                // The key ID this env var belongs to (empty for non-key configs like bedrock_config, connection_string)
}

// CompatConfig holds the compat plugin feature flags.
type CompatConfig struct {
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
func (c *CompatConfig) UnmarshalJSON(data []byte) error {
	type compatConfig struct {
		ConvertTextToChat                   *bool `json:"convert_text_to_chat"`
		ConvertChatToResponses              *bool `json:"convert_chat_to_responses"`
		ShouldDropParams                    *bool `json:"should_drop_params"`
		ShouldConvertParams                 *bool `json:"should_convert_params"`
		AzureDeepseek                       *bool `json:"azure_deepseek"`
		ForceReasoningOnlyModelsToResponses *bool `json:"force_reasoning_only_models_to_responses"`
		ConvertDecisionToResponses          *bool `json:"convert_decision_to_responses"`
	}
	var s compatConfig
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

// ClientConfig represents the core configuration for Bifrost HTTP transport and the Bifrost Client.
// It includes settings for excess request handling, Prometheus metrics, and initial pool size.
type ClientConfig struct {
	// Input-only presence information; never persisted or included in responses/hashes.
	inferenceAuthProvided bool

	DropExcessRequests                      bool                                  `json:"drop_excess_requests"`                       // Drop excess requests if the provider queue is full
	InitialPoolSize                         int                                   `json:"initial_pool_size"`                          // The initial pool size for the bifrost client
	PrometheusLabels                        []string                              `json:"prometheus_labels"`                          // The labels to be used for prometheus metrics
	EnableLogging                           *bool                                 `json:"enable_logging"`                             // Enable logging of requests and responses
	DisableContentLogging                   bool                                  `json:"disable_content_logging"`                    // Disable logging of content
	RetainContentInObjectStorage            bool                                  `json:"retain_content_in_object_storage"`           // When content logging is disabled (config or header), still offload content to object storage as hidden instead of dropping it
	ObjectStorageTags                       tables.ObjectStorageTags              `json:"object_storage_tags,omitempty"`              // Tags on stored log objects per log table; a table left out keeps the default tags
	AllowPerRequestContentStorageOverride   bool                                  `json:"allow_per_request_content_storage_override"` // Allow per-request override of content storage via x-bf-disable-content-logging header/context
	AllowPerRequestRawOverride              bool                                  `json:"allow_per_request_raw_override"`             // Allow per-request override of raw request/response visibility via x-bf-send-back-raw-request and x-bf-send-back-raw-response headers
	AllowDirectKeys                         bool                                  `json:"allow_direct_keys"`                          // Allow callers to bypass the registered key pool via x-bf-direct-key: true header
	VKRotationCooldown                      schemas.Duration                      `json:"vk_rotation_cooldown,omitempty"`             // Grace period during which a rotated virtual key's previous value still authenticates (e.g. "5m"); 0 = old value stops working immediately
	DisableDBPingsInHealth                  bool                                  `json:"disable_db_pings_in_health"`
	LogRetentionDays                        int                                   `json:"log_retention_days" validate:"min=1"`         // Number of days to retain logs (minimum 1 day)
	EnforceAuthOnInference                  bool                                  `json:"enforce_auth_on_inference"`                   // Require auth (VK, API key, or user token) on inference endpoints
	DualCredentialConflictBehavior          tables.DualCredentialConflictBehavior `json:"dual_credential_conflict_behavior,omitempty"` // Behavior when both an IDP token and a VK are present on an inference request
	SafeguardsClassifier                    *schemas.SafeguardsClassifier         `json:"safeguards_classifier,omitempty"`
	SafeguardsClassifierThreshold           *int                                  `json:"safeguards_classifier_threshold,omitempty"`     // Stage 1 severity (1-100) at or above which a call goes to the reviewer; nil means 50
	SafeguardsReviewerThreshold             *int                                  `json:"safeguards_reviewer_threshold,omitempty"`       // Stage 2 severity (1-100) at or above which a call is flagged; nil means 50
	ExtraFieldsPlacement                    tables.ExtraFieldsPlacement           `json:"extra_fields_placement,omitempty"`              // Where inference responses carry extra_fields: "body" (default) or "headers"
	EnforceGovernanceHeader                 bool                                  `json:"enforce_governance_header,omitempty"`           // Deprecated: use EnforceAuthOnInference
	EnforceSCIMAuth                         bool                                  `json:"enforce_scim_auth,omitempty"`                   // Deprecated: use EnforceAuthOnInference
	AllowedOrigins                          []string                              `json:"allowed_origins,omitempty"`                     // Additional allowed origins for CORS and WebSocket (localhost is always allowed)
	AllowedHeaders                          []string                              `json:"allowed_headers,omitempty"`                     // Additional allowed headers for CORS and WebSocket
	MaxRequestBodySizeMB                    int                                   `json:"max_request_body_size_mb"`                      // The maximum request body size in MB
	Compat                                  CompatConfig                          `json:"compat"`                                        // Compat plugin configuration
	MCPAgentDepth                           int                                   `json:"mcp_agent_depth"`                               // The maximum depth for MCP agent mode tool execution
	MCPMaxInstructionsPerClient             int                                   `json:"mcp_max_instructions_per_client"`               // Byte bound on one server's forwarded instructions; 0 is the default
	MCPMaxInstructionsTotal                 int                                   `json:"mcp_max_instructions_total"`                    // Byte bound on the whole forwarded aggregate; 0 is the default
	MCPOpenAPIMaxSpecMB                     int                                   `json:"mcp_openapi_max_spec_mb"`                       // Size limit on an openapi MCP client's spec in MiB; 0 is the default (32)
	BifrostURL                              *schemas.SecretVar                    `json:"bifrost_url,omitempty"`                         // The gateway's public base URL; /v1/mcp tool calls address it. Supports env var syntax ("env.MY_VAR")
	BifrostMCPAllowWrites                   *bool                                 `json:"bifrost_mcp_allow_writes,omitempty"`            // Whether /v1/mcp serves non-GET /api tools; nil is true
	MCPCodeModeLimits                       *schemas.MCPCodeModeLimits            `json:"mcp_code_mode_limits,omitempty"`                // Per-execution code mode limits; nil or zero fields use the defaults
	MCPOAuthPrivateAllowlist                []string                              `json:"mcp_oauth_private_allowlist,omitempty"`         // Private hosts, IPs and CIDRs the MCP OAuth chain may reach for clients registered with admin auth
	A2APrivateAllowlist                     []string                              `json:"a2a_private_allowlist,omitempty"`               // Private hosts, IPs and CIDRs the Agent Gateway may reach for clients registered with admin auth
	MCPOAuthReturnURLAllowlist              []string                              `json:"mcp_oauth_return_url_allowlist,omitempty"`      // Origins (scheme://host[:port]) an MCP OAuth callback may return the browser to
	MCPToolExecutionTimeout                 int                                   `json:"mcp_tool_execution_timeout"`                    // The timeout for individual tool execution in seconds
	MCPCodeModeBindingLevel                 string                                `json:"mcp_code_mode_binding_level"`                   // Code mode binding level: "server" or "tool"
	MCPToolSyncInterval                     int                                   `json:"mcp_tool_sync_interval"`                        // Global tool sync interval in minutes (default: 10, 0 = built-in default)
	MCPMaxProtocolVersion                   string                                `json:"mcp_max_protocol_version,omitempty"`            // Global cap on the MCP protocol version offered to upstreams ("" or "auto" = newest)
	MCPServerMaxProtocolVersion             string                                `json:"mcp_server_max_protocol_version,omitempty"`     // Cap on the MCP protocol version Bifrost's /mcp serves ("" or "auto" = newest)
	MCPDisableAutoToolInject                bool                                  `json:"mcp_disable_auto_tool_inject"`                  // When true, MCP tools are not injected into requests by default
	MCPEnableTempTokenAuth                  bool                                  `json:"mcp_enable_temp_token_auth"`                    // When true, scoped temp tokens can authorize MCP per-user OAuth and per-user-headers auth pages. User-mode flows never mint regardless.
	MCPLastUserCredential                   bool                                  `json:"mcp_last_user_credential"`                      // Default for per_user_oauth MCP clients' last_user_credential
	HeaderFilterConfig                      *tables.GlobalHeaderFilterConfig      `json:"header_filter_config,omitempty"`                // Global header filtering configuration for x-bf-eh-* headers
	AsyncJobResultTTL                       int                                   `json:"async_job_result_ttl"`                          // Default TTL for async job results in seconds (default: 3600 = 1 hour)
	RequiredHeaders                         []string                              `json:"required_headers,omitempty"`                    // Headers that must be present on every request (case-insensitive)
	LoggingHeaders                          []string                              `json:"logging_headers,omitempty"`                     // Headers to capture in log metadata
	WhitelistedRoutes                       []string                              `json:"whitelisted_routes,omitempty"`                  // Routes that bypass auth middleware
	HideDeletedVirtualKeysInFilters         bool                                  `json:"hide_deleted_virtual_keys_in_filters"`          // Hide deleted virtual keys from logs/MCP filter data
	DeleteExpiredVirtualKeys                bool                                  `json:"delete_expired_virtual_keys"`                   // Delete expired virtual keys by default; a key's delete_after_expire overrides this
	EnforceVKObjectOwnership                bool                                  `json:"enforce_vk_object_ownership"`                   // Restrict provider objects (files, batches, containers, ...) to the virtual key that created them
	SkipAccessProfileUserVirtualKeyCreation bool                                  `json:"skip_access_profile_user_virtual_key_creation"` // Enterprise: a user's first access profile does not create a virtual key for them
	SkipAccessProfileUserVirtualKeyDeletion bool                                  `json:"skip_access_profile_user_virtual_key_deletion"` // Enterprise: losing the last access profile does not delete the user's virtual keys
	EntityAccessProfileMode                 tables.EntityAccessProfileMode        `json:"entity_access_profile_mode,omitempty"`          // Enterprise: "union" (default) or "intersect" combination of team, business unit and customer access profiles with a caller's own access
	HiddenRequestTypes                      []string                              `json:"hidden_request_types,omitempty"`                // Request types excluded from dashboard and log API reads; logs are still written
	UsageEstimationTokenizers               []string                              `json:"usage_estimation_tokenizers,omitempty"`         // Embedded tokenizer families ("anthropic", "deepseek", "llama2", "llama3", "all") used to estimate a cancelled stream's usage; empty uses only o200k_base/cl100k_base
	RoutingChainMaxDepth                    int                                   `json:"routing_chain_max_depth"`                       // Maximum depth for chained model router evaluation (default: 10)
	MCPExternalClientURL                    *schemas.SecretVar                    `json:"mcp_external_client_url,omitempty"`             // Public base URL used as redirect_uri when Bifrost acts as an OAuth client to upstream MCP servers. Supports env var syntax ("env.MY_VAR")
	MCPClientMetadataURL                    *schemas.SecretVar                    `json:"mcp_client_metadata_url,omitempty"`             // Full URL where Bifrost's Client ID Metadata Document is hosted; empty serves it under mcp_external_client_url
	MCPOAuthClientName                      string                                `json:"mcp_oauth_client_name,omitempty"`               // client_name Bifrost presents to upstream MCP authorization servers; empty uses the default
	MCPOAuthClientURI                       string                                `json:"mcp_oauth_client_uri,omitempty"`                // client_uri Bifrost presents; empty uses the MCP external client URL
	MCPOAuthLogoURI                         string                                `json:"mcp_oauth_logo_uri,omitempty"`                  // logo_uri Bifrost presents; empty sends none
	SkillsExternalClientURL                 *schemas.SecretVar                    `json:"skills_external_client_url,omitempty"`          // Public base URL for Skills Repository marketplaces; empty disables marketplace serving
	A2AStoreRawRequestResponse              bool                                  `json:"a2a_store_raw_request_response"`
	A2AExternalClientURL                    *schemas.SecretVar                    `json:"a2a_external_client_url,omitempty"` // Public base URL used for Agent Gateway push-notification callback URLs and served agent card URLs. Supports env var syntax ("env.MY_VAR") and vault refs
	MCPServerAuthMode                       tables.MCPServerAuthMode              `json:"mcp_server_auth_mode,omitempty"`    // How /mcp authenticates inbound clients: headers (default), both, or oauth.
	OAuth2ServerConfig                      *tables.OAuth2ServerConfig            `json:"oauth2_server_config,omitempty"`    // OAuth2 AS-specific settings (IssuerURL, token TTLs). Only relevant when MCPServerAuthMode is both or oauth.
	ConfigHash                              string                                `json:"-"`                                 // Config hash for reconciliation (not serialized)
	DumpErrorsInConsoleLogs                 bool                                  `json:"dump_errors_in_console_logs"`       // Dump error details in console logs
	DisableBifrostUserAgent                 bool                                  `json:"disable_bifrost_user_agent"`        // Send the HTTP library's default User-Agent to providers instead of bifrost/<version>; takes a restart
	WebhookConfig                           *tables.WebhookConfig                 `json:"webhook_config,omitempty"`          // Global webhook delivery settings; nil means all defaults
}

// IsMCPOAuthDiscoveryEnabled reports whether the well-known OAuth discovery
// endpoints and JWKS endpoint should be live. True when MCPServerAuthMode is
// both or oauth.
func (c *ClientConfig) IsMCPOAuthDiscoveryEnabled() bool {
	return c.MCPServerAuthMode == tables.MCPServerAuthModeBoth || c.MCPServerAuthMode == tables.MCPServerAuthModeOAuth
}

// UnmarshalJSON defaults all bool fields to true when absent from JSON.
func (c *ClientConfig) UnmarshalJSON(data []byte) error {
	type ClientConfigAlias ClientConfig
	alias := ClientConfigAlias{
		EnforceVKObjectOwnership: true, // an omitted field keeps provider objects bound to their creator
		Compat: CompatConfig{
			ConvertTextToChat:                   true,
			ConvertChatToResponses:              true,
			ShouldDropParams:                    true,
			ShouldConvertParams:                 true,
			AzureDeepseek:                       true,
			ForceReasoningOnlyModelsToResponses: true,
		},
	}
	input := struct {
		*ClientConfigAlias
		EnforceAuthOnInference *bool `json:"enforce_auth_on_inference"`
	}{ClientConfigAlias: &alias}
	if err := sonic.Unmarshal(data, &input); err != nil {
		return err
	}
	*c = ClientConfig(alias)
	c.inferenceAuthProvided = input.EnforceAuthOnInference != nil
	if input.EnforceAuthOnInference != nil {
		c.EnforceAuthOnInference = *input.EnforceAuthOnInference
	}
	return nil
}

// HasInferenceAuthSetting distinguishes an explicit JSON opt-out from omission.
func (c *ClientConfig) HasInferenceAuthSetting() bool { return c.inferenceAuthProvided }

// GenerateClientConfigHash generates a SHA256 hash of the client configuration.
// This is used to detect changes between config.json and database config.
func (c *ClientConfig) GenerateClientConfigHash() (string, error) {
	hash := sha256.New()

	// Hash boolean fields
	if c.DropExcessRequests {
		hash.Write([]byte("dropExcessRequests:true"))
	} else {
		hash.Write([]byte("dropExcessRequests:false"))
	}

	enableLogging := c.EnableLogging == nil || *c.EnableLogging
	if enableLogging {
		hash.Write([]byte("enableLogging:true"))
	} else {
		hash.Write([]byte("enableLogging:false"))
	}

	if c.DisableContentLogging {
		hash.Write([]byte("disableContentLogging:true"))
	} else {
		hash.Write([]byte("disableContentLogging:false"))
	}

	if c.DisableDBPingsInHealth {
		hash.Write([]byte("disableDBPingsInHealth:true"))
	} else {
		hash.Write([]byte("disableDBPingsInHealth:false"))
	}

	if c.EnforceAuthOnInference {
		hash.Write([]byte("enforceAuthOnInference:true"))
	} else {
		hash.Write([]byte("enforceAuthOnInference:false"))
	}

	if c.DualCredentialConflictBehavior != "" && c.DualCredentialConflictBehavior != tables.DualCredentialConflictBehaviorPreferIDP {
		hash.Write([]byte("dualCredentialConflictBehavior:" + string(c.DualCredentialConflictBehavior)))
	}

	// Only hash non-default value to avoid legacy config hash churn on upgrade.
	if c.SafeguardsClassifier != nil {
		writeLengthPrefixed(hash, "safeguardsClassifier:", c.SafeguardsClassifier.Classifier.QualifiedName())
		writeLengthPrefixed(hash, "safeguardsReviewer:", c.SafeguardsClassifier.Reviewer.QualifiedName())
	}
	writeSafeguardThreshold(hash, "safeguardsClassifierThreshold:", c.SafeguardsClassifierThreshold)
	writeSafeguardThreshold(hash, "safeguardsReviewerThreshold:", c.SafeguardsReviewerThreshold)
	if c.ExtraFieldsPlacement != "" && c.ExtraFieldsPlacement != tables.ExtraFieldsPlacementBody {
		hash.Write([]byte("extraFieldsPlacement:" + string(c.ExtraFieldsPlacement)))
	}

	if c.Compat.ConvertTextToChat {
		hash.Write([]byte("compatConvertTextToChat:true"))
	}
	if c.Compat.ConvertChatToResponses {
		hash.Write([]byte("compatConvertChatToResponses:true"))
	}
	if c.Compat.ShouldDropParams {
		hash.Write([]byte("compatShouldDropParams:true"))
	}
	if c.Compat.ShouldConvertParams {
		hash.Write([]byte("compatShouldConvertParams:true"))
	}
	if c.Compat.AzureDeepseek {
		hash.Write([]byte("compatAzureDeepseek:true"))
	}
	if !c.Compat.ForceReasoningOnlyModelsToResponses {
		hash.Write([]byte("compatForceReasoningOnlyModelsToResponses:false"))
	}
	if c.Compat.ConvertDecisionToResponses {
		hash.Write([]byte("compatConvertDecisionToResponses:true"))
	}

	// Only hash non-default value to avoid legacy config hash churn.
	if c.HideDeletedVirtualKeysInFilters {
		hash.Write([]byte("hideDeletedVirtualKeysInFilters:true"))
	}
	if c.DeleteExpiredVirtualKeys {
		hash.Write([]byte("deleteExpiredVirtualKeys:true"))
	}
	if c.SkipAccessProfileUserVirtualKeyCreation {
		hash.Write([]byte("skipAccessProfileUserVirtualKeyCreation:true"))
	}
	if c.SkipAccessProfileUserVirtualKeyDeletion {
		hash.Write([]byte("skipAccessProfileUserVirtualKeyDeletion:true"))
	}
	if c.EntityAccessProfileMode != "" && c.EntityAccessProfileMode != tables.EntityAccessProfileModeUnion {
		hash.Write([]byte("entityAccessProfileMode:" + string(c.EntityAccessProfileMode)))
	}
	// Default is true; only hash the opt-out to avoid config hash churn on upgrade.
	if !c.EnforceVKObjectOwnership {
		hash.Write([]byte("enforceVKObjectOwnership:false"))
	}

	// Always hash when non-zero — explicitly setting the default (10) is a meaningful
	// config change that should be reflected in the hash. The migration that introduces
	// this field backfills existing rows with RoutingChainMaxDepth=10 and regenerates
	// their config_hash so there is no hash churn on upgrade for unmodified configs.
	if c.RoutingChainMaxDepth > 0 {
		hash.Write([]byte("routingChainMaxDepth:" + strconv.Itoa(c.RoutingChainMaxDepth)))
	}

	if c.MCPAgentDepth > 0 {
		hash.Write([]byte("mcpAgentDepth:" + strconv.Itoa(c.MCPAgentDepth)))
	} else {
		hash.Write([]byte("mcpAgentDepth:0"))
	}
	// No else: 0 is the default, so writing ":0" would change every existing config's hash.
	if c.MCPMaxInstructionsPerClient > 0 {
		hash.Write([]byte("mcpMaxInstructionsPerClient:" + strconv.Itoa(c.MCPMaxInstructionsPerClient)))
	}
	if c.MCPMaxInstructionsTotal > 0 {
		hash.Write([]byte("mcpMaxInstructionsTotal:" + strconv.Itoa(c.MCPMaxInstructionsTotal)))
	}
	if c.MCPOpenAPIMaxSpecMB > 0 {
		hash.Write([]byte("mcpOpenAPIMaxSpecMB:" + strconv.Itoa(c.MCPOpenAPIMaxSpecMB)))
	}

	if c.MCPToolExecutionTimeout > 0 {
		hash.Write([]byte("mcpToolExecutionTimeout:" + strconv.Itoa(c.MCPToolExecutionTimeout)))
	} else {
		hash.Write([]byte("mcpToolExecutionTimeout:0"))
	}

	if c.MCPCodeModeBindingLevel != "" {
		hash.Write([]byte("mcpCodeModeBindingLevel:" + c.MCPCodeModeBindingLevel))
	} else {
		hash.Write([]byte("mcpCodeModeBindingLevel:server"))
	}

	if c.MCPToolSyncInterval > 0 {
		hash.Write([]byte("mcpToolSyncInterval:" + strconv.Itoa(c.MCPToolSyncInterval)))
	} else {
		hash.Write([]byte("mcpToolSyncInterval:0"))
	}

	// Only hash non-default value to avoid legacy config hash churn on upgrade.
	if c.MCPDisableAutoToolInject {
		hash.Write([]byte("mcpDisableAutoToolInject:true"))
	}

	// Only hash non-default value to avoid legacy config hash churn on upgrade.

	// Only hash non-default value to avoid legacy config hash churn on upgrade.
	if c.MCPEnableTempTokenAuth {
		hash.Write([]byte("mcpEnableTempTokenAuth:true"))
	}

	// Only hash non-default value to avoid legacy config hash churn on upgrade.
	if c.MCPLastUserCredential {
		hash.Write([]byte("mcpLastUserCredential:true"))
	}

	// Only hash non-default value to avoid legacy config hash churn on upgrade.
	if c.AllowPerRequestContentStorageOverride {
		hash.Write([]byte("allowPerRequestContentStorageOverride:true"))
	}

	// Only hash non-default value to avoid legacy config hash churn on upgrade.
	if c.RetainContentInObjectStorage {
		hash.Write([]byte("retainContentInObjectStorage:true"))
	}

	if c.AllowPerRequestRawOverride {
		hash.Write([]byte("allowPerRequestRawOverride:true"))
	}

	// Only hash non-default value to avoid legacy config hash churn on upgrade.
	if c.AllowDirectKeys {
		hash.Write([]byte("allowDirectKeys:true"))
	}

	// Only hash non-default value to avoid legacy config hash churn on upgrade.
	if c.VKRotationCooldown > 0 {
		hash.Write([]byte("vkRotationCooldown:" + strconv.FormatInt(int64(c.VKRotationCooldown), 10)))
	}

	if c.AsyncJobResultTTL > 0 {
		hash.Write([]byte("asyncJobResultTTL:" + strconv.Itoa(c.AsyncJobResultTTL)))
	} else {
		hash.Write([]byte("asyncJobResultTTL:0"))
	}

	// Only hash non-default value to avoid legacy config hash churn on upgrade.
	if c.DumpErrorsInConsoleLogs {
		hash.Write([]byte("dumpErrorsInConsoleLogs:true"))
	}
	// Only hash non-default value to avoid legacy config hash churn on upgrade.
	if c.DisableBifrostUserAgent {
		hash.Write([]byte("disableBifrostUserAgent:true"))
	}

	// Only hash when present to avoid legacy config hash churn on upgrade.
	if c.MCPCodeModeLimits != nil {
		data, err := sonic.Marshal(c.MCPCodeModeLimits)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("mcpCodeModeLimits:"))
		hash.Write(data)
	}

	// Only hash when present to avoid legacy config hash churn on upgrade. An explicit
	// empty list is present: it revokes every host, so it must read as a file change.
	if c.MCPOAuthPrivateAllowlist != nil {
		data, err := sortedStringsJSON(c.MCPOAuthPrivateAllowlist)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("mcpOAuthPrivateAllowlist:"))
		hash.Write(data)
	}
	if c.MCPOAuthReturnURLAllowlist != nil {
		data, err := sortedStringsJSON(c.MCPOAuthReturnURLAllowlist)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("mcpOAuthReturnURLAllowlist:"))
		hash.Write(data)
	}
	if c.A2APrivateAllowlist != nil {
		data, err := sortedStringsJSON(c.A2APrivateAllowlist)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("a2aPrivateAllowlist:"))
		hash.Write(data)
	}

	// Only hash when present to avoid legacy config hash churn on upgrade.
	if c.WebhookConfig != nil {
		data, err := sonic.Marshal(c.WebhookConfig)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("webhookConfig:"))
		hash.Write(data)
	}

	// Hash integer fields
	data, err := sonic.Marshal(c.InitialPoolSize)
	if err != nil {
		return "", err
	}
	hash.Write(data)

	data, err = sonic.Marshal(c.LogRetentionDays)
	if err != nil {
		return "", err
	}
	hash.Write(data)

	data, err = sonic.Marshal(c.MaxRequestBodySizeMB)
	if err != nil {
		return "", err
	}
	hash.Write(data)

	// Hash PrometheusLabels (sorted for deterministic hashing)
	if len(c.PrometheusLabels) > 0 {
		sortedLabels := make([]string, len(c.PrometheusLabels))
		copy(sortedLabels, c.PrometheusLabels)
		sort.Strings(sortedLabels)
		data, err := sonic.Marshal(sortedLabels)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash AllowedOrigins (sorted for deterministic hashing)
	if len(c.AllowedOrigins) > 0 {
		sortedOrigins := make([]string, len(c.AllowedOrigins))
		copy(sortedOrigins, c.AllowedOrigins)
		sort.Strings(sortedOrigins)
		data, err := sonic.Marshal(sortedOrigins)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash AllowedHeaders (sorted for deterministic hashing)
	if len(c.AllowedHeaders) > 0 {
		sortedHeaders := make([]string, len(c.AllowedHeaders))
		copy(sortedHeaders, c.AllowedHeaders)
		sort.Strings(sortedHeaders)
		data, err := sonic.Marshal(sortedHeaders)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash LoggingHeaders (sorted for deterministic hashing)
	if len(c.LoggingHeaders) > 0 {
		sortedLogging := make([]string, len(c.LoggingHeaders))
		copy(sortedLogging, c.LoggingHeaders)
		sort.Strings(sortedLogging)
		data, err := sonic.Marshal(sortedLogging)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("loggingHeaders:"))
		hash.Write(data)
	}

	// Hash HiddenRequestTypes (sorted for deterministic hashing). Only hashed when
	// set so existing config hashes do not churn on upgrade.
	if len(c.HiddenRequestTypes) > 0 {
		sortedHidden := make([]string, len(c.HiddenRequestTypes))
		copy(sortedHidden, c.HiddenRequestTypes)
		sort.Strings(sortedHidden)
		data, err := sonic.Marshal(sortedHidden)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("hiddenRequestTypes:"))
		hash.Write(data)
	}

	// Only hashed when set so existing config hashes do not churn on upgrade.
	if c.ObjectStorageTags != nil {
		data, err := objectStorageTagsHashJSON(c.ObjectStorageTags)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("objectStorageTags:"))
		hash.Write(data)
	}

	// Hash UsageEstimationTokenizers (sorted for deterministic hashing). Only
	// hashed when set so existing config hashes do not churn on upgrade.
	if len(c.UsageEstimationTokenizers) > 0 {
		sortedTokenizers := make([]string, len(c.UsageEstimationTokenizers))
		copy(sortedTokenizers, c.UsageEstimationTokenizers)
		sort.Strings(sortedTokenizers)
		data, err := sonic.Marshal(sortedTokenizers)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("usageEstimationTokenizers:"))
		hash.Write(data)
	}

	// Hash RequiredHeaders (sorted for deterministic hashing)
	if len(c.RequiredHeaders) > 0 {
		sortedRequired := make([]string, len(c.RequiredHeaders))
		copy(sortedRequired, c.RequiredHeaders)
		sort.Strings(sortedRequired)
		data, err := sonic.Marshal(sortedRequired)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("requiredHeaders:"))
		hash.Write(data)
	}

	// Hash WhitelistedRoutes (sorted for deterministic hashing)
	if len(c.WhitelistedRoutes) > 0 {
		sortedRoutes := make([]string, len(c.WhitelistedRoutes))
		copy(sortedRoutes, c.WhitelistedRoutes)
		sort.Strings(sortedRoutes)
		data, err := sonic.Marshal(sortedRoutes)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("whitelistedRoutes:"))
		hash.Write(data)
	}

	// Hash HeaderFilterConfig
	if c.HeaderFilterConfig != nil {
		// Hash Allowlist (sorted for deterministic hashing)
		if len(c.HeaderFilterConfig.Allowlist) > 0 {
			sortedAllowlist := make([]string, len(c.HeaderFilterConfig.Allowlist))
			copy(sortedAllowlist, c.HeaderFilterConfig.Allowlist)
			sort.Strings(sortedAllowlist)
			data, err := sonic.Marshal(sortedAllowlist)
			if err != nil {
				return "", err
			}
			hash.Write([]byte("headerFilterConfig.allowlist:"))
			hash.Write(data)
		}
		// Hash Denylist (sorted for deterministic hashing)
		if len(c.HeaderFilterConfig.Denylist) > 0 {
			sortedDenylist := make([]string, len(c.HeaderFilterConfig.Denylist))
			copy(sortedDenylist, c.HeaderFilterConfig.Denylist)
			sort.Strings(sortedDenylist)
			data, err := sonic.Marshal(sortedDenylist)
			if err != nil {
				return "", err
			}
			hash.Write([]byte("headerFilterConfig.denylist:"))
			hash.Write(data)
		}
	}

	if c.MCPExternalClientURL.IsSet() {
		if c.MCPExternalClientURL.IsFromSecret() {
			hash.Write([]byte("externalClientURL:ref:" + c.MCPExternalClientURL.GetRawRef()))
		} else {
			hash.Write([]byte("externalClientURL:val:" + c.MCPExternalClientURL.GetValue()))
		}
	}
	if c.MCPClientMetadataURL.IsSet() {
		if c.MCPClientMetadataURL.IsFromSecret() {
			hash.Write([]byte("clientMetadataURL:ref:" + c.MCPClientMetadataURL.GetRawRef()))
		} else {
			hash.Write([]byte("clientMetadataURL:val:" + c.MCPClientMetadataURL.GetValue()))
		}
	}
	// Only hashed when set to avoid hash churn on existing configs that predate the fields.
	if c.MCPOAuthClientName != "" {
		writeLengthPrefixed(hash, "mcpOAuthClientName:", c.MCPOAuthClientName)
	}
	if c.MCPOAuthClientURI != "" {
		writeLengthPrefixed(hash, "mcpOAuthClientURI:", c.MCPOAuthClientURI)
	}
	if c.MCPOAuthLogoURI != "" {
		writeLengthPrefixed(hash, "mcpOAuthLogoURI:", c.MCPOAuthLogoURI)
	}
	if c.SkillsExternalClientURL != nil {
		if c.SkillsExternalClientURL.IsFromSecret() {
			hash.Write([]byte("skillsExternalClientURL:ref:" + c.SkillsExternalClientURL.GetRawRef()))
		} else {
			hash.Write([]byte("skillsExternalClientURL:val:" + c.SkillsExternalClientURL.GetValue()))
		}
	}

	// Only hashed when set to avoid hash churn on existing configs that predate the field.
	if c.A2AStoreRawRequestResponse {
		hash.Write([]byte("a2aStoreRawRequestResponse:true"))
	}
	if c.A2AExternalClientURL != nil {
		if c.A2AExternalClientURL.IsFromSecret() {
			hash.Write([]byte("a2aExternalClientURL:ref:" + c.A2AExternalClientURL.GetRawRef()))
		} else {
			hash.Write([]byte("a2aExternalClientURL:val:" + c.A2AExternalClientURL.GetValue()))
		}
	}
	// Length-prefixed, so where each value ends is unambiguous: a URL whose path
	// ends in the next field's text must not hash like a shorter URL with that
	// field set. Each is written only when set, so configs without them keep their hash.
	if c.BifrostURL != nil {
		if c.BifrostURL.IsFromSecret() {
			writeLengthPrefixed(hash, "bifrostURL:ref:", c.BifrostURL.GetRawRef())
		} else if v := c.BifrostURL.GetValue(); v != "" {
			writeLengthPrefixed(hash, "bifrostURL:val:", v)
		}
	}
	if c.BifrostMCPAllowWrites != nil {
		writeLengthPrefixed(hash, "bifrostMCPAllowWrites:", strconv.FormatBool(*c.BifrostMCPAllowWrites))
	}

	// Only hash non-default values to avoid legacy config hash churn on upgrade —
	// existing configs carry an empty auth mode and a nil OAuth2 server config.
	if c.MCPServerAuthMode != "" {
		hash.Write([]byte("mcpServerAuthMode:" + string(c.MCPServerAuthMode)))
	}
	// Hash OAuth2ServerConfig field-by-field (not via Marshal) for a stable,
	// deterministic byte stream that does not depend on serializer field order.
	if c.OAuth2ServerConfig != nil {
		oc := c.OAuth2ServerConfig
		if oc.IssuerURL.IsSet() {
			if oc.IssuerURL.IsFromEnv() {
				hash.Write([]byte("oauth2IssuerURL:env:" + oc.IssuerURL.GetRawRef()))
			} else {
				hash.Write([]byte("oauth2IssuerURL:val:" + oc.IssuerURL.GetValue()))
			}
		}
		// Each is hashed only when set, so configs without them keep their hash. The NUL
		// ends the unframed issuer URL, which cannot hold control characters.
		if oc.BrowserBaseURL.IsSet() {
			writeLengthPrefixed(hash, "\x00oauth2BrowserBaseURL:", secretVarHashForm(oc.BrowserBaseURL))
		}
		for _, issuer := range oc.AdditionalIssuerURLs {
			writeLengthPrefixed(hash, "\x00oauth2AdditionalIssuerURL:", secretVarHashForm(issuer))
		}
		hash.Write([]byte("oauth2AuthCodeTTL:" + strconv.Itoa(oc.AuthCodeTTL)))
		hash.Write([]byte("oauth2AccessTokenTTL:" + strconv.Itoa(oc.AccessTokenTTL)))
		// Unset policy fields contribute nothing so rows stored before they were
		// hashed keep their hash; once set, a file edit must win over the DB row.
		for _, uri := range oc.AllowedRedirectURIs {
			hash.Write([]byte("oauth2AllowedRedirectURI:" + uri))
		}
		if oc.DisableVKIdentity {
			hash.Write([]byte("oauth2DisableVKIdentity:true"))
		}
		// Client gateways are only hashed when set, so configs without them keep
		// their existing hash.
		if cc := oc.ClaudeCodeGateway(); cc != nil {
			// The NUL starts the block where no redirect URI can reach: URIs are written
			// unframed (kept for existing hashes) and cannot hold control characters.
			hash.Write([]byte("\x00gateways.claude_code.enabled:" + strconv.FormatBool(cc.Enabled)))
			if cc.ManagedSettings != nil {
				// MarshalSorted sorts map keys at every level, so the bytes are stable.
				settings, err := providerUtils.MarshalSorted(cc.ManagedSettings)
				if err != nil {
					return "", fmt.Errorf("failed to marshal gateways.claude_code.managed_settings: %w", err)
				}
				hash.Write([]byte("gateways.claude_code.managed_settings:"))
				hash.Write(settings)
			}
			if t := cc.Telemetry; t != nil {
				hash.Write([]byte("gateways.claude_code.telemetry.enabled:" + strconv.FormatBool(t.Enabled)))
				// Length-prefixed, so where one value ends is unambiguous: concatenated, a value
				// containing the next field's text hashed like two shorter values.
				for _, d := range t.Destinations {
					writeLengthPrefixed(hash, "gateways.claude_code.telemetry.endpoint:", secretVarHashForm(d.Endpoint))
					names := slices.Sorted(maps.Keys(d.Headers))
					for _, name := range names {
						writeLengthPrefixed(hash, "gateways.claude_code.telemetry.header.name:", name)
						writeLengthPrefixed(hash, "gateways.claude_code.telemetry.header.value:", secretVarHashForm(d.Headers[name]))
					}
				}
				for _, key := range t.DropAttributes {
					writeLengthPrefixed(hash, "gateways.claude_code.telemetry.drop:", key)
				}
			}
		}
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// GenerateClientConfigHashWithToolManager extends GenerateClientConfigHash to also cover
// the mcp.tool_manager_config file section. When tm is nil it returns the same value as
// GenerateClientConfigHash, so it is safe to call unconditionally.
func (c *ClientConfig) GenerateClientConfigHashWithToolManager(tm *schemas.MCPToolManagerConfig) (string, error) {
	base, err := c.GenerateClientConfigHash()
	if err != nil || tm == nil {
		return base, err
	}
	h := sha256.New()
	h.Write([]byte(base))
	h.Write([]byte("toolMgrAgentDepth:" + strconv.Itoa(tm.MaxAgentDepth)))
	h.Write([]byte("toolMgrTimeout:" + strconv.FormatInt(int64(math.Ceil(tm.ToolExecutionTimeout.D().Seconds())), 10)))
	h.Write([]byte("toolMgrCodeMode:" + string(tm.CodeModeBindingLevel)))
	if tm.DisableAutoToolInject {
		h.Write([]byte("toolMgrDisableAutoInject:true"))
	} else {
		h.Write([]byte("toolMgrDisableAutoInject:false"))
	}
	// Only hash a non-default value, so a config written before this field existed keeps
	// producing the same hash on upgrade.
	if tm.CodeModeLimits != nil {
		data, err := sonic.Marshal(tm.CodeModeLimits)
		if err != nil {
			return "", err
		}
		h.Write([]byte("toolMgrCodeModeLimits:"))
		h.Write(data)
	}
	// Same presence rule as mcpOAuthPrivateAllowlist in GenerateClientConfigHash.
	if tm.OAuthPrivateAllowlist != nil {
		data, err := sortedStringsJSON(tm.OAuthPrivateAllowlist)
		if err != nil {
			return "", err
		}
		h.Write([]byte("toolMgrOAuthPrivateAllowlist:"))
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// sortedStringsJSON marshals a sorted copy of values, so a list's hash does
// not depend on the order its entries were written in.
func sortedStringsJSON(values []string) ([]byte, error) {
	sorted := make([]string, len(values))
	copy(sorted, values)
	sort.Strings(sorted)
	return sonic.Marshal(sorted)
}

// Redacted returns a copy of ClientConfig with any env-backed SecretVar fields masked.
func (c *ClientConfig) Redacted() ClientConfig {
	out := *c
	if c.SkillsExternalClientURL != nil && c.SkillsExternalClientURL.IsFromSecret() {
		out.SkillsExternalClientURL = c.SkillsExternalClientURL.Redacted()
	}
	if c.MCPExternalClientURL != nil && c.MCPExternalClientURL.IsFromSecret() {
		out.MCPExternalClientURL = c.MCPExternalClientURL.Redacted()
	}
	if c.MCPClientMetadataURL != nil && c.MCPClientMetadataURL.IsFromSecret() {
		out.MCPClientMetadataURL = c.MCPClientMetadataURL.Redacted()
	}
	if c.A2AExternalClientURL != nil && c.A2AExternalClientURL.IsFromSecret() {
		out.A2AExternalClientURL = c.A2AExternalClientURL.Redacted()
	}
	if c.BifrostURL != nil && c.BifrostURL.IsFromSecret() {
		out.BifrostURL = c.BifrostURL.Redacted()
	}
	out.OAuth2ServerConfig = c.OAuth2ServerConfig.Redacted()
	out.ObjectStorageTags = redactObjectStorageTags(c.ObjectStorageTags)
	return out
}

// redactObjectStorageTags copies tags with env-backed values masked.
func redactObjectStorageTags(in tables.ObjectStorageTags) tables.ObjectStorageTags {
	if in == nil {
		return nil
	}
	out := make(tables.ObjectStorageTags, len(in))
	for table, specs := range in {
		copied := make([]tables.ObjectStorageTagSpec, len(specs))
		for i, spec := range specs {
			copied[i] = spec
			if spec.Value != nil && spec.Value.IsFromSecret() {
				copied[i].Value = spec.Value.Redacted()
			}
		}
		out[table] = copied
	}
	return out
}

// ObjectStorageTagsEqual reports whether two tag configs are the same, comparing env refs rather than their values.
func ObjectStorageTagsEqual(a, b tables.ObjectStorageTags) bool {
	left, errA := objectStorageTagsHashJSON(a)
	right, errB := objectStorageTagsHashJSON(b)
	return errA == nil && errB == nil && string(left) == string(right)
}

// objectStorageTagsHashJSON encodes tags for hashing, using env refs rather than their resolved values.
func objectStorageTagsHashJSON(in tables.ObjectStorageTags) ([]byte, error) {
	type hashedSpec struct {
		Key   string `json:"k"`
		Field string `json:"f,omitempty"`
		Value string `json:"v,omitempty"`
	}
	tableNames := make([]string, 0, len(in))
	for table := range in {
		tableNames = append(tableNames, table)
	}
	sort.Strings(tableNames)
	ordered := make([][]any, 0, len(in))
	for _, table := range tableNames {
		specs := make([]hashedSpec, len(in[table]))
		for i, spec := range in[table] {
			specs[i] = hashedSpec{Key: spec.Key, Field: spec.Field}
			if spec.Value != nil {
				if spec.Value.IsFromSecret() {
					specs[i].Value = "ref:" + spec.Value.GetRawRef()
				} else {
					specs[i].Value = "val:" + spec.Value.GetValue()
				}
			}
		}
		ordered = append(ordered, []any{table, specs})
	}
	return sonic.Marshal(ordered)
}

// ProviderConfig is a provider's configuration: network, concurrency, proxy and the rest of its
// settings. It holds no keys: a provider's keys are rows of their own, and inside Bifrost they
// travel as a separate []schemas.Key, read where they are kept, and passed only where they are
// needed. A format that nests keys inside a provider (config.json) splits them off as it is read.
type ProviderConfig struct {
	NetworkConfig            *schemas.NetworkConfig            `json:"network_config,omitempty"`              // Network-related settings
	ConcurrencyAndBufferSize *schemas.ConcurrencyAndBufferSize `json:"concurrency_and_buffer_size,omitempty"` // Concurrency settings
	ProxyConfig              *schemas.ProxyConfig              `json:"proxy_config,omitempty"`                // Proxy configuration
	SendBackRawRequest       bool                              `json:"send_back_raw_request"`                 // Include raw request in BifrostResponse
	SendBackRawResponse      bool                              `json:"send_back_raw_response"`                // Include raw response in BifrostResponse
	StoreRawRequestResponse  bool                              `json:"store_raw_request_response"`            // Capture raw request/response for internal logging only; strip from API responses returned to clients
	IgnoreProviderCost       bool                              `json:"ignore_provider_cost"`                  // Ignore provider-reported usage.cost and price from Bifrost's catalog
	RawRequestResponseMode   schemas.RawRequestResponseMode    `json:"raw_request_response_mode,omitempty"`   // Which requests the raw toggles apply to: "all" (default) or "errors_only"
	CustomProviderConfig     *schemas.CustomProviderConfig     `json:"custom_provider_config,omitempty"`      // Custom provider configuration
	OpenAIConfig             *schemas.OpenAIConfig             `json:"openai_config,omitempty"`               // OpenAI-specific configuration
	SafeguardsClassifier     *schemas.SafeguardsClassifier     `json:"safeguards_classifier,omitempty"`
	PromptCache              *schemas.PromptCacheConfig        `json:"prompt_cache,omitempty"`         // Prompt-cache breakpoint injection
	InjectedTools            []schemas.InjectedTool            `json:"injected_tools,omitempty"`       // MCP tools injected and auto-executed server side
	Passthrough              *schemas.PassthroughPolicy        `json:"passthrough,omitempty"`          // Routes the HTTP relays may forward
	OnClientDisconnect       *schemas.ClientDisconnectPolicy   `json:"on_client_disconnect,omitempty"` // Whether upstream calls keep running after the client disconnects
	ConfigHash               string                            `json:"config_hash,omitempty"`          // Hash of config.json version, used for change detection
	Status                   string                            `json:"status,omitempty"`               // Model discovery status for keyless providers
	Description              string                            `json:"description,omitempty"`          // Model discovery error message for keyless providers
	Keys                     []schemas.Key                     `json:"keys,omitempty"`                 // Provider keys; used for in-memory provider lookup and alias resolution
}

// Redacted returns a redacted copy of the provider configuration: network and proxy secrets
// masked, every other field carried as is. Keys are redacted on their own by RedactedKeys.
func (p *ProviderConfig) Redacted() *ProviderConfig {
	var redactedNetworkConfig *schemas.NetworkConfig
	if p.NetworkConfig != nil {
		redactedNetworkConfig = p.NetworkConfig.Redacted()
	}
	redactedConfig := ProviderConfig{
		NetworkConfig:            redactedNetworkConfig,
		ConcurrencyAndBufferSize: p.ConcurrencyAndBufferSize,
		SendBackRawRequest:       p.SendBackRawRequest,
		SendBackRawResponse:      p.SendBackRawResponse,
		StoreRawRequestResponse:  p.StoreRawRequestResponse,
		IgnoreProviderCost:       p.IgnoreProviderCost,
		RawRequestResponseMode:   p.RawRequestResponseMode,
		CustomProviderConfig:     p.CustomProviderConfig,
		OpenAIConfig:             p.OpenAIConfig,
		SafeguardsClassifier:     p.SafeguardsClassifier,
		PromptCache:              p.PromptCache,
		InjectedTools:            p.InjectedTools,
		Passthrough:              p.Passthrough,
		OnClientDisconnect:       p.OnClientDisconnect,
		ConfigHash:               p.ConfigHash,
		Status:                   p.Status,
		Description:              p.Description,
	}
	if p.ProxyConfig != nil {
		redactedConfig.ProxyConfig = p.ProxyConfig.Redacted()
	}
	return &redactedConfig
}

// RedactedKey returns a copy of key as the API shows it: identifiers readable, credentials masked,
// Models and BlacklistedModels never nil (an empty JSON array, not null), and Enabled copied rather
// than shared. key itself, which may be shared, is left untouched.
func RedactedKey(key schemas.Key) schemas.Key {
	models := key.Models
	if models == nil {
		models = []string{} // Ensure models is never nil in JSON response
	}
	blacklistedModels := key.BlacklistedModels
	if blacklistedModels == nil {
		blacklistedModels = []string{} // Match models: empty JSON array, not null
	}
	redacted := schemas.Key{
		ID:                key.ID,
		Name:              key.Name,
		Models:            models,
		BlacklistedModels: blacklistedModels,
		Weight:            key.Weight,
		ConfigHash:        key.ConfigHash,
	}
	if key.Enabled != nil {
		enabled := *key.Enabled
		redacted.Enabled = &enabled
	}
	if key.Aliases != nil {
		redacted.Aliases = make(schemas.KeyAliases, len(key.Aliases))
		for name, alias := range key.Aliases {
			redacted.Aliases[name] = alias.Redacted()
		}
	}
	redacted.Value = *key.Value.Redacted()
	// Carried as is: nil is inherit, so it must not be defaulted like the flags below.
	redacted.DisableContentLogging = key.DisableContentLogging
	redacted.ServiceTier = key.ServiceTier
	// Add back use for batch api
	if key.UseForBatchAPI != nil {
		redacted.UseForBatchAPI = key.UseForBatchAPI
	} else {
		redacted.UseForBatchAPI = new(false)
	}
	// Add back use anthropic endpoints
	if key.UseAnthropicEndpoints != nil {
		redacted.UseAnthropicEndpoints = key.UseAnthropicEndpoints
	} else {
		redacted.UseAnthropicEndpoints = new(false)
	}
	// Add back use openai endpoints
	if key.UseOpenAIEndpoints != nil {
		redacted.UseOpenAIEndpoints = key.UseOpenAIEndpoints
	} else {
		redacted.UseOpenAIEndpoints = new(false)
	}

	// Add model discovery status and error
	redacted.Status = key.Status
	redacted.Description = key.Description

	// Redact Azure key config if present
	if key.AzureKeyConfig != nil {
		azureConfig := &schemas.AzureKeyConfig{}
		// The endpoint is a hostname, not a credential: surface it in plaintext.
		azureConfig.Endpoint = *key.AzureKeyConfig.Endpoint.RedactedIfSecret()
		if key.AzureKeyConfig.ClientID != nil {
			azureConfig.ClientID = key.AzureKeyConfig.ClientID.Redacted()
		}
		if key.AzureKeyConfig.ClientSecret != nil {
			azureConfig.ClientSecret = key.AzureKeyConfig.ClientSecret.Redacted()
		}
		if key.AzureKeyConfig.TenantID != nil {
			azureConfig.TenantID = key.AzureKeyConfig.TenantID.Redacted()
		}
		if len(key.AzureKeyConfig.Scopes) > 0 {
			azureConfig.Scopes = key.AzureKeyConfig.Scopes
		}
		azureConfig.UseSpeechEndpoints = key.AzureKeyConfig.UseSpeechEndpoints
		azureConfig.UseVoiceLiveEndpoints = key.AzureKeyConfig.UseVoiceLiveEndpoints
		redacted.AzureKeyConfig = azureConfig
	}

	// Redact Vertex key config if present
	if key.VertexKeyConfig != nil {
		vertexConfig := &schemas.VertexKeyConfig{}
		vertexConfig.ProjectID = *key.VertexKeyConfig.ProjectID.Redacted()
		vertexConfig.ProjectNumber = *key.VertexKeyConfig.ProjectNumber.Redacted()
		// The region is a public identifier, not a credential: surface it in plaintext.
		vertexConfig.Region = *key.VertexKeyConfig.Region.RedactedIfSecret()
		vertexConfig.AuthCredentials = *key.VertexKeyConfig.AuthCredentials.Redacted()
		vertexConfig.ForceSingleRegion = key.VertexKeyConfig.ForceSingleRegion
		vertexConfig.UseSessionRouting = key.VertexKeyConfig.UseSessionRouting
		vertexConfig.UseNativeStructuredOutput = key.VertexKeyConfig.UseNativeStructuredOutput
		vertexConfig.AWSWorkloadIdentity = key.VertexKeyConfig.AWSWorkloadIdentity.Redacted()
		// Add back gcs config
		if key.VertexKeyConfig.BatchGCSConfig != nil {
			vertexConfig.BatchGCSConfig = key.VertexKeyConfig.BatchGCSConfig
		}
		redacted.VertexKeyConfig = vertexConfig
	}

	// Redact Bedrock key config if present
	if key.BedrockKeyConfig != nil {
		bedrockConfig := &schemas.BedrockKeyConfig{}
		bedrockConfig.AccessKey = *key.BedrockKeyConfig.AccessKey.Redacted()
		bedrockConfig.SecretKey = *key.BedrockKeyConfig.SecretKey.Redacted()
		if key.BedrockKeyConfig.SessionToken != nil {
			bedrockConfig.SessionToken = key.BedrockKeyConfig.SessionToken.Redacted()
		}
		// The region is a public identifier, not a credential: surface it in plaintext.
		if key.BedrockKeyConfig.Region != nil {
			bedrockConfig.Region = key.BedrockKeyConfig.Region.RedactedIfSecret()
		}
		if key.BedrockKeyConfig.ARN != nil {
			bedrockConfig.ARN = key.BedrockKeyConfig.ARN.Redacted()
		}
		if key.BedrockKeyConfig.RoleARN != nil {
			bedrockConfig.RoleARN = key.BedrockKeyConfig.RoleARN.Redacted()
		}
		if key.BedrockKeyConfig.ExternalID != nil {
			bedrockConfig.ExternalID = key.BedrockKeyConfig.ExternalID.Redacted()
		}
		if key.BedrockKeyConfig.RoleSessionName != nil {
			bedrockConfig.RoleSessionName = key.BedrockKeyConfig.RoleSessionName.Redacted()
		}
		if key.BedrockKeyConfig.BatchRoleARN != nil {
			bedrockConfig.BatchRoleARN = key.BedrockKeyConfig.BatchRoleARN.Redacted()
		}
		// Preserve literal identifiers, but mask resolved secret references.
		if key.BedrockKeyConfig.ProjectID != nil {
			bedrockConfig.ProjectID = key.BedrockKeyConfig.ProjectID.RedactedIfSecret()
		}
		// Add back s3 config
		if key.BedrockKeyConfig.BatchS3Config != nil {
			bedrockConfig.BatchS3Config = key.BedrockKeyConfig.BatchS3Config
		}
		bedrockConfig.Endpoints = key.BedrockKeyConfig.Endpoints.Redacted()
		redacted.BedrockKeyConfig = bedrockConfig
	}

	// Redact Bedrock Mantle key config if present
	if key.BedrockMantleKeyConfig != nil {
		mantleConfig := &schemas.BedrockMantleKeyConfig{}
		mantleConfig.AccessKey = *key.BedrockMantleKeyConfig.AccessKey.Redacted()
		mantleConfig.SecretKey = *key.BedrockMantleKeyConfig.SecretKey.Redacted()
		if key.BedrockMantleKeyConfig.SessionToken != nil {
			mantleConfig.SessionToken = key.BedrockMantleKeyConfig.SessionToken.Redacted()
		}
		// The region is a public identifier, not a credential: surface it in plaintext.
		if key.BedrockMantleKeyConfig.Region != nil {
			mantleConfig.Region = key.BedrockMantleKeyConfig.Region.RedactedIfSecret()
		}
		if key.BedrockMantleKeyConfig.RoleARN != nil {
			mantleConfig.RoleARN = key.BedrockMantleKeyConfig.RoleARN.Redacted()
		}
		if key.BedrockMantleKeyConfig.ExternalID != nil {
			mantleConfig.ExternalID = key.BedrockMantleKeyConfig.ExternalID.Redacted()
		}
		if key.BedrockMantleKeyConfig.RoleSessionName != nil {
			mantleConfig.RoleSessionName = key.BedrockMantleKeyConfig.RoleSessionName.Redacted()
		}
		// Preserve literal identifiers, but mask resolved secret references.
		if key.BedrockMantleKeyConfig.ProjectID != nil {
			mantleConfig.ProjectID = key.BedrockMantleKeyConfig.ProjectID.RedactedIfSecret()
		}
		mantleConfig.Endpoints = key.BedrockMantleKeyConfig.Endpoints.Redacted()
		redacted.BedrockMantleKeyConfig = mantleConfig
	}

	// Redact SageMaker key config if present
	if key.SageMakerKeyConfig != nil {
		smConfig := &schemas.SageMakerKeyConfig{}
		smConfig.AccessKey = *key.SageMakerKeyConfig.AccessKey.Redacted()
		smConfig.SecretKey = *key.SageMakerKeyConfig.SecretKey.Redacted()
		if key.SageMakerKeyConfig.SessionToken != nil {
			smConfig.SessionToken = key.SageMakerKeyConfig.SessionToken.Redacted()
		}
		if key.SageMakerKeyConfig.Region != nil {
			smConfig.Region = key.SageMakerKeyConfig.Region.RedactedIfSecret()
		}
		if key.SageMakerKeyConfig.RoleARN != nil {
			smConfig.RoleARN = key.SageMakerKeyConfig.RoleARN.Redacted()
		}
		if key.SageMakerKeyConfig.ExternalID != nil {
			smConfig.ExternalID = key.SageMakerKeyConfig.ExternalID.Redacted()
		}
		if key.SageMakerKeyConfig.RoleSessionName != nil {
			smConfig.RoleSessionName = key.SageMakerKeyConfig.RoleSessionName.Redacted()
		}
		smConfig.Endpoints = key.SageMakerKeyConfig.Endpoints.Redacted()
		redacted.SageMakerKeyConfig = smConfig
	}

	if key.VLLMKeyConfig != nil {
		vllmConfig := &schemas.VLLMKeyConfig{
			ModelName: key.VLLMKeyConfig.ModelName,
		}
		// The URL is a service address, not a credential: surface it in plaintext.
		vllmConfig.URL = *key.VLLMKeyConfig.URL.RedactedIfSecret()
		redacted.VLLMKeyConfig = vllmConfig
	}

	if key.ReplicateKeyConfig != nil {
		replicateConfig := &schemas.ReplicateKeyConfig{
			UseDeploymentsEndpoint: key.ReplicateKeyConfig.UseDeploymentsEndpoint,
		}
		redacted.ReplicateKeyConfig = replicateConfig
	}

	if key.OllamaKeyConfig != nil {
		ollamaConfig := &schemas.OllamaKeyConfig{}
		// The URL is a service address, not a credential: surface it in plaintext.
		ollamaConfig.URL = *key.OllamaKeyConfig.URL.RedactedIfSecret()
		redacted.OllamaKeyConfig = ollamaConfig
	}

	if key.SGLKeyConfig != nil {
		sglConfig := &schemas.SGLKeyConfig{}
		// The URL is a service address, not a credential: surface it in plaintext.
		sglConfig.URL = *key.SGLKeyConfig.URL.RedactedIfSecret()
		redacted.SGLKeyConfig = sglConfig
	}

	if key.CloudflareKeyConfig != nil {
		cloudflareConfig := &schemas.CloudflareKeyConfig{}
		// The account ID is an identifier, not a credential: surface it in plaintext.
		cloudflareConfig.AccountID = *key.CloudflareKeyConfig.AccountID.RedactedIfSecret()
		redacted.CloudflareKeyConfig = cloudflareConfig
	}

	if key.CoreWeaveForgeKeyConfig != nil {
		redacted.CoreWeaveForgeKeyConfig = &schemas.CoreWeaveForgeKeyConfig{
			Project: key.CoreWeaveForgeKeyConfig.Project,
		}
	}

	if key.AnthropicKeyConfig != nil {
		// Identifiers readable unless secret-backed; the identity token always masked.
		redacted.AnthropicKeyConfig = key.AnthropicKeyConfig.Redacted()
	}

	// Redact Databricks key config if present
	if key.DatabricksKeyConfig != nil {
		databricksConfig := &schemas.DatabricksKeyConfig{
			APIFormat:          key.DatabricksKeyConfig.APIFormat,
			ForwardGatewayTags: key.DatabricksKeyConfig.ForwardGatewayTags,
			Scopes:             slices.Clone(key.DatabricksKeyConfig.Scopes),
		}
		// The workspace URL is a hostname, not a credential: surface it in
		// plaintext so the UI can round-trip it, mirroring the Azure endpoint.
		databricksConfig.WorkspaceURL = *key.DatabricksKeyConfig.WorkspaceURL.RedactedIfSecret()
		if key.DatabricksKeyConfig.ClientID != nil {
			databricksConfig.ClientID = key.DatabricksKeyConfig.ClientID.Redacted()
		}
		if key.DatabricksKeyConfig.ClientSecret != nil {
			databricksConfig.ClientSecret = key.DatabricksKeyConfig.ClientSecret.Redacted()
		}
		redacted.DatabricksKeyConfig = databricksConfig
	}

	if key.OAuthKeyConfig != nil {
		redacted.OAuthKeyConfig = key.OAuthKeyConfig.Redacted()
	}
	return redacted
}

// RedactedKeys returns RedactedKey of each of keys, in order. It is the key half of what the API
// redacts; ProviderConfig.Redacted is the provider half.
func RedactedKeys(keys []schemas.Key) []schemas.Key {
	redactedKeys := make([]schemas.Key, len(keys))
	for i, key := range keys {
		redactedKeys[i] = RedactedKey(key)
	}
	return redactedKeys
}

// GenerateConfigHash generates a SHA256 hash of the provider configuration.
// This is used to detect changes between config.json and database config.
// Keys are excluded as they are hashed separately.
func (p *ProviderConfig) GenerateConfigHash(providerName string) (string, error) {
	var customProviderConfig []byte
	if p.CustomProviderConfig != nil {
		// RequestPathOverrides is a map, so the encoding must sort keys or the same provider
		// hashes differently between restarts and is reconciled as edited.
		data, err := providerUtils.MarshalSorted(p.CustomProviderConfig)
		if err != nil {
			return "", err
		}
		customProviderConfig = data
	}
	hash, err := p.generateConfigHash(providerName, customProviderConfig)
	if err != nil {
		return "", err
	}
	if p.CustomProviderConfig != nil && len(p.CustomProviderConfig.RequestPathOverrides) >= 2 {
		// Only multi-override encodings changed when overrides were sorted; the marker lets
		// reconciliation tell a sorted-era hash from one written by an older build.
		hash += SortedOverridesConfigHashMarker
	}
	return hash, nil
}

// SortedOverridesConfigHashMarker suffixes the config_hash of a custom provider with two or
// more request_path_overrides once they are hashed in sorted order. A stored hash without it
// on such a provider was written by an older build, whose override order is unknown.
const SortedOverridesConfigHashMarker = ":sorted-overrides"

// LegacyOverrideOrderConfigHash returns the config_hash a provider had on builds that hashed
// request_path_overrides with the unsorted encoder, with its overrides encoded in the given
// order. Reconciliation uses it to recognise a hash stored by such a build; tests use it to
// craft one.
func (p *ProviderConfig) LegacyOverrideOrderConfigHash(providerName string, order []schemas.RequestType) (string, error) {
	var customProviderConfig []byte
	if p.CustomProviderConfig != nil {
		data, err := legacyCustomProviderConfigBytes(p.CustomProviderConfig, order)
		if err != nil {
			return "", err
		}
		customProviderConfig = data
	}
	return p.generateConfigHash(providerName, customProviderConfig)
}

// ConfigHashMatchesLegacyOverrideOrder reports whether storedHash is this provider's hash
// under the unsorted request_path_overrides encoding of older builds, in any override order.
// GenerateConfigHash sorts them, so the first restart on a sorted build sees a mismatch for
// every custom provider with two or more overrides even when config.json is untouched;
// reconciliation calls this before treating that mismatch as a file edit, so keys added
// through the API or dashboard survive the upgrade. It runs only after a direct compare
// failed, never on the request path.
func (p *ProviderConfig) ConfigHashMatchesLegacyOverrideOrder(providerName, storedHash string) (bool, error) {
	if p.CustomProviderConfig == nil || strings.HasSuffix(storedHash, SortedOverridesConfigHashMarker) {
		return false, nil
	}
	return hashMatchesAnyLegacyOrder(p.CustomProviderConfig.RequestPathOverrides, storedHash, func(order []schemas.RequestType) (string, error) {
		return p.LegacyOverrideOrderConfigHash(providerName, order)
	})
}

// ConfigHashLegacyOverrideOrderUnverifiable reports whether storedHash was written by an older
// build with unsorted request_path_overrides (it lacks SortedOverridesConfigHashMarker), yet
// ConfigHashMatchesLegacyOverrideOrder cannot say whether config.json changed because the
// provider has more overrides than maxLegacyMapPermutations. For such a provider a hash
// mismatch does not prove that config.json was edited, so reconciliation must not treat it as
// proof either. Once the sorted hash is stored it carries the marker, so this holds on the
// upgrade boot only and later edits are detected normally.
func (p *ProviderConfig) ConfigHashLegacyOverrideOrderUnverifiable(storedHash string) bool {
	return storedHash != "" && !strings.HasSuffix(storedHash, SortedOverridesConfigHashMarker) &&
		p.CustomProviderConfig != nil &&
		len(p.CustomProviderConfig.RequestPathOverrides) > maxLegacyMapPermutations
}

// legacyCustomProviderConfigBytes rebuilds the bytes the unsorted encoder fed the hasher for
// cfg with its request_path_overrides in the given order. The struct's other fields hold no
// map, so its sorted encoding differs from the legacy one only inside that field.
func legacyCustomProviderConfigBytes(cfg *schemas.CustomProviderConfig, order []schemas.RequestType) ([]byte, error) {
	data, err := providerUtils.MarshalSorted(cfg)
	if err != nil || len(cfg.RequestPathOverrides) == 0 {
		return data, err
	}
	sorted, err := providerUtils.MarshalSorted(cfg.RequestPathOverrides)
	if err != nil {
		return nil, err
	}
	legacy, err := legacyMapBytes(cfg.RequestPathOverrides, order)
	if err != nil {
		return nil, err
	}
	const field = `"request_path_overrides":`
	sortedField := append([]byte(field), sorted...)
	if !bytes.Contains(data, sortedField) {
		return nil, fmt.Errorf("request_path_overrides not found in the encoded custom provider config")
	}
	return bytes.Replace(data, sortedField, append([]byte(field), legacy...), 1), nil
}

// generateConfigHash composes the provider hash; customProviderConfig is the already-encoded
// custom provider config (sorted for current hashes, in a given override order for legacy
// ones) or nil when the provider has none.
func (p *ProviderConfig) generateConfigHash(providerName string, customProviderConfig []byte) (string, error) {
	hash := sha256.New()

	// Hash provider name
	hash.Write([]byte(providerName))

	// Hash NetworkConfig
	if p.NetworkConfig != nil {
		data, err := sonic.Marshal(p.NetworkConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash ConcurrencyAndBufferSize
	if p.ConcurrencyAndBufferSize != nil {
		data, err := sonic.Marshal(p.ConcurrencyAndBufferSize)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash ProxyConfig
	if p.ProxyConfig != nil {
		data, err := sonic.Marshal(p.ProxyConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash CustomProviderConfig (already encoded by the caller)
	if customProviderConfig != nil {
		hash.Write(customProviderConfig)
	}

	// Hash OpenAIConfig
	if p.OpenAIConfig != nil {
		data, err := sonic.Marshal(p.OpenAIConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	if p.SafeguardsClassifier != nil {
		writeLengthPrefixed(hash, "safeguardsClassifier:", p.SafeguardsClassifier.Classifier.QualifiedName())
		writeLengthPrefixed(hash, "safeguardsReviewer:", p.SafeguardsClassifier.Reviewer.QualifiedName())
	}
	// Hash PromptCache
	if p.PromptCache != nil {
		data, err := sonic.Marshal(p.PromptCache)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash InjectedTools
	if len(p.InjectedTools) > 0 {
		data, err := sonic.Marshal(p.InjectedTools)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash Passthrough
	if p.Passthrough != nil {
		data, err := sonic.Marshal(p.Passthrough)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash OnClientDisconnect
	if p.OnClientDisconnect != nil {
		data, err := sonic.Marshal(p.OnClientDisconnect)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash SendBackRawRequest
	if p.SendBackRawRequest {
		hash.Write([]byte("sendBackRawRequest"))
	}

	// Hash SendBackRawResponse
	if p.SendBackRawResponse {
		hash.Write([]byte("sendBackRawResponse"))
	}

	// Hash StoreRawRequestResponse
	if p.StoreRawRequestResponse {
		hash.Write([]byte("storeRawRequestResponse"))
	}

	// Hash IgnoreProviderCost
	if p.IgnoreProviderCost {
		hash.Write([]byte("ignoreProviderCost"))
	}

	// Hash RawRequestResponseMode; "all" hashes like unset so existing hashes stay stable
	if p.RawRequestResponseMode == schemas.RawRequestResponseModeErrorsOnly {
		hash.Write([]byte("rawRequestResponseMode:errors_only"))
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// GenerateKeyHash generates a SHA256 hash for an individual key.
// This is used to detect changes to keys between config.json and database.
// Skips: ID (dynamic UUID), timestamps
func GenerateKeyHash(key schemas.Key) (string, error) {
	var aliases []byte
	if key.Aliases != nil {
		// A map, so the encoding must sort keys or the same key hashes differently between
		// restarts and is reconciled as edited.
		data, err := providerUtils.MarshalSorted(key.Aliases)
		if err != nil {
			return "", err
		}
		aliases = data
	}
	return generateKeyHash(key, aliases)
}

// LegacyAliasOrderKeyHash returns the config_hash a key had on builds that hashed aliases
// with the unsorted encoder, with its aliases encoded in the given order. Reconciliation uses
// it to recognise a hash stored by such a build; tests use it to craft one.
func LegacyAliasOrderKeyHash(key schemas.Key, order []string) (string, error) {
	var aliases []byte
	if key.Aliases != nil {
		data, err := legacyAliasBytes(key.Aliases, order)
		if err != nil {
			return "", err
		}
		aliases = data
	}
	return generateKeyHash(key, aliases)
}

// maxLegacyMapPermutations bounds the upgrade searches in KeyHashMatchesLegacyAliasOrder and
// ProviderConfig.ConfigHashMatchesLegacyOverrideOrder: seven entries is 5040 hashes, a few
// milliseconds once per mismatching row at startup. A row with more entries falls back to
// treating the mismatch as a file edit, which is what every build before the sorted hash did
// at random.
const maxLegacyMapPermutations = 7

// KeyHashMatchesLegacyAliasOrder reports whether storedHash is this key's hash under the
// unsorted alias encoding of older builds, in any alias order. GenerateKeyHash sorts alias
// names, so the first restart on a sorted build sees a mismatch for every key with two or
// more aliases even when config.json is untouched; reconciliation calls this before treating
// that mismatch as a file edit, so API and dashboard edits survive the upgrade. It runs only
// after a direct compare failed, never on the request path.
func KeyHashMatchesLegacyAliasOrder(key schemas.Key, storedHash string) (bool, error) {
	return hashMatchesAnyLegacyOrder(map[string]schemas.AliasConfig(key.Aliases), storedHash, func(order []string) (string, error) {
		return LegacyAliasOrderKeyHash(key, order)
	})
}

// hashMatchesAnyLegacyOrder reports whether legacyHash, called with every ordering of m's
// keys, produces storedHash. It is the search behind the upgrade paths from unsorted map
// encodings; a map with fewer than two entries has a single encoding, so a mismatch there is
// a real change.
func hashMatchesAnyLegacyOrder[K ~string, V any](m map[K]V, storedHash string, legacyHash func(order []K) (string, error)) (bool, error) {
	n := len(m)
	if storedHash == "" || n < 2 || n > maxLegacyMapPermutations {
		return false, nil
	}
	names := make([]K, 0, n)
	for name := range m {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool { return names[i] < names[j] })
	// Heap's algorithm visits every ordering once, swapping one pair per step.
	counters := make([]int, n)
	for i := 0; ; {
		candidate, err := legacyHash(names)
		if err != nil {
			return false, err
		}
		if candidate == storedHash {
			return true, nil
		}
		for i = 0; i < n && counters[i] >= i; i++ {
			counters[i] = 0
		}
		if i >= n {
			return false, nil
		}
		if i%2 == 0 {
			names[0], names[i] = names[i], names[0]
		} else {
			names[counters[i]], names[i] = names[i], names[counters[i]]
		}
		counters[i]++
	}
}

// legacyAliasBytes rebuilds the bytes the unsorted encoder fed the hasher for aliases in the
// given order.
func legacyAliasBytes(aliases schemas.KeyAliases, order []string) ([]byte, error) {
	return legacyMapBytes(map[string]schemas.AliasConfig(aliases), order)
}

// legacyMapBytes rebuilds sonic's default (unsorted) encoding of m with its entries in the
// given order: each quoted key, a colon and the value's own encoding, comma-joined inside
// braces.
func legacyMapBytes[K ~string, V any](m map[K]V, order []K) ([]byte, error) {
	if len(order) != len(m) {
		return nil, fmt.Errorf("order names %d entries, map has %d", len(order), len(m))
	}
	var b bytes.Buffer
	b.WriteByte('{')
	for i, name := range order {
		value, ok := m[name]
		if !ok {
			return nil, fmt.Errorf("%q is not in the map", name)
		}
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := sonic.Marshal(name)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		v, err := sonic.Marshal(value)
		if err != nil {
			return nil, err
		}
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// generateKeyHash composes the key hash; aliases is the already-encoded alias map (sorted for
// current hashes, in a given order for legacy ones) or nil when the key has none.
// oauthKeyConfigHashView returns the copy of an OAuth block that the key hash is computed
// over. Its secret-bearing fields carry their source, as the top-level Value does: a reference
// as "ref:<reference>" and a literal as "val:<value>". Hashing the resolved value instead would
// make an unchanged config.json look edited whenever the environment or vault rotates the
// secret behind it, and reconciliation would then replace the stored key and its edits.
func oauthKeyConfigHashView(cfg *schemas.OAuthKeyConfig) *schemas.OAuthKeyConfig {
	view := *cfg
	source := func(v *schemas.SecretVar) *schemas.SecretVar {
		if v == nil {
			return nil
		}
		if v.IsFromSecret() {
			return &schemas.SecretVar{Val: "ref:" + v.GetRawRef()}
		}
		return &schemas.SecretVar{Val: "val:" + v.Val}
	}
	view.TokenURL = *source(&cfg.TokenURL)
	view.ClientID = source(cfg.ClientID)
	view.ClientSecret = source(cfg.ClientSecret)
	view.PrivateKey = source(cfg.PrivateKey)
	return &view
}

// anthropicKeyConfigHashView is oauthKeyConfigHashView for anthropic_key_config: every field
// hashes by its source, so a rotated env identity token does not read as a config.json edit.
func anthropicKeyConfigHashView(cfg *schemas.AnthropicKeyConfig) *schemas.AnthropicKeyConfig {
	view := &schemas.AnthropicKeyConfig{}
	wif := cfg.WorkloadIdentity
	if wif == nil {
		return view
	}
	source := func(v *schemas.SecretVar) *schemas.SecretVar {
		if v == nil {
			return nil
		}
		if v.IsFromSecret() {
			return &schemas.SecretVar{Val: "ref:" + v.GetRawRef()}
		}
		return &schemas.SecretVar{Val: "val:" + v.Val}
	}
	view.WorkloadIdentity = &schemas.AnthropicWorkloadIdentityConfig{
		FederationRuleID: *source(&wif.FederationRuleID),
		OrganizationID:   *source(&wif.OrganizationID),
		ServiceAccountID: *source(&wif.ServiceAccountID),
		WorkspaceID:      source(wif.WorkspaceID),
	}
	if src := wif.IdentitySource; src != nil {
		view.WorkloadIdentity.IdentitySource = &schemas.IdentitySource{Type: src.Type, Path: source(src.Path), Token: source(src.Token)}
	}
	return view
}

func generateKeyHash(key schemas.Key, aliases []byte) (string, error) {
	hash := sha256.New()
	// Hash Name
	hash.Write([]byte(key.Name))
	// Hash Value (prefix with source type to prevent collisions between ref and literal)
	if key.Value.IsFromSecret() {
		hash.Write([]byte("ref:" + key.Value.GetRawRef()))
	} else {
		hash.Write([]byte("val:" + key.Value.Val))
	}
	// Hash Models (key-level model restrictions)
	if len(key.Models) > 0 {
		sortedModels := make([]string, len(key.Models))
		copy(sortedModels, key.Models)
		sort.Strings(sortedModels)
		data, err := sonic.Marshal(sortedModels)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash BlacklistedModels (key-level deny list)
	if len(key.BlacklistedModels) > 0 {
		sortedBlacklistedModels := make([]string, len(key.BlacklistedModels))
		copy(sortedBlacklistedModels, key.BlacklistedModels)
		sort.Strings(sortedBlacklistedModels)
		data, err := sonic.Marshal(sortedBlacklistedModels)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("blacklistedModels:"))
		hash.Write(data)
	}
	// Hash Weight
	data, err := sonic.Marshal(key.Weight)
	if err != nil {
		return "", err
	}
	hash.Write(data)
	// Hash AzureKeyConfig
	if key.AzureKeyConfig != nil {
		data, err := sonic.Marshal(key.AzureKeyConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash VertexKeyConfig
	if key.VertexKeyConfig != nil {
		data, err := sonic.Marshal(key.VertexKeyConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash BedrockKeyConfig
	if key.BedrockKeyConfig != nil {
		data, err := sonic.Marshal(key.BedrockKeyConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash BedrockMantleKeyConfig
	if key.BedrockMantleKeyConfig != nil {
		data, err := sonic.Marshal(key.BedrockMantleKeyConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash SageMakerKeyConfig
	if key.SageMakerKeyConfig != nil {
		data, err := sonic.Marshal(key.SageMakerKeyConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash Aliases (encoded by the caller, see GenerateKeyHash).
	if aliases != nil {
		hash.Write(aliases)
	}
	// Hash VLLMKeyConfig
	if key.VLLMKeyConfig != nil {
		data, err := sonic.Marshal(key.VLLMKeyConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash ReplicateKeyConfig
	if key.ReplicateKeyConfig != nil {
		data, err := sonic.Marshal(key.ReplicateKeyConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash OllamaKeyConfig
	if key.OllamaKeyConfig != nil {
		data, err := sonic.Marshal(key.OllamaKeyConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash SGLKeyConfig
	if key.SGLKeyConfig != nil {
		data, err := sonic.Marshal(key.SGLKeyConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash CloudflareKeyConfig
	if key.CloudflareKeyConfig != nil {
		data, err := sonic.Marshal(key.CloudflareKeyConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash CoreWeaveForgeKeyConfig
	if key.CoreWeaveForgeKeyConfig != nil && key.CoreWeaveForgeKeyConfig.Project != "" {
		data, err := sonic.Marshal(key.CoreWeaveForgeKeyConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash AnthropicKeyConfig by source, as OAuthKeyConfig below.
	if key.AnthropicKeyConfig != nil {
		data, err := providerUtils.MarshalSorted(anthropicKeyConfigHashView(key.AnthropicKeyConfig))
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash DatabricksKeyConfig
	if key.DatabricksKeyConfig != nil {
		data, err := sonic.Marshal(key.DatabricksKeyConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash OAuthKeyConfig. extra_params is a map, so the encoding must sort keys or the same
	// key hashes differently between restarts and reconciliation replaces dashboard edits.
	if key.OAuthKeyConfig != nil {
		data, err := providerUtils.MarshalSorted(oauthKeyConfigHashView(key.OAuthKeyConfig))
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash Enabled (nil = false, only true produces different hash)
	if key.Enabled != nil && *key.Enabled {
		hash.Write([]byte("enabled:true"))
	}
	// Hash DisableContentLogging only when the key says something, so every key that predates the
	// field keeps the hash it already has and config sync sees no drift on upgrade.
	if key.DisableContentLogging != nil {
		if *key.DisableContentLogging {
			hash.Write([]byte("disableContentLogging:true"))
		} else {
			hash.Write([]byte("disableContentLogging:false"))
		}
	}
	// Hash UseForBatchAPI (nil = default false for new keys)
	useForBatchAPI := false
	if key.UseForBatchAPI != nil {
		useForBatchAPI = *key.UseForBatchAPI
	}
	if useForBatchAPI {
		hash.Write([]byte("useForBatchAPI:true"))
	}
	// Hash UseAnthropicEndpoints (nil = default false for new keys)
	useAnthropicEndpoints := false
	if key.UseAnthropicEndpoints != nil {
		useAnthropicEndpoints = *key.UseAnthropicEndpoints
	}
	if useAnthropicEndpoints {
		hash.Write([]byte("useAnthropicEndpoints:true"))
	}
	if key.ServiceTier != nil {
		hash.Write([]byte("serviceTier:" + string(*key.ServiceTier)))
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// VirtualKeyHashInput represents the fields used for virtual key hash generation.
// This struct is used to create a consistent hash from TableVirtualKey,
// excluding dynamic fields like ID, timestamps, and relationship objects.
type VirtualKeyHashInput struct {
	Name        string
	Description string
	IsActive    bool
	OwnerType   *string
	OwnerID     *string
	RateLimitID *string
	// ProviderConfigs and MCPConfigs are hashed separately as they contain nested data
	ProviderConfigs []VirtualKeyProviderConfigHashInput
	MCPConfigs      []VirtualKeyMCPConfigHashInput
}

// VirtualKeyProviderConfigHashInput represents provider config fields for hashing
type VirtualKeyProviderConfigHashInput struct {
	Provider          string
	Weight            *float64
	AllowedModels     []string
	BlacklistedModels []string
	AllowAllKeys      bool
	RateLimitID       *string
	KeyIDs            []string // Only key IDs, not full key objects
}

// VirtualKeyMCPConfigHashInput represents MCP config fields for hashing
type VirtualKeyMCPConfigHashInput struct {
	MCPClientID    uint
	ToolsToExecute []string
}

// GenerateVirtualKeyHash generates a SHA256 hash for a virtual key.
// This is used to detect changes to virtual keys between config.json and database.
// Skips: ID (primary key), CreatedAt, UpdatedAt, and relationship objects (Team, Customer, Budget, RateLimit)
func GenerateVirtualKeyHash(vk tables.TableVirtualKey) (string, error) {
	hash := sha256.New()
	// Hash Name
	hash.Write([]byte(vk.Name))
	// Hash Description
	hash.Write([]byte(vk.Description))
	// Hash the resolved value so that secret rotation (vault/env change) is
	// detected as a config change and triggers a re-sync.
	hash.Write([]byte(vk.Value.GetValue()))
	// Hash IsActive (nil treated as DB default true)
	if vk.IsActiveValue() {
		hash.Write([]byte("isActive:true"))
	} else {
		hash.Write([]byte("isActive:false"))
	}
	// Hash AllowAllProviders so a config.json flip triggers re-sync
	if vk.AllowAllProviders {
		hash.Write([]byte("allowAllProviders:true"))
	} else {
		hash.Write([]byte("allowAllProviders:false"))
	}
	// Hash DisableContentLogging only when the key says something. Nil is inherit, and writing
	// nothing for it keeps every key that predates the column on the hash it already has, so
	// config sync sees no drift on upgrade (the unconditional AllowAllProviders write above is
	// what forced a backfill migration).
	if vk.DisableContentLogging != nil {
		if *vk.DisableContentLogging {
			hash.Write([]byte("disableContentLogging:true"))
		} else {
			hash.Write([]byte("disableContentLogging:false"))
		}
	}
	// Hash Metadata only when the key has some, so every key that predates the column keeps its
	// hash. Written as JSON-encoded [key, value] pairs in key order, so map iteration order cannot
	// move the hash and no key/value boundary is ambiguous.
	if len(vk.Metadata) > 0 {
		pairs := make([][2]string, 0, len(vk.Metadata))
		for k, v := range vk.Metadata {
			pairs = append(pairs, [2]string{k, v})
		}
		sort.Slice(pairs, func(i, j int) bool { return pairs[i][0] < pairs[j][0] })
		data, err := sonic.Marshal(pairs)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("metadata:"))
		hash.Write(data)
	}
	// Hash relay access only when the key declares it, so every key that predates relays keeps its
	// hash, and by what it grants: whole relays hash as relay_grants did before routes existed.
	if configs := vk.DeclaredRelayConfigs(); configs != nil {
		prefix := "relayConfigs:"
		entries, wholeRelays := RelayAccessHashEntries(configs)
		if wholeRelays {
			prefix = "relayGrants:"
		}
		hash.Write([]byte(prefix + strings.Join(entries, ",")))
	}
	// Hash ExpiresAt only when set, so rows created before expiry existed keep their hash
	if vk.ExpiresAt != nil {
		hash.Write([]byte("expiresAt:" + vk.ExpiresAt.UTC().Format(time.RFC3339Nano)))
	}
	// Hash DeleteAfterExpire only when set, for the same reason
	if vk.DeleteAfterExpire != nil {
		hash.Write([]byte(fmt.Sprintf("deleteAfterExpire:%t", *vk.DeleteAfterExpire)))
	}
	// Hash the owner. Team, customer and business unit owners write what their old owner columns
	// wrote, so a key's hash does not change with the move to the owner pair.
	if vk.OwnerType != nil && vk.OwnerID != nil {
		switch *vk.OwnerType {
		case tables.EntityTypeTeam:
			hash.Write([]byte("teamID:" + *vk.OwnerID))
		case tables.EntityTypeCustomer:
			hash.Write([]byte("customerID:" + *vk.OwnerID))
		case "business_unit":
			hash.Write([]byte("businessUnitID:" + *vk.OwnerID))
		default:
			hash.Write([]byte("owner:" + *vk.OwnerType + ":" + *vk.OwnerID))
		}
	}
	// Hash RateLimitID
	if vk.RateLimitID != nil {
		hash.Write([]byte("rateLimitID:" + *vk.RateLimitID))
	}
	// Hash ProviderConfigs
	if len(vk.ProviderConfigs) > 0 {
		// Copy and sort provider configs for deterministic hashing
		sortedProviderConfigs := make([]tables.TableVirtualKeyProviderConfig, len(vk.ProviderConfigs))
		copy(sortedProviderConfigs, vk.ProviderConfigs)
		sort.Slice(sortedProviderConfigs, func(i, j int) bool {
			if sortedProviderConfigs[i].Provider != sortedProviderConfigs[j].Provider {
				return sortedProviderConfigs[i].Provider < sortedProviderConfigs[j].Provider
			}
			ri, rj := "", ""
			if sortedProviderConfigs[i].RateLimitID != nil {
				ri = *sortedProviderConfigs[i].RateLimitID
			}
			if sortedProviderConfigs[j].RateLimitID != nil {
				rj = *sortedProviderConfigs[j].RateLimitID
			}
			if ri != rj {
				return ri < rj
			}
			wi, wj := sortedProviderConfigs[i].Weight, sortedProviderConfigs[j].Weight
			if (wi == nil) != (wj == nil) {
				return wi == nil
			}
			if wi != nil && wj != nil && *wi != *wj {
				return *wi < *wj
			}
			return false
		})
		// Filter out provider configs that are not available
		providerConfigsForHash := make([]VirtualKeyProviderConfigHashInput, len(sortedProviderConfigs))
		for i, pc := range sortedProviderConfigs {
			// Sort key IDs for deterministic hashing
			keyIDs := make([]string, len(pc.Keys))
			for j, k := range pc.Keys {
				keyIDs[j] = k.KeyID
			}
			sort.Strings(keyIDs)

			// Sort allowed models for deterministic hashing
			sortedAllowedModels := make([]string, len(pc.AllowedModels))
			copy(sortedAllowedModels, pc.AllowedModels)
			sort.Strings(sortedAllowedModels)

			// Sort blacklisted models for deterministic hashing
			sortedBlacklistedModels := make([]string, len(pc.BlacklistedModels))
			copy(sortedBlacklistedModels, pc.BlacklistedModels)
			sort.Strings(sortedBlacklistedModels)
			providerConfigsForHash[i] = VirtualKeyProviderConfigHashInput{
				Provider:          pc.Provider,
				Weight:            pc.Weight,
				AllowedModels:     sortedAllowedModels,
				BlacklistedModels: sortedBlacklistedModels,
				AllowAllKeys:      pc.AllowAllKeys,
				RateLimitID:       pc.RateLimitID,
				KeyIDs:            keyIDs,
			}
		}
		data, err := sonic.Marshal(providerConfigsForHash)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	// Hash MCPConfigs
	if len(vk.MCPConfigs) > 0 {
		// Copy and sort MCP configs for deterministic hashing
		sortedMCPConfigs := make([]tables.TableVirtualKeyMCPConfig, len(vk.MCPConfigs))
		copy(sortedMCPConfigs, vk.MCPConfigs)
		sort.Slice(sortedMCPConfigs, func(i, j int) bool {
			return sortedMCPConfigs[i].MCPClientID < sortedMCPConfigs[j].MCPClientID
		})

		mcpConfigsForHash := make([]VirtualKeyMCPConfigHashInput, len(sortedMCPConfigs))
		for i, mc := range sortedMCPConfigs {
			// Sort tools for deterministic hashing
			sortedTools := make([]string, len(mc.ToolsToExecute))
			copy(sortedTools, mc.ToolsToExecute)
			sort.Strings(sortedTools)

			mcpConfigsForHash[i] = VirtualKeyMCPConfigHashInput{
				MCPClientID:    mc.MCPClientID,
				ToolsToExecute: sortedTools,
			}
		}
		data, err := sonic.Marshal(mcpConfigsForHash)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// GenerateBudgetHash generates a SHA256 hash for a budget.
// This is used to detect changes to budgets between config.json and database.
// Skips: LastReset, CurrentUsage, CreatedAt, UpdatedAt (dynamic fields)
func GenerateBudgetHash(b tables.TableBudget) (string, error) {
	hash := sha256.New()

	// Hash ID
	hash.Write([]byte(b.ID))

	// Hash MaxLimit
	data, err := sonic.Marshal(b.MaxLimit)
	if err != nil {
		return "", err
	}
	hash.Write(data)

	// Hash ResetDuration
	hash.Write([]byte(b.ResetDuration))

	// Hash the quarter definition, without which a quarter-start edit in
	// config.json is invisible to change detection and never reaches the database.
	//
	// Read the effective month rather than ResetConfigJSON: this function compares
	// a budget parsed from config.json against one read from the database, and only
	// the latter has the blob populated, since BeforeSave has not run on the former.
	// Hashing the blob would make the two disagree on every comparison and resync
	// forever. Gating on the duration keeps every non-quarterly budget's digest
	// byte-identical, so upgrading does not look like a config change.
	if tables.IsQuarterlyDuration(b.ResetDuration) {
		hash.Write([]byte(strconv.Itoa(int(b.QuarterStartMonth()))))
	}

	// The owner config.json names, only when set, so a budget without one keeps its earlier hash.
	if b.OwnerType != nil && b.OwnerID != nil && *b.OwnerType != "" {
		hash.Write([]byte("owner:" + *b.OwnerType + ":" + *b.OwnerID))
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// GenerateRateLimitHash generates a SHA256 hash for a rate limit.
// This is used to detect changes to rate limits between config.json and database.
// Skips: CurrentUsage, LastReset, CreatedAt, UpdatedAt (dynamic fields)
func GenerateRateLimitHash(rl tables.TableRateLimit) (string, error) {
	hash := sha256.New()

	// Hash ID
	hash.Write([]byte(rl.ID))

	// Hash TokenMaxLimit
	if rl.TokenMaxLimit != nil {
		data, err := sonic.Marshal(*rl.TokenMaxLimit)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash TokenResetDuration
	if rl.TokenResetDuration != nil {
		hash.Write([]byte(*rl.TokenResetDuration))
	}

	// Hash RequestMaxLimit
	if rl.RequestMaxLimit != nil {
		data, err := sonic.Marshal(*rl.RequestMaxLimit)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash RequestResetDuration
	if rl.RequestResetDuration != nil {
		hash.Write([]byte(*rl.RequestResetDuration))
	}

	// Hash ExcludeCachedReadTokens only when set, under its own tag, so a limit
	// that leaves it off keeps the hash it had before the flag existed.
	if rl.ExcludeCachedReadTokens {
		hash.Write([]byte("exclude_cached_read_tokens:true"))
	}

	// The owner config.json names, only when set, so a limit without one keeps its earlier hash.
	if rl.OwnerType != nil && rl.OwnerID != nil && *rl.OwnerType != "" {
		hash.Write([]byte("owner:" + *rl.OwnerType + ":" + *rl.OwnerID))
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// generateRetiredCustomerHash hashes a row of the retired customer table the way config.json sync did
// before customers became entity records, for the migrations that rehash those rows and for telling a
// row stored under it from a changed one.
func generateRetiredCustomerHash(c retiredCustomerConfig) (string, error) {
	hash := sha256.New()

	// Hash ID
	hash.Write([]byte(c.ID))

	// Hash Name
	hash.Write([]byte(c.Name))

	// Collect budget IDs from both sources so config-file context (BudgetID) and
	// DB context (Budgets) produce the same hash for the same logical state.
	seen := make(map[string]bool, len(c.Budgets)+1)
	if c.BudgetID != nil {
		seen[*c.BudgetID] = true
	}
	for _, b := range c.Budgets {
		seen[b.ID] = true
	}
	budgetIDs := make([]string, 0, len(seen))
	for id := range seen {
		budgetIDs = append(budgetIDs, id)
	}
	sort.Strings(budgetIDs)
	for _, id := range budgetIDs {
		hash.Write([]byte("budgetID:" + id))
	}

	// Only when set, so a customer declaring none keeps the hash it had before the field existed.
	if c.AccessProfile != "" {
		hash.Write([]byte("accessProfile:" + c.AccessProfile))
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// generateRetiredTeamHash hashes a row of the retired team table the way config.json sync did before
// teams became entity records, for the migrations that rehash those rows.
func generateRetiredTeamHash(t retiredTeamConfig) (string, error) {
	hash := sha256.New()

	// Hash ID
	hash.Write([]byte(t.ID))

	// Hash Name
	hash.Write([]byte(t.Name))

	// Hash CustomerID
	if t.CustomerID != nil {
		hash.Write([]byte("customerID:" + *t.CustomerID))
	}

	// Hash sorted budget IDs — team now owns multiple budgets; slice order must not
	// affect the hash, otherwise config-sync would flip the hash on every reload.
	if len(t.Budgets) > 0 {
		ids := make([]string, len(t.Budgets))
		for i, b := range t.Budgets {
			ids[i] = b.ID
		}
		sort.Strings(ids)
		hash.Write([]byte("budgetIDs:"))
		for i, id := range ids {
			if i > 0 {
				hash.Write([]byte{','})
			}
			hash.Write([]byte(id))
		}
	}

	// Hash Profile - use Profile if set, else marshal ParsedProfile
	// (Profile has json:"-" so when loading from JSON, only ParsedProfile is populated)
	// Use encoding/json for consistency with BeforeSave hook serialization
	if t.Profile != nil {
		hash.Write([]byte("profile:" + *t.Profile))
	} else if t.ParsedProfile != nil {
		data, err := json.Marshal(t.ParsedProfile)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("profile:" + string(data)))
	}

	// Hash Config - use Config if set, else marshal ParsedConfig
	// Use encoding/json for consistency with BeforeSave hook serialization
	if t.Config != nil {
		hash.Write([]byte("config:" + *t.Config))
	} else if t.ParsedConfig != nil {
		data, err := json.Marshal(t.ParsedConfig)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("config:" + string(data)))
	}

	// Hash Claims - use Claims if set, else marshal ParsedClaims
	// Use encoding/json for consistency with BeforeSave hook serialization
	if t.Claims != nil {
		hash.Write([]byte("claims:" + *t.Claims))
	} else if t.ParsedClaims != nil {
		data, err := json.Marshal(t.ParsedClaims)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("claims:" + string(data)))
	}

	// Only when set, so a team declaring none keeps the hash it had before the field existed.
	if t.AccessProfile != "" {
		hash.Write([]byte("accessProfile:" + t.AccessProfile))
	}
	// Hash DisableContentLogging only when the team says something, so every team that predates
	// the column keeps the hash it already has and config sync sees no drift on upgrade.
	if t.DisableContentLogging != nil {
		if *t.DisableContentLogging {
			hash.Write([]byte("disableContentLogging:true"))
		} else {
			hash.Write([]byte("disableContentLogging:false"))
		}
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// RetiredEntityHashes returns the hashes config.json sync stored a team or customer under before it was
// an entity record, nil for any other type. Those hashes covered the budgets the entry declared, and
// for some stored rows also the listed budgets it owned, so both are returned.
func RetiredEntityHashes(e EntityConfig, listedBudgetIDs []string) ([]string, error) {
	hash := func(budgets []tables.TableBudget) (string, error) {
		if e.Type == tables.EntityTypeCustomer {
			return generateRetiredCustomerHash(retiredCustomerConfig{ID: e.ID, Name: e.Name, Budgets: budgets, AccessProfile: e.AccessProfile})
		}
		team := retiredTeamConfig{ID: e.ID, Name: e.Name, Budgets: budgets, Profile: e.Profile, ParsedProfile: e.ParsedProfile, Config: e.Config, ParsedConfig: e.ParsedConfig,
			Claims: e.Claims, ParsedClaims: e.ParsedClaims, AccessProfile: e.AccessProfile, DisableContentLogging: e.DisableContentLogging}
		for _, p := range e.Parents {
			if p.Type == tables.EntityTypeCustomer && p.Primary {
				team.CustomerID = new(p.ID)
			}
		}
		return generateRetiredTeamHash(team)
	}
	if e.Type != tables.EntityTypeTeam && e.Type != tables.EntityTypeCustomer {
		return nil, nil
	}
	declared, err := hash(e.Budgets)
	if err != nil {
		return nil, err
	}
	all := slices.Clone(e.Budgets)
	for _, id := range listedBudgetIDs {
		all = append(all, tables.TableBudget{ID: id})
	}
	withListed, err := hash(all)
	return []string{declared, withListed}, err
}

// GenerateEntityHash hashes everything a config.json record declares, so the merge can tell a changed
// declaration from an unchanged one. Budgets and parents are hashed in a fixed order, so reordering
// them in the file is not a change; usage and timestamps are not hashed.
func GenerateEntityHash(e EntityConfig) (string, error) {
	hash := sha256.New()
	writeHashField(hash, "type", e.Type)
	writeHashField(hash, "id", e.ID)
	writeHashField(hash, "name", e.Name)
	writeHashField(hash, "source_id", derefStr(e.SourceID))
	parents := make([]string, 0, len(e.Parents))
	for _, p := range e.Parents {
		parents = append(parents, p.Type+":"+p.ID+":"+strconv.FormatBool(p.Primary))
	}
	sort.Strings(parents)
	for _, p := range parents {
		writeHashField(hash, "parent", p)
	}
	budgets := append([]tables.TableBudget(nil), e.Budgets...)
	sort.Slice(budgets, func(i, j int) bool { return budgets[i].ID < budgets[j].ID })
	for _, b := range budgets {
		budgetHash, err := GenerateBudgetHash(b)
		if err != nil {
			return "", err
		}
		writeHashField(hash, "budget", b.ID+":"+budgetHash)
	}
	writeHashField(hash, "rate_limit_id", derefStr(e.RateLimitID))
	if e.RateLimit != nil {
		rateLimitHash, err := GenerateRateLimitHash(*e.RateLimit)
		if err != nil {
			return "", err
		}
		writeHashField(hash, "rate_limit", e.RateLimit.ID+":"+rateLimitHash)
	}
	writeHashField(hash, "calendar_aligned", strconv.FormatBool(e.CalendarAligned))
	if e.DisableContentLogging != nil {
		writeHashField(hash, "disable_content_logging", strconv.FormatBool(*e.DisableContentLogging))
	}
	for _, field := range []struct {
		name   string
		raw    *string
		parsed map[string]any
	}{{"profile", e.Profile, e.ParsedProfile}, {"config", e.Config, e.ParsedConfig}, {"claims", e.Claims, e.ParsedClaims}} {
		switch {
		case field.raw != nil:
			writeHashField(hash, field.name, *field.raw)
		case field.parsed != nil:
			// encoding/json, as the record's BeforeSave serializes it.
			data, err := json.Marshal(field.parsed)
			if err != nil {
				return "", err
			}
			writeHashField(hash, field.name, string(data))
		}
	}
	writeHashField(hash, "access_profile", e.AccessProfile)
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// GenerateEntityTypeHash hashes what config.json declares for an entity type.
func GenerateEntityTypeHash(t EntityTypeConfig) (string, error) {
	hash := sha256.New()
	writeHashField(hash, "slug", t.Slug)
	writeHashField(hash, "name", t.Name)
	writeHashField(hash, "icon", t.Icon)
	writeHashField(hash, "attachment", t.Attachment)
	members := append([]string(nil), t.MemberTypes...)
	sort.Strings(members)
	for _, m := range members {
		writeHashField(hash, "member_type", m)
	}
	if t.DisplayOrder != nil {
		writeHashField(hash, "display_order", strconv.Itoa(*t.DisplayOrder))
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// GenerateModelConfigHash generates a SHA256 hash for a model config.
// This is used to detect changes to model configs between config.json and database.
// Skips: CreatedAt, UpdatedAt, and relationship objects (dynamic fields)
func GenerateModelConfigHash(m tables.TableModelConfig) (string, error) {
	// Normalize an empty scope to "global" so a config.json entry that omits scope
	// hashes identically to the defaulted DB row.
	scope := m.Scope
	if scope == "" {
		scope = tables.ModelConfigScopeGlobal
	}
	hash := sha256.New()
	writeHashField(hash, "id", m.ID)
	writeHashField(hash, "model_name", m.ModelName)
	writeHashField(hash, "provider", derefStr(m.Provider))
	writeHashField(hash, "scope", scope)
	writeHashField(hash, "scope_id", derefStr(m.ScopeID))
	writeHashField(hash, "budget_id", derefStr(m.BudgetID))
	writeHashField(hash, "rate_limit_id", derefStr(m.RateLimitID))
	sortedBudgetIDs := append([]string(nil), m.BudgetIDs...)
	sort.Strings(sortedBudgetIDs)
	for _, id := range sortedBudgetIDs {
		writeHashField(hash, "budget_ids", id)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// GenerateProviderGovernanceHash generates a SHA256 hash for provider-governance
// bindings only (provider name + budget/rate-limit references).
// It intentionally excludes provider runtime/config fields and keys.
func GenerateProviderGovernanceHash(p tables.TableProvider) (string, error) {
	hash := sha256.New()
	writeHashField(hash, "name", p.Name)
	writeHashField(hash, "budget_id", derefStr(p.BudgetID))
	writeHashField(hash, "rate_limit_id", derefStr(p.RateLimitID))
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// GenerateComplexityAnalyzerConfigHashes returns stable section hashes for
// config.json-sourced analyzer config.
func GenerateComplexityAnalyzerConfigHashes(config *ComplexityAnalyzerConfig) (ComplexityAnalyzerConfigHashes, error) {
	if config == nil {
		return ComplexityAnalyzerConfigHashes{}, fmt.Errorf("complexity analyzer config is nil")
	}

	normalized := config.Normalized()
	normalized.ConfigHashes = ComplexityAnalyzerConfigHashes{}
	if err := normalized.Validate(); err != nil {
		return ComplexityAnalyzerConfigHashes{}, err
	}

	simpleHash, err := hashComplexityValue(normalized.Keywords.SimpleKeywords)
	if err != nil {
		return ComplexityAnalyzerConfigHashes{}, fmt.Errorf("failed to hash simple keywords: %w", err)
	}
	mediumHash, err := hashComplexityValue(normalized.Keywords.MediumKeywords)
	if err != nil {
		return ComplexityAnalyzerConfigHashes{}, fmt.Errorf("failed to hash medium keywords: %w", err)
	}
	complexHash, err := hashComplexityValue(normalized.Keywords.ComplexKeywords)
	if err != nil {
		return ComplexityAnalyzerConfigHashes{}, fmt.Errorf("failed to hash complex keywords: %w", err)
	}

	hashes := ComplexityAnalyzerConfigHashes{
		SimpleKeywords:  simpleHash,
		MediumKeywords:  mediumHash,
		ComplexKeywords: complexHash,
	}

	if normalized.Semantic != nil {
		settingsHash, err := hashComplexityValue(normalized.Semantic)
		if err != nil {
			return ComplexityAnalyzerConfigHashes{}, fmt.Errorf("failed to hash semantic settings: %w", err)
		}
		hashes.SemanticSettings = settingsHash
	}

	if config.Classifier != "" {
		settingsHash, err := hashComplexityValue(normalized.Classifier)
		if err != nil {
			return ComplexityAnalyzerConfigHashes{}, fmt.Errorf("failed to hash classifier settings: %w", err)
		}
		hashes.ClassifierSettings = settingsHash
	}

	if normalized.Decision != nil {
		settingsHash, err := hashComplexityValue(normalized.Decision)
		if err != nil {
			return ComplexityAnalyzerConfigHashes{}, fmt.Errorf("failed to hash decision settings: %w", err)
		}
		hashes.DecisionSettings = settingsHash
	}

	if normalized.LLM != nil {
		settingsHash, err := hashComplexityValue(normalized.LLM)
		if err != nil {
			return ComplexityAnalyzerConfigHashes{}, fmt.Errorf("failed to hash llm settings: %w", err)
		}
		hashes.LLMSettings = settingsHash
	}

	if normalized.Session != nil {
		settingsHash, err := hashComplexityValue(normalized.Session)
		if err != nil {
			return ComplexityAnalyzerConfigHashes{}, fmt.Errorf("failed to hash session settings: %w", err)
		}
		hashes.SessionSettings = settingsHash
	}

	if normalized.Suggestions != nil {
		settingsHash, err := hashComplexityValue(normalized.Suggestions)
		if err != nil {
			return ComplexityAnalyzerConfigHashes{}, fmt.Errorf("failed to hash suggestions settings: %w", err)
		}
		hashes.SuggestionsSettings = settingsHash
	}

	return hashes, nil
}

// legacyMediumKeywordsHashFromSectionHashes combines legacy code and technical hashes into the canonical medium hash.
func legacyMediumKeywordsHashFromSectionHashes(codeHash, technicalHash string) (string, error) {
	if codeHash == "" && technicalHash == "" {
		return "", nil
	}
	return hashComplexityValue(struct {
		CodeKeywords      string `json:"code_keywords"`
		TechnicalKeywords string `json:"technical_keywords"`
	}{
		CodeKeywords:      codeHash,
		TechnicalKeywords: technicalHash,
	})
}

// hashComplexityValue returns a stable hash for one complexity configuration section.
func hashComplexityValue(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// writeHashField writes a field identifier and a length-prefixed value so the
// resulting byte stream is unambiguous and cannot collide via concatenation.
func writeHashField(hash hash.Hash, fieldID, value string) {
	hash.Write([]byte(fieldID))
	hash.Write([]byte(":"))
	hash.Write([]byte(strconv.Itoa(len(value))))
	hash.Write([]byte(":"))
	hash.Write([]byte(value))
	hash.Write([]byte(";"))
}

// GenerateRoutingRuleHash generates a SHA256 hash for a routing rule.
// This is used to detect changes to routing rules between config.json and database.
// routingTargetHashPayload is a canonical struct for hashing a routing target.
// Used to ensure deterministic hashes regardless of slice order.
// Fields use plain string (not *string) so nil and "" both marshal to "" and produce the same hash.
type routingTargetHashPayload struct {
	Provider string  `json:"provider"`
	Model    string  `json:"model"`
	KeyID    string  `json:"key_id"`
	Weight   float64 `json:"weight"`
	// TTFTTimeoutMs is omitted when unset so targets without it keep their hash.
	TTFTTimeoutMs int `json:"ttft_timeout_ms,omitempty"`
}

// derefStr returns the dereferenced value of s, or "" if s is nil.
func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// derefInt returns the dereferenced value of n, or 0 if n is nil.
func derefInt(n *int) int {
	if n == nil {
		return 0
	}
	return *n
}

// Skips: CreatedAt, UpdatedAt (dynamic fields)
func GenerateRoutingRuleHash(r tables.TableRoutingRule) (string, error) {
	hash := sha256.New()

	// Hash ID
	hash.Write([]byte(r.ID))

	// Hash Name
	hash.Write([]byte(r.Name))

	// Hash Description
	hash.Write([]byte(r.Description))

	// Hash Enabled (nil treated as DB default true)
	if r.EnabledValue() {
		hash.Write([]byte("enabled:true"))
	} else {
		hash.Write([]byte("enabled:false"))
	}

	// Hash CelExpression
	hash.Write([]byte(r.CelExpression))

	// Hash Targets: sort by canonical marshaled payload for determinism, then hash each target as a single blob
	targets := make([]tables.TableRoutingTarget, len(r.Targets))
	copy(targets, r.Targets)
	sort.Slice(targets, func(i, j int) bool {
		pi := routingTargetHashPayload{Provider: derefStr(targets[i].Provider), Model: derefStr(targets[i].Model), KeyID: derefStr(targets[i].KeyID), Weight: targets[i].Weight, TTFTTimeoutMs: derefInt(targets[i].TTFTTimeoutMs)}
		pj := routingTargetHashPayload{Provider: derefStr(targets[j].Provider), Model: derefStr(targets[j].Model), KeyID: derefStr(targets[j].KeyID), Weight: targets[j].Weight, TTFTTimeoutMs: derefInt(targets[j].TTFTTimeoutMs)}
		di, err := sonic.Marshal(pi)
		if err != nil {
			return false
		}
		dj, err := sonic.Marshal(pj)
		if err != nil {
			return false
		}
		return string(di) < string(dj)
	})
	for _, t := range targets {
		payload := routingTargetHashPayload{Provider: derefStr(t.Provider), Model: derefStr(t.Model), KeyID: derefStr(t.KeyID), Weight: t.Weight, TTFTTimeoutMs: derefInt(t.TTFTTimeoutMs)}
		data, err := sonic.Marshal(payload)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash Fallbacks: use DB string when set, else marshal ParsedFallbacks (config-origin)
	if r.Fallbacks != nil {
		hash.Write([]byte(*r.Fallbacks))
	} else if len(r.ParsedFallbacks) > 0 {
		data, err := sonic.Marshal(r.ParsedFallbacks)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash Query: use raw string when set, else marshal ParsedQuery (config-origin)
	// Use OrderedMap's deterministic marshalling to ensure consistent hashes across runs
	if r.Query != nil {
		hash.Write([]byte(*r.Query))
	} else if len(r.ParsedQuery) > 0 {
		// Convert map to OrderedMap and use sorted marshalling for deterministic hashes
		orderedMap := schemas.OrderedMapFromMap(r.ParsedQuery)
		data, err := orderedMap.MarshalSorted()
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash ChainRule
	if r.ChainRule {
		hash.Write([]byte("chain_rule:true"))
	} else {
		hash.Write([]byte("chain_rule:false"))
	}

	// Hash Scope
	hash.Write([]byte(r.Scope))

	// Hash ScopeID (nil = global)
	scopeID := ""
	if r.ScopeID != nil {
		scopeID = *r.ScopeID
	}
	hash.Write([]byte(scopeID))

	// Hash Priority
	hash.Write([]byte(strconv.Itoa(r.Priority)))

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// GeneratePricingOverrideHash generates a SHA256 hash for a pricing override.
// Skips: CreatedAt, UpdatedAt, ConfigHash (dynamic/meta fields).
func GeneratePricingOverrideHash(p tables.TablePricingOverride) (string, error) {
	hash := sha256.New()
	hash.Write([]byte(p.ID))
	hash.Write([]byte(p.Name))
	hash.Write([]byte(p.ScopeKind))
	hash.Write([]byte(derefStr(p.UserID)))
	hash.Write([]byte(derefStr(p.VirtualKeyID)))
	hash.Write([]byte(derefStr(p.ProviderID)))
	hash.Write([]byte(derefStr(p.ProviderKeyID)))
	hash.Write([]byte(p.MatchType))
	hash.Write([]byte(p.Pattern))
	hash.Write([]byte(p.RequestTypesJSON))
	hash.Write([]byte(p.PricingPatchJSON))
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// GenerateMCPClientHash generates a SHA256 hash for an MCP client.
// This is used to detect changes to MCP clients between config.json and database.
// Skips: ID (autoIncrement), ClientID (system-assigned), CreatedAt, UpdatedAt (dynamic fields)
func GenerateMCPClientHash(m tables.TableMCPClient) (string, error) {
	hash := sha256.New()

	// Hash Name
	hash.Write([]byte(m.Name))

	// Hash ConnectionType
	hash.Write([]byte(m.ConnectionType))

	// Hash ConnectionString
	if m.ConnectionString != nil {
		if m.ConnectionString.IsFromSecret() {
			hash.Write([]byte(m.ConnectionString.GetRawRef()))
		} else {
			hash.Write([]byte(m.ConnectionString.Val))
		}
	}

	// Hash StdioConfig
	if m.StdioConfig != nil {
		data, err := sonic.Marshal(m.StdioConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash TLSConfig
	if m.TLSConfig != nil {
		data, err := sonic.Marshal(m.TLSConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash ToolsToExecute (sorted for deterministic hashing)
	if len(m.ToolsToExecute) > 0 {
		sortedTools := make([]string, len(m.ToolsToExecute))
		copy(sortedTools, m.ToolsToExecute)
		sort.Strings(sortedTools)
		data, err := sonic.Marshal(sortedTools)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash Headers (sorted for deterministic hashing)
	if len(m.Headers) > 0 {
		keys := make([]string, 0, len(m.Headers))
		for k := range m.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			val := m.Headers[k]
			if val.IsFromSecret() {
				hash.Write([]byte(k + ":ref:" + val.GetRawRef()))
			} else {
				hash.Write([]byte(k + ":val:" + val.Val))
			}
		}
	}

	// Hash AuthType so switching a client's auth scheme in config.json
	// drifts the hash and triggers reconciliation. Normalize the empty
	// value to the column default so a row hashed before save matches the
	// same row hashed after load.
	authType := m.AuthType
	if authType == "" {
		authType = string(schemas.MCPAuthTypeHeaders)
	}
	hash.Write([]byte("auth_type:" + authType))

	// Hash a declared endpoint_slug (normalised) so editing it drifts the hash. Empty contributes
	// nothing, so entries that omit it keep matching hashes stored before the field was hashed.
	if m.EndpointSlug != "" {
		hash.Write([]byte("endpoint_slug:" + Slugify(m.EndpointSlug)))
	}

	// Hash NeedsSessionStickiness so toggling it in config.json drifts the
	// hash and triggers reconciliation — without this, editing only this
	// field would leave the row's migration-backfilled (or nil-defaulted)
	// value in place indefinitely, since nothing else about the row changed.
	//
	// nil contributes nothing — identical to how this field hashed before it
	// existed in the formula at all. That's deliberate: a config.json entry
	// that still omits the field must keep coincidentally matching a stale
	// (pre-migration) stored hash, so the migration's true-backfill for
	// existing shared clients isn't clobbered by a forced file-wins resync
	// on the next restart just because config.json never mentions the field.
	// true and false each get their own distinct marker: only an *explicit*
	// value in config.json represents a real opinion worth detecting as a
	// change. Collapsing false into nil's zero-contribution (as this used to
	// do) meant an admin's explicit `needs_session_stickiness: false` edit
	// could coincidentally hash-match a stale stored hash and silently never
	// take effect.
	if m.NeedsSessionStickiness != nil {
		if *m.NeedsSessionStickiness {
			hash.Write([]byte("needs_session_stickiness:true"))
		} else {
			hash.Write([]byte("needs_session_stickiness:false"))
		}
	}

	// Only a set value contributes, so existing hashes are unchanged.
	if m.MaxProtocolVersion != "" {
		hash.Write([]byte("max_protocol_version:" + m.MaxProtocolVersion))
	}
	// Only a set value contributes, so existing hashes are unchanged. The length frames the text, so a
	// description cannot end in what a later flag writes and hash like that flag being on.
	if m.Description != "" {
		hash.Write([]byte("description:" + strconv.Itoa(len(m.Description)) + ":" + m.Description))
	}
	// Only true contributes, so a file edit of this flag syncs while clients without code mode keep their hash.
	if m.IsCodeModeClient {
		hash.Write([]byte("is_code_mode_client:true"))
	}
	// Inherit contributes nothing, so existing hashes are unchanged.
	if m.ServerTypeOnSlug != schemas.MCPServerTypeOnSlugInherit {
		hash.Write([]byte("server_type_on_slug:" + m.ServerTypeOnSlug.String()))
	}
	// nil (expose all) contributes nothing; [] and listed entries do.
	for _, list := range []struct {
		name  string
		value schemas.WhiteList
	}{{"prompts_to_expose", m.PromptsToExpose}, {"resources_to_expose", m.ResourcesToExpose}} {
		if list.value != nil {
			// JSON keeps entry boundaries: ["a,b"] and ["a","b"] hash apart.
			data, err := sonic.Marshal([]string(list.value))
			if err != nil {
				return "", err
			}
			hash.Write([]byte(list.name + ":"))
			hash.Write(data)
		}
	}

	// Hash PerUserHeaderKeys (sorted for deterministic hashing) so edits to
	// the declared header-name schema in config.json drift the hash.
	if len(m.PerUserHeaderKeys) > 0 {
		sortedKeys := make([]string, len(m.PerUserHeaderKeys))
		copy(sortedKeys, m.PerUserHeaderKeys)
		sort.Strings(sortedKeys)
		data, err := sonic.Marshal(sortedKeys)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash PendingOAuthConfig so edits to the inline `oauth_config` block
	// in config.json drift the hash and trigger reconciliation. Rows built
	// from config.json carry only the runtime struct (the JSON column is
	// populated later, by BeforeSave), so fall back to marshaling it with
	// encoding/json — the same encoder BeforeSave uses to write the column
	// — keeping both forms byte-identical.
	if m.PendingOAuthConfigJSON != nil && *m.PendingOAuthConfigJSON != "" {
		hash.Write([]byte(*m.PendingOAuthConfigJSON))
	} else if m.PendingOAuthConfig != nil {
		data, err := json.Marshal(m.PendingOAuthConfig)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash the token_exchange scoping block so edits to it in config.json
	// drift the hash and trigger reconciliation. Same JSON-column-first
	// fallback shape as PendingOAuthConfig above, for the same reason.
	if m.TokenExchangeJSON != nil && *m.TokenExchangeJSON != "" {
		hash.Write([]byte(*m.TokenExchangeJSON))
	} else if m.TokenExchange != nil {
		data, err := json.Marshal(m.TokenExchange)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Same for the client_credentials block.
	if m.ClientCredentialsJSON != nil && *m.ClientCredentialsJSON != "" {
		hash.Write([]byte(*m.ClientCredentialsJSON))
	} else if m.ClientCredentials != nil {
		data, err := json.Marshal(m.ClientCredentials)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Same for the aws_sigv4 block.
	if m.AWSSigV4JSON != nil && *m.AWSSigV4JSON != "" {
		hash.Write([]byte(*m.AWSSigV4JSON))
	} else if m.AWSSigV4 != nil {
		data, err := json.Marshal(m.AWSSigV4)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash openapi_config so a changed spec, upstream, credential set or option
	// in config.json drifts the hash and triggers reconciliation. The spec is
	// hashed by content (or by its file reference when the content was not
	// inlined), credentials by ref or value like Headers above; server-computed
	// metadata (sizes, counts) is derived from these and contributes nothing.
	// spec_url is hashed whenever it is set, inline spec or not: relative
	// servers (and Swagger 2.0 documents without a host) resolve against it, so
	// it can pick the upstream even when it does not supply the document. An
	// empty base_url means the same as none. Every field is length-framed, so
	// no value can run into the field written after it.
	if m.OpenAPIConfig != nil {
		oc := m.OpenAPIConfig
		writeField := func(label, value string) {
			fmt.Fprintf(hash, "openapi:%d:%s=%d:%s;", len(label), label, len(value), value)
		}
		switch {
		case oc.Spec != "":
			specSum := sha256.Sum256([]byte(oc.Spec))
			writeField("spec_sha256", hex.EncodeToString(specSum[:]))
		case oc.SpecFile != nil && *oc.SpecFile != "":
			writeField("spec_file", *oc.SpecFile)
		}
		if oc.SpecURL != nil && *oc.SpecURL != "" {
			writeField("spec_url", *oc.SpecURL)
		}
		if oc.BaseURL != nil && *oc.BaseURL != "" {
			writeField("base_url", *oc.BaseURL)
		}
		if len(oc.SecurityCredentials) > 0 {
			names := make([]string, 0, len(oc.SecurityCredentials))
			for name := range oc.SecurityCredentials {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				cred := oc.SecurityCredentials[name]
				for _, part := range []struct {
					label string
					v     *schemas.SecretVar
				}{{"value", cred.Value}, {"username", cred.Username}, {"password", cred.Password}} {
					if part.v == nil {
						continue
					}
					if part.v.IsFromSecret() {
						writeField("cred_ref:"+name+":"+part.label, part.v.GetRawRef())
					} else {
						writeField("cred_val:"+name+":"+part.label, part.v.Val)
					}
				}
			}
		}
		if oc.IncludeDeprecated {
			writeField("include_deprecated", "true")
		}
		if oc.MaxResponseBytes != 0 {
			writeField("max_response_bytes", fmt.Sprintf("%d", oc.MaxResponseBytes))
		}
	}

	// Hash the per-client tool sync interval and tool execution timeout (whole
	// seconds) so editing only these in config.json drifts the hash. 0 means
	// "use the global setting" and contributes nothing, so entries that omit
	// them keep matching hashes stored before these fields were hashed.
	if m.ToolSyncInterval != 0 {
		hash.Write([]byte("tool_sync_interval:" + strconv.Itoa(m.ToolSyncInterval)))
	}
	if m.ToolExecutionTimeout != 0 {
		hash.Write([]byte("tool_execution_timeout:" + strconv.Itoa(m.ToolExecutionTimeout)))
	}

	// Hash PerUserDiscovery so flipping it in config.json drifts the hash. Only
	// true contributes: false is the default every row and every file entry
	// written before the field existed already has, and a stored hash from
	// that time must keep matching a file that still omits the field.
	if m.PerUserDiscovery != nil && *m.PerUserDiscovery {
		hash.Write([]byte("per_user_discovery:true"))
	}
	// Inherit contributes nothing, so existing hashes are unchanged.
	if m.LastUserCredential != schemas.MCPLastUserCredentialInherit {
		hash.Write([]byte("last_user_credential:" + m.LastUserCredential.String()))
	}

	// Hash tool_pricing in tool order, so a price edited in config.json drifts the hash and syncs like any
	// other field. Each entry is length-framed. An empty map contributes nothing, so a client without prices
	// keeps its earlier hash; MCPClientHashMatchesLegacy recognises a priced client's earlier hash.
	for _, tool := range slices.Sorted(maps.Keys(m.ToolPricing)) {
		price := strconv.FormatFloat(m.ToolPricing[tool], 'g', -1, 64)
		fmt.Fprintf(hash, "tool_pricing:%d:%s=%s;", len(tool), tool, price)
	}

	// will enable it in the future with a migration
	// hash.Write([]byte("disabled:" + strconv.FormatBool(m.Disabled)))
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// MCPClientHashMatchesLegacy reports whether storedHash is this client's hash under the formula of an older
// build. Builds before tool_pricing was hashed left out the prices, and builds before is_code_mode_client was
// hashed left out code mode as well; no build hashed prices without code mode, so that form is never tried.
// The first restart after each change sees a mismatch for every affected client even when config.json is
// untouched, so reconciliation calls this before treating a mismatch as a file edit: UI and API edits
// survive, and the caller adds the file's prices for tools the stored row does not price, since those builds
// never stored a file client's prices at create. The code-mode form also needs storedCodeMode: without code
// mode both formulas agree, so a stored client without it that now declares it is a file edit, not an old hash.
func MCPClientHashMatchesLegacy(m tables.TableMCPClient, storedHash string, storedCodeMode bool) (bool, error) {
	if storedHash == "" {
		return false, nil
	}
	priced := len(m.ToolPricing) > 0
	m.ToolPricing = nil
	if priced {
		legacy, err := GenerateMCPClientHash(m)
		if err != nil {
			return false, err
		}
		if legacy == storedHash {
			return true, nil
		}
	}
	if !m.IsCodeModeClient || !storedCodeMode {
		return false, nil
	}
	m.IsCodeModeClient = false
	legacy, err := GenerateMCPClientHash(m)
	if err != nil {
		return false, err
	}
	return legacy == storedHash, nil
}

// GenerateWebhookEndpointHash generates a SHA256 hash of a webhook endpoint's
// declared fields. This is used to detect changes between config.json and
// database config. Operational fields (failure counters, timestamps) and the
// generated ID are excluded on purpose.
func GenerateWebhookEndpointHash(endpoint *tables.TableWebhookEndpoint) (string, error) {
	hash := sha256.New()

	hash.Write([]byte("name:" + endpoint.Name))
	hash.Write([]byte("url:" + endpoint.URL))

	// The signing secret is deliberately excluded: it is set once at creation
	// and rotates only through RotateWebhookEndpointSecret, so config-file
	// sync must not treat a changed webhooks[].secret as a mutation — doing so
	// would store the new hash while UpdateWebhookEndpoint leaves the credential
	// untouched, silently diverging the two.

	// Hash Events (sorted for deterministic hashing)
	if len(endpoint.Events) > 0 {
		sortedEvents := make([]string, 0, len(endpoint.Events))
		for _, event := range endpoint.Events {
			sortedEvents = append(sortedEvents, string(event))
		}
		sort.Strings(sortedEvents)
		data, err := sonic.Marshal(sortedEvents)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	hash.Write([]byte("includeResponse:" + strconv.FormatBool(endpoint.IncludeResponse)))
	hash.Write([]byte("allowPrivateNetwork:" + strconv.FormatBool(endpoint.AllowPrivateNetwork)))
	hash.Write([]byte("disabled:" + strconv.FormatBool(endpoint.Disabled)))

	hash.Write([]byte("maxRetries:" + strconv.Itoa(endpoint.MaxRetries)))
	hash.Write([]byte("retryBackoffInitialSeconds:" + strconv.Itoa(endpoint.RetryBackoffInitialSeconds)))
	hash.Write([]byte("retryBackoffMaxSeconds:" + strconv.Itoa(endpoint.RetryBackoffMaxSeconds)))
	hash.Write([]byte("attemptTimeoutSeconds:" + strconv.Itoa(endpoint.AttemptTimeoutSeconds)))
	hash.Write([]byte("maxResponsePayloadKBs:" + strconv.Itoa(endpoint.MaxResponsePayloadKBs)))
	hash.Write([]byte("maxConcurrentDeliveries:" + strconv.Itoa(endpoint.MaxConcurrentDeliveries)))

	// Hash Headers (sorted for deterministic hashing)
	if len(endpoint.Headers) > 0 {
		keys := make([]string, 0, len(endpoint.Headers))
		for k := range endpoint.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			val := endpoint.Headers[k]
			if val.IsFromSecret() {
				hash.Write([]byte(k + ":ref:" + val.GetRawRef()))
			} else {
				hash.Write([]byte(k + ":val:" + val.Val))
			}
		}
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// hashAgentSecretVar contributes a SecretVar to an agent registration hash.
// Secret-backed values hash their reference so an unresolved env/vault ref is
// stable across boots; literal values hash the value itself.
func hashAgentSecretVar(h hash.Hash, label string, v *schemas.SecretVar) {
	if v == nil {
		return
	}
	if v.IsFromSecret() {
		writeHashField(h, label+":ref", v.GetRawRef())
	} else {
		writeHashField(h, label+":val", v.Val)
	}
}

// hashAgentUpstreamAuth contributes one upstream auth block to an agent
// registration hash. Maps and slices are sorted for deterministic hashing.
func hashAgentUpstreamAuth(h hash.Hash, label string, auth *schemas.UpstreamAuth) {
	if auth == nil {
		return
	}
	writeHashField(h, label+":type", string(auth.Type))
	writeHashField(h, label+":advanced", strconv.FormatBool(auth.Advanced))
	if len(auth.Headers) > 0 {
		keys := make([]string, 0, len(auth.Headers))
		for k := range auth.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			value := auth.Headers[k]
			hashAgentSecretVar(h, label+":header:"+k, &value)
		}
	}
	schemes := make([]string, len(auth.SecuritySchemes))
	copy(schemes, auth.SecuritySchemes)
	sort.Strings(schemes)
	for _, scheme := range schemes {
		writeHashField(h, label+":scheme", scheme)
	}
	if auth.OAuth != nil {
		writeHashField(h, label+":oauth:provider_url", auth.OAuth.ProviderURL)
		writeHashField(h, label+":oauth:discovery_url", auth.OAuth.DiscoveryURL)
		writeHashField(h, label+":oauth:token_url", auth.OAuth.TokenURL)
		writeHashField(h, label+":oauth:resource", auth.OAuth.Resource)
		hashAgentSecretVar(h, label+":oauth:client_id", auth.OAuth.ClientID)
		hashAgentSecretVar(h, label+":oauth:client_secret", auth.OAuth.ClientSecret)
		scopes := make([]string, len(auth.OAuth.Scopes))
		copy(scopes, auth.OAuth.Scopes)
		sort.Strings(scopes)
		for _, scope := range scopes {
			writeHashField(h, label+":oauth:scope", scope)
		}
	}
	if auth.AWSSigV4 != nil {
		writeHashField(h, label+":aws_sigv4:service", auth.AWSSigV4.SigningService())
		hashAgentSecretVar(h, label+":aws_sigv4:region", auth.AWSSigV4.Region)
		hashAgentSecretVar(h, label+":aws_sigv4:role_arn", auth.AWSSigV4.RoleARN)
		hashAgentSecretVar(h, label+":aws_sigv4:external_id", auth.AWSSigV4.ExternalID)
		hashAgentSecretVar(h, label+":aws_sigv4:session_name", auth.AWSSigV4.SessionName)
	}
	if auth.TLS != nil {
		writeHashField(h, label+":tls:insecure_skip_verify", strconv.FormatBool(auth.TLS.InsecureSkipVerify))
		hashAgentSecretVar(h, label+":tls:ca_cert_pem", auth.TLS.CACertPEM)
		hashAgentSecretVar(h, label+":tls:client_cert_pem", auth.TLS.ClientCertPEM)
		hashAgentSecretVar(h, label+":tls:client_key_pem", auth.TLS.ClientKeyPEM)
	}
}

// GenerateAgentRegistrationHash generates a SHA256 hash of an Agent Gateway
// registration's admin-declared fields, including its virtual-key grants. It
// is used to detect changes between config.json and database config.
// Timestamps and the stored hash itself are excluded.
func GenerateAgentRegistrationHash(r *schemas.AgentRegistration) (string, error) {
	hash := sha256.New()
	writeHashField(hash, "name", r.Name)
	writeHashField(hash, "agent_card_url", r.AgentCardURL)
	writeHashField(hash, "enabled", strconv.FormatBool(r.Enabled))
	writeHashField(hash, "allow_by_default", strconv.FormatBool(r.AllowByDefault))
	writeHashField(hash, "forward_accepted_credential", strconv.FormatBool(r.ForwardAcceptedCredential))
	writeHashField(hash, "forward_accepted_credential_overrides_auth", strconv.FormatBool(r.ForwardAcceptedCredentialOverridesAuth))
	writeHashField(hash, "require_public_target", strconv.FormatBool(r.RequirePublicTarget))
	origins := append([]string(nil), r.CredentialOrigins...)
	sort.Strings(origins)
	for _, origin := range origins {
		writeHashField(hash, "credential_origin", origin)
	}
	ids := make([]string, len(r.VirtualKeyIDs))
	copy(ids, r.VirtualKeyIDs)
	sort.Strings(ids)
	for _, id := range ids {
		writeHashField(hash, "virtual_key_id", id)
	}
	hashAgentUpstreamAuth(hash, "discovery_auth", r.DiscoveryAuth)
	hashAgentUpstreamAuth(hash, "runtime_auth", r.RuntimeAuth)
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// RelayAccessHashEntries renders a holder's relay access for a config hash, sorted, by what it
// grants. When every relay is granted on every route it renders the relay names alone, as
// relay_grants hashed before routes existed, so those declarations keep their hash whether they
// move to relay_configs or not; otherwise each relay renders with its sorted routes.
func RelayAccessHashEntries[G tables.RelayGrant](configs []G) (entries []string, wholeRelays bool) {
	wholeRelays = true
	for _, g := range configs {
		if !g.GetRoutes().IsUnrestricted() {
			wholeRelays = false
			break
		}
	}
	entries = make([]string, 0, len(configs))
	for _, g := range configs {
		if wholeRelays {
			entries = append(entries, g.GetRelayName())
			continue
		}
		ids := slices.Clone([]string(g.GetRoutes()))
		sort.Strings(ids)
		entries = append(entries, g.GetRelayName()+"="+strings.Join(ids, "|"))
	}
	sort.Strings(entries)
	return entries, wholeRelays
}

// GenerateRelayHash generates a SHA256 hash of a relay as config.json declares it, the way
// ProviderConfig.GenerateConfigHash hashes a provider: each field is written on its own and each
// optional block only when set, so a field added to RelayConfig does not move the hash of every
// stored relay on upgrade. This is used to detect changes between config.json and the stored row.
func GenerateRelayHash(cfg *schemas.RelayConfig) (string, error) {
	hash := sha256.New()

	// Hash Name, BaseURL and Description
	hash.Write([]byte(cfg.Name))
	hash.Write([]byte("baseURL:" + cfg.BaseURL))
	if cfg.Description != "" {
		hash.Write([]byte("description:" + cfg.Description))
	}

	// Hash Auth
	data, err := sonic.Marshal(cfg.Auth)
	if err != nil {
		return "", err
	}
	hash.Write([]byte("auth:"))
	hash.Write(data)

	// Hash Credential. Every secret here and below hashes its reference, like a provider key's
	// value: the row stores the reference and resolves it on read, so a rotated value is not a change.
	if cfg.Credential != nil {
		hashRelaySecret(hash, "credential", cfg.Credential.Value)
		if aws := cfg.Credential.AWS; aws != nil {
			hash.Write([]byte("credentialAWS:"))
			hashRelaySecret(hash, "credentialAWS:accessKey", aws.AccessKey)
			hashRelaySecret(hash, "credentialAWS:secretKey", aws.SecretKey)
			hashRelaySecret(hash, "credentialAWS:sessionToken", aws.SessionToken)
			hashRelaySecret(hash, "credentialAWS:region", aws.Region)
			hashRelaySecret(hash, "credentialAWS:roleARN", aws.RoleARN)
			hashRelaySecret(hash, "credentialAWS:externalID", aws.ExternalID)
			hashRelaySecret(hash, "credentialAWS:sessionName", aws.SessionName)
		}
	}

	// Hash ExtraHeaders (sorted for deterministic hashing)
	if len(cfg.ExtraHeaders) > 0 {
		names := make([]string, 0, len(cfg.ExtraHeaders))
		for name := range cfg.ExtraHeaders {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			value := cfg.ExtraHeaders[name]
			hashRelaySecret(hash, "extraHeader:"+name, &value)
		}
	}

	// Hash Network
	if cfg.Network != nil {
		data, err := sonic.Marshal(cfg.Network)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("network:"))
		hash.Write(data)
	}

	// Hash ProxyConfig
	if p := cfg.ProxyConfig; p != nil {
		hash.Write([]byte("proxyConfig:" + string(p.Type)))
		hashRelaySecret(hash, "proxyConfig:url", p.URL)
		hashRelaySecret(hash, "proxyConfig:username", p.Username)
		hashRelaySecret(hash, "proxyConfig:password", p.Password)
		hashRelaySecret(hash, "proxyConfig:caCertPEM", p.CACertPEM)
	}

	// Hash Usage
	if cfg.Usage != nil {
		data, err := sonic.Marshal(cfg.Usage)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("usage:"))
		hash.Write(data)
	}

	// Hash Streaming
	if cfg.Streaming != nil {
		data, err := sonic.Marshal(cfg.Streaming)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("streaming:"))
		hash.Write(data)
	}

	// Hash Routes in file order (order still breaks ties between equally specific routes); route headers are a map, so sort keys
	if len(cfg.Routes) > 0 {
		data, err := providerUtils.MarshalSorted(cfg.Routes)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("routes:"))
		hash.Write(data)
	}

	// Hash SkipRouteCheck
	if cfg.SkipRouteCheck {
		hash.Write([]byte("skipRouteCheck"))
	}

	// Hash IgnoreUpstreamCost
	if cfg.IgnoreUpstreamCost {
		hash.Write([]byte("ignoreUpstreamCost"))
	}

	// Hash BodyOverrides; a map, so sort keys
	if len(cfg.BodyOverrides) > 0 {
		data, err := providerUtils.MarshalSorted(cfg.BodyOverrides)
		if err != nil {
			return "", err
		}
		hash.Write([]byte("bodyOverrides:"))
		hash.Write(data)
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// hashRelaySecret contributes one relay secret to a relay hash, prefixed with its source type like a
// provider key's value so a reference and a literal never collide. A nil secret contributes nothing.
func hashRelaySecret(h hash.Hash, label string, v *schemas.SecretVar) {
	if v == nil {
		return
	}
	if v.IsFromSecret() {
		h.Write([]byte(label + ":ref:" + v.GetRawRef()))
	} else {
		h.Write([]byte(label + ":val:" + v.Val))
	}
}

// GeneratePluginHash generates a SHA256 hash for a plugin.
// This is used to detect changes to plugins between config.json and database.
// Skips: ID (autoIncrement), CreatedAt, UpdatedAt, IsCustom (dynamic fields)
func GeneratePluginHash(p tables.TablePlugin) (string, error) {
	hash := sha256.New()

	// Hash Name
	hash.Write([]byte(p.Name))

	// Hash Enabled
	if p.Enabled {
		hash.Write([]byte("enabled:true"))
	} else {
		hash.Write([]byte("enabled:false"))
	}

	// Hash Path
	if p.Path != nil {
		hash.Write([]byte("path:" + *p.Path))
	}

	// Hash Config (use ConfigJSON for consistent hashing)
	// Normalize: nil and empty map ({}) are treated as equivalent (no hash contribution)
	if p.ConfigJSON != "" && p.ConfigJSON != "{}" {
		hash.Write([]byte(p.ConfigJSON))
	} else if p.Config != nil {
		// Check if Config is a non-empty map before hashing
		// Use encoding/json for consistency with BeforeSave hook serialization
		data, err := json.Marshal(p.Config)
		if err != nil {
			return "", err
		}
		// Only hash if it's not an empty object
		if string(data) != "{}" && string(data) != "null" {
			hash.Write(data)
		}
	}

	// Hash Version when set, so hashes already persisted by the config_hash migration stay valid.
	if p.Version != 0 {
		data, err := sonic.Marshal(p.Version)
		if err != nil {
			return "", err
		}
		hash.Write(data)
	}

	// Hash Placement and Order when set. config.json owns whichever of the two it declares,
	// so changing one has to read as a file edit; declaring neither contributes nothing and
	// leaves the stored ordering untouched.
	if p.Placement != nil {
		hash.Write([]byte("placement:" + string(*p.Placement)))
	}
	if p.Order != nil {
		hash.Write([]byte("order:" + strconv.Itoa(*p.Order)))
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// frameworkConfigHashPayload holds the config.json-sourced fields used for hashing.
//
// LiveModelsSyncInterval and OpenAPIURL carry omitempty deliberately: a nil pointer must
// marshal to exactly the bytes this struct produced before the field existed,
// so hashes already persisted in framework_configs stay valid and no upgraded
// deployment sees a spurious "file changed" override on first boot.
type frameworkConfigHashPayload struct {
	PricingURL             *string `json:"pricing_url"`
	ModelParametersURL     *string `json:"model_parameters_url"`
	PricingSyncInterval    *int64  `json:"pricing_sync_interval"`
	LiveModelsSyncInterval *int64  `json:"live_models_sync_interval,omitempty"`
	OpenAPIURL             *string `json:"openapi_url,omitempty"`
}

type frameworkConfigHashPayloadWithMCP struct {
	PricingURL             *string `json:"pricing_url"`
	ModelParametersURL     *string `json:"model_parameters_url"`
	PricingSyncInterval    *int64  `json:"pricing_sync_interval"`
	MCPLibraryURL          *string `json:"mcp_library_url"`
	MCPLibrarySyncInterval *int64  `json:"mcp_library_sync_interval"`
	LiveModelsSyncInterval *int64  `json:"live_models_sync_interval,omitempty"`
	OpenAPIURL             *string `json:"openapi_url,omitempty"`
}

// FrameworkConfigHashOptions adds optional framework config fields to the
// config.json change-detection hash while preserving the legacy pricing-only
// hash when omitted.
type FrameworkConfigHashOptions struct {
	MCPLibraryURL          *string
	MCPLibrarySyncInterval *int64
	LiveModelsSyncInterval *int64
	OpenAPIURL             *string
}

// GenerateFrameworkConfigHash generates a SHA256 hash for a framework config.
// This is used to detect changes to framework config between config.json and database.
func GenerateFrameworkConfigHash(pricingURL *string, modelParametersURL *string, pricingSyncInterval *int64, opts ...FrameworkConfigHashOptions) (string, error) {
	var data []byte
	var err error
	if len(opts) > 0 {
		if opts[0].MCPLibraryURL == nil && opts[0].MCPLibrarySyncInterval == nil {
			// Only live-models config was supplied. Staying on the pricing-only
			// payload keeps the digest identical to a pre-MCP deployment's when
			// the live interval is also nil.
			data, err = sonic.Marshal(frameworkConfigHashPayload{
				PricingURL:             pricingURL,
				ModelParametersURL:     modelParametersURL,
				PricingSyncInterval:    pricingSyncInterval,
				LiveModelsSyncInterval: opts[0].LiveModelsSyncInterval,
				OpenAPIURL:             opts[0].OpenAPIURL,
			})
		} else {
			data, err = sonic.Marshal(frameworkConfigHashPayloadWithMCP{
				PricingURL:             pricingURL,
				ModelParametersURL:     modelParametersURL,
				PricingSyncInterval:    pricingSyncInterval,
				MCPLibraryURL:          opts[0].MCPLibraryURL,
				MCPLibrarySyncInterval: opts[0].MCPLibrarySyncInterval,
				LiveModelsSyncInterval: opts[0].LiveModelsSyncInterval,
				OpenAPIURL:             opts[0].OpenAPIURL,
			})
		}
	} else {
		data, err = sonic.Marshal(frameworkConfigHashPayload{
			PricingURL:          pricingURL,
			ModelParametersURL:  modelParametersURL,
			PricingSyncInterval: pricingSyncInterval,
		})
	}
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:]), nil
}

// AuthConfig represents configured auth config for Bifrost dashboard
type AuthConfig struct {
	AdminUserName *schemas.SecretVar `json:"admin_username"`
	AdminPassword *schemas.SecretVar `json:"admin_password"`
	IsEnabled     bool               `json:"is_enabled"`
}

// ConfigMap maps provider names to their configurations.
type ConfigMap map[schemas.ModelProvider]ProviderConfig

// GovernanceConfig contains governance entities loaded from the config store or
// reconciled from config.json.
type GovernanceConfig struct {
	VirtualKeys []tables.TableVirtualKey `json:"virtual_keys"`
	// EntityTypes and Entities are the organization in config.json's shape: the types it defines and
	// every record with its parents and the limits it holds. Read from the file, and from the store in
	// the same shape for the config.json merge to compare against.
	EntityTypes []EntityTypeConfig `json:"entity_types,omitempty"`
	Entities    EntityConfigs      `json:"entities,omitempty"`
	// Records and RecordLinks are the organization as it is stored: every record with the budgets and
	// rate limit it holds, and every link. Never read from the file.
	Records                  []tables.TableEntity          `json:"-"`
	RecordLinks              []tables.TableEntityLink      `json:"-"`
	Budgets                  []tables.TableBudget          `json:"budgets"`
	RateLimits               []tables.TableRateLimit       `json:"rate_limits"`
	ModelConfigs             []tables.TableModelConfig     `json:"model_configs"`
	Providers                []tables.TableProvider        `json:"providers"`
	RoutingRules             []tables.TableRoutingRule     `json:"routing_rules,omitempty"` // read from config.json only so the loader can drop it with a warning (ignoreRemovedRoutingConfig)
	PricingOverrides         []tables.TablePricingOverride `json:"pricing_overrides,omitempty"`
	AuthConfig               *AuthConfig                   `json:"auth_config,omitempty"`
	ComplexityAnalyzerConfig *ComplexityAnalyzerConfig     `json:"complexity_analyzer_config,omitempty"` // read from config.json only so the loader can drop it with a warning
}

// MaxOpenAPIURLLength bounds the framework config's openapi_url, matching config.schema.json.
const MaxOpenAPIURLLength = 2048

// ValidateOpenAPIURL accepts an empty setting (the build's default spec), an
// absolute http(s) URL, or a relative path that stays inside the app directory. An
// absolute path is refused: the setting is writable over the API, and a spec file
// belongs beside config.json.
func ValidateOpenAPIURL(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	if len(value) > MaxOpenAPIURLLength {
		return fmt.Errorf("must be at most %d characters", MaxOpenAPIURLLength)
	}
	if strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Hostname() == "" {
			return fmt.Errorf("must be an absolute http(s) URL or a path relative to the app directory")
		}
		return nil
	}
	if strings.Contains(value, "://") {
		return fmt.Errorf("must be an http(s) URL or a path relative to the app directory")
	}
	clean := filepath.Clean(filepath.FromSlash(value))
	if filepath.IsAbs(clean) || strings.HasPrefix(value, "/") || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("must be a path relative to the app directory that stays inside it")
	}
	return nil
}

// MaxPublicURLLength is the longest public URL a setting accepts: bifrost_url
// and the MCP, Skills and A2A external client URLs are stored in varchar(512)
// columns, so a longer value would be accepted and then fail to save.
const MaxPublicURLLength = 512

// ValidatePublicBaseURL accepts an empty setting or a public HTTP base URL without private URL components.
// Errors omit the value because it may contain credentials resolved from a secret reference.
func ValidatePublicBaseURL(value string) error {
	if value == "" {
		return nil
	}
	if len(value) > MaxPublicURLLength {
		return fmt.Errorf("must be at most %d characters", MaxPublicURLLength)
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("must be an absolute HTTP or HTTPS URL")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(value, "#") {
		return fmt.Errorf("must not contain userinfo, query, or fragment components")
	}
	return nil
}

// MaxAdditionalIssuerURLs caps oauth2_server_config.additional_issuer_urls.
const MaxAdditionalIssuerURLs = 10

// ValidateOAuth2AdditionalIssuers checks oauth2_server_config.additional_issuer_urls:
// they need issuer_url, each is an absolute HTTP(S) base URL, and no two issuers,
// the primary included, share a hostname, since the hostname picks the issuer.
func ValidateOAuth2AdditionalIssuers(oc *tables.OAuth2ServerConfig) error {
	if oc == nil || len(oc.AdditionalIssuerURLs) == 0 {
		return nil
	}
	if len(oc.AdditionalIssuerURLs) > MaxAdditionalIssuerURLs {
		return fmt.Errorf("oauth2_server_config.additional_issuer_urls allows at most %d entries", MaxAdditionalIssuerURLs)
	}
	primary := oc.IssuerURL.GetValue()
	if primary == "" {
		return fmt.Errorf("oauth2_server_config.additional_issuer_urls requires issuer_url")
	}
	hosts := map[string]bool{IssuerHost(primary): true}
	for i, issuer := range oc.AdditionalIssuerURLs {
		value := issuer.GetValue()
		if value == "" && issuer.IsFromSecret() {
			return fmt.Errorf("oauth2_server_config.additional_issuer_urls[%d] references %s, which resolves to an empty value", i, issuer.GetRawRef())
		}
		if value == "" {
			return fmt.Errorf("oauth2_server_config.additional_issuer_urls[%d] is empty", i)
		}
		if err := ValidatePublicBaseURL(value); err != nil {
			return fmt.Errorf("oauth2_server_config.additional_issuer_urls[%d] %w", i, err)
		}
		if _, rest, _ := strings.Cut(value, "://"); strings.Contains(strings.SplitN(rest, "/", 2)[0], "%") {
			return fmt.Errorf("oauth2_server_config.additional_issuer_urls[%d] host must not be percent-encoded", i)
		}
		host := IssuerHost(value)
		if hosts[host] {
			return fmt.Errorf("oauth2_server_config.additional_issuer_urls[%d] repeats the hostname of another issuer", i)
		}
		hosts[host] = true
	}
	return nil
}

// IssuerHost is the lowercased host of an issuer URL, without a default port, so
// it compares equal to the Host a request for that issuer arrives with.
func IssuerHost(issuer string) string {
	u, err := url.Parse(strings.TrimSpace(issuer))
	if err != nil {
		return ""
	}
	return NormalizeHost(u.Host)
}

// NormalizeHost lowercases host and drops a default port (443 or 80). The scheme
// is left out on purpose: behind a proxy a request's scheme is not reliable.
func NormalizeHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if strings.HasSuffix(host, ":443") || strings.HasSuffix(host, ":80") {
		host = host[:strings.LastIndexByte(host, ':')]
	}
	return host
}

// ValidateOAuth2BrowserBaseURL checks oauth2_server_config.browser_base_url, which
// must be an absolute HTTP(S) base URL when set, and a reference must resolve.
func ValidateOAuth2BrowserBaseURL(oc *tables.OAuth2ServerConfig) error {
	if oc == nil || !oc.BrowserBaseURL.IsSet() {
		return nil
	}
	if oc.BrowserBaseURL.IsFromSecret() && oc.BrowserBaseURL.GetValue() == "" {
		return fmt.Errorf("oauth2_server_config.browser_base_url references %s, which resolves to an empty value", oc.BrowserBaseURL.GetRawRef())
	}
	if err := ValidatePublicBaseURL(oc.BrowserBaseURL.GetValue()); err != nil {
		return fmt.Errorf("oauth2_server_config.browser_base_url %w", err)
	}
	return nil
}

// ValidateSafeguardThresholds checks the two safeguard thresholds: each, when set, is a whole
// number from 1 to 100.
func ValidateSafeguardThresholds(c *ClientConfig) error {
	for _, t := range []struct {
		name  string
		value *int
	}{{"safeguards_classifier_threshold", c.SafeguardsClassifierThreshold}, {"safeguards_reviewer_threshold", c.SafeguardsReviewerThreshold}} {
		if t.value != nil && !schemas.ValidSafeguardThreshold(*t.value) {
			return fmt.Errorf("%s must be a whole number from 1 to %d", t.name, schemas.MaxSafeguardThreshold)
		}
	}
	return nil
}

// writeSafeguardThreshold hashes a safeguard threshold under prefix. An unset one writes
// nothing, so a config with no threshold set hashes as one without the fields.
func writeSafeguardThreshold(h hash.Hash, prefix string, threshold *int) {
	if threshold != nil {
		writeLengthPrefixed(h, prefix, strconv.Itoa(*threshold))
	}
}

// writeLengthPrefixed writes prefix, then value preceded by its byte length, so
// a value can never run on into the field written after it.
func writeLengthPrefixed(h hash.Hash, prefix, value string) {
	h.Write([]byte(prefix + strconv.Itoa(len(value)) + ":" + value))
}

// secretVarHashForm is the form of a SecretVar that goes into the config hash:
// the reference for an env or vault value (so a changed environment does not
// look like a changed config), the plain value otherwise.
func secretVarHashForm(v *schemas.SecretVar) string {
	if v == nil {
		return ""
	}
	if v.IsFromSecret() {
		return "ref:" + v.GetRawRef()
	}
	return "val:" + v.GetValue()
}

// EntityTypeConfig is one entity type config.json declares in governance.entity_types: a new type,
// or the shape of an existing one (built-in types included). The sync creates and updates types from
// the file and never deletes one itself.
type EntityTypeConfig struct {
	Slug       string `json:"slug"`
	Name       string `json:"name"`
	Icon       string `json:"icon,omitempty"`
	Attachment string `json:"attachment"`
	// MemberTypes are the types whose records this type's records contain; attachment entities only.
	MemberTypes []string `json:"member_types,omitempty"`
	// DisplayOrder places the type among the others; nil keeps the stored position, or puts a new type last.
	DisplayOrder *int   `json:"display_order,omitempty"`
	ConfigHash   string `json:"config_hash,omitempty"`
}

// EntityParentConfig names one record a declared record is linked into.
type EntityParentConfig struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	// Primary marks the record's primary parent of that type.
	Primary bool `json:"primary,omitempty"`
}

// EntityConfigs are the records of governance.entities. config.json writes them as an object with one
// section per entity type, keyed by the type's slug, and the records of a section are of that type.
type EntityConfigs []EntityConfig

// UnmarshalJSON reads the sections into one list, in file order. A record may repeat its type, but
// naming another type than its section's is refused, since either reading could delete a stored record.
func (e *EntityConfigs) UnmarshalJSON(data []byte) error {
	*e = nil
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if token == nil {
		return nil
	}
	if token != json.Delim('{') {
		return errors.New(`governance.entities must be an object with one section per entity type, such as {"team": [...], "customer": [...]}`)
	}
	records := EntityConfigs{}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return err
		}
		entityType, _ := key.(string)
		var section []EntityConfig
		if err := decoder.Decode(&section); err != nil {
			return fmt.Errorf("governance.entities.%s: %w", entityType, err)
		}
		for i := range section {
			if section[i].Type != "" && section[i].Type != entityType {
				return fmt.Errorf("governance.entities.%s[%d] names type %q: a record belongs in the section of its type", entityType, i, section[i].Type)
			}
			section[i].Type = entityType
		}
		records = append(records, section...)
	}
	*e = records
	return nil
}

// MarshalJSON writes the records as one section per entity type.
func (e EntityConfigs) MarshalJSON() ([]byte, error) {
	sections := map[string][]EntityConfig{}
	for _, record := range e {
		entityType := record.Type
		record.Type = ""
		sections[entityType] = append(sections[entityType], record)
	}
	return json.Marshal(sections)
}

// EntityConfig is one record config.json declares in governance.entities: its type, its parents, and
// the budgets and rate limit it holds.
type EntityConfig struct {
	Type     string               `json:"type,omitempty"`
	ID       string               `json:"id"`
	Name     string               `json:"name"`
	SourceID *string              `json:"source_id,omitempty"`
	Parents  []EntityParentConfig `json:"parents,omitempty"`
	// Budgets are held inline and matched to stored budgets by id.
	Budgets []tables.TableBudget `json:"budgets,omitempty"`
	// RateLimitID names a governance.rate_limits row the record holds; RateLimit declares one inline.
	RateLimitID     *string                `json:"rate_limit_id,omitempty"`
	RateLimit       *tables.TableRateLimit `json:"rate_limit,omitempty"`
	CalendarAligned bool                   `json:"calendar_aligned,omitempty"`
	// DisableContentLogging is the record's own say on content logging: nil inherits, true turns
	// content off, false keeps it on.
	DisableContentLogging *bool          `json:"disable_content_logging,omitempty"`
	Profile               *string        `json:"-"`
	ParsedProfile         map[string]any `json:"profile,omitempty"`
	Config                *string        `json:"-"`
	ParsedConfig          map[string]any `json:"config,omitempty"`
	Claims                *string        `json:"-"`
	ParsedClaims          map[string]any `json:"claims,omitempty"`
	// AccessProfile names the access profile the record holds; applied by builds that have access profiles.
	AccessProfile string `json:"access_profile,omitempty"`
	ConfigHash    string `json:"config_hash,omitempty"`
}

// Key names the record as "type:id", the form holder lookups and the merge key it by.
func (e EntityConfig) Key() string { return e.Type + ":" + e.ID }

// RateLimitRef returns the id of the rate limit the record holds: the inline one's, or rate_limit_id.
func (e EntityConfig) RateLimitRef() *string {
	if e.RateLimit != nil && e.RateLimit.ID != "" {
		id := e.RateLimit.ID
		return &id
	}
	return e.RateLimitID
}

// DeclaresLimits reports whether the record declares budgets or a rate limit of its own.
func (e EntityConfig) DeclaresLimits() bool {
	return len(e.Budgets) > 0 || e.RateLimit != nil || (e.RateLimitID != nil && *e.RateLimitID != "")
}

// retiredTeamConfig is the config shape of a row of the retired team table, kept for the migrations
// that rehash those rows.
type retiredTeamConfig struct {
	ID                    string
	Name                  string
	CustomerID            *string
	Budgets               []tables.TableBudget
	Profile               *string
	ParsedProfile         map[string]any
	Config                *string
	ParsedConfig          map[string]any
	Claims                *string
	ParsedClaims          map[string]any
	AccessProfile         string
	DisableContentLogging *bool
}

// retiredCustomerConfig is the config shape of a row of the retired customer table, kept for the
// migrations that rehash those rows.
type retiredCustomerConfig struct {
	ID            string
	Name          string
	BudgetID      *string
	Budgets       []tables.TableBudget
	AccessProfile string
}

// legacyTeamConfig reads a retired team row in the config shape, for migrations that rehash it.
func legacyTeamConfig(t tables.LegacyTeam) retiredTeamConfig {
	cfg := retiredTeamConfig{ID: t.ID, Name: t.Name, CustomerID: t.CustomerID, Profile: t.Profile, Config: t.Config, Claims: t.Claims}
	for _, b := range t.Budgets {
		cfg.Budgets = append(cfg.Budgets, tables.TableBudget{ID: b.ID})
	}
	return cfg
}

// legacyCustomerConfig reads a retired customer row in the config shape, for migrations that rehash it.
func legacyCustomerConfig(c tables.LegacyCustomer) retiredCustomerConfig {
	cfg := retiredCustomerConfig{ID: c.ID, Name: c.Name}
	for _, b := range c.Budgets {
		cfg.Budgets = append(cfg.Budgets, tables.TableBudget{ID: b.ID})
	}
	return cfg
}

// EntityConfigFromRecord reads a stored record, with its parent links, in the config shape the
// config.json merge compares against.
func EntityConfigFromRecord(record tables.TableEntity, links []tables.TableEntityLink) EntityConfig {
	cfg := EntityConfig{Type: record.EntityType, ID: record.ID, Name: record.Name, SourceID: record.SourceID, Budgets: record.Budgets,
		RateLimit: record.RateLimit, RateLimitID: record.RateLimitID(), CalendarAligned: record.CalendarAligned,
		DisableContentLogging: record.DisableContentLogging, Profile: record.Profile, ParsedProfile: record.ParsedProfile,
		Config: record.Config, ParsedConfig: record.ParsedConfig, Claims: record.Claims, ParsedClaims: record.ParsedClaims,
		ConfigHash: record.ConfigHash}
	for _, l := range links {
		if l.ChildType == record.EntityType && l.ChildID == record.ID {
			cfg.Parents = append(cfg.Parents, EntityParentConfig{Type: l.ParentType, ID: l.ParentID, Primary: l.IsPrimary})
		}
	}
	return cfg
}

// EntityTypeConfigFromRow reads a stored entity type in the config shape.
func EntityTypeConfigFromRow(row tables.TableEntityType) EntityTypeConfig {
	order := row.DisplayOrder
	return EntityTypeConfig{Slug: row.Slug, Name: row.Name, Icon: row.Icon, Attachment: row.Attachment,
		MemberTypes: row.ParsedMemberTypes, DisplayOrder: &order, ConfigHash: row.ConfigHash}
}
