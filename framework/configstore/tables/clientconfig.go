package tables

import (
	"encoding/json"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"gorm.io/gorm"
)

// DualCredentialConflictBehavior controls what happens on inference requests that
// carry both an IDP access token (Authorization: Bearer <jwt>) and a virtual key (x-bf-vk).
type DualCredentialConflictBehavior string

const (
	// DualCredentialConflictBehaviorError rejects the request with 400.
	DualCredentialConflictBehaviorError DualCredentialConflictBehavior = "error"
	// DualCredentialConflictBehaviorPreferVK drops the IDP token and authenticates via the virtual key.
	DualCredentialConflictBehaviorPreferVK DualCredentialConflictBehavior = "prefer_vk"
	// DualCredentialConflictBehaviorPreferIDP uses the IDP token for identity (default when unset).
	DualCredentialConflictBehaviorPreferIDP DualCredentialConflictBehavior = "prefer_idp"
)

// ExtraFieldsPlacement controls where inference responses carry Bifrost's extra_fields metadata.
type ExtraFieldsPlacement string

const (
	// ExtraFieldsPlacementBody keeps extra_fields in the JSON body (default when unset).
	ExtraFieldsPlacementBody ExtraFieldsPlacement = "body"
	// ExtraFieldsPlacementHeaders removes extra_fields from the body and sends its scalar fields as x-bifrost-* headers.
	ExtraFieldsPlacementHeaders ExtraFieldsPlacement = "headers"
)

// EntityAccessProfileMode controls how the access profiles of the entities a caller belongs to
// (teams, business units, customers) combine with the caller's own access. The values match a
// project's access rule, since they are the same choice.
type EntityAccessProfileMode string

const (
	// EntityAccessProfileModeUnion lets those profiles add to what the caller may reach
	// (default when unset). Shown as "Extend".
	EntityAccessProfileModeUnion EntityAccessProfileMode = "union"
	// EntityAccessProfileModeIntersect makes each level holding a profile cap what the caller
	// may reach: the caller keeps only what every such level also allows. Shown as "Restrict".
	EntityAccessProfileModeIntersect EntityAccessProfileMode = "intersect"
)

// TableClientConfig represents global client configuration in the database
type TableClientConfig struct {
	ID                                      uint                           `gorm:"primaryKey;autoIncrement" json:"id"`
	DropExcessRequests                      bool                           `gorm:"default:false" json:"drop_excess_requests"`
	PrometheusLabelsJSON                    string                         `gorm:"type:text" json:"-"` // JSON serialized []string
	AllowedOriginsJSON                      string                         `gorm:"type:text" json:"-"` // JSON serialized []string
	AllowedHeadersJSON                      string                         `gorm:"type:text" json:"-"` // JSON serialized []string
	HeaderFilterConfigJSON                  string                         `gorm:"type:text" json:"-"` // JSON serialized GlobalHeaderFilterConfig
	ObjectStorageTagsJSON                   string                         `gorm:"type:text" json:"-"` // JSON serialized ObjectStorageTags; empty means default tags
	MetadataJSON                            string                         `gorm:"type:text" json:"-"` // JSON serialized map[string]any for UI/admin preferences (e.g. onboarding_dismissed). Bypasses config.json sync.
	InitialPoolSize                         int                            `gorm:"default:300" json:"initial_pool_size"`
	EnableLogging                           *bool                          `gorm:"default:true" json:"enable_logging"`
	DisableContentLogging                   bool                           `gorm:"default:false" json:"disable_content_logging"`          // DisableContentLogging controls whether sensitive content (inputs, outputs, embeddings, etc.) is logged
	RetainContentInObjectStorage            bool                           `gorm:"default:false" json:"retain_content_in_object_storage"` // When content logging is disabled, still offload content to object storage as hidden instead of dropping it
	DisableDBPingsInHealth                  bool                           `gorm:"default:false" json:"disable_db_pings_in_health"`
	DumpErrorsInConsoleLogs                 bool                           `gorm:"default:false" json:"dump_errors_in_console_logs"`       // Dump full error details to the server console logs
	DisableBifrostUserAgent                 bool                           `gorm:"default:false" json:"disable_bifrost_user_agent"`        // Send the HTTP library's default User-Agent to providers instead of bifrost/<version>
	LogRetentionDays                        int                            `gorm:"default:365" json:"log_retention_days" validate:"min=1"` // Number of days to retain logs (minimum 1 day)
	EnforceAuthOnInference                  bool                           `gorm:"default:false" json:"enforce_auth_on_inference"`
	EnforceGovernanceHeader                 bool                           `gorm:"" json:"enforce_governance_header"`
	EnforceSCIMAuth                         bool                           `gorm:"default:false" json:"enforce_scim_auth"`
	DualCredentialConflictBehavior          DualCredentialConflictBehavior `gorm:"column:dual_credential_conflict_behavior;type:varchar(20);not null;default:'prefer_idp'" json:"dual_credential_conflict_behavior"`
	SafeguardsClassifier                    *schemas.SafeguardsClassifier  `gorm:"column:safeguards_classifier;type:text;serializer:json" json:"safeguards_classifier"`
	SafeguardsClassifierThreshold           *int                           `gorm:"column:safeguards_classifier_threshold" json:"safeguards_classifier_threshold"`
	SafeguardsReviewerThreshold             *int                           `gorm:"column:safeguards_reviewer_threshold" json:"safeguards_reviewer_threshold"`
	ExtraFieldsPlacement                    ExtraFieldsPlacement           `gorm:"column:extra_fields_placement;type:varchar(20);not null;default:'body'" json:"extra_fields_placement"`
	EntityAccessProfileMode                 EntityAccessProfileMode        `gorm:"column:entity_access_profile_mode;type:varchar(20);not null;default:'union'" json:"entity_access_profile_mode"`
	MaxRequestBodySizeMB                    int                            `gorm:"default:100" json:"max_request_body_size_mb"`
	MCPAgentDepth                           int                            `gorm:"default:10" json:"mcp_agent_depth"`
	MCPToolExecutionTimeout                 int                            `gorm:"default:180" json:"mcp_tool_execution_timeout"`                      // Timeout for individual tool execution in seconds (default: 180)
	MCPCodeModeBindingLevel                 string                         `gorm:"default:server" json:"mcp_code_mode_binding_level"`                  // How tools are exposed in VFS: "server" or "tool"
	MCPToolSyncInterval                     int                            `gorm:"default:10" json:"mcp_tool_sync_interval"`                           // Global tool sync interval in minutes (default: 10, 0 = built-in default)
	MCPMaxProtocolVersion                   string                         `gorm:"type:varchar(20);default:''" json:"mcp_max_protocol_version"`        // Global cap on the MCP protocol version ("" or "auto" = newest)
	MCPServerMaxProtocolVersion             string                         `gorm:"type:varchar(20);default:''" json:"mcp_server_max_protocol_version"` // Cap on the MCP protocol version Bifrost's /mcp serves ("" or "auto" = newest)
	MCPDisableAutoToolInject                bool                           `gorm:"default:false" json:"mcp_disable_auto_tool_inject"`                  // When true, MCP tools are not injected into requests by default
	MCPMaxInstructionsPerClient             int                            `gorm:"default:0" json:"mcp_max_instructions_per_client"`                   // Byte bound on one server's forwarded instructions; 0 is the default
	MCPMaxInstructionsTotal                 int                            `gorm:"default:0" json:"mcp_max_instructions_total"`                        // Byte bound on the whole aggregate; 0 is the default
	MCPEnableTempTokenAuth                  bool                           `gorm:"default:false" json:"mcp_enable_temp_token_auth"`                    // When true, scoped temp tokens can authorize MCP per-user OAuth and per-user-headers auth pages. User-mode flows never mint regardless.
	MCPLastUserCredential                   bool                           `gorm:"default:false" json:"mcp_last_user_credential"`                      // Default for per_user_oauth MCP clients' last_user_credential: a caller's sign-in stands in for a dead admin discovery credential
	AsyncJobResultTTL                       int                            `gorm:"default:3600" json:"async_job_result_ttl"`                           // Default TTL for async job results in seconds (default: 3600 = 1 hour)
	RequiredHeadersJSON                     string                         `gorm:"type:text" json:"-"`                                                 // JSON serialized []string
	LoggingHeadersJSON                      string                         `gorm:"type:text" json:"-"`                                                 // JSON serialized []string
	HideDeletedVirtualKeysInFilters         bool                           `gorm:"default:false" json:"hide_deleted_virtual_keys_in_filters"`          // Hide deleted virtual keys in logs filter dropdowns
	DeleteExpiredVirtualKeys                bool                           `gorm:"default:false" json:"delete_expired_virtual_keys"`                   // Default for virtual keys without an explicit delete_after_expire: delete them once expired
	EnforceVKObjectOwnership                bool                           `gorm:"default:true" json:"enforce_vk_object_ownership"`                    // Restrict provider objects to the virtual key that created them
	SkipAccessProfileUserVirtualKeyCreation bool                           `gorm:"default:false" json:"skip_access_profile_user_virtual_key_creation"` // A user's first access profile does not create a virtual key for them
	SkipAccessProfileUserVirtualKeyDeletion bool                           `gorm:"default:false" json:"skip_access_profile_user_virtual_key_deletion"` // Losing the last access profile does not delete the user's virtual keys
	HiddenRequestTypesJSON                  string                         `gorm:"type:text" json:"-"`                                                 // JSON serialized []string of request types hidden from log reads
	UsageEstimationTokenizersJSON           string                         `gorm:"type:text" json:"-"`                                                 // JSON serialized []string of tokenizer families used to estimate a cancelled stream's usage
	RoutingChainMaxDepth                    int                            `gorm:"default:10" json:"routing_chain_max_depth"`                          // Maximum depth for routing rule chain evaluation (default: 10)
	MCPExternalClientURL                    string                         `gorm:"type:varchar(512)" json:"mcp_external_client_url,omitempty"`         // Public base URL used as redirect_uri when Bifrost acts as an OAuth client to upstream MCP servers
	MCPClientMetadataURL                    string                         `gorm:"type:varchar(512)" json:"mcp_client_metadata_url,omitempty"`         // Where Bifrost's Client ID Metadata Document is hosted, when not under mcp_external_client_url
	MCPOAuthClientName                      string                         `gorm:"column:mcp_oauth_client_name;type:varchar(255)" json:"mcp_oauth_client_name,omitempty"`
	MCPOAuthClientURI                       string                         `gorm:"column:mcp_oauth_client_uri;type:varchar(512)" json:"mcp_oauth_client_uri,omitempty"`
	MCPOAuthLogoURI                         string                         `gorm:"column:mcp_oauth_logo_uri;type:varchar(512)" json:"mcp_oauth_logo_uri,omitempty"`
	SkillsExternalClientURL                 string                         `gorm:"type:varchar(512)" json:"skills_external_client_url,omitempty"` // Public base URL for Skills Repository marketplaces; empty disables marketplace serving
	A2AStoreRawRequestResponse              bool                           `gorm:"column:a2a_store_raw_request_response;default:false" json:"a2a_store_raw_request_response"`
	A2AExternalClientURL                    string                         `gorm:"type:varchar(512)" json:"a2a_external_client_url,omitempty"`      // Public base URL used for Agent Gateway push-notification callback URLs and served agent card URLs
	WhitelistedRoutesJSON                   string                         `gorm:"type:text" json:"-"`                                              // JSON serialized []string
	AllowPerRequestContentStorageOverride   bool                           `gorm:"default:false" json:"allow_per_request_content_storage_override"` // Allow per-request override for content storage (e.g. long-term vs ephemeral)
	AllowPerRequestRawOverride              bool                           `gorm:"default:false" json:"allow_per_request_raw_override"`             // Allow per-request override for raw request/response storage
	AllowDirectKeys                         bool                           `gorm:"default:false" json:"allow_direct_keys"`                          // Allow callers to bypass the registered key pool via x-bf-direct-key header
	VKRotationCooldownNS                    int64                          `gorm:"column:vk_rotation_cooldown_ns;default:0" json:"-"`               // Rotation grace period in nanoseconds (Go duration encoding); 0 = previous value stops working immediately

	// Compat plugin feature flags
	CompatConvertTextToChat                   bool `gorm:"column:compat_convert_text_to_chat;default:false" json:"-"`
	CompatConvertChatToResponses              bool `gorm:"column:compat_convert_chat_to_responses;default:false" json:"-"`
	CompatShouldDropParams                    bool `gorm:"column:compat_should_drop_params;default:false" json:"-"`
	CompatShouldConvertParams                 bool `gorm:"column:compat_should_convert_params;default:false" json:"-"`
	CompatAzureDeepseek                       bool `gorm:"column:compat_azure_deepseek;default:false" json:"-"`
	CompatForceReasoningOnlyModelsToResponses bool `gorm:"column:compat_force_reasoning_only_models_to_responses;default:false" json:"-"`
	CompatConvertDecisionToResponses          bool `gorm:"column:compat_convert_decision_to_responses;default:false" json:"-"`

	// MCPOpenAPIMaxSpecMB limits an openapi MCP client's spec, in MiB; 0 is the built-in 32.
	// The explicit column name avoids GORM deriving "mcp_open_api_..." from the field name.
	MCPOpenAPIMaxSpecMB int `gorm:"column:mcp_openapi_max_spec_mb;default:0" json:"mcp_openapi_max_spec_mb"`

	// BifrostURL is the gateway's public base URL; empty leaves self URLs to the request.
	BifrostURL string `gorm:"column:bifrost_url;type:varchar(512)" json:"bifrost_url,omitempty"`
	// BifrostMCPAllowWrites gates /v1/mcp's non-GET /api tools; NULL is true. A pointer, so GORM
	// stores false instead of substituting a column default for the zero value.
	BifrostMCPAllowWrites *bool `gorm:"column:bifrost_mcp_allow_writes" json:"bifrost_mcp_allow_writes,omitempty"`

	// MCPServerAuthMode controls how /mcp authenticates inbound clients.
	// Stored as a plain varchar column so it can be read without JSON parsing.
	MCPServerAuthMode MCPServerAuthMode `gorm:"column:mcp_server_auth_mode;type:varchar(20);not null;default:'headers'" json:"mcp_server_auth_mode"`
	// OAuth2ServerConfigJSON holds the OAuth2 AS-specific settings (IssuerURL,
	// AuthCodeTTL, AccessTokenTTL) as a JSON blob. Only relevant when
	// MCPServerAuthMode is both or oauth. Deserialized into OAuth2ServerConfig
	// by AfterFind. The explicit column name avoids GORM deriving the leading
	// acronym as "o_auth2_..." from the field name.
	OAuth2ServerConfigJSON string `gorm:"column:oauth2_server_config_json;type:text" json:"-"`
	// WebhookConfigJSON holds the webhook delivery settings as a JSON blob,
	// deserialized into Webhooks by AfterFind.
	WebhookConfigJSON string `gorm:"column:webhook_config_json;type:text" json:"-"`
	// MCPCodeModeLimitsJSON holds the per-execution code mode limits as a JSON blob,
	// deserialized into MCPCodeModeLimits by AfterFind.
	MCPCodeModeLimitsJSON          string `gorm:"column:mcp_code_mode_limits_json;type:text" json:"-"`
	MCPOAuthPrivateAllowlistJSON   string `gorm:"column:mcp_oauth_private_allowlist_json;type:text" json:"-"`    // JSON serialized []string
	A2APrivateAllowlistJSON        string `gorm:"column:a2a_private_allowlist_json;type:text" json:"-"`          // JSON serialized []string
	MCPOAuthReturnURLAllowlistJSON string `gorm:"column:mcp_oauth_return_url_allowlist_json;type:text" json:"-"` // JSON serialized []string

	// Config hash is used to detect the changes synced from config.json file
	// Every time we sync the config.json file, we will update the config hash
	ConfigHash string `gorm:"type:varchar(255);null" json:"config_hash"`

	CreatedAt time.Time `gorm:"index;not null" json:"created_at"`
	UpdatedAt time.Time `gorm:"index;not null" json:"updated_at"`

	// Virtual fields for runtime use (not stored in DB)
	PrometheusLabels   []string                  `gorm:"-" json:"prometheus_labels"`
	AllowedOrigins     []string                  `gorm:"-" json:"allowed_origins,omitempty"`
	AllowedHeaders     []string                  `gorm:"-" json:"allowed_headers,omitempty"`
	RequiredHeaders    []string                  `gorm:"-" json:"required_headers,omitempty"`
	LoggingHeaders     []string                  `gorm:"-" json:"logging_headers,omitempty"`
	HiddenRequestTypes []string                  `gorm:"-" json:"hidden_request_types,omitempty"`
	WhitelistedRoutes  []string                  `gorm:"-" json:"whitelisted_routes,omitempty"`
	HeaderFilterConfig *GlobalHeaderFilterConfig `gorm:"-" json:"header_filter_config,omitempty"`
	ObjectStorageTags  ObjectStorageTags         `gorm:"-" json:"object_storage_tags,omitempty"`
	Metadata           map[string]any            `gorm:"-" json:"metadata,omitempty"`
	OAuth2ServerConfig *OAuth2ServerConfig       `gorm:"-" json:"oauth2_server_config,omitempty"`
	WebhookConfig      *WebhookConfig            `gorm:"-" json:"webhook_config,omitempty"`

	// UsageEstimationTokenizers is persisted as UsageEstimationTokenizersJSON.
	UsageEstimationTokenizers []string `gorm:"-" json:"usage_estimation_tokenizers,omitempty"`

	MCPCodeModeLimits *schemas.MCPCodeModeLimits `gorm:"-" json:"mcp_code_mode_limits,omitempty"` // Virtual: per-execution code mode limits

	MCPOAuthPrivateAllowlist   []string `gorm:"-" json:"mcp_oauth_private_allowlist,omitempty"`    // Virtual: private targets the MCP OAuth chain may reach
	A2APrivateAllowlist        []string `gorm:"-" json:"a2a_private_allowlist,omitempty"`          // Virtual: private targets the Agent Gateway may reach
	MCPOAuthReturnURLAllowlist []string `gorm:"-" json:"mcp_oauth_return_url_allowlist,omitempty"` // Virtual: origins an MCP OAuth callback may return to
}

// WebhookConfig holds global webhook delivery settings. Delivery
// tuning (retries, backoff, timeouts, payload caps) lives on each endpoint;
// only storage policy is global. Zero values fall back to the defaults,
// read at server startup.
type WebhookConfig struct {
	DeliveryHistoryRetentionDays int `json:"delivery_history_retention_days,omitempty"` // How long delivery history rows are kept (default: 30)
}

// DeliveryHistoryRetention returns the configured retention for webhook
// delivery history rows, falling back to the default (30 days) when unset.
// Safe on a nil receiver — nil means all defaults.
func (w *WebhookConfig) DeliveryHistoryRetention() time.Duration {
	if w == nil || w.DeliveryHistoryRetentionDays <= 0 {
		return 30 * 24 * time.Hour
	}
	return time.Duration(w.DeliveryHistoryRetentionDays) * 24 * time.Hour
}

// TableName sets the table name for each model
func (TableClientConfig) TableName() string { return "config_client" }

func (cc *TableClientConfig) BeforeSave(tx *gorm.DB) error {
	if cc.PrometheusLabels != nil {
		data, err := json.Marshal(cc.PrometheusLabels)
		if err != nil {
			return err
		}
		cc.PrometheusLabelsJSON = string(data)
	} else {
		cc.PrometheusLabelsJSON = "[]"
	}

	if cc.AllowedOrigins != nil {
		data, err := json.Marshal(cc.AllowedOrigins)
		if err != nil {
			return err
		}
		cc.AllowedOriginsJSON = string(data)
	} else {
		cc.AllowedOriginsJSON = "[]"
	}

	if cc.AllowedHeaders != nil {
		data, err := json.Marshal(cc.AllowedHeaders)
		if err != nil {
			return err
		}
		cc.AllowedHeadersJSON = string(data)
	} else {
		cc.AllowedHeadersJSON = "[]"
	}

	if cc.WhitelistedRoutes != nil {
		data, err := json.Marshal(cc.WhitelistedRoutes)
		if err != nil {
			return err
		}
		cc.WhitelistedRoutesJSON = string(data)
	} else {
		cc.WhitelistedRoutesJSON = "[]"
	}

	if cc.RequiredHeaders != nil {
		data, err := json.Marshal(cc.RequiredHeaders)
		if err != nil {
			return err
		}
		cc.RequiredHeadersJSON = string(data)
	} else {
		cc.RequiredHeadersJSON = "[]"
	}

	if cc.LoggingHeaders != nil {
		data, err := json.Marshal(cc.LoggingHeaders)
		if err != nil {
			return err
		}
		cc.LoggingHeadersJSON = string(data)
	} else {
		cc.LoggingHeadersJSON = "[]"
	}

	if cc.HiddenRequestTypes != nil {
		data, err := json.Marshal(cc.HiddenRequestTypes)
		if err != nil {
			return err
		}
		cc.HiddenRequestTypesJSON = string(data)
	} else {
		cc.HiddenRequestTypesJSON = "[]"
	}

	if cc.UsageEstimationTokenizers != nil {
		data, err := json.Marshal(cc.UsageEstimationTokenizers)
		if err != nil {
			return err
		}
		cc.UsageEstimationTokenizersJSON = string(data)
	} else {
		cc.UsageEstimationTokenizersJSON = "[]"
	}

	if cc.HeaderFilterConfig != nil {
		data, err := json.Marshal(cc.HeaderFilterConfig)
		if err != nil {
			return err
		}
		cc.HeaderFilterConfigJSON = string(data)
	} else {
		cc.HeaderFilterConfigJSON = ""
	}

	if cc.ObjectStorageTags != nil {
		data, err := cc.ObjectStorageTags.StorageJSON()
		if err != nil {
			return err
		}
		cc.ObjectStorageTagsJSON = data
	} else {
		cc.ObjectStorageTagsJSON = ""
	}

	// Metadata is preserved when nil — callers that DELETE+CREATE through
	// UpdateClientConfig must carry MetadataJSON forward explicitly, since the
	// API ClientConfig does not expose Metadata. A nil Metadata here means
	// "leave whatever MetadataJSON the caller set untouched."
	if cc.Metadata != nil {
		data, err := json.Marshal(cc.Metadata)
		if err != nil {
			return err
		}
		cc.MetadataJSON = string(data)
	}

	if cc.OAuth2ServerConfig != nil {
		data, err := cc.OAuth2ServerConfig.StorageJSON()
		if err != nil {
			return err
		}
		cc.OAuth2ServerConfigJSON = data
	} else {
		cc.OAuth2ServerConfigJSON = ""
	}

	if cc.WebhookConfig != nil {
		data, err := json.Marshal(cc.WebhookConfig)
		if err != nil {
			return err
		}
		cc.WebhookConfigJSON = string(data)
	} else {
		cc.WebhookConfigJSON = ""
	}

	if cc.MCPCodeModeLimits != nil {
		data, err := json.Marshal(cc.MCPCodeModeLimits)
		if err != nil {
			return err
		}
		cc.MCPCodeModeLimitsJSON = string(data)
	} else {
		cc.MCPCodeModeLimitsJSON = ""
	}

	if len(cc.MCPOAuthPrivateAllowlist) > 0 {
		data, err := json.Marshal(cc.MCPOAuthPrivateAllowlist)
		if err != nil {
			return err
		}
		cc.MCPOAuthPrivateAllowlistJSON = string(data)
	} else {
		cc.MCPOAuthPrivateAllowlistJSON = ""
	}
	if len(cc.MCPOAuthReturnURLAllowlist) > 0 {
		data, err := json.Marshal(cc.MCPOAuthReturnURLAllowlist)
		if err != nil {
			return err
		}
		cc.MCPOAuthReturnURLAllowlistJSON = string(data)
	} else {
		cc.MCPOAuthReturnURLAllowlistJSON = ""
	}
	if len(cc.A2APrivateAllowlist) > 0 {
		data, err := json.Marshal(cc.A2APrivateAllowlist)
		if err != nil {
			return err
		}
		cc.A2APrivateAllowlistJSON = string(data)
	} else {
		cc.A2APrivateAllowlistJSON = ""
	}

	return nil
}

// AfterFind hooks for deserialization
func (cc *TableClientConfig) AfterFind(tx *gorm.DB) error {
	if cc.PrometheusLabelsJSON != "" {
		if err := json.Unmarshal([]byte(cc.PrometheusLabelsJSON), &cc.PrometheusLabels); err != nil {
			return err
		}
	}

	if cc.AllowedOriginsJSON != "" {
		if err := json.Unmarshal([]byte(cc.AllowedOriginsJSON), &cc.AllowedOrigins); err != nil {
			return err
		}
	}

	if cc.AllowedHeadersJSON != "" {
		if err := json.Unmarshal([]byte(cc.AllowedHeadersJSON), &cc.AllowedHeaders); err != nil {
			return err
		}
	}

	if cc.WhitelistedRoutesJSON != "" {
		if err := json.Unmarshal([]byte(cc.WhitelistedRoutesJSON), &cc.WhitelistedRoutes); err != nil {
			return err
		}
	}

	if cc.RequiredHeadersJSON != "" {
		if err := json.Unmarshal([]byte(cc.RequiredHeadersJSON), &cc.RequiredHeaders); err != nil {
			return err
		}
	}

	if cc.LoggingHeadersJSON != "" {
		if err := json.Unmarshal([]byte(cc.LoggingHeadersJSON), &cc.LoggingHeaders); err != nil {
			return err
		}
	}

	if cc.HiddenRequestTypesJSON != "" {
		if err := json.Unmarshal([]byte(cc.HiddenRequestTypesJSON), &cc.HiddenRequestTypes); err != nil {
			return err
		}
	}

	if cc.UsageEstimationTokenizersJSON != "" {
		if err := json.Unmarshal([]byte(cc.UsageEstimationTokenizersJSON), &cc.UsageEstimationTokenizers); err != nil {
			return err
		}
	}

	if cc.HeaderFilterConfigJSON != "" {
		var headerFilterConfig GlobalHeaderFilterConfig
		if err := json.Unmarshal([]byte(cc.HeaderFilterConfigJSON), &headerFilterConfig); err != nil {
			return err
		}
		cc.HeaderFilterConfig = &headerFilterConfig
	}

	if cc.ObjectStorageTagsJSON != "" {
		var objectStorageTags ObjectStorageTags
		if err := json.Unmarshal([]byte(cc.ObjectStorageTagsJSON), &objectStorageTags); err != nil {
			return err
		}
		cc.ObjectStorageTags = objectStorageTags
	}

	if cc.MetadataJSON != "" {
		var metadata map[string]any
		if err := json.Unmarshal([]byte(cc.MetadataJSON), &metadata); err != nil {
			return err
		}
		cc.Metadata = metadata
	} else {
		cc.Metadata = nil
	}

	if cc.OAuth2ServerConfigJSON != "" {
		var authCfg OAuth2ServerConfig
		if err := json.Unmarshal([]byte(cc.OAuth2ServerConfigJSON), &authCfg); err != nil {
			return err
		}
		cc.OAuth2ServerConfig = &authCfg
	} else {
		cc.OAuth2ServerConfig = nil
	}

	if cc.WebhookConfigJSON != "" {
		var webhooksCfg WebhookConfig
		if err := json.Unmarshal([]byte(cc.WebhookConfigJSON), &webhooksCfg); err != nil {
			return err
		}
		cc.WebhookConfig = &webhooksCfg
	} else {
		cc.WebhookConfig = nil
	}

	if cc.MCPCodeModeLimitsJSON != "" {
		var limits schemas.MCPCodeModeLimits
		if err := json.Unmarshal([]byte(cc.MCPCodeModeLimitsJSON), &limits); err != nil {
			return err
		}
		cc.MCPCodeModeLimits = &limits
	} else {
		cc.MCPCodeModeLimits = nil
	}

	if cc.MCPOAuthPrivateAllowlistJSON != "" {
		if err := json.Unmarshal([]byte(cc.MCPOAuthPrivateAllowlistJSON), &cc.MCPOAuthPrivateAllowlist); err != nil {
			return err
		}
	} else {
		cc.MCPOAuthPrivateAllowlist = nil
	}
	if cc.MCPOAuthReturnURLAllowlistJSON != "" {
		if err := json.Unmarshal([]byte(cc.MCPOAuthReturnURLAllowlistJSON), &cc.MCPOAuthReturnURLAllowlist); err != nil {
			return err
		}
	} else {
		cc.MCPOAuthReturnURLAllowlist = nil
	}
	if cc.A2APrivateAllowlistJSON != "" {
		if err := json.Unmarshal([]byte(cc.A2APrivateAllowlistJSON), &cc.A2APrivateAllowlist); err != nil {
			return err
		}
	} else {
		cc.A2APrivateAllowlist = nil
	}

	return nil
}
