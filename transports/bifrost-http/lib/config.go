// Package lib provides core functionality for the Bifrost HTTP service,
// including context propagation, header management, and integration with monitoring systems.
package lib

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/agent"
	"github.com/maximhq/bifrost/core/mcp"
	mcputils "github.com/maximhq/bifrost/core/mcp/utils"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/core/streamusage"
	"github.com/maximhq/bifrost/framework"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/maximhq/bifrost/framework/envutils"
	"github.com/maximhq/bifrost/framework/featureflags"
	"github.com/maximhq/bifrost/framework/kvstore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/mcp_headers"
	"github.com/maximhq/bifrost/framework/mcpcatalog"
	"github.com/maximhq/bifrost/framework/mcpdiscovery"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/oauth2"
	"github.com/maximhq/bifrost/framework/objectstore"
	"github.com/maximhq/bifrost/framework/openapimcp"
	plugins "github.com/maximhq/bifrost/framework/plugins"
	"github.com/maximhq/bifrost/framework/vectorstore"
	"github.com/maximhq/bifrost/plugins/compat"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/plugins/logging"
	"github.com/maximhq/bifrost/plugins/maxim"
	"github.com/maximhq/bifrost/plugins/otel"
	"github.com/maximhq/bifrost/plugins/prompts"
	"github.com/maximhq/bifrost/plugins/routing"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/plugins/routing/rules"
	"github.com/maximhq/bifrost/plugins/semanticcache"
	"github.com/maximhq/bifrost/plugins/telemetry"
	"gorm.io/gorm"
)

// StreamChunkInterceptor intercepts streaming chunks before they're sent to clients.
// Implementations can modify, filter, or observe chunks in real-time.
// This interface enables proper dependency injection for streaming handlers.
type StreamChunkInterceptor interface {
	// InterceptChunk processes a chunk before it's written to the client.
	// Returns the (potentially modified) chunk, or nil to skip the chunk entirely.
	InterceptChunk(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, chunk *schemas.BifrostStreamChunk) (*schemas.BifrostStreamChunk, error)
}

// HandlerStore provides access to runtime configuration values for handlers.
// This interface allows handlers to access only the configuration they need
// without depending on the entire ConfigStore, improving testability and decoupling.
type HandlerStore interface {
	// GetHeaderMatcher returns the precompiled header matcher for header filtering
	GetHeaderMatcher() *HeaderMatcher
	// GetStreamChunkInterceptor returns the interceptor for streaming chunks.
	// Returns nil if no plugins are loaded or streaming interception is not needed.
	GetStreamChunkInterceptor() StreamChunkInterceptor
	// GetAsyncJobExecutor returns the cached async job executor.
	// Returns nil if LogsStore or governance plugin is not configured.
	GetAsyncJobExecutor() *logstore.AsyncJobExecutor
	// GetAsyncJobResultTTL returns the default TTL for async job results in seconds.
	GetAsyncJobResultTTL() int
	// GetKVStore returns the shared in-memory kvstore instance.
	// Returns nil if not initialized.
	GetKVStore() *kvstore.Store
	// GetMCPHeaderCombinedAllowlist returns the combined allowlist for MCP headers
	GetMCPHeaderCombinedAllowlist() schemas.WhiteList
	// ShouldAllowPerRequestStorageOverride returns whether per-request overrides for content storage are permitted
	ShouldAllowPerRequestStorageOverride() bool
	// ShouldAllowPerRequestRawOverride returns whether per-request overrides for raw request/response visibility are permitted
	ShouldAllowPerRequestRawOverride() bool
	// ShouldAllowDirectKeys returns whether callers may bypass the registered key pool via x-bf-direct-key header
	ShouldAllowDirectKeys() bool
	// ShouldSendExtraFieldsInHeaders returns whether inference responses carry extra_fields as headers instead of in the body
	ShouldSendExtraFieldsInHeaders() bool
	// ShouldCaptureClientIP returns whether request logs record the caller's IP (logs_store.capture_client_ip)
	ShouldCaptureClientIP() bool
	// IsProviderConfigured reports whether provider has a configuration on this gateway
	IsProviderConfigured(provider schemas.ModelProvider) bool
	// GetCustomProviderPassthrough returns a custom provider's base provider type and whether it
	// opted in to HTTP passthrough; ok is false when provider is not a configured custom provider
	GetCustomProviderPassthrough(provider schemas.ModelProvider) (baseProvider schemas.ModelProvider, enabled bool, ok bool)
	// GetMCPExternalClientURL returns the configured external base URL Bifrost uses as the
	// redirect_uri when acting as an OAuth client to upstream MCP servers, or empty string
	// if not configured (falls back to dynamic Host-header-based URL).
	GetMCPExternalClientURL() string
}

// Retry backoff constants for validation
const (
	MinRetryBackoff = 100 * time.Millisecond     // Minimum retry backoff: 100ms
	MaxRetryBackoff = 1000000 * time.Millisecond // Maximum retry backoff: 1000000ms (1000 seconds)
)

const (
	DBLookupMaxRetries = 5
	DBLookupDelay      = 1 * time.Second
)

const (
	// SourceOfTruthSplit preserves the current DB/config.json merge behavior.
	SourceOfTruthSplit = "split"
	// SourceOfTruthConfigJSON makes present config.json sections authoritative during startup sync.
	SourceOfTruthConfigJSON = "config.json"
)

// getWeight safely dereferences a *float64 weight pointer, returning 1.0 as default if nil.
// This allows distinguishing between "not set" (nil -> 1.0) and "explicitly set to 0" (0.0).
func getWeight(w *float64) float64 {
	if w == nil {
		return 1.0
	}
	return *w
}

// BuiltinPluginNames is the canonical list of built-in plugin names.
// It is the single source of truth — update here when adding or removing a built-in plugin.
var builtinPluginNames = []string{
	telemetry.PluginName,
	prompts.PluginName,
	logging.PluginName,
	governance.PluginName,
	otel.PluginName,
	semanticcache.PluginName,
	compat.PluginName,
	maxim.PluginName,
	routing.PluginName,
}

func GetBuiltinPluginNames() []string {
	return slices.Clone(builtinPluginNames)
}

// IsBuiltinPlugin checks if a plugin is a built-in plugin
func IsBuiltinPlugin(name string) bool {
	return slices.Contains(builtinPluginNames, name)
}

// pluginOrderInfo stores ordering metadata for a plugin.
type pluginOrderInfo struct {
	Placement schemas.PluginPlacement
	Order     int
}

type ServerConfig struct {
	ReadBufferSize int    `json:"read_buffer_size,omitempty"`
	BasePath       string `json:"base_path,omitempty"` // URL path prefix behind a reverse proxy, e.g. "/bifrost"; see ResolveBasePath

	// BodyBufferPoolLimitBytes caps the request-body buffer a pooled keep-alive
	// connection keeps between requests; larger buffers are released after each
	// request. Not set uses DefaultBodyBufferPoolLimitBytes and 0 means unlimited, so
	// it is a pointer to tell the two apart. See ApplyBodyBufferPoolLimit. Deploy-time
	// only - read from config.json at startup.
	BodyBufferPoolLimitBytes *int `json:"body_buffer_pool_limit_bytes,omitempty"`

	// PluginDownloadPrivateAllowlist lists hostnames, IPs, and CIDR ranges that custom
	// plugin (.so) downloads may reach even when they resolve to a private/loopback/
	// link-local/CGNAT address (blocked by default to prevent SSRF). Use only for trusted
	// internal artifact hosts. Deploy-time only - read from config.json/environment at
	// startup, never settable via the plugin admin API. Invalid entries fail server startup.
	PluginDownloadPrivateAllowlist []string `json:"plugin_download_private_allowlist,omitempty"`

	// A2AGRPCBaseDomain and A2AGRPCPort enable the Agent Gateway's shared gRPC
	// listener and the per-agent hostnames advertised on served cards
	// (<agent-name>.<base-domain>:<port>). The operator must point a wildcard DNS
	// record for *.<base-domain> at this server; requests are routed to the agent
	// named by the first DNS label of the dialed authority. Agent names longer
	// than 63 characters cannot form a DNS label and are not served over gRPC.
	// A2AGRPCPort is the advertised (public) port; when a load balancer or port
	// mapping sits in front, the BIFROST_A2A_GRPC_LISTEN_PORT environment
	// variable overrides the local bind port without changing what cards
	// advertise. Deploy-time only: all values are read at startup and gRPC stays
	// disabled while the domain or advertised port is unset.
	A2AGRPCBaseDomain            string `json:"a2a_grpc_base_domain,omitempty"`
	A2AGRPCPort                  int    `json:"a2a_grpc_port,omitempty"`
	A2AAllowPrivatePushCallbacks bool   `json:"a2a_allow_private_push_callbacks,omitempty"` // test environments only; default false
}

// ConfigData represents the configuration data for the Bifrost HTTP transport.
// It contains the client configuration, provider configurations, MCP configuration,
// vector store configuration, config store configuration, and logs store configuration.
type ConfigData struct {
	// Version controls how empty arrays in allow-list fields are interpreted when loading
	// from config.json. Omitting this field or setting it to 2 uses v1.5.0+ semantics:
	// empty = deny all, ["*"] = allow all. Setting it to 1 restores v1.4.x semantics:
	// empty = allow all (equivalent to ["*"]).
	Version           int                       `json:"version,omitempty"`
	EnvLabel          string                    `json:"env_label,omitempty"`
	DisableOnboarding *bool                     `json:"disable_onboarding,omitempty"` // Hides the UI setup checklist without touching the config store
	Server            *ServerConfig             `json:"server,omitempty"`
	SourceOfTruth     string                    `json:"source_of_truth,omitempty"`
	Client            *configstore.ClientConfig `json:"client"`
	EncryptionKey     *schemas.SecretVar        `json:"encryption_key"`
	// Deprecated: Use GovernanceConfig.AuthConfig instead
	AuthConfig *configstore.AuthConfig `json:"auth_config,omitempty"`
	// SetupToken is the operator-provisioned bootstrap secret required to create the
	// very first admin account (see AuthMiddleware.bootstrapToken). It is never
	// persisted to the config store — only read from this file (or, when absent here,
	// the BIFROST_SETUP_TOKEN env var) — so every node in a multi-node deployment reads
	// the same value from its own identical config/env rather than relying on a
	// per-process generated value.
	SetupToken         *schemas.SecretVar                    `json:"setup_token,omitempty"`
	Providers          map[string]configstore.ProviderConfig `json:"providers"`
	FrameworkConfig    *framework.FrameworkConfig            `json:"framework,omitempty"`
	MCP                *schemas.MCPConfig                    `json:"mcp,omitempty"`
	Webhooks           []*WebhookEndpointConfig              `json:"webhooks,omitempty"`
	Agents             []*AgentRegistrationFileConfig        `json:"agents,omitempty"`
	Relays             []*schemas.RelayConfig                `json:"relays,omitempty"`
	DatasheetOverrides []DatasheetOverrideFileConfig         `json:"datasheet_overrides,omitempty"`
	ModelRouters       []configstore.ModelRouter             `json:"model_routers,omitempty"`
	Governance         *configstore.GovernanceConfig         `json:"governance,omitempty"`
	VectorStoreConfig  *vectorstore.Config                   `json:"vector_store,omitempty"`
	ConfigStoreConfig  *configstore.Config                   `json:"config_store,omitempty"`
	LogsStoreConfig    *logstore.Config                      `json:"logs_store,omitempty"`
	Plugins            []*schemas.PluginConfig               `json:"plugins,omitempty"`
	WebSocket          *schemas.WebSocketConfig              `json:"websocket,omitempty"`
	FeatureFlags       *FeatureFlagsFileConfig               `json:"feature_flags,omitempty"`
	// ProxyConfig is the global outbound proxy (the dashboard's proxy settings page), not a
	// provider's own proxy_config.
	ProxyConfig *GlobalProxyFileConfig `json:"proxy_config,omitempty"`
	// Warp is the Warp settings page (models, behaviour, log search, topics).
	Warp *WarpFileConfig `json:"warp,omitempty"`

	presentSections           map[string]bool
	presentGovernanceSections map[string]bool
	presentMCPSections        map[string]bool
	SkillsRegistry            *SkillsRegistryConfig `json:"skills_registry,omitempty"`
	rejectedMCPClients        map[string]bool       // file clients dropped while loading, by name; a config.json sync keeps their stored clients
	rejectedMCPClientIDs      map[string]bool       // the same clients by their declared client_id, for a renamed entry
}

// rejectMCPClient records a file client dropped while loading, so a config.json
// sync keeps the stored client it names, by name or by declared client_id.
func (cd *ConfigData) rejectMCPClient(c *schemas.MCPClientConfig) {
	if cd.rejectedMCPClients == nil {
		cd.rejectedMCPClients = map[string]bool{}
	}
	cd.rejectedMCPClients[c.Name] = true
	if c.ID != "" {
		if cd.rejectedMCPClientIDs == nil {
			cd.rejectedMCPClientIDs = map[string]bool{}
		}
		cd.rejectedMCPClientIDs[c.ID] = true
	}
}

// SkillsRegistryConfig defines declarative skill definitions in config.json.
type SkillsRegistryConfig struct {
	Enabled *bool                 `json:"enabled,omitempty"`
	Skills  []SkillsRegistryEntry `json:"skills,omitempty"`
}

// SkillsRegistryEntry describes a single skill to reconcile from config.json.
type SkillsRegistryEntry struct {
	Name             string                 `json:"name"`
	Description      string                 `json:"description"`
	License          string                 `json:"license,omitempty"`
	Compatibility    string                 `json:"compatibility,omitempty"`
	AllowedTools     string                 `json:"allowed_tools,omitempty"`
	ExtraFrontmatter map[string]interface{} `json:"extra_frontmatter,omitempty"`
	Metadata         map[string]string      `json:"metadata,omitempty"`
	SkillMDBody      string                 `json:"skill_md_body"`
	Version          string                 `json:"version"`
	Files            []SkillsRegistryFile   `json:"files,omitempty"`
}

// SkillsRegistryFile describes a file attached to a config-defined skill.
type SkillsRegistryFile struct {
	Path       string `json:"path"`
	SourceType string `json:"source_type"`
	// Source-type-specific fields
	URL     string `json:"url,omitempty"`     // for source_type "url"
	Content string `json:"content,omitempty"` // for source_type "text"
	DataURL string `json:"dataurl,omitempty"` // for source_type "dataurl"
}

// FeatureFlagsFileConfig is the config.json / Helm shape for feature flag
// boot overrides. Values declared here win over DB overrides and are
// rendered as "locked" in the UI so operators must edit config.json (or
// re-deploy Helm) to change them.
type FeatureFlagsFileConfig struct {
	Flags map[string]FeatureFlagFileValue `json:"flags"`
}

// FeatureFlagFileValue accepts either a JSON literal bool or a string. The
// string form supports the same "env.NAME" indirection used elsewhere in
// config.json (encryption_key, provider creds), so Helm can flip flags via
// container env vars without re-templating the JSON. Recognized truthy
// string values are "true", "1", "yes", "on" (case-insensitive); anything
// else parses as false.
type FeatureFlagFileValue struct {
	Enabled bool `json:"enabled"`
}

// UnmarshalJSON accepts {"enabled": true} (literal bool), {"enabled": "true"}
// (string literal), or {"enabled": "env.BIFROST_FOO"} (env-var indirection).
// The string form is critical for Helm because chart values are stringly
// typed when sourced from env vars.
func (v *FeatureFlagFileValue) UnmarshalJSON(data []byte) error {
	var raw struct {
		Enabled json.RawMessage `json:"enabled"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if len(raw.Enabled) == 0 {
		return nil
	}
	// Literal bool path.
	var asBool bool
	if err := json.Unmarshal(raw.Enabled, &asBool); err == nil {
		v.Enabled = asBool
		return nil
	}
	// String path: literal "true"/"false" or "env.X" indirection.
	var asStr string
	if err := json.Unmarshal(raw.Enabled, &asStr); err != nil {
		return fmt.Errorf("feature flag enabled: must be bool or string, got %s", string(raw.Enabled))
	}
	resolved := asStr
	if envKey, ok := strings.CutPrefix(asStr, "env."); ok {
		resolved = os.Getenv(envKey)
	}
	switch strings.ToLower(strings.TrimSpace(resolved)) {
	case "true", "1", "yes", "on":
		v.Enabled = true
	default:
		v.Enabled = false
	}
	return nil
}

// WebhookEndpointConfig declares one webhook endpoint in config.json.
// The secret is optional and best supplied as an env reference; when absent
// one is generated at creation time. The tuning knobs are optional; zero
// means "use the delivery worker's default".
type WebhookEndpointConfig struct {
	ID                  string                           `json:"id,omitempty"`
	Name                string                           `json:"name"`
	URL                 string                           `json:"url"`
	Secret              *schemas.SecretVar               `json:"secret,omitempty"`
	Events              []configstoreTables.WebhookEvent `json:"events"`
	Headers             map[string]schemas.SecretVar     `json:"headers,omitempty"`
	IncludeResponse     bool                             `json:"include_response,omitempty"`
	AllowPrivateNetwork bool                             `json:"allow_private_network,omitempty"`
	Disabled            bool                             `json:"disabled,omitempty"`

	MaxRetries                 int `json:"max_retries,omitempty"`
	RetryBackoffInitialSeconds int `json:"retry_backoff_initial_seconds,omitempty"`
	RetryBackoffMaxSeconds     int `json:"retry_backoff_max_seconds,omitempty"`
	AttemptTimeoutSeconds      int `json:"attempt_timeout_seconds,omitempty"`
	MaxResponsePayloadKBs      int `json:"max_response_payload_kbs,omitempty"`
	MaxConcurrentDeliveries    int `json:"max_concurrent_deliveries,omitempty"`
}

// toTable converts a file declaration into the table model.
func (w *WebhookEndpointConfig) toTable() *configstoreTables.TableWebhookEndpoint {
	return &configstoreTables.TableWebhookEndpoint{
		ID:                         w.ID,
		Name:                       w.Name,
		URL:                        w.URL,
		Secret:                     w.Secret,
		Events:                     w.Events,
		Headers:                    w.Headers,
		IncludeResponse:            w.IncludeResponse,
		AllowPrivateNetwork:        w.AllowPrivateNetwork,
		Disabled:                   w.Disabled,
		MaxRetries:                 w.MaxRetries,
		RetryBackoffInitialSeconds: w.RetryBackoffInitialSeconds,
		RetryBackoffMaxSeconds:     w.RetryBackoffMaxSeconds,
		AttemptTimeoutSeconds:      w.AttemptTimeoutSeconds,
		MaxResponsePayloadKBs:      w.MaxResponsePayloadKBs,
		MaxConcurrentDeliveries:    w.MaxConcurrentDeliveries,
	}
}

// AgentRegistrationFileConfig declares one Agent Gateway registration in
// config.json. It mirrors the create API's request shape: enabled defaults to
// true when omitted, virtual_key_ids declares the exact grant set, and
// timestamps plus the config hash are server-managed. Auth secrets accept the
// usual env./vault. references.
type AgentRegistrationFileConfig struct {
	Name                                   string                `json:"name"`
	AgentCardURL                           string                `json:"agent_card_url"`
	Enabled                                *bool                 `json:"enabled,omitempty"`
	AllowByDefault                         bool                  `json:"allow_by_default,omitempty"`
	ForwardAcceptedCredential              bool                  `json:"forward_accepted_credential,omitempty"`
	ForwardAcceptedCredentialOverridesAuth bool                  `json:"forward_accepted_credential_overrides_auth,omitempty"`
	DiscoveryAuth                          *schemas.UpstreamAuth `json:"discovery_auth,omitempty"`
	RuntimeAuth                            *schemas.UpstreamAuth `json:"runtime_auth,omitempty"`
	CredentialOrigins                      []string              `json:"credential_origins,omitempty"`
	VirtualKeyIDs                          []string              `json:"virtual_key_ids,omitempty"`
}

// agentFileNamePattern matches the agent manager's name rule: a lowercase
// URL-safe slug, because the name appears in gateway URLs and grant rows.
var agentFileNamePattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// validate applies the minimal subset of the agent manager's create-time
// validation that a file declaration must pass before touching the store.
// The manager re-validates everything else when the gateway is initialized.
func (a *AgentRegistrationFileConfig) validate() error {
	name := strings.TrimSpace(a.Name)
	if name == "" || len(name) > 255 || !agentFileNamePattern.MatchString(name) {
		return errors.New("name must be 1-255 lowercase ASCII letters, numbers, or single hyphens, and must start and end with a letter or number")
	}
	parsed, err := url.ParseRequestURI(a.AgentCardURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return errors.New("agent_card_url must be an absolute HTTP(S) URL without user info")
	}
	_, err = agent.ValidateCredentialOrigins(a.CredentialOrigins)
	return err
}

// toRegistration converts a file declaration into the domain model the
// configstore CRUD accepts. Slices are sorted to match the API create path so
// hashing and grant writes stay deterministic.
func (a *AgentRegistrationFileConfig) toRegistration() *schemas.AgentRegistration {
	enabled := true
	if a.Enabled != nil {
		enabled = *a.Enabled
	}
	ids := slices.Clone(a.VirtualKeyIDs)
	sort.Strings(ids)
	origins, _ := agent.ValidateCredentialOrigins(a.CredentialOrigins)
	now := time.Now().UTC()
	return &schemas.AgentRegistration{
		Name:                                   strings.TrimSpace(a.Name),
		AgentCardURL:                           a.AgentCardURL,
		Enabled:                                enabled,
		AllowByDefault:                         a.AllowByDefault,
		ForwardAcceptedCredential:              a.ForwardAcceptedCredential,
		ForwardAcceptedCredentialOverridesAuth: a.ForwardAcceptedCredentialOverridesAuth,
		DiscoveryAuth:                          a.DiscoveryAuth,
		RuntimeAuth:                            a.RuntimeAuth,
		CredentialOrigins:                      origins,
		VirtualKeyIDs:                          ids,
		CreatedAt:                              now,
		UpdatedAt:                              now,
	}
}

// normalizeSourceOfTruth returns the configured source-of-truth mode, defaulting to split.
func normalizeSourceOfTruth(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", SourceOfTruthSplit:
		return SourceOfTruthSplit
	case SourceOfTruthConfigJSON:
		return SourceOfTruthConfigJSON
	default:
		// Unknown values fall back to split rather than persisting an invalid
		// mode. Schema validation rejects unknown values upstream; this guards
		// any path that bypasses it so reconciliation never acts on garbage.
		logger.Warn("unknown source_of_truth %q, defaulting to %q", value, SourceOfTruthSplit)
		return SourceOfTruthSplit
	}
}

// isConfigJSONSourceOfTruth reports whether present config.json sections own reconciliation.
func (cd *ConfigData) isConfigJSONSourceOfTruth() bool {
	if cd == nil {
		return false
	}
	return normalizeSourceOfTruth(cd.SourceOfTruth) == SourceOfTruthConfigJSON
}

// sectionPresent reports whether a top-level config.json section was explicitly provided.
func (cd *ConfigData) sectionPresent(name string) bool {
	if cd == nil {
		return false
	}
	if cd.presentSections != nil {
		return cd.presentSections[name]
	}
	switch name {
	case "client":
		return cd.Client != nil
	case "providers":
		return cd.Providers != nil
	case "mcp":
		return cd.MCP != nil
	case "agents":
		return cd.Agents != nil
	case "relays":
		return cd.Relays != nil
	case "datasheet_overrides":
		return cd.DatasheetOverrides != nil
	case "model_routers":
		return cd.ModelRouters != nil
	case "governance":
		return cd.Governance != nil
	case "plugins":
		return cd.Plugins != nil
	case "framework":
		return cd.FrameworkConfig != nil
	case "vector_store":
		return cd.VectorStoreConfig != nil
	case "logs_store":
		return cd.LogsStoreConfig != nil
	case "config_store":
		return cd.ConfigStoreConfig != nil
	default:
		return false
	}
}

// mcpSectionPresent reports whether a field under the top-level "mcp" object was explicitly
// provided in config.json (e.g. "virtual_mcps", "client_configs"). Used to decide whether
// config.json is the source of truth for that MCP subsection.
func (cd *ConfigData) mcpSectionPresent(name string) bool {
	return cd.presentMCPSections[name]
}

// governanceSectionPresent reports whether a governance collection was explicitly provided.
func (cd *ConfigData) governanceSectionPresent(name string) bool {
	if cd == nil || cd.Governance == nil {
		return false
	}
	if cd.presentGovernanceSections != nil {
		return cd.presentGovernanceSections[name]
	}
	switch name {
	case "virtual_keys":
		return cd.Governance.VirtualKeys != nil
	case "teams":
		return cd.Governance.Teams != nil
	case "customers":
		return cd.Governance.Customers != nil
	case "budgets":
		return cd.Governance.Budgets != nil
	case "rate_limits":
		return cd.Governance.RateLimits != nil
	case "model_configs":
		return cd.Governance.ModelConfigs != nil
	case "providers":
		return cd.Governance.Providers != nil
	case "routing_rules":
		return cd.Governance.RoutingRules != nil
	case "pricing_overrides":
		return cd.Governance.PricingOverrides != nil
	default:
		return false
	}
}

// UnmarshalJSON unmarshals the ConfigData from JSON using internal unmarshallers
// for VectorStoreConfig, ConfigStoreConfig, and LogsStoreConfig to ensure proper
// type safety and configuration parsing.
func (cd *ConfigData) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("failed to inspect config data: %w", err)
	}
	cd.presentSections = make(map[string]bool, len(raw))
	for key := range raw {
		cd.presentSections[key] = true
	}

	// First, unmarshal into a temporary struct to get all fields except the complex configs
	type TempConfigData struct {
		Version            int                                   `json:"version,omitempty"`
		EnvLabel           string                                `json:"env_label,omitempty"`
		DisableOnboarding  *bool                                 `json:"disable_onboarding,omitempty"`
		SourceOfTruth      string                                `json:"source_of_truth,omitempty"`
		FrameworkConfig    json.RawMessage                       `json:"framework,omitempty"`
		Server             *ServerConfig                         `json:"server,omitempty"`
		Client             *configstore.ClientConfig             `json:"client"`
		EncryptionKey      *schemas.SecretVar                    `json:"encryption_key"`
		AuthConfig         *configstore.AuthConfig               `json:"auth_config,omitempty"`
		SetupToken         *schemas.SecretVar                    `json:"setup_token,omitempty"`
		Providers          map[string]configstore.ProviderConfig `json:"providers"`
		MCP                *schemas.MCPConfig                    `json:"mcp,omitempty"`
		Webhooks           []*WebhookEndpointConfig              `json:"webhooks,omitempty"`
		Agents             []*AgentRegistrationFileConfig        `json:"agents,omitempty"`
		Relays             []*schemas.RelayConfig                `json:"relays,omitempty"`
		DatasheetOverrides []DatasheetOverrideFileConfig         `json:"datasheet_overrides,omitempty"`
		ModelRouters       []configstore.ModelRouter             `json:"model_routers,omitempty"`
		Governance         *configstore.GovernanceConfig         `json:"governance,omitempty"`
		VectorStoreConfig  json.RawMessage                       `json:"vector_store,omitempty"`
		ConfigStoreConfig  json.RawMessage                       `json:"config_store,omitempty"`
		LogsStoreConfig    json.RawMessage                       `json:"logs_store,omitempty"`
		Plugins            []*schemas.PluginConfig               `json:"plugins,omitempty"`
		WebSocket          *schemas.WebSocketConfig              `json:"websocket,omitempty"`
		FeatureFlags       *FeatureFlagsFileConfig               `json:"feature_flags,omitempty"`
		ProxyConfig        *GlobalProxyFileConfig                `json:"proxy_config,omitempty"`
		Warp               *WarpFileConfig                       `json:"warp,omitempty"`
		SkillsRegistry     *SkillsRegistryConfig                 `json:"skills_registry,omitempty"`
	}

	var temp TempConfigData
	if err := json.Unmarshal(data, &temp); err != nil {
		return fmt.Errorf("failed to unmarshal config data: %w", err)
	}

	// Set simple fields
	cd.Version = temp.Version
	cd.EnvLabel = temp.EnvLabel
	cd.DisableOnboarding = temp.DisableOnboarding
	cd.SourceOfTruth = normalizeSourceOfTruth(temp.SourceOfTruth)
	cd.Client = temp.Client
	cd.Server = temp.Server
	cd.EncryptionKey = temp.EncryptionKey
	cd.AuthConfig = temp.AuthConfig
	cd.SetupToken = temp.SetupToken
	cd.Providers = temp.Providers
	cd.MCP = temp.MCP
	cd.Webhooks = temp.Webhooks
	cd.Agents = temp.Agents
	cd.Relays = temp.Relays
	cd.DatasheetOverrides = temp.DatasheetOverrides
	cd.ModelRouters = temp.ModelRouters
	cd.Governance = temp.Governance
	cd.Plugins = temp.Plugins
	cd.WebSocket = temp.WebSocket
	cd.FeatureFlags = temp.FeatureFlags
	cd.ProxyConfig = temp.ProxyConfig
	cd.Warp = temp.Warp
	cd.presentGovernanceSections = nil
	if rawGovernance, ok := raw["governance"]; ok && len(rawGovernance) > 0 {
		var rawGovernanceFields map[string]json.RawMessage
		if err := json.Unmarshal(rawGovernance, &rawGovernanceFields); err == nil {
			cd.presentGovernanceSections = make(map[string]bool, len(rawGovernanceFields))
			for key := range rawGovernanceFields {
				cd.presentGovernanceSections[key] = true
			}
		}
	}
	cd.presentMCPSections = nil
	if rawMCP, ok := raw["mcp"]; ok && len(rawMCP) > 0 {
		var rawMCPFields map[string]json.RawMessage
		if err := json.Unmarshal(rawMCP, &rawMCPFields); err == nil {
			cd.presentMCPSections = make(map[string]bool, len(rawMCPFields))
			for key := range rawMCPFields {
				cd.presentMCPSections[key] = true
			}
		}
	}
	cd.SkillsRegistry = temp.SkillsRegistry
	// Initialize providers map if nil
	if cd.Providers == nil {
		cd.Providers = make(map[string]configstore.ProviderConfig)
	}

	// Parse VectorStoreConfig using its internal unmarshaler
	if len(temp.VectorStoreConfig) > 0 {
		var vectorStoreConfig vectorstore.Config
		if err := json.Unmarshal(temp.VectorStoreConfig, &vectorStoreConfig); err != nil {
			return fmt.Errorf("failed to unmarshal vector store config: %w", err)
		}
		cd.VectorStoreConfig = &vectorStoreConfig
	}

	// Parse FrameworkConfig using its internal unmarshaler
	if len(temp.FrameworkConfig) > 0 {
		var frameworkConfig framework.FrameworkConfig
		if err := json.Unmarshal(temp.FrameworkConfig, &frameworkConfig); err != nil {
			return fmt.Errorf("failed to unmarshal framework config: %w", err)
		}
		cd.FrameworkConfig = &frameworkConfig
	}

	// Parse ConfigStoreConfig using its internal unmarshaler
	if len(temp.ConfigStoreConfig) > 0 {
		var configStoreConfig configstore.Config
		if err := json.Unmarshal(temp.ConfigStoreConfig, &configStoreConfig); err != nil {
			return fmt.Errorf("failed to unmarshal config store config: %w", err)
		}
		cd.ConfigStoreConfig = &configStoreConfig
	}

	// Parse LogsStoreConfig using its internal unmarshaler
	if len(temp.LogsStoreConfig) > 0 {
		var logsStoreConfig logstore.Config
		if err := json.Unmarshal(temp.LogsStoreConfig, &logsStoreConfig); err != nil {
			return fmt.Errorf("failed to unmarshal logs store config: %w", err)
		}
		cd.LogsStoreConfig = &logsStoreConfig
	}
	return nil
}

// GovernanceFileSync names the teams and customers a LoadConfig wrote from config.json, as the file
// declares them: the ones that are new, or whose declaration changed since the hash stored at the last
// sync - every one the file declares, under source_of_truth config.json. Enterprise reads it to apply
// what an entry declares beyond the OSS fields, such as access_profile, exactly where the entry
// changed, so a dashboard edit to an unchanged entity is left alone.
type GovernanceFileSync struct {
	Teams     []configstoreTables.TableTeam
	Customers []configstoreTables.TableCustomer
}

// Config represents a high-performance in-memory configuration store for Bifrost.
// It provides thread-safe access to provider configurations with database persistence.
//
// Features:
//   - Pure in-memory storage for ultra-fast access
//   - Environment variable processing for API keys and key-level configurations
//   - Thread-safe operations with read-write mutexes
//   - Real-time configuration updates via HTTP API
//   - Automatic database persistence for all changes
//   - Support for provider-specific key configurations (Azure, Vertex, Bedrock)
//   - Lock-free plugin reads via atomic.Pointer for minimal hot-path latency
type Config struct {
	Mu              sync.RWMutex // Exported for direct access from handlers (governance plugin)
	muMCP           sync.RWMutex
	muWebhooks      sync.RWMutex
	muEnabledAgents sync.RWMutex
	client          *bifrost.Bifrost

	configPath string

	// GovernanceFileSync is what the last LoadConfig wrote from config.json's teams and customers.
	GovernanceFileSync GovernanceFileSync

	// Stores
	ConfigStore configstore.ConfigStore
	VectorStore vectorstore.VectorStore
	LogsStore   logstore.LogStore
	// LogsStoreConfig is the effective logs store configuration used to create LogsStore.
	LogsStoreConfig *logstore.Config
	// ConfigStoreConfig is the config.json config store configuration used to
	// create ConfigStore, or nil when the store was defaulted (SQLite) or is
	// disabled. Downstream migrations that run against the config store
	// (bifrost-enterprise) read their migration settings from it.
	ConfigStoreConfig *configstore.Config
	ObjectStore       objectstore.ObjectStore

	// oauth2SigningKey caches the immutable OAuth2 signing key used to sign and
	// verify Bifrost-issued /mcp JWTs. The key is created once via an idempotent
	// insert and never rotated, so it is identical across nodes and immutable for
	// the process lifetime. Caching it here lets the JWKS, token-issuance, and
	// JWT-verify paths share a single load — sparing each a DB read + private-key
	// decrypt per request — through one invalidation point. See
	// GetOAuth2SigningKey.
	oauth2SigningKey atomic.Pointer[configstoreTables.OAuth2SigningKey]

	// enabledAgents mirrors MCP's config-owned allow-by-default lookup: membership
	// means the registration is enabled and the value is AllowByDefault.
	enabledAgents map[string]bool

	// In-memory storage
	ServerConfig     *ServerConfig
	ClientConfig     *configstore.ClientConfig
	Providers        map[schemas.ModelProvider]configstore.ProviderConfig
	MCPConfig        *schemas.MCPConfig
	GovernanceConfig *configstore.GovernanceConfig
	FrameworkConfig  *framework.FrameworkConfig
	ProxyConfig      *configstoreTables.GlobalProxyConfig
	// warpFileConfig is config.json's warp section, applied by ApplyWarpFileConfig once the Warp
	// service exists; warpFileIsSourceOfTruth applies it on every boot rather than when it changes.
	warpFileConfig          *WarpFileConfig
	warpFileIsSourceOfTruth bool
	// HTTPClientFactory hands out outbound clients that honour ProxyConfig per purpose
	// and follow its changes live (see network.HTTPClientFactory).
	HTTPClientFactory *network.HTTPClientFactory

	// SetupToken is the resolved operator-provisioned bootstrap secret (see
	// ConfigData.SetupToken / resolveSetupToken). Empty when the operator hasn't
	// configured one. Never persisted — read fresh from config/env on every boot.
	SetupToken string

	// webhookEndpoints serves webhook endpoint config to the request path and
	// the delivery worker without database reads. Guarded by muWebhooks;
	// handlers mutate it in lockstep with every database write. Operational
	// counters are deliberately not mirrored here — reads that need them go
	// to the store.
	webhookEndpoints       map[string]*configstoreTables.TableWebhookEndpoint // keyed by ID
	webhookEndpointsByName map[string]string                                  // unique name -> ID

	// Plugin Storage (SINGLE SOURCE OF TRUTH)
	// All plugins are stored in BasePlugins. Interface-specific caches are
	// derived views rebuilt automatically on any plugin change.
	// Lock-free reads via atomic.Pointer for hot-path performance.
	pluginsMu            sync.Mutex                                                // Protects structural changes to BasePlugins
	pluginOrderMap       map[string]pluginOrderInfo                                // Plugin ordering metadata (protected by pluginsMu)
	BasePlugins          atomic.Pointer[[]schemas.BasePlugin]                      // Master list of all plugins
	LLMPlugins           atomic.Pointer[[]schemas.LLMPlugin]                       // Derived cache (auto-rebuilt)
	MCPPlugins           atomic.Pointer[[]schemas.MCPPlugin]                       // Derived cache (auto-rebuilt)
	A2APlugins           atomic.Pointer[[]schemas.A2APlugin]                       // Derived cache (auto-rebuilt)
	RelayPlugins         atomic.Pointer[[]schemas.RelayPlugin]                     // Derived cache (auto-rebuilt)
	HTTPTransportPlugins atomic.Pointer[[]schemas.HTTPTransportPlugin]             // Derived cache (auto-rebuilt)
	ConfigMarshallers    atomic.Pointer[map[string]schemas.ConfigMarshallerPlugin] // Derived cache (auto-rebuilt)
	PluginLoader         plugins.PluginLoader

	// Plugin metadata from config file/database
	PluginConfigs []*schemas.PluginConfig

	// Plugin status tracking (co-located with plugin instances)
	pluginStatusMu sync.RWMutex
	pluginStatus   map[string]schemas.PluginStatus // name -> status

	OAuthProvider           *oauth2.OAuth2Provider
	OAuthTokenRefreshWorker *oauth2.OAuthTokenRefreshWorker
	OAuthSweepWorker        *oauth2.PerUserOAuthSweepWorker

	// MCPHeadersProvider backs MCPAuthTypePerUserHeaders credential storage.
	// Constructed alongside OAuthProvider and passed into the Bifrost core
	// init so the per-user-headers resolver can resolve / persist values
	// scoped by (auth_mode, identity, mcp_client).
	MCPHeadersProvider    *mcp_headers.Provider
	MCPHeadersSweepWorker *mcp_headers.CredentialSweepWorker

	// MCPSharedDiscoveryStore and MCPPerUserDiscoveryStore keep the
	// discoveries of MCP clients without and with per_user_discovery, and are
	// passed into the Bifrost core init beside MCPHeadersProvider.
	MCPSharedDiscoveryStore  *mcpdiscovery.SharedStore
	MCPPerUserDiscoveryStore *mcpdiscovery.PerUserStore

	// Async job executor (initialized during setup if LogsStore + governance are available)
	AsyncJobExecutor *logstore.AsyncJobExecutor
	// Shared in-memory kvstore for transport-level protocol coordination.
	KVStore *kvstore.Store

	// Process-wide feature flag store. Flags are code-declared via
	// featureflags.Register; this struct holds the effective state with
	// layered overrides (DB then file). May be wired with a SyncDelegate
	// by enterprise for cluster-wide gossip.
	FeatureFlags *featureflags.Store

	// Catalog managers
	ModelCatalog *modelcatalog.ModelCatalog
	MCPCatalog   *mcpcatalog.MCPCatalog

	// Optional event broadcaster for real-time updates (e.g., WebSocket).
	// Set by HTTP server at startup; may be nil in non-HTTP usage.
	EventBroadcaster schemas.EventBroadcaster
	// NotificationPublisher persists and delivers role-targeted dashboard
	// notifications. Assigned at startup and deliberately unused in-tree: it is
	// the seam enterprise builds and plugins publish through. See the doc on
	// schemas.NotificationPublisher before adding the first caller.
	NotificationPublisher schemas.NotificationPublisher
	// NotificationResolver marks a subject's notifications as handled. Assigned
	// alongside NotificationPublisher.
	NotificationResolver schemas.NotificationResolver

	// EnvLabel is a short label (max 10 chars) displayed in the UI sidebar to identify the
	// environment (e.g. "staging", "prod"). Set via config.json env_label or BIFROST_ENV_LABEL env var.
	EnvLabel string

	DisableOnboarding bool // Hides the UI setup checklist for every user

	// StreamingDecompressThreshold overrides the default threshold (10MB) for
	// switching from buffered to streaming request decompression. Set by
	// enterprise from LargePayloadConfig.RequestThresholdBytes. Zero means
	// use schemas.DefaultLargePayloadRequestThresholdBytes.
	StreamingDecompressThreshold int64
	// WebSocket configuration for WS gateway features (Responses WS mode, Realtime API).
	WebSocketConfig *schemas.WebSocketConfig

	// Precompiled header matcher for header filtering. Rebuilt on config change.
	headerMatcher atomic.Pointer[HeaderMatcher]
}

// DefaultClientConfig is the default client config used when no config is provided.
var DefaultClientConfig = configstore.ClientConfig{
	DropExcessRequests:              false,
	PrometheusLabels:                []string{},
	InitialPoolSize:                 schemas.DefaultInitialPoolSize,
	EnableLogging:                   new(true),
	DisableContentLogging:           false,
	RetainContentInObjectStorage:    false,
	EnforceAuthOnInference:          true,
	AllowedOrigins:                  []string{"*"},
	AllowedHeaders:                  []string{},
	WhitelistedRoutes:               []string{},
	MaxRequestBodySizeMB:            100,
	MCPAgentDepth:                   10,
	MCPToolExecutionTimeout:         30,
	MCPCodeModeBindingLevel:         string(schemas.CodeModeBindingLevelServer),
	MCPEnableTempTokenAuth:          false,
	HideDeletedVirtualKeysInFilters: false,
	DeleteExpiredVirtualKeys:        false,
	EnforceVKObjectOwnership:        true,
	RoutingChainMaxDepth:            rules.DefaultChainMaxDepth,
	Compat:                          configstore.CompatConfig{ForceReasoningOnlyModelsToResponses: true},
}

// applyV1Compat normalizes ConfigData to restore v1.4.x allow-list semantics.
// In v1.4.x, empty arrays in allow-list fields meant "allow all". In v1.5.0+ they mean
// "deny all". When config.json sets version: 1, this function converts empty arrays to
// the explicit wildcard ["*"] (or sets AllowAllKeys=true) before any further processing,
// so the rest of the stack sees v1.5.0-compatible data throughout.
//
// Affected fields:
//   - Provider key Models: nil/[] → ["*"]
//   - VK ProviderConfigs empty list → backfill all configured providers with AllowedModels: ["*"], AllowAllKeys: true
//   - VK ProviderConfig AllowedModels: [] → ["*"]
//   - VK ProviderConfig key_ids empty (AllowAllKeys=false, no Keys) → AllowAllKeys=true
//   - VK MCPConfigs empty list → backfill all configured MCP clients with ToolsToExecute: ["*"]
//
// Note: tools_to_execute within a VK MCP config entry is NOT normalized — an empty
// tools_to_execute already meant "skip this client" in v1.4.x, so the behavior is unchanged.
func applyV1Compat(configData *ConfigData) {
	// 1. Provider key models
	for providerName, providerCfg := range configData.Providers {
		changed := false
		for i := range providerCfg.Keys {
			if len(providerCfg.Keys[i].Models) == 0 {
				providerCfg.Keys[i].Models = schemas.WhiteList{"*"}
				changed = true
			}
		}
		if changed {
			configData.Providers[providerName] = providerCfg
		}
	}

	if configData.Governance == nil {
		return
	}

	// 2. VK-level allow-list fields
	for i := range configData.Governance.VirtualKeys {
		vk := &configData.Governance.VirtualKeys[i]

		// Provider configs: empty list → backfill all configured providers
		if len(vk.ProviderConfigs) == 0 {
			providerNames := make([]string, 0, len(configData.Providers))
			for providerName := range configData.Providers {
				providerNames = append(providerNames, strings.ToLower(providerName))
			}
			sort.Strings(providerNames)
			for _, providerName := range providerNames {
				vk.ProviderConfigs = append(vk.ProviderConfigs, configstoreTables.TableVirtualKeyProviderConfig{
					Provider:      providerName,
					AllowedModels: schemas.WhiteList{"*"},
					AllowAllKeys:  true,
				})
			}
		} else {
			for j := range vk.ProviderConfigs {
				pc := &vk.ProviderConfigs[j]
				if len(pc.AllowedModels) == 0 {
					pc.AllowedModels = schemas.WhiteList{"*"}
				}
				if !pc.AllowAllKeys && len(pc.Keys) == 0 {
					pc.AllowAllKeys = true
				}
			}
		}

		// MCP configs: empty list → backfill all configured MCP clients
		if len(vk.MCPConfigs) == 0 && configData.MCP != nil {
			for _, mcpClient := range configData.MCP.ClientConfigs {
				if mcpClient == nil {
					continue
				}
				vk.MCPConfigs = append(vk.MCPConfigs, configstoreTables.TableVirtualKeyMCPConfig{
					MCPClientName:  mcpClient.Name,
					ToolsToExecute: schemas.WhiteList{"*"},
				})
			}
		}
	}
}

// promoteDeprecatedCalendarAligned lifts the legacy per-budget / per-rate-limit
// calendar_aligned input to the owning VK or Team. Owner wins if already true;
// otherwise OR across descendants (own budgets/rate-limit + every provider
// config's budgets/rate-limit). Inner pointers are always cleared. Mirrors the
// enterprise promoteDeprecatedAccessProfileCalendarAligned at the access
// profile level. Runs on every load regardless of config version
func promoteDeprecatedCalendarAligned(configData *ConfigData) {
	if configData == nil || configData.Governance == nil {
		return
	}
	// Build ID-keyed lookup maps for the global budget/rate-limit sections so
	// customer entries (which reference by ID, not inline) can promote legacy
	// calendar_aligned flags from the referenced rows.
	budgetsByID := make(map[string]*configstoreTables.TableBudget, len(configData.Governance.Budgets))
	for i := range configData.Governance.Budgets {
		b := &configData.Governance.Budgets[i]
		budgetsByID[b.ID] = b
	}
	rateLimitsByID := make(map[string]*configstoreTables.TableRateLimit, len(configData.Governance.RateLimits))
	for i := range configData.Governance.RateLimits {
		rl := &configData.Governance.RateLimits[i]
		rateLimitsByID[rl.ID] = rl
	}
	// A governance.budgets row naming a key promotes like an inline one.
	budgetsOfVirtualKey := map[string][]configstoreTables.TableBudget{}
	for i := range configData.Governance.Budgets {
		budget := &configData.Governance.Budgets[i]
		if budget.VirtualKeyID != nil {
			budgetsOfVirtualKey[*budget.VirtualKeyID] = append(budgetsOfVirtualKey[*budget.VirtualKeyID], *budget)
		}
	}
	for i := range configData.Governance.VirtualKeys {
		vk := &configData.Governance.VirtualKeys[i]
		promoteCalendarAligned(&vk.CalendarAligned, vk.Budgets, vk.RateLimit)
		for j := range vk.ProviderConfigs {
			pc := &vk.ProviderConfigs[j]
			promoteCalendarAligned(&vk.CalendarAligned, pc.Budgets, pc.RateLimit)
		}
		promoteCalendarAligned(&vk.CalendarAligned, budgetsOfVirtualKey[vk.ID], nil)
	}
	// promoteCalendarAligned only clears the copies it is given.
	for i := range configData.Governance.Budgets {
		if configData.Governance.Budgets[i].VirtualKeyID != nil {
			configData.Governance.Budgets[i].CalendarAlignedInput = nil
		}
	}
	for i := range configData.Governance.Teams {
		team := &configData.Governance.Teams[i]
		promoteCalendarAligned(&team.CalendarAligned, team.Budgets, team.RateLimit)
	}
	for i := range configData.Governance.Customers {
		customer := &configData.Governance.Customers[i]
		// Inline budgets (new multi-budget format): promote directly.
		promoteCalendarAligned(&customer.CalendarAligned, customer.Budgets, nil)
		// Legacy budget_id reference: look up the referenced row.
		if customer.BudgetID != nil {
			if b := budgetsByID[*customer.BudgetID]; b != nil {
				if b.CalendarAlignedInput != nil && *b.CalendarAlignedInput {
					customer.CalendarAligned = true
				}
				b.CalendarAlignedInput = nil
			}
		}
		if customer.RateLimitID != nil {
			if rl := rateLimitsByID[*customer.RateLimitID]; rl != nil {
				if rl.CalendarAlignedInput != nil && *rl.CalendarAlignedInput {
					customer.CalendarAligned = true
				}
				rl.CalendarAlignedInput = nil
			}
		}
	}
}

// ignoreBudgetBusinessUnitIDs clears business_unit_id on every governance.budgets entry, with a
// warning. A business unit's budgets are declared on the business unit (business_units[].budgets, or
// its budget_id), so a governance.budgets row does not name a unit itself; honouring the field would
// give a unit a budget its own entry knows nothing about.
func ignoreBudgetBusinessUnitIDs(configData *ConfigData, warn func(string, ...any)) {
	if configData == nil || configData.Governance == nil {
		return
	}
	for i := range configData.Governance.Budgets {
		budget := &configData.Governance.Budgets[i]
		if budget.BusinessUnitID == nil {
			continue
		}
		warn("config.json sets business_unit_id on budget %q in governance.budgets, which is not read: declare a business unit's budgets on the business unit (business_units[].budgets)", budget.ID)
		budget.BusinessUnitID = nil
	}
}

// promoteCalendarAligned ORs each child's legacy calendar_aligned input into
// the owner's flag and clears the child field. Treats a nil child pointer as
// "not set" — only explicit true contributes.
func promoteCalendarAligned(owner *bool, budgets []configstoreTables.TableBudget, rateLimit *configstoreTables.TableRateLimit) {
	for i := range budgets {
		if budgets[i].CalendarAlignedInput != nil && *budgets[i].CalendarAlignedInput {
			*owner = true
		}
		budgets[i].CalendarAlignedInput = nil
	}
	if rateLimit != nil && rateLimit.CalendarAlignedInput != nil {
		if *rateLimit.CalendarAlignedInput {
			*owner = true
		}
		rateLimit.CalendarAlignedInput = nil
	}
}

// FeatureFlagWarp gates Warp, the in-dashboard agent. On by default in OSS
// and off by default in the enterprise build, where an operator turns it on
// per deployment. While it is off every /api/warp route answers 404 and new
// logs are not embedded into Warp's index, and the dashboard hides the
// launcher, dock and settings page. On is only the gate: Warp still answers
// nothing until it is configured with a provider and a vector store.
// The UI references the same id in ui/lib/constants/featureFlags.ts.
const FeatureFlagWarp = "warp"

// FeatureFlagPhraseSuggestions gates the phrase suggestions dashboard: a
// semantic model router's Suggestions tab, its settings sheet and the draft
// bar. Off by default in every build, so a few deployments can try the
// suggestion APIs before the dashboard ships. It gates only the UI: the
// /api/routing/model-routers/{id}/suggestions routes, request capture and scheduled
// runs keep working as a router's suggestions settings say, flag on or off.
// The UI references the same id in ui/lib/constants/featureFlags.ts.
const FeatureFlagPhraseSuggestions = "phrase-suggestions"

// registerFeatureFlags adds Bifrost's code-declared flags to the process-wide
// registry. LoadConfig runs more than once per process in tests, so a flag that
// is already registered is not an error.
func registerFeatureFlags(_ context.Context) error {
	defs := []featureflags.FlagDef{
		{
			ID:                FeatureFlagWarp,
			DisplayName:       "Warp",
			Description:       "Warp, the in-dashboard agent that answers questions about this deployment's logs, spend and configuration. While off, the Warp API and UI are hidden and new logs are not indexed for Warp's semantic search.",
			Default:           true,
			EnterpriseDefault: new(false),
		},
		{
			ID:          FeatureFlagPhraseSuggestions,
			DisplayName: "Phrase suggestions",
			Description: "The phrase suggestions dashboard: a semantic model router's Suggestions tab, which proposes phrases for its tiers from captured traffic. While off the dashboard hides it; the suggestion APIs and scheduled runs keep working as configured.",
			Default:     false,
		},
	}
	for _, def := range defs {
		if err := featureflags.Register(def); err != nil && !errors.Is(err, featureflags.ErrFlagAlreadyRegistered) {
			return err
		}
	}
	return nil
}

// LoadConfig loads initial configuration from a JSON config file into memory
// with full preprocessing including environment variable resolution and key config parsing.
// All processing is done upfront to ensure zero latency when retrieving data.
//
// If the config file doesn't exist, the system starts with default configuration
// and users can add providers dynamically via the HTTP API.
//
// This method handles:
//   - JSON config file parsing
//   - Environment variable substitution for API keys (env.VARIABLE_NAME)
//   - Key-level config processing for Azure, Vertex, and Bedrock (Endpoint, APIVersion, ProjectID, Region, AuthCredentials)
//   - Case conversion for provider names (e.g., "OpenAI" -> "openai")
//   - In-memory storage for ultra-fast access during request processing
//   - Graceful handling of missing config files
//
// ConfigDir returns the directory config.json was loaded from. Relative paths in
// the file (openapi_config.spec_file) resolve against it.
func (c *Config) ConfigDir() string {
	if c == nil || c.configPath == "" {
		return ""
	}
	return filepath.Dir(c.configPath)
}

func LoadConfig(ctx context.Context, configDirPath string) (*Config, error) {
	configFilePath := filepath.Join(configDirPath, "config.json")
	configDBPath := filepath.Join(configDirPath, "config.db")
	logsDBPath := filepath.Join(configDirPath, "logs.db")
	// Initialize config
	config := &Config{
		configPath: configFilePath,
		Providers:  make(map[schemas.ModelProvider]configstore.ProviderConfig),
		LLMPlugins: atomic.Pointer[[]schemas.LLMPlugin]{},
	}
	// Register feature flags before any file/DB-driven init so the
	// registry is populated even when config.json is absent. initFeatureFlags
	// (called below) hydrates DB overrides and applies file overrides; both
	// depend on the registry being populated to surface flags correctly.
	if err := registerFeatureFlags(ctx); err != nil {
		logger.Error("failed to register feature flags: %v", err)
	}
	absConfigFilePath, err := filepath.Abs(configFilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to get absolute path for config file: %w", err)
	}
	// Parse config file if it exists; otherwise use empty ConfigData (defaults will apply)
	var configData ConfigData
	data, err := os.ReadFile(configFilePath)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("failed to read config file: %w", err)
		}
		// No config file — configData stays zero-value, defaults will apply
		logger.Info("config file not found at path: %s, initializing with default values", absConfigFilePath)
	} else {
		// Schema warning check
		var schema map[string]any
		if err := json.Unmarshal(data, &schema); err != nil {
			return nil, fmt.Errorf("failed to unmarshal schema: %w", err)
		}
		if schemaURL, ok := schema["$schema"].(string); !ok || strings.TrimSpace(schemaURL) == "" {
			yellowColor := "\033[33m"
			resetColor := "\033[0m"
			message := fmt.Sprintf("config file %s does not include a \"$schema\" location. Set it to %q or your mirrored schema location to enable IDE validation.", absConfigFilePath, DefaultConfigSchemaURL)
			boxWidth := 100
			contentWidth := boxWidth - 4
			words := strings.Fields(message)
			var lines []string
			currentLine := ""
			for _, word := range words {
				if currentLine == "" {
					currentLine = word
				} else if len(currentLine)+1+len(word) <= contentWidth {
					currentLine += " " + word
				} else {
					lines = append(lines, currentLine)
					currentLine = word
				}
			}
			if currentLine != "" {
				lines = append(lines, currentLine)
			}
			fmt.Printf("%s╔%s╗%s\n", yellowColor, strings.Repeat("═", boxWidth-2), resetColor)
			for _, l := range lines {
				padding := contentWidth - len(l)
				if padding < 0 {
					padding = 0
				}
				fmt.Printf("%s║ %s%s ║%s\n", yellowColor, l, strings.Repeat(" ", padding), resetColor)
			}
			fmt.Printf("%s╚%s╝%s\n", yellowColor, strings.Repeat("═", boxWidth-2), resetColor)
			fmt.Println("")
			logger.Warn("config file %s does not include a \"$schema\" location", absConfigFilePath)
		}
		// Parse config data
		if err := json.Unmarshal(data, &configData); err != nil {
			return nil, fmt.Errorf("failed to unmarshal config: %w", err)
		}
		logger.Info("loading configuration from: %s", absConfigFilePath)
		warnMultiUnitCalendarConfig(data, logger.Warn)
		// Promote deprecated per-budget / per-rate-limit calendar_aligned to the
		// owning VK / Team. Independent of config version — the deprecation
		// predates the v1/v2 allow-list split.
		promoteDeprecatedCalendarAligned(&configData)
		ignoreBudgetBusinessUnitIDs(&configData, logger.Warn)
		// If version is 1, apply v1.4.x compatibility: empty allow-list arrays mean "allow all"
		if configData.Version == 1 {
			logger.Info("config version 1 detected, applying v1.4.x compatibility semantics (empty arrays = allow all)")
			applyV1Compat(&configData)
		}
	}

	// 1. Encryption (before stores so BeforeSave hooks work correctly)
	if err := initEncryption(&configData); err != nil {
		return nil, err
	}
	// 1a. Vault config acknowledgement (initialization handled by enterprise layer)
	initVault(&configData)
	// 1b. Bootstrap setup token (from config file or BIFROST_SETUP_TOKEN env var)
	config.SetupToken = resolveSetupToken(&configData)
	// 2. Stores (config, logs, vector) — creates defaults for absent configs
	if err := initStores(ctx, config, &configData, configDBPath, logsDBPath); err != nil {
		return nil, err
	}
	// 3. KV store
	if err := initKVStore(config); err != nil {
		return nil, err
	}
	// 3a. Feature flags (after ConfigStore from initStores, before handlers)
	if err := initFeatureFlags(ctx, config, &configData); err != nil {
		return nil, err
	}
	// 4. Client config (store → file → defaults)
	if err := loadClientConfig(ctx, config, &configData); err != nil {
		return nil, err
	}
	dropDuplicateTelemetryDestinations(config.ClientConfig)
	// Reject an out-of-range client config (e.g. auth_code_ttl above the cap)
	// loudly at startup instead of silently correcting it, so in-memory, core,
	// and DB state cannot diverge.
	if err := validateClientConfig(config.ClientConfig); err != nil {
		return nil, err
	}
	if err := ApplyMCPOAuthPrivateAllowlist(config.ClientConfig.MCPOAuthPrivateAllowlist); err != nil {
		return nil, fmt.Errorf("mcp_oauth_private_allowlist: %w", err)
	}
	if err := logstore.ApplyObjectStorageTags(config.ClientConfig.ObjectStorageTags, logger); err != nil {
		return nil, fmt.Errorf("object_storage_tags: %w", err)
	}
	if oc := config.ClientConfig.OAuth2ServerConfig; oc != nil && slices.Contains(oc.AllowedRedirectURIs, configstoreTables.AllowAnyRedirectURI) {
		logger.Warn(`oauth2_server_config.allowed_redirect_uris contains "*": any MCP OAuth client may register any https callback, so only the consent page stands between a user and a phishing client`)
	}
	config.SetHeaderMatcher(NewHeaderMatcher(config.ClientConfig.HeaderFilterConfig))
	// 4a. Global proxy (store only). Loaded before providers so the first
	// GetConfigForProvider already sees it for providers that inherit it.
	loadGlobalProxyConfig(ctx, config)
	// Outbound clients for non-inference traffic (webhooks, skills, plugin downloads,
	// MCP, OAuth, catalog sync, telemetry), built now so everything constructed below
	// can take it. Registered as the process default for call sites without a handle.
	config.HTTPClientFactory = network.NewHTTPClientFactory(config.ProxyConfig.ToNetwork(), logger)
	network.SetDefaultHTTPClientFactory(config.HTTPClientFactory)
	// 5. Providers (store → file → auto-detect)
	if err := loadProviders(ctx, config, &configData); err != nil {
		return nil, err
	}
	// 6. MCP config
	loadMCPConfig(ctx, config, &configData)
	for _, problem := range unresolvedInjectedTools(config.Providers, config.GetMCPClientNames()) {
		logger.Warn("%s; requests to this provider are sent without it until the client exists", problem)
	}
	// 7. Webhook endpoints
	loadWebhooksConfig(ctx, config, &configData)
	// 7a. Relays (before governance, whose virtual keys may grant them)
	loadRelaysConfig(ctx, config, &configData)
	// 8. Governance config
	loadGovernanceConfig(ctx, config, &configData)
	// 8a. Model routers
	syncModelRoutersFromFile(ctx, config, &configData)
	// 8b. Agent Gateway registrations (after governance so file-declared virtual
	// keys exist before agent grants referencing them are written)
	loadAgentsConfig(ctx, config, &configData)
	// 9. Auth config
	if err := loadAuthConfig(ctx, config, &configData); err != nil {
		return nil, err
	}
	// 9a. Global proxy config (read by the enterprise build when it builds its outbound clients)
	loadProxyConfig(ctx, config, &configData)
	// 9b. Warp config from the file, applied later by the server through the Warp service
	config.warpFileConfig = configData.Warp
	config.warpFileIsSourceOfTruth = configData.isConfigJSONSourceOfTruth()
	// 10. Plugins
	loadPlugins(ctx, config, &configData)
	// 11. Skills registry (after plugins, before framework)
	loadSkillsRegistry(ctx, config, &configData)
	// 12. Framework config and pricing manager
	// PUT /api/config refuses an openapi_url outside the app directory; config.json
	// gets the same rule. An env reference is checked once resolved, in
	// ResolveFrameworkPricingConfig.
	if fc := configData.FrameworkConfig; fc != nil && fc.Pricing != nil && fc.Pricing.OpenAPIURL != nil && !strings.HasPrefix(strings.TrimSpace(*fc.Pricing.OpenAPIURL), "env.") {
		if err := configstore.ValidateOpenAPIURL(*fc.Pricing.OpenAPIURL); err != nil {
			return nil, fmt.Errorf("openapi_url %w", err)
		}
	}
	initFrameworkConfig(ctx, config, &configData)
	// 13. Encryption sync
	syncEncryption(ctx, config)
	// 14. Env label (config.json takes precedence over BIFROST_ENV_LABEL env var)
	truncateLabel := func(s string) string {
		r := []rune(s)
		if len(r) > 14 {
			return string(r[:14])
		}
		return s
	}
	if label := strings.TrimSpace(configData.EnvLabel); label != "" {
		config.EnvLabel = truncateLabel(label)
	} else if label := strings.TrimSpace(os.Getenv("BIFROST_ENV_LABEL")); label != "" {
		config.EnvLabel = truncateLabel(label)
	}
	// 14a. Disable onboarding (config.json takes precedence over BIFROST_DISABLE_ONBOARDING env var).
	// Never persisted, so it holds on deployments whose config store does not survive a restart.
	if configData.DisableOnboarding != nil {
		config.DisableOnboarding = *configData.DisableOnboarding
	} else if v, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("BIFROST_DISABLE_ONBOARDING"))); err == nil {
		config.DisableOnboarding = v
	}
	// 15. WebSocket defaults
	if configData.WebSocket != nil {
		configData.WebSocket.CheckAndSetDefaults()
		config.WebSocketConfig = configData.WebSocket
	} else {
		wsConfig := &schemas.WebSocketConfig{}
		wsConfig.CheckAndSetDefaults()
		config.WebSocketConfig = wsConfig
	}
	// 16. Server config
	if configData.Server != nil {
		config.ServerConfig = configData.Server
	} else {
		config.ServerConfig = &ServerConfig{
			ReadBufferSize: 1024 * 64,
		}
	}
	return config, nil
}

// initStores initializes config, logs, and vector stores.
// When config data sections are absent (nil), creates default SQLite stores for persistence.
func initStores(ctx context.Context, config *Config, configData *ConfigData, configDBPath, logsDBPath string) error {
	var err error
	// Initialize config store
	if configData.ConfigStoreConfig != nil && configData.ConfigStoreConfig.Enabled {
		// Explicit config store configuration from config.json. Its migrations
		// pause materialized-view refreshes under the log store's
		// migration_matview_cancel_after when config.json carries the log store;
		// a log store configured only in the database is not readable until the
		// config store has migrated, so the default applies then.
		var storeOpts []configstore.Option
		if configData.LogsStoreConfig != nil {
			storeOpts = append(storeOpts, configstore.WithMigrationMatViewPause(logstore.MigrationMatViewPauseOptions(configData.LogsStoreConfig, logger)))
		}
		config.ConfigStore, err = configstore.NewConfigStore(ctx, configData.ConfigStoreConfig, logger, storeOpts...)
		if err != nil {
			return err
		}
		config.ConfigStoreConfig = configData.ConfigStoreConfig
		logger.Info("config store initialized")
	} else if configData.ConfigStoreConfig == nil {
		// No config store section — create default SQLite store for persistence
		config.ConfigStore, err = configstore.NewConfigStore(ctx, &configstore.Config{
			Enabled: true,
			Type:    configstore.ConfigStoreTypeSQLite,
			Config: &configstore.SQLiteConfig{
				Path: configDBPath,
			},
		}, logger)
		if err != nil {
			return fmt.Errorf("failed to initialize default config store: %w", err)
		}
		logger.Info("config store initialized (default SQLite)")
	}
	// else: ConfigStoreConfig is present but Enabled == false — leave ConfigStore nil
	runConfigStoreReadyHook(ctx, config.ConfigStore)

	// Clear restart required flag on server startup
	if config.ConfigStore != nil {
		if err = config.ConfigStore.ClearRestartRequiredConfig(ctx); err != nil {
			logger.Warn("failed to clear restart required config: %v", err)
		}
	}

	// Initialize log store
	if configData.LogsStoreConfig != nil && configData.LogsStoreConfig.Enabled {
		// Explicit logs store configuration from config.json
		config.LogsStore, err = logstore.NewLogStore(ctx, configData.LogsStoreConfig, logger)
		if err != nil {
			return err
		}
		config.LogsStoreConfig = configData.LogsStoreConfig
		if err := initSkillsObjectStore(ctx, config, configData.LogsStoreConfig); err != nil {
			return err
		}
		logger.Info("logs store initialized")
	} else if configData.LogsStoreConfig == nil {
		// No logs store section — check DB for stored config (if available), then fall back to default SQLite
		var logStoreConfig *logstore.Config
		if config.ConfigStore != nil {
			var dbErr error
			logStoreConfig, dbErr = config.ConfigStore.GetLogsStoreConfig(ctx)
			if dbErr != nil {
				return fmt.Errorf("failed to get logs store config: %w", dbErr)
			}
		}
		if logStoreConfig == nil {
			logStoreConfig = &logstore.Config{
				Enabled: true,
				Type:    logstore.LogStoreTypeSQLite,
				Config: &logstore.SQLiteConfig{
					Path: logsDBPath,
				},
			}
		}
		config.LogsStore, err = logstore.NewLogStore(ctx, logStoreConfig, logger)
		if err != nil {
			// Handle case where stored path doesn't exist, create new at default path
			if logStoreConfig.Type == logstore.LogStoreTypeSQLite && errors.Is(err, os.ErrNotExist) {
				storedPath := ""
				if sqliteConfig, ok := logStoreConfig.Config.(*logstore.SQLiteConfig); ok {
					storedPath = sqliteConfig.Path
				}
				if storedPath != logsDBPath {
					logger.Warn("failed to locate logstore file at path: %s: %v. Creating new one at path: %s", storedPath, err, logsDBPath)
					logStoreConfig = &logstore.Config{
						Enabled: true,
						Type:    logstore.LogStoreTypeSQLite,
						Config: &logstore.SQLiteConfig{
							Path: logsDBPath,
						},
					}
					config.LogsStore, err = logstore.NewLogStore(ctx, logStoreConfig, logger)
					if err != nil {
						return fmt.Errorf("failed to initialize logs store: %v", err)
					}
					config.LogsStoreConfig = logStoreConfig
				} else {
					return fmt.Errorf("failed to initialize logs store: %v", err)
				}
			} else {
				return fmt.Errorf("failed to initialize logs store: %v", err)
			}
		}
		if config.LogsStoreConfig == nil {
			config.LogsStoreConfig = logStoreConfig
		}
		logger.Info("logs store initialized")
		if err := initSkillsObjectStore(ctx, config, logStoreConfig); err != nil {
			return err
		}
		if config.ConfigStore != nil {
			if err = config.ConfigStore.UpdateLogsStoreConfig(ctx, logStoreConfig); err != nil {
				return fmt.Errorf("failed to update logs store config: %w", err)
			}
		}
	}

	attachWarpHistoryLock(config)

	// Initialize vector store (only if explicitly configured)
	if configData.VectorStoreConfig != nil && configData.VectorStoreConfig.Enabled {
		logger.Info("connecting to vectorstore")
		config.VectorStore, err = vectorstore.NewVectorStore(ctx, configData.VectorStoreConfig, logger)
		if err != nil {
			logger.Fatal("failed to connect to vector store: %v", err)
		}
		if config.ConfigStore != nil {
			if err = config.ConfigStore.UpdateVectorStoreConfig(ctx, configData.VectorStoreConfig); err != nil {
				logger.Warn("failed to update vector store config: %v", err)
			}
		}
	}
	return nil
}

// attachWarpHistoryLock gives a ClickHouse logs store the config-store lock, so
// Warp history writes from every replica sharing that ClickHouse serialize.
// ClickHouse has no transactions to do it with, and its own locks are
// per-process. The SQL stores do not take a locker: they use row locks. Without
// a config store there is nothing shared to lock on, and the store keeps its
// single-instance behaviour.
func attachWarpHistoryLock(config *Config) {
	if config.ConfigStore == nil || config.LogsStore == nil {
		return
	}
	lockable, ok := config.LogsStore.(interface {
		SetDistributedLocker(logstore.DistributedLocker)
	})
	if !ok {
		return
	}
	lockable.SetDistributedLocker(configstore.NewDistributedLockManager(config.ConfigStore, logger, configstore.WithDefaultTTL(30*time.Second)))
}

// applyClientConfigDefaults fills in default values for zero-value fields in a ClientConfig.
// This ensures partial configs (from file or DB) get sensible defaults for unset fields.
// NormalizeHiddenRequestTypes trims, drops empty entries, and de-duplicates a list of
// request types while preserving the caller's order. A list with nothing left returns nil
// so "hide nothing" has a single representation in the store and the config hash.
func NormalizeHiddenRequestTypes(types []string) []string {
	var out []string
	seen := make(map[string]struct{}, len(types))
	for _, t := range types {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

// NormalizeUsageEstimationTokenizers trims, lowercases and de-duplicates the tokenizer
// families a cancelled stream's usage is estimated with, preserving the caller's order.
// A name that is neither an embedded family nor "all" is an error. A list with nothing
// left returns nil, so "base encodings only" has one representation in the store and hash.
func NormalizeUsageEstimationTokenizers(families []string) ([]string, error) {
	var out []string
	seen := make(map[string]struct{}, len(families))
	for _, f := range families {
		f = strings.ToLower(strings.TrimSpace(f))
		if f == "" {
			continue
		}
		if f != streamusage.FamilyAll && !slices.Contains(streamusage.Families, f) {
			return nil, fmt.Errorf("usage_estimation_tokenizers: unknown tokenizer %q; supported: %s or %q", f, strings.Join(streamusage.Families, ", "), streamusage.FamilyAll)
		}
		if _, ok := seen[f]; ok {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	return out, nil
}

func applyClientConfigDefaults(cc *configstore.ClientConfig) {
	if cc.InitialPoolSize == 0 {
		cc.InitialPoolSize = DefaultClientConfig.InitialPoolSize
	}
	if cc.MaxRequestBodySizeMB == 0 {
		cc.MaxRequestBodySizeMB = DefaultClientConfig.MaxRequestBodySizeMB
	}
	if cc.MCPAgentDepth == 0 {
		cc.MCPAgentDepth = DefaultClientConfig.MCPAgentDepth
	}
	if cc.RoutingChainMaxDepth == 0 {
		cc.RoutingChainMaxDepth = DefaultClientConfig.RoutingChainMaxDepth
	}
	if cc.MCPToolExecutionTimeout == 0 {
		cc.MCPToolExecutionTimeout = DefaultClientConfig.MCPToolExecutionTimeout
	}
	if cc.MCPCodeModeBindingLevel == "" {
		cc.MCPCodeModeBindingLevel = DefaultClientConfig.MCPCodeModeBindingLevel
	}
	if cc.AllowedOrigins == nil {
		cc.AllowedOrigins = DefaultClientConfig.AllowedOrigins
	}
	if cc.AllowedHeaders == nil {
		cc.AllowedHeaders = DefaultClientConfig.AllowedHeaders
	}
	if cc.EnableLogging == nil {
		cc.EnableLogging = new(true)
	}
}

// validateClientConfig checks invariants on a fully-merged client config that
// must hold regardless of the source (config.json, DB, or defaults). It returns
// an error rather than silently correcting a value so an out-of-range setting
// fails loudly at startup instead of diverging in-memory state from what the
// operator wrote — and stays wrong (re-warned, unpersisted) on every restart.
func validateClientConfig(cc *configstore.ClientConfig) error {
	// PUT /api/config rejects an unknown tokenizer family; config.json and stored rows
	// reach the runtime here, so a typo fails boot instead of silently counting with
	// the base encodings.
	if _, err := NormalizeUsageEstimationTokenizers(cc.UsageEstimationTokenizers); err != nil {
		return err
	}
	// The /api/config handler rejects an over-max auth_code_ttl, but config.json
	// and any DB row written before the cap existed bypass that path. Fail fast
	// here, the point where every config source converges, so a leaked one-time
	// code can never be minted with a lifetime above the ceiling. A zero/omitted
	// value is valid — it resolves to the default at issuance.
	if oc := cc.OAuth2ServerConfig; oc != nil && oc.AuthCodeTTL > configstoreTables.MaxAuthCodeTTL {
		return fmt.Errorf("oauth2_server_config.auth_code_ttl %d exceeds the maximum of %d seconds (15 minutes)", oc.AuthCodeTTL, configstoreTables.MaxAuthCodeTTL)
	}
	// Same reasoning for the rotation grace period: PUT /api/config bounds it,
	// but config.json and pre-existing DB rows reach the runtime through here.
	// An out-of-range cooldown would keep a retired virtual key authenticating
	// past the ceiling the API promises.
	if cd := cc.VKRotationCooldown.D(); cd < 0 {
		return fmt.Errorf("vk_rotation_cooldown %s must not be negative", cd)
	} else if cd > configstore.MaxVKRotationCooldown {
		return fmt.Errorf("vk_rotation_cooldown %s exceeds the maximum of %s (30 days)", cd, configstore.MaxVKRotationCooldown)
	}
	// Object storage tags are applied after the client config is stored, so a config the
	// upload path would refuse is rejected here first and never reaches the store, where it
	// would fail every later startup too. The check tolerates an env.VAR this node lacks.
	if err := logstore.CheckObjectStorageTags(cc.ObjectStorageTags); err != nil {
		return fmt.Errorf("object_storage_tags: %w", err)
	}
	// When OAuth discovery is enabled, every issuer reference (the discovery
	// documents' issuer/token_endpoint/jwks_uri, the authorize redirect, JWT
	// iss/aud) must come from a fixed, operator-set value rather than the
	// per-request Host header, which is reachable pre-auth via the always-public
	// /.well-known/ routes. Same fail-fast-at-load philosophy as the auth_code_ttl
	// check above: a config.json or pre-existing DB row that predates this
	// requirement must not silently run with a Host-derived issuer.
	// Client gateways issue the same URLs and tokens from the same issuer, so
	// they need one pinned whatever the MCP auth mode.
	if oc := cc.OAuth2ServerConfig; oc.AnyClientGatewayEnabled() && (!oc.IssuerURL.IsSet() || oc.IssuerURL.GetValue() == "") {
		return fmt.Errorf("oauth2_server_config.issuer_url must be set to a non-empty value when a client gateway (oauth2_server_config.gateways) is enabled")
	}
	if err := cc.OAuth2ServerConfig.ValidateClientGateways(); err != nil {
		return err
	}
	if cc.IsMCPOAuthDiscoveryEnabled() {
		oc := cc.OAuth2ServerConfig
		// A reference ("env.X") counts as set even when it resolves to nothing,
		// so the resolved value is checked too; the error never echoes it.
		if oc == nil || !oc.IssuerURL.IsSet() || oc.IssuerURL.GetValue() == "" {
			return fmt.Errorf("oauth2_server_config.issuer_url must be set to a non-empty value when mcp_server_auth_mode is oauth or both")
		}
	}
	// Failing rather than ignoring it: falling back to the issuer would send
	// browsers to a hostname they may not resolve.
	if err := configstore.ValidateOAuth2BrowserBaseURL(cc.OAuth2ServerConfig); err != nil {
		return err
	}
	if err := configstore.ValidateOAuth2AdditionalIssuers(cc.OAuth2ServerConfig); err != nil {
		return err
	}
	// Entries match exactly, so a partial wildcard would silently approve nothing.
	// PUT /api/config rejects one; config.json and older DB rows reach here.
	if oc := cc.OAuth2ServerConfig; oc != nil {
		for _, uri := range oc.AllowedRedirectURIs {
			if uri != configstoreTables.AllowAnyRedirectURI && strings.Contains(uri, "*") {
				return fmt.Errorf(`oauth2_server_config.allowed_redirect_uris supports only a bare "*" wildcard`)
			}
		}
	}
	if err := redirectURIControlCharError(cc.OAuth2ServerConfig); err != nil {
		return err
	}
	// PUT /api/config bounds the OpenAPI spec limit; config.json and older DB
	// rows reach here, and a larger value would let one spec's parse hold
	// several GiB.
	if mb := cc.MCPOpenAPIMaxSpecMB; mb < 0 || mb > configstore.MaxMCPOpenAPISpecMB {
		return fmt.Errorf("mcp_openapi_max_spec_mb %d must be between 0 (the default, 32) and %d", mb, configstore.MaxMCPOpenAPISpecMB)
	}
	// The allowlist relaxes an SSRF guard, so a typo must stop startup rather
	// than leave an entry that silently matches nothing.
	if _, err := network.ValidatePrivateTargetAllowlist(cc.MCPOAuthPrivateAllowlist); err != nil {
		return fmt.Errorf("mcp_oauth_private_allowlist: %w", err)
	}
	if _, err := network.ValidatePrivateTargetAllowlist(cc.A2APrivateAllowlist); err != nil {
		return fmt.Errorf("a2a_private_allowlist: %w", err)
	}
	if err := ValidateMCPOAuthReturnURLAllowlist(cc.MCPOAuthReturnURLAllowlist); err != nil {
		return fmt.Errorf("mcp_oauth_return_url_allowlist: %w", err)
	}
	return nil
}

// maxMCPOAuthReturnURLLength bounds a return_url, which is stored on the flow and sent back in a Location header.
const maxMCPOAuthReturnURLLength = 2048

// ValidateMCPOAuthReturnURLAllowlist checks the origins an MCP OAuth callback may return the browser
// to. Each entry is scheme://host[:port] with nothing after it, https unless the host is loopback.
func ValidateMCPOAuthReturnURLAllowlist(entries []string) error {
	for _, entry := range entries {
		if _, err := mcpOAuthReturnOrigin(entry, true); err != nil {
			return fmt.Errorf("invalid entry %q: %w", entry, err)
		}
	}
	return nil
}

// mcpOAuthReturnPathPrefix is the dashboard root a root-relative return_url must sit under.
const mcpOAuthReturnPathPrefix = "/workspace/"

// ResolveMCPOAuthReturnURL checks a caller's return_url and returns the form the callback redirects
// to, re-serialized from the parsed URL so the browser reads what was checked. An absolute URL must
// have its origin on allowlist; a root-relative one names a dashboard page and needs no entry.
// "" stays "": the callback then keeps its Bifrost page.
func ResolveMCPOAuthReturnURL(returnURL string, allowlist []string) (string, error) {
	if returnURL == "" {
		return "", nil
	}
	if len(returnURL) > maxMCPOAuthReturnURLLength {
		return "", fmt.Errorf("return_url must be at most %d characters", maxMCPOAuthReturnURLLength)
	}
	if IsMCPOAuthReturnPath(returnURL) {
		return mcpOAuthReturnPath(returnURL)
	}
	origin, err := mcpOAuthReturnOrigin(returnURL, false)
	if err != nil {
		return "", fmt.Errorf("return_url %w", err)
	}
	for _, entry := range allowlist {
		if allowed, err := mcpOAuthReturnOrigin(entry, true); err == nil && allowed == origin {
			parsed, _ := url.Parse(returnURL)
			return parsed.String(), nil
		}
	}
	return "", fmt.Errorf("return_url origin %s is not in mcp_oauth_return_url_allowlist", origin)
}

// IsMCPOAuthReturnPath reports whether a return_url is the root-relative form, a page on Bifrost itself.
func IsMCPOAuthReturnPath(returnURL string) bool {
	return strings.HasPrefix(returnURL, "/")
}

// mcpOAuthReturnPath checks a root-relative return_url: a dashboard path, written without
// server.base_path, that a browser cannot read as another host or walk out of the dashboard with.
func mcpOAuthReturnPath(value string) (string, error) {
	refused := fmt.Errorf("return_url must be an absolute http(s) URL or a path under %s", mcpOAuthReturnPathPrefix)
	if strings.ContainsFunc(value, func(r rune) bool { return r == '\\' || r == '#' || r < 0x20 || r == 0x7f }) {
		return "", refused
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" || parsed.User != nil || parsed.Opaque != "" {
		return "", refused
	}
	// parsed.Path is decoded, so an encoded dot segment or backslash is caught here too.
	if !strings.HasPrefix(parsed.Path, mcpOAuthReturnPathPrefix) || strings.Contains(parsed.Path, "\\") || path.Clean(parsed.Path) != strings.TrimSuffix(parsed.Path, "/") {
		return "", refused
	}
	return parsed.String(), nil
}

// mcpOAuthReturnOrigin parses value as an absolute http(s) URL without userinfo or fragment and
// returns its origin, lowercased and without a default port. originOnly also refuses a path or query.
func mcpOAuthReturnOrigin(value string, originOnly bool) (string, error) {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" || parsed.Opaque != "" {
		return "", fmt.Errorf("must be an absolute http(s) URL")
	}
	scheme, host := strings.ToLower(parsed.Scheme), strings.ToLower(parsed.Hostname())
	if scheme != "https" && scheme != "http" {
		return "", fmt.Errorf("must be an absolute http(s) URL")
	}
	if host == "" || strings.ContainsAny(host, "*\\") {
		return "", fmt.Errorf("must name one host, without wildcards")
	}
	if scheme == "http" && !network.IsLocalhost(host) {
		return "", fmt.Errorf("must use https unless the host is localhost")
	}
	if parsed.User != nil || parsed.Fragment != "" || strings.Contains(value, "#") {
		return "", fmt.Errorf("must not carry userinfo or a fragment")
	}
	if originOnly && ((parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || strings.Contains(value, "?")) {
		return "", fmt.Errorf("must be an origin (scheme://host[:port]) without a path or query")
	}
	port := parsed.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return scheme + "://" + host, nil
}

// ApplyMCPOAuthPrivateAllowlist publishes entries as the private-target
// allowlist the MCP OAuth chain (discovery, registration, token requests)
// uses for clients registered with admin auth. Entries are validated where
// they are accepted (validateClientConfig, PUT /api/config); if they still
// fail to parse here the allowlist is cleared rather than left stale.
func ApplyMCPOAuthPrivateAllowlist(entries []string) error {
	if len(entries) == 0 {
		oauth2.SetPrivateTargetAllowlist(nil)
		return nil
	}
	allow, err := network.ValidatePrivateTargetAllowlist(entries)
	if err != nil {
		oauth2.SetPrivateTargetAllowlist(nil)
		return err
	}
	oauth2.SetPrivateTargetAllowlist(allow)
	return nil
}

// sanitizeMCPExternalOAuthURLs validates the MCP, Agent Gateway, and skills public URL overrides
// on a ClientConfig and clears any invalid override so it cannot leak into
// OAuth URL generation. The warning intentionally omits the offending value:
// these fields support env-var references (`env.MY_VAR`), and echoing the
// resolved value would let a misconfigured deployment surface env contents
// in logs.
func sanitizeMCPExternalOAuthURLs(client *configstore.ClientConfig) {
	if client == nil {
		return
	}
	if err := configstore.ValidatePublicBaseURL(client.MCPExternalClientURL.GetValue()); err != nil {
		logger.Warn("mcp_external_client_url %v; override will be ignored and OAuth URLs will fall back to the request Host header", err)
		client.MCPExternalClientURL = nil
	}
	if err := ValidateClientMetadataURL(client.MCPClientMetadataURL.GetValue()); err != nil {
		logger.Warn("mcp_client_metadata_url %v; Bifrost's Client ID Metadata Document will be served under mcp_external_client_url", err)
		client.MCPClientMetadataURL = nil
	}
	if err := ValidateMCPOAuthClientName(client.MCPOAuthClientName); err != nil {
		logger.Warn("mcp_oauth_client_name %v; the default client name will be used", err)
		client.MCPOAuthClientName = ""
	}
	if err := ValidateMCPOAuthClientLink(client.MCPOAuthClientURI); err != nil {
		logger.Warn("mcp_oauth_client_uri %v; the MCP external client URL will be used", err)
		client.MCPOAuthClientURI = ""
	}
	if err := ValidateMCPOAuthClientLink(client.MCPOAuthLogoURI); err != nil {
		logger.Warn("mcp_oauth_logo_uri %v; no logo will be presented", err)
		client.MCPOAuthLogoURI = ""
	}
	if err := configstore.ValidatePublicBaseURL(client.SkillsExternalClientURL.GetValue()); err != nil {
		logger.Warn("skills_external_client_url %v; marketplace serving will be disabled", err)
		client.SkillsExternalClientURL = nil
	}
	if err := configstore.ValidatePublicBaseURL(client.A2AExternalClientURL.GetValue()); err != nil {
		logger.Warn("a2a_external_client_url %v; Agent Gateway protocol endpoints will be disabled", err)
		client.A2AExternalClientURL = nil
	}
	if err := configstore.ValidatePublicBaseURL(client.BifrostURL.GetValue()); err != nil {
		logger.Warn("bifrost_url %v; it will be ignored and self URLs will follow the request", err)
		client.BifrostURL = nil
	}
}

// loadClientConfig loads and merges client config from file with store using hash-based reconciliation.
// The hash covers both the client section and mcp.tool_manager_config so that UI changes to either
// survive restarts when the file is unchanged.
func loadClientConfig(ctx context.Context, config *Config, configData *ConfigData) error {
	var clientConfig *configstore.ClientConfig
	var err error
	if config.ConfigStore != nil {
		clientConfig, err = config.ConfigStore.GetClientConfig(ctx)
		if err != nil && !errors.Is(err, configstore.ErrNotFound) {
			return fmt.Errorf("failed to get client config from store: %w", err)
		}
	}

	// toolManagerFromFile returns the mcp.tool_manager_config section of the file, or nil.
	var toolManagerFromFile *schemas.MCPToolManagerConfig
	if configData.MCP != nil {
		toolManagerFromFile = configData.MCP.ToolManagerConfig
	}

	fileAuth := configData.AuthConfig
	if configData.Governance != nil && configData.Governance.AuthConfig != nil {
		fileAuth = configData.Governance.AuthConfig
	}
	firstAdmin := false
	// File-only deployments have no persisted auth to compare against, so first-admin
	// detection (and the inference-auth default) needs a store. loadAuthConfig keeps
	// the existing warn-and-continue behavior for them.
	if fileAuth != nil && fileAuth.IsEnabled && config.ConfigStore != nil {
		var existingAuth *configstore.AuthConfig
		existingAuth, err = config.ConfigStore.GetAuthConfig(ctx)
		if err != nil && !errors.Is(err, configstore.ErrNotFound) {
			return fmt.Errorf("failed to get auth config from store: %w", err)
		}
		firstAdmin = existingAuth == nil
		if firstAdmin && (fileAuth.AdminUserName == nil || fileAuth.AdminUserName.GetValue() == "" ||
			fileAuth.AdminPassword == nil || fileAuth.AdminPassword.GetValue() == "") {
			return fmt.Errorf("auth username and password must be provided for initial admin setup")
		}
		// Check hashability before saving client settings. loadAuthConfig accepts
		// this prepared hash, so initial setup does not hash the password twice.
		if firstAdmin && !isPasswordHash(fileAuth.AdminPassword.GetValue()) {
			hashed, hashErr := encrypt.Hash(fileAuth.AdminPassword.GetValue())
			if hashErr != nil {
				return fmt.Errorf("invalid initial admin password: %w", hashErr)
			}
			fileAuth.AdminPassword = preserveSecretVar(fileAuth.AdminPassword, hashed)
		}
	}

	fileInferenceAuthProvided := configData.Client != nil && configData.Client.HasInferenceAuthSetting()
	if configData.Client == nil && firstAdmin {
		if clientConfig != nil {
			copied := *clientConfig
			configData.Client = &copied
		} else {
			configData.Client = new(DefaultClientConfig)
		}
	}
	// Hash file input before resolving an omitted setting against the database.
	// Mark new secure defaults so adding explicit false is a detectable file change,
	// even though both decode to the same boolean. Preserve legacy hashes on upgrade.
	var fileHash, baseHash string
	if configData.Client != nil {
		// Checked before hashing: a file URI imitating the gateway block's NUL framing must
		// fail here, not match a stored row's hash and be silently ignored.
		if err := redirectURIControlCharError(configData.Client.OAuth2ServerConfig); err != nil {
			return err
		}
		fileHash, err = configData.Client.GenerateClientConfigHashWithToolManager(toolManagerFromFile)
		if err != nil {
			return fmt.Errorf("failed to hash client config: %w", err)
		}
		baseHash, err = configData.Client.GenerateClientConfigHash()
		if err != nil {
			return fmt.Errorf("failed to hash client config: %w", err)
		}
		const defaultMarker = ":inference-auth-default"
		if !fileInferenceAuthProvided && (firstAdmin || clientConfig == nil ||
			strings.HasSuffix(clientConfig.ConfigHash, defaultMarker)) {
			fileHash += defaultMarker
		}
	}
	// An omitted enforce_auth_on_inference resolves to true for a first admin and for a
	// fresh deployment (no stored client config). An existing deployment keeps whatever
	// its database holds; an explicit value in the file always wins.
	if configData.Client != nil && !fileInferenceAuthProvided {
		if firstAdmin || clientConfig == nil {
			configData.Client.EnforceAuthOnInference = true
		} else {
			configData.Client.EnforceAuthOnInference = clientConfig.EnforceAuthOnInference
		}
	}
	if configData.Client != nil {
		configData.Client.EnforceGovernanceHeader = configData.Client.EnforceAuthOnInference
		configData.Client.EnforceSCIMAuth = configData.Client.EnforceAuthOnInference
	}

	// Case 1: No config in DB - use file config (or defaults)
	if clientConfig == nil {
		logger.Debug("client config not found in store, using config file")
		if configData.Client != nil {
			sanitizeMCPExternalOAuthURLs(configData.Client)
			config.ClientConfig = configData.Client
			applyClientConfigDefaults(config.ClientConfig)
			applyToolManagerToClientConfig(config.ClientConfig, toolManagerFromFile)
			config.ClientConfig.ConfigHash = fileHash
		} else {
			config.ClientConfig = new(DefaultClientConfig)
			applyToolManagerToClientConfig(config.ClientConfig, toolManagerFromFile)
			defaultHash, hashErr := toolManagerOnlyHash(toolManagerFromFile)
			if hashErr != nil {
				logger.Warn("failed to generate default client config hash: %v", hashErr)
			} else {
				config.ClientConfig.ConfigHash = defaultHash
			}
		}
		if err = persistReconciledClientConfig(ctx, config); err != nil {
			return err
		}
		return nil
	}
	// Case 2: Config exists in DB
	config.ClientConfig = clientConfig
	applyClientConfigDefaults(config.ClientConfig)
	// Case 2a: No client section in the file. The DB config is kept, except that a
	// tool_manager_config the file changed since it was stored is applied, the same
	// file-wins rule Case 2b uses; an unchanged one keeps dashboard edits.
	if configData.Client == nil {
		if toolManagerFromFile == nil {
			logger.Debug("no client config in file, using DB config")
			return nil
		}
		tmHash, hashErr := toolManagerOnlyHash(toolManagerFromFile)
		if hashErr != nil {
			return fmt.Errorf("failed to hash mcp.tool_manager_config: %w", hashErr)
		}
		forceToolManagerSync := configData.isConfigJSONSourceOfTruth() && configData.sectionPresent("mcp")
		if !forceToolManagerSync && clientConfig.ConfigHash == tmHash {
			logger.Debug("mcp.tool_manager_config unchanged, keeping DB config")
			return nil
		}
		logger.Info("mcp.tool_manager_config was updated in config.json, syncing. Note that: file config takes precedence.")
		applyToolManagerToClientConfig(config.ClientConfig, toolManagerFromFile)
		config.ClientConfig.ConfigHash = tmHash
		if err = persistReconciledClientConfig(ctx, config); err != nil {
			return err
		}
		return nil
	}
	// Case 2b: Both DB and file config exist - use hash-based reconciliation.
	// The hash covers both the client section and mcp.tool_manager_config so a change
	// in either section triggers a file-wins sync.
	// When config.json owns this section, the file always wins regardless of the
	// stored hash: UI/API edits do not bump ConfigHash, so a hash match cannot prove
	// the DB row is unchanged. Forcing the sync reverts UI drift back to file values.
	forceClientSync := configData.isConfigJSONSourceOfTruth() && configData.sectionPresent("client")
	if !firstAdmin && !forceClientSync && clientConfig.ConfigHash == fileHash {
		// Hash matches - keep DB config (preserves UI changes to both client and tool manager settings)
		logger.Debug("client config hash matches, keeping DB config")
	} else if !firstAdmin && !forceClientSync &&
		clientConfig.ConfigHash == baseHash && toolManagerFromFile != nil {
		// Legacy hash match (pre-upgrade): the stored hash covers only the client section and
		// matches the file, meaning the client section is unchanged. Only apply the tool manager
		// settings from the file so that client-section UI changes survive the upgrade.
		logger.Info("upgrading config hash to include mcp.tool_manager_config; applying tool manager settings from file, client config preserved from DB")
		applyToolManagerToClientConfig(config.ClientConfig, toolManagerFromFile)
		config.ClientConfig.ConfigHash = fileHash
		if err = persistReconciledClientConfig(ctx, config); err != nil {
			return err
		}
	} else {
		// Full hash mismatch - file changed, sync from file (file takes precedence)
		logger.Info("client config was updated in config.json, syncing. Note that: file config takes precedence.")
		noteConfigFileApplied("client_config", "client")
		sanitizeMCPExternalOAuthURLs(configData.Client)
		config.ClientConfig = configData.Client
		config.ClientConfig.ConfigHash = fileHash
		// Declared under mcp, not client: the client section replacing the row must not lift it.
		if config.ClientConfig.MCPMaxProtocolVersion == "" {
			config.ClientConfig.MCPMaxProtocolVersion = clientConfig.MCPMaxProtocolVersion
		}
		if config.ClientConfig.MCPServerMaxProtocolVersion == "" {
			config.ClientConfig.MCPServerMaxProtocolVersion = clientConfig.MCPServerMaxProtocolVersion
		}
		applyClientConfigDefaults(config.ClientConfig)
		applyToolManagerToClientConfig(config.ClientConfig, toolManagerFromFile)
		if err = persistReconciledClientConfig(ctx, config); err != nil {
			return err
		}
	}
	return nil
}

// redirectURIControlCharError refuses a redirect URI holding a control character, as the
// config API does. No working callback has one, and the config hash relies on it: the client
// gateway block is framed by a NUL no redirect URI may reach.
func redirectURIControlCharError(oc *configstoreTables.OAuth2ServerConfig) error {
	if oc == nil {
		return nil
	}
	for _, uri := range oc.AllowedRedirectURIs {
		if strings.ContainsFunc(uri, unicode.IsControl) {
			return fmt.Errorf("oauth2_server_config.allowed_redirect_uris entry %q contains a control character", uri)
		}
	}
	return nil
}

// dropDuplicateTelemetryDestinations skips every Claude Code telemetry collector listed more than
// once, with a warning, so startup neither fails nor persists them; forwarding is paused when no
// collector is left. PUT /api/config still refuses them.
func dropDuplicateTelemetryDestinations(cc *configstore.ClientConfig) {
	if cc == nil {
		return
	}
	gw := cc.OAuth2ServerConfig.ClaudeCodeGateway()
	if gw == nil || gw.Telemetry == nil {
		return
	}
	for _, i := range gw.Telemetry.DropDuplicateDestinations() {
		logger.Warn("skipping oauth2_server_config.gateways.claude_code.telemetry.destinations[%d]: its endpoint is listed more than once, so every entry for it is skipped; list each collector once", i)
	}
	if gw.Telemetry.Enabled && len(gw.Telemetry.Destinations) == 0 {
		gw.Telemetry.Enabled = false
		logger.Warn("pausing oauth2_server_config.gateways.claude_code.telemetry: no collector is left after skipping repeated ones")
	}
}

// persistReconciledClientConfig validates the client config loadClientConfig
// settled on, then writes it to the store. LoadConfig validates it again once
// loading finishes; checking first as well keeps a value startup would reject
// out of the store, so correcting config.json is enough to recover.
func persistReconciledClientConfig(ctx context.Context, config *Config) error {
	dropDuplicateTelemetryDestinations(config.ClientConfig)
	if err := validateClientConfig(config.ClientConfig); err != nil {
		return err
	}
	if config.ConfigStore == nil {
		return nil
	}
	if err := config.ConfigStore.UpdateClientConfig(ctx, config.ClientConfig); err != nil {
		return fmt.Errorf("failed to update client config: %w", err)
	}
	return nil
}

// toolManagerOnlyHash is the config hash of a file with an mcp.tool_manager_config
// and no client section: the default client config with tm applied. Case 1 of
// loadClientConfig stores it and Case 2a compares against it.
func toolManagerOnlyHash(tm *schemas.MCPToolManagerConfig) (string, error) {
	cc := new(DefaultClientConfig)
	applyToolManagerToClientConfig(cc, tm)
	return cc.GenerateClientConfigHashWithToolManager(tm)
}

// applyToolManagerToClientConfig copies tool manager settings from the file into ClientConfig.
// Only called when the file has changed (hash mismatch) or on first startup.
// Zero/empty file values reset the field to its default so users can remove a setting
// from the file and have it revert to the default rather than being silently preserved.
func applyToolManagerToClientConfig(cc *configstore.ClientConfig, tm *schemas.MCPToolManagerConfig) {
	if tm == nil {
		return
	}
	if tm.MaxAgentDepth > 0 {
		cc.MCPAgentDepth = tm.MaxAgentDepth
	} else {
		cc.MCPAgentDepth = DefaultClientConfig.MCPAgentDepth
	}
	if d := tm.ToolExecutionTimeout.D(); d > 0 {
		cc.MCPToolExecutionTimeout = int(math.Ceil(d.Seconds()))
	} else {
		cc.MCPToolExecutionTimeout = DefaultClientConfig.MCPToolExecutionTimeout
	}
	if tm.CodeModeBindingLevel != "" {
		cc.MCPCodeModeBindingLevel = string(tm.CodeModeBindingLevel)
	} else {
		cc.MCPCodeModeBindingLevel = DefaultClientConfig.MCPCodeModeBindingLevel
	}
	cc.MCPDisableAutoToolInject = tm.DisableAutoToolInject
	cc.MCPMaxInstructionsPerClient = tm.MaxInstructionsPerClient
	cc.MCPMaxInstructionsTotal = tm.MaxInstructionsTotal
	// client_config.mcp_code_mode_limits is a first-class setting, so an omitted
	// tool_manager_config.code_mode_limits keeps it instead of resetting it.
	if tm.CodeModeLimits != nil {
		cc.MCPCodeModeLimits = tm.CodeModeLimits
	}
	// Same for client_config.mcp_oauth_private_allowlist.
	if tm.OAuthPrivateAllowlist != nil {
		cc.MCPOAuthPrivateAllowlist = tm.OAuthPrivateAllowlist
	}
}

// loadProviders loads and merges providers from file with store using hash reconciliation
func loadProviders(ctx context.Context, config *Config, configData *ConfigData) error {
	var providersInConfigStore map[schemas.ModelProvider]configstore.ProviderConfig
	var err error
	if config.ConfigStore != nil {
		logger.Debug("getting providers config from store")
		providersInConfigStore, err = config.ConfigStore.GetProvidersConfig(ctx)
		if err != nil {
			logger.Warn("failed to get providers config from store: %v", err)
		}
	}
	if providersInConfigStore == nil {
		logger.Debug("no providers config found in store, processing from config file")
		providersInConfigStore = make(map[schemas.ModelProvider]configstore.ProviderConfig)
	}
	existingProvidersForPrune := providersInConfigStore
	providersSectionPresent := configData.sectionPresent("providers")
	if configData.isConfigJSONSourceOfTruth() && providersSectionPresent {
		logger.Debug("source_of_truth=config.json: syncing providers exactly from config file")
		authoritativeProviders := make(map[schemas.ModelProvider]configstore.ProviderConfig, len(configData.Providers))
		for providerName, providerCfgInFile := range configData.Providers {
			provider := schemas.ModelProvider(strings.ToLower(providerName))
			existingCfg, exists := providersInConfigStore[provider]
			processAuthoritativeProvider(providerName, providerCfgInFile, existingCfg, exists, authoritativeProviders)
		}
		providersInConfigStore = authoritativeProviders
	} else {
		// Process provider configurations from file
		if len(configData.Providers) > 0 {
			for providerName, providerCfgInFile := range configData.Providers {
				if err = processProvider(config, providerName, providerCfgInFile, providersInConfigStore); err != nil {
					logger.Warn("failed to process provider %s: %v", providerName, err)
				}
			}
		} else if len(providersInConfigStore) == 0 && (!configData.isConfigJSONSourceOfTruth() || providersSectionPresent) {
			// No providers in file and none in DB — auto-detect from environment
			config.autoDetectProviders(ctx)
			maps.Copy(providersInConfigStore, config.Providers)
		}
	}
	// Update store and config
	if config.ConfigStore != nil {
		logger.Debug("updating providers config in store")
		if configData.isConfigJSONSourceOfTruth() && providersSectionPresent {
			err = syncAuthoritativeProvidersInStore(ctx, config.ConfigStore, existingProvidersForPrune, providersInConfigStore)
		} else {
			err = config.ConfigStore.UpdateProvidersConfig(ctx, providersInConfigStore)
		}
		if err != nil {
			logger.Fatal("failed to update providers config: %v", err)
		}
	}
	config.Providers = providersInConfigStore
	return nil
}

// syncAuthoritativeProvidersInStore persists providers and deletes DB-only providers and keys.
func syncAuthoritativeProvidersInStore(
	ctx context.Context,
	store configstore.ConfigStore,
	existingProviders map[schemas.ModelProvider]configstore.ProviderConfig,
	authoritativeProviders map[schemas.ModelProvider]configstore.ProviderConfig,
) error {
	return store.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		for provider, existingConfig := range existingProviders {
			newConfig, keepProvider := authoritativeProviders[provider]
			if !keepProvider {
				if err := store.DeleteProvider(ctx, provider, tx); err != nil {
					return err
				}
				continue
			}
			keepKeys := make(map[string]bool, len(newConfig.Keys))
			for _, key := range newConfig.Keys {
				if key.ID != "" {
					keepKeys[key.ID] = true
				}
			}
			for _, key := range existingConfig.Keys {
				if key.ID != "" && !keepKeys[key.ID] {
					if err := store.DeleteProviderKey(ctx, provider, key.ID, tx); err != nil {
						return err
					}
				}
			}
		}
		return store.UpdateProvidersConfig(ctx, authoritativeProviders, tx)
	})
}

// processProvider processes a single provider configuration from config file
func processProvider(
	_ *Config,
	providerName string,
	providerCfgInFile configstore.ProviderConfig,
	providersInConfigStore map[schemas.ModelProvider]configstore.ProviderConfig,
) error {
	provider := schemas.ModelProvider(strings.ToLower(providerName))

	if err := ValidateCustomProvider(providerCfgInFile, provider); err != nil {
		return err
	}
	if err := providerCfgInFile.Passthrough.Validate(); err != nil {
		return fmt.Errorf("invalid passthrough for provider %s: %w", provider, err)
	}
	if !providerCfgInFile.RawRequestResponseMode.IsValid() {
		return fmt.Errorf("invalid raw_request_response_mode %q for provider %s: must be \"all\" or \"errors_only\"", providerCfgInFile.RawRequestResponseMode, provider)
	}

	baseProvider := provider
	if providerCfgInFile.CustomProviderConfig != nil && providerCfgInFile.CustomProviderConfig.BaseProviderType != "" {
		baseProvider = providerCfgInFile.CustomProviderConfig.BaseProviderType
	}

	// Process environment variables in keys (including key-level configs)
	for i, providerKeyInFile := range providerCfgInFile.Keys {
		if providerKeyInFile.ID == "" {
			providerCfgInFile.Keys[i].ID = uuid.NewString()
		}
		if err := providerKeyInFile.Aliases.Validate(baseProvider); err != nil {
			return fmt.Errorf("invalid aliases for key %q in provider %s: %w", providerKeyInFile.Name, provider, err)
		}
		if err := schemas.ValidateKeyServiceTier(baseProvider, providerKeyInFile.ServiceTier); err != nil {
			return fmt.Errorf("invalid key %q in provider %s: %w", providerKeyInFile.Name, provider, err)
		}
	}
	// Generate hash from config.json provider config
	fileProviderConfigHash, err := providerCfgInFile.GenerateConfigHash(string(provider))
	if err != nil {
		logger.Warn("failed to generate config hash for %s: %v", provider, err)
	}
	providerCfgInFile.ConfigHash = fileProviderConfigHash
	// Merge with existing config using hash-based reconciliation
	mergeProviderWithHash(provider, providerCfgInFile, providersInConfigStore)
	return nil
}

// processAuthoritativeProvider adds one config.json provider to the authoritative provider set.
func processAuthoritativeProvider(
	providerName string,
	providerCfgInFile configstore.ProviderConfig,
	existingCfg configstore.ProviderConfig,
	exists bool,
	providers map[schemas.ModelProvider]configstore.ProviderConfig,
) {
	provider := schemas.ModelProvider(strings.ToLower(providerName))
	if err := ValidateCustomProvider(providerCfgInFile, provider); err != nil {
		logger.Warn("invalid custom provider config for %s (writing through): %v", provider, err)
	}
	if err := providerCfgInFile.Passthrough.Validate(); err != nil {
		logger.Warn("invalid passthrough for provider %s (writing through): %v", provider, err)
	}
	if !providerCfgInFile.RawRequestResponseMode.IsValid() {
		logger.Warn("invalid raw_request_response_mode %q for provider %s (writing through): must be \"all\" or \"errors_only\"", providerCfgInFile.RawRequestResponseMode, provider)
	}
	baseProvider := provider
	if providerCfgInFile.CustomProviderConfig != nil && providerCfgInFile.CustomProviderConfig.BaseProviderType != "" {
		baseProvider = providerCfgInFile.CustomProviderConfig.BaseProviderType
	}
	for i, providerKeyInFile := range providerCfgInFile.Keys {
		if providerKeyInFile.ID == "" {
			providerCfgInFile.Keys[i].ID = uuid.NewString()
		}
		if err := providerKeyInFile.Aliases.Validate(baseProvider); err != nil {
			logger.Warn("invalid aliases for key %q in provider %s (writing through): %v", providerKeyInFile.Name, provider, err)
		}
		if err := schemas.ValidateKeyServiceTier(baseProvider, providerKeyInFile.ServiceTier); err != nil {
			logger.Warn("invalid key %q in provider %s (writing through): %v", providerKeyInFile.Name, provider, err)
		}
	}
	fileProviderConfigHash, err := providerCfgInFile.GenerateConfigHash(string(provider))
	if err != nil {
		logger.Warn("failed to generate config hash for %s: %v", provider, err)
	}
	providerCfgInFile.ConfigHash = fileProviderConfigHash
	if exists {
		providerCfgInFile.Keys = mergeProviderKeys(provider, providerCfgInFile.Keys, existingCfg.Keys)
		providerCfgInFile.Status = existingCfg.Status
		providerCfgInFile.Description = existingCfg.Description
	}
	providers[provider] = providerCfgInFile
}

// mergeProviderWithHash merges provider config using hash-based reconciliation
func mergeProviderWithHash(
	provider schemas.ModelProvider,
	providerCfgInFile configstore.ProviderConfig,
	providersInConfigStore map[schemas.ModelProvider]configstore.ProviderConfig,
) {
	existingCfg, exists := providersInConfigStore[provider]
	if !exists {
		// New provider - add from config.json
		providersInConfigStore[provider] = providerCfgInFile
		noteConfigFileApplied("provider", string(provider))
		return
	}
	// Provider exists in DB - compare hashes
	hashMatches := existingCfg.ConfigHash == providerCfgInFile.ConfigHash
	if !hashMatches {
		if legacy, err := providerCfgInFile.ConfigHashMatchesLegacyOverrideOrder(string(provider), existingCfg.ConfigHash); err == nil && legacy {
			// Same file provider, hashed by an older build with unsorted request_path_overrides:
			// keep the stored keys and move the stored hash to the sorted form so this search runs once.
			logger.Debug("provider %s carries a pre-sorted request_path_overrides hash, keeping stored version", provider)
			existingCfg.ConfigHash = providerCfgInFile.ConfigHash
			hashMatches = true
		}
	}
	if !hashMatches && providerCfgInFile.ConfigHashLegacyOverrideOrderUnverifiable(existingCfg.ConfigHash) {
		// Too many overrides to tell an older build's unsorted hash from a file edit. The provider's
		// own settings come from the file, as they did on every boot before the hash was sorted, but
		// keys are reconciled one by one so those added through the API or dashboard are not dropped.
		// The stored hash then carries the sorted-overrides marker, so this runs on the upgrade boot
		// only and later edits take the normal mismatch path below.
		logger.Warn("provider %s has too many request_path_overrides to verify its stored config hash, syncing settings from config file and keeping API-added keys", provider)
		noteConfigFileApplied("provider", string(provider))
		providerCfgInFile.Keys = reconcileProviderKeys(provider, providerCfgInFile.Keys, existingCfg.Keys)
		providersInConfigStore[provider] = providerCfgInFile
	} else if !hashMatches {
		// Hash mismatch - config.json was changed, sync from file
		logger.Debug("config hash mismatch for provider %s, syncing from config file", provider)
		noteConfigFileApplied("provider", string(provider))
		mergedKeys := mergeProviderKeys(provider, providerCfgInFile.Keys, existingCfg.Keys)
		providerCfgInFile.Keys = mergedKeys
		providersInConfigStore[provider] = providerCfgInFile
	} else {
		// Provider hash matches - but still check individual keys
		logger.Debug("config hash matches for provider %s, checking individual keys", provider)
		mergedKeys := reconcileProviderKeys(provider, providerCfgInFile.Keys, existingCfg.Keys)
		existingCfg.Keys = mergedKeys
		providersInConfigStore[provider] = existingCfg
	}
}

// mergeProviderKeys syncs keys when provider hash has changed (file is source of truth).
// Keys in file are kept, keys only in DB are removed.
func mergeProviderKeys(provider schemas.ModelProvider, keysInConfigJSON, dbKeys []schemas.Key) []schemas.Key {
	mergedKeys := keysInConfigJSON
	for _, dbKey := range dbKeys {
		found := false
		for i, fileKey := range keysInConfigJSON {
			// Compare by hash to detect changes
			fileKeyHash, err := configstore.GenerateKeyHash(fileKey)
			if err != nil {
				logger.Warn("failed to generate key hash for file key %s (%s): %v, falling back to name comparison", fileKey.Name, provider, err)
				if fileKey.Name == dbKey.Name {
					keysInConfigJSON[i].ID = dbKey.ID
					keysInConfigJSON[i].Status = dbKey.Status
					keysInConfigJSON[i].Description = dbKey.Description
					found = true
					break
				}
				continue
			}
			// Assign ConfigHash to file key (marks it as from config.json)
			keysInConfigJSON[i].ConfigHash = fileKeyHash
			// Use stored ConfigHash for comparison if available
			if dbKey.ConfigHash != "" {
				if fileKeyHash == dbKey.ConfigHash || fileKey.Name == dbKey.Name {
					keysInConfigJSON[i].ID = dbKey.ID
					keysInConfigJSON[i].Status = dbKey.Status
					keysInConfigJSON[i].Description = dbKey.Description
					found = true
					break
				}
			} else {
				// No stored hash (legacy) - fall back to generating fresh hash
				dbKeyHash, err := configstore.GenerateKeyHash(schemas.Key{
					Name:                   dbKey.Name,
					Value:                  dbKey.Value,
					Models:                 dbKey.Models,
					BlacklistedModels:      dbKey.BlacklistedModels,
					Weight:                 dbKey.Weight,
					AzureKeyConfig:         dbKey.AzureKeyConfig,
					VertexKeyConfig:        dbKey.VertexKeyConfig,
					BedrockKeyConfig:       dbKey.BedrockKeyConfig,
					BedrockMantleKeyConfig: dbKey.BedrockMantleKeyConfig,
					SageMakerKeyConfig:     dbKey.SageMakerKeyConfig,
					ReplicateKeyConfig:     dbKey.ReplicateKeyConfig,
					Aliases:                dbKey.Aliases,
					VLLMKeyConfig:          dbKey.VLLMKeyConfig,
					OllamaKeyConfig:        dbKey.OllamaKeyConfig,
					SGLKeyConfig:           dbKey.SGLKeyConfig,
					DatabricksKeyConfig:    dbKey.DatabricksKeyConfig,
					CloudflareKeyConfig:    dbKey.CloudflareKeyConfig,
					AnthropicKeyConfig:     dbKey.AnthropicKeyConfig,
					OAuthKeyConfig:         dbKey.OAuthKeyConfig,
					Enabled:                dbKey.Enabled,
					UseForBatchAPI:         dbKey.UseForBatchAPI,
					UseAnthropicEndpoints:  dbKey.UseAnthropicEndpoints,
					ServiceTier:            dbKey.ServiceTier,
				})
				if err != nil {
					logger.Warn("failed to generate key hash for db key %s (%s): %v, falling back to name comparison", dbKey.Name, provider, err)
					if fileKey.Name == dbKey.Name {
						keysInConfigJSON[i].ID = dbKey.ID
						keysInConfigJSON[i].Status = dbKey.Status
						keysInConfigJSON[i].Description = dbKey.Description
						found = true
						break
					}
					continue
				}
				if fileKeyHash == dbKeyHash || fileKey.Name == dbKey.Name {
					keysInConfigJSON[i].ID = dbKey.ID
					keysInConfigJSON[i].Status = dbKey.Status
					keysInConfigJSON[i].Description = dbKey.Description
					found = true
					break
				}
			}
		}
		if !found {
			// Key exists in DB but not in file - skip it (file is source of truth when hash changed)
			logger.Debug("key %s exists in DB but not in file for provider %s, removing", dbKey.Name, provider)
		}
	}
	return mergedKeys
}

// reconcileProviderKeys reconciles keys when provider hash matches
func reconcileProviderKeys(provider schemas.ModelProvider, keysInConfigJSON, dbKeys []schemas.Key) []schemas.Key {
	mergedKeys := make([]schemas.Key, 0)
	fileKeysByName := make(map[string]int) // name -> index in file keys
	for i, fileKey := range keysInConfigJSON {
		fileKeysByName[fileKey.Name] = i
	}
	// Process DB keys - check if they exist in file and compare hashes
	for _, dbKey := range dbKeys {
		if fileIdx, exists := fileKeysByName[dbKey.Name]; exists {
			fileKey := keysInConfigJSON[fileIdx]
			fileKeyHash, err := configstore.GenerateKeyHash(fileKey)
			if err != nil {
				logger.Warn("failed to generate key hash for file key %s (%s): %v", fileKey.Name, provider, err)
				mergedKeys = append(mergedKeys, dbKey)
				delete(fileKeysByName, dbKey.Name)
				continue
			}

			// Compare file hash against STORED config hash (not fresh hash from DB values)
			// This ensures DB updates are preserved when config.json hasn't changed
			if dbKey.ConfigHash != "" {
				if fileKeyHash == dbKey.ConfigHash {
					// File unchanged - keep DB version (preserves user updates)
					mergedKeys = append(mergedKeys, dbKey)
				} else if legacy, err := configstore.KeyHashMatchesLegacyAliasOrder(fileKey, dbKey.ConfigHash); err == nil && legacy {
					// Same file key, hashed by an older build with unsorted aliases: keep the stored
					// edits and move the stored hash to the sorted form so this search runs once.
					logger.Debug("key %s for provider %s carries a pre-sorted alias hash, keeping stored version", fileKey.Name, provider)
					dbKey.ConfigHash = fileKeyHash
					mergedKeys = append(mergedKeys, dbKey)
				} else {
					// File changed - use file version but preserve ID and set ConfigHash
					logger.Debug("key %s changed in config file for provider %s, updating", fileKey.Name, provider)
					fileKey.ID = dbKey.ID
					fileKey.ConfigHash = fileKeyHash
					fileKey.Status = dbKey.Status
					fileKey.Description = dbKey.Description
					mergedKeys = append(mergedKeys, fileKey)
				}
			} else {
				// No stored hash (legacy) - fall back to generating fresh hash for comparison
				dbKeyHash, err := configstore.GenerateKeyHash(schemas.Key{
					Name:                   dbKey.Name,
					Value:                  dbKey.Value,
					Models:                 dbKey.Models,
					BlacklistedModels:      dbKey.BlacklistedModels,
					Weight:                 dbKey.Weight,
					AzureKeyConfig:         dbKey.AzureKeyConfig,
					VertexKeyConfig:        dbKey.VertexKeyConfig,
					BedrockKeyConfig:       dbKey.BedrockKeyConfig,
					BedrockMantleKeyConfig: dbKey.BedrockMantleKeyConfig,
					SageMakerKeyConfig:     dbKey.SageMakerKeyConfig,
					ReplicateKeyConfig:     dbKey.ReplicateKeyConfig,
					Aliases:                dbKey.Aliases,
					VLLMKeyConfig:          dbKey.VLLMKeyConfig,
					OllamaKeyConfig:        dbKey.OllamaKeyConfig,
					SGLKeyConfig:           dbKey.SGLKeyConfig,
					DatabricksKeyConfig:    dbKey.DatabricksKeyConfig,
					CloudflareKeyConfig:    dbKey.CloudflareKeyConfig,
					AnthropicKeyConfig:     dbKey.AnthropicKeyConfig,
					OAuthKeyConfig:         dbKey.OAuthKeyConfig,
					Enabled:                dbKey.Enabled,
					UseForBatchAPI:         dbKey.UseForBatchAPI,
					UseAnthropicEndpoints:  dbKey.UseAnthropicEndpoints,
					ServiceTier:            dbKey.ServiceTier,
				})
				if err != nil {
					logger.Warn("failed to generate key hash for db key %s (%s): %v", dbKey.Name, provider, err)
					mergedKeys = append(mergedKeys, dbKey)
					delete(fileKeysByName, dbKey.Name)
					continue
				}
				if fileKeyHash != dbKeyHash {
					// Key changed in file - use file version but preserve ID and set ConfigHash
					logger.Debug("key %s changed in config file for provider %s, updating", fileKey.Name, provider)
					fileKey.ID = dbKey.ID
					fileKey.ConfigHash = fileKeyHash
					fileKey.Status = dbKey.Status
					fileKey.Description = dbKey.Description
					mergedKeys = append(mergedKeys, fileKey)
				} else {
					// Key unchanged - keep DB version
					mergedKeys = append(mergedKeys, dbKey)
				}
			}
			delete(fileKeysByName, dbKey.Name) // Mark as processed
		} else {
			// Key only in DB - preserve it (added via dashboard)
			mergedKeys = append(mergedKeys, dbKey)
		}
	}
	// Add keys only in file (new keys from config.json)
	for _, idx := range fileKeysByName {
		fileKey := keysInConfigJSON[idx]
		// Generate and assign ConfigHash for new keys from config.json
		fileKeyHash, err := configstore.GenerateKeyHash(fileKey)
		if err != nil {
			logger.Warn("failed to generate key hash for new file key %s (%s): %v", fileKey.Name, provider, err)
		} else {
			fileKey.ConfigHash = fileKeyHash
		}
		mergedKeys = append(mergedKeys, fileKey)
	}
	return mergedKeys
}

// loadMCPConfig loads and merges MCP config from file
// prepareOpenAPIClientFromFile normalizes an openapi client declared in
// config.json: the auth type must be one the synthesized server can honor, a
// spec_file is read now (relative to the config directory) so the persisted
// row carries the document and never depends on the file staying in place, and
// the server-computed metadata is filled from a parse so the stored row matches
// an API-created one. A spec_url is left to be fetched at connect time.
func prepareOpenAPIClientFromFile(c *schemas.MCPClientConfig, configDir string, maxSpecBytes int) error {
	if c.OpenAPIConfig == nil {
		return fmt.Errorf("connection_type 'openapi' requires openapi_config")
	}
	switch c.AuthType {
	case "", schemas.MCPAuthTypeNone, schemas.MCPAuthTypeHeaders, schemas.MCPAuthTypePerUserHeaders, schemas.MCPAuthTypeAWSSigV4:
	default:
		return fmt.Errorf("auth_type %q is not supported for connection_type 'openapi' (use none, headers, per_user_headers or aws_sigv4)", c.AuthType)
	}
	oc := c.OpenAPIConfig
	if strings.TrimSpace(oc.Spec) == "" && oc.SpecFile != nil && strings.TrimSpace(*oc.SpecFile) != "" {
		data, err := openapimcp.LoadFile(*oc.SpecFile, configDir, maxSpecBytes)
		if err != nil {
			return fmt.Errorf("openapi_config.spec_file: %w", err)
		}
		oc.Spec = string(data)
	}
	if strings.TrimSpace(oc.Spec) != "" {
		specURL := ""
		if oc.SpecURL != nil {
			specURL = *oc.SpecURL
		}
		_, syn, err := openapimcp.Preview([]byte(oc.Spec), openapimcp.ParseOptions{SpecURL: specURL, MaxBytes: maxSpecBytes}, openapimcp.SynthesizeOptions{ClientName: c.Name, IncludeDeprecated: oc.IncludeDeprecated}, oc.BaseURL)
		if err != nil {
			return fmt.Errorf("openapi_config.spec: %w", err)
		}
		openapimcp.ApplyMetadata(oc, []byte(oc.Spec), syn.Document, syn)
	} else if !oc.HasSpecSource() {
		return fmt.Errorf("openapi_config requires one of spec, spec_file or spec_url")
	}
	return nil
}

// ResolveMCPClientAuthType returns the auth type a new MCP client is stored and run
// with, or why the client cannot be created. An omitted auth type is headers, the
// store's column default, so a client connects the same way before and after a
// restart. The per-user types open a new streamable HTTP connection for each call,
// which neither an SSE server nor a STDIO subprocess can serve. The API create and
// the config.json load both apply it, so a client one refuses the other refuses too.
func ResolveMCPClientAuthType(authType schemas.MCPAuthType, connectionType schemas.MCPConnectionType) (schemas.MCPAuthType, error) {
	switch authType {
	case "":
		return schemas.MCPAuthTypeHeaders, nil
	case schemas.MCPAuthTypeNone, schemas.MCPAuthTypeHeaders, schemas.MCPAuthTypeOauth:
		return authType, nil
	case schemas.MCPAuthTypeClientCredentials:
		// The bearer token goes on an HTTP request, which a STDIO subprocess never receives.
		if connectionType == schemas.MCPConnectionTypeSTDIO {
			return "", fmt.Errorf("auth_type %q is not supported for connection_type '%s' (use connection_type 'http' or 'sse')", authType, connectionType)
		}
		return authType, nil
	case schemas.MCPAuthTypeAWSSigV4:
		// The signature goes on an HTTP request: the MCP server's, or an openapi upstream's.
		if connectionType == schemas.MCPConnectionTypeSTDIO {
			return "", fmt.Errorf("auth_type %q is not supported for connection_type '%s' (use connection_type 'http', 'sse' or 'openapi')", authType, connectionType)
		}
		return authType, nil
	case schemas.MCPAuthTypePerUserOauth, schemas.MCPAuthTypePerUserHeaders, schemas.MCPAuthTypeTokenExchange:
		if connectionType == schemas.MCPConnectionTypeSSE || connectionType == schemas.MCPConnectionTypeSTDIO {
			return "", fmt.Errorf("auth_type %q is not supported for connection_type '%s' (use connection_type 'http')", authType, connectionType)
		}
		return authType, nil
	default:
		return "", fmt.Errorf("Invalid auth_type %q: must be one of none, headers, oauth, per_user_oauth, per_user_headers, token_exchange, client_credentials, aws_sigv4", authType)
	}
}

// NormalizeMCPClientDescription returns an MCP client description trimmed of surrounding
// whitespace, or why it cannot be stored. Models read the description in the code mode
// catalogue, so it must stay one short line: at most schemas.MaxMCPClientDescriptionLength
// characters (the unit config.schema.json's maxLength counts) and no control or line-separator characters (newline, carriage return and tab
// included). The API create and update and the config.json load all apply it.
func NormalizeMCPClientDescription(description string) (string, error) {
	description = strings.TrimSpace(description)
	if length := utf8.RuneCountInString(description); length > schemas.MaxMCPClientDescriptionLength {
		return "", fmt.Errorf("description must be at most %d characters, got %d", schemas.MaxMCPClientDescriptionLength, length)
	}
	if strings.ContainsFunc(description, func(r rune) bool {
		return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
	}) {
		return "", fmt.Errorf("description must be a single line without control characters")
	}
	return description, nil
}

// mcpClientCredentialsLoadTimeout bounds discovering a client_credentials token
// endpoint while loading config.json, so an unreachable upstream delays startup
// by at most this long.
const mcpClientCredentialsLoadTimeout = 15 * time.Second

// loadMCPConfig loads the MCP client configs from the store and config.json and
// reconciles the two. A config.json client that cannot be created is skipped, and a
// stored client of the same name keeps its stored configuration.
func loadMCPConfig(ctx context.Context, config *Config, configData *ConfigData) {
	if config.ConfigStore == nil {
		if configData.MCP != nil && len(configData.MCP.ClientConfigs) > 0 {
			logger.Warn("config store is disabled - MCP manager will not be initialized. MCP clients require config store for persistence.")
		}
		return
	}
	logger.Debug("getting MCP config from store")
	tableMCPConfig, storeErr := config.ConfigStore.GetMCPConfig(ctx)
	if storeErr != nil {
		logger.Warn("failed to get MCP config from store: %v", storeErr)
	}
	// Validate MCP client names from config file before processing
	if configData.MCP != nil && len(configData.MCP.ClientConfigs) > 0 {
		// Matched the way the sync will match: by name, then, where config.json is
		// the source of truth, by declared client_id (syncMCPConfigFromFile).
		storedByName := map[string]*schemas.MCPClientConfig{}
		storedByID := map[string]*schemas.MCPClientConfig{}
		if tableMCPConfig != nil {
			for _, stored := range tableMCPConfig.ClientConfigs {
				if stored != nil {
					storedByName[stored.Name] = stored
					if stored.ID != "" {
						storedByID[stored.ID] = stored
					}
				}
			}
		}
		matchByID := configData.isConfigJSONSourceOfTruth() && configData.sectionPresent("mcp")
		valid := make([]*schemas.MCPClientConfig, 0, len(configData.MCP.ClientConfigs))
		for _, c := range configData.MCP.ClientConfigs {
			if c == nil {
				continue
			}
			if err := mcp.ValidateMCPClientName(c.Name); err != nil {
				logger.Warn("skipping MCP client config %q from config file: %v", c.Name, err)
				continue
			}
			authType, err := ResolveMCPClientAuthType(c.AuthType, c.ConnectionType)
			if err != nil {
				logger.Error("skipping MCP client config %q from config file: %v; an existing client keeps its stored configuration", c.Name, err)
				configData.rejectMCPClient(c)
				continue
			}
			c.AuthType = authType
			description, err := NormalizeMCPClientDescription(c.Description)
			if err != nil {
				logger.Error("skipping MCP client config %q from config file: %v; an existing client keeps its stored configuration", c.Name, err)
				configData.rejectMCPClient(c)
				continue
			}
			c.Description = description
			// Lowercased here so the runtime and the store hold the keys the API would save.
			c.PerUserHeaderKeys = mcputils.CanonicalizeHeaderKeys(c.PerUserHeaderKeys)
			// The token endpoint is discovered and stored the same way the API does
			// on save; a client whose endpoint cannot be resolved is skipped. A stored
			// client keeps its auth type, connection string, public-only rule, and its
			// block when the entry omits one (pinMCPClientImmutableFields), so
			// preparation uses what will run.
			stored := storedByName[c.Name]
			if stored == nil && matchByID && c.ID != "" {
				stored = storedByID[c.ID]
			}
			effectiveAuth, serverURL, requirePublic := c.AuthType, c.ConnectionString, c.RequirePublicTarget
			if stored != nil {
				effectiveAuth = cmp.Or(stored.AuthType, schemas.MCPAuthTypeHeaders)
				serverURL = stored.ConnectionString
				requirePublic = requirePublic || stored.RequirePublicTarget
			}
			keepsStoredBlock := c.ClientCredentials == nil && stored != nil && stored.ClientCredentials != nil
			// A declared credential whose reference resolves to nothing would replace a
			// working block (or create a client) that cannot get a token.
			if field := unresolvedClientCredential(c.ClientCredentials); effectiveAuth == schemas.MCPAuthTypeClientCredentials && field != "" {
				logger.Error("skipping MCP client config %q from config file: client_credentials.%s resolves to an empty value; an existing client keeps its stored configuration", c.Name, field)
				configData.rejectMCPClient(c)
				continue
			}
			if effectiveAuth == schemas.MCPAuthTypeClientCredentials && !keepsStoredBlock {
				resolveCtx, cancel := context.WithTimeout(ctx, mcpClientCredentialsLoadTimeout)
				resolved, err := oauth2.PrepareClientCredentials(resolveCtx, strings.TrimSpace(serverURL.GetValue()), requirePublic, c.ClientCredentials)
				cancel()
				if err != nil {
					logger.Error("skipping MCP client config %q from config file: %v; an existing client keeps its stored configuration", c.Name, err)
					configData.rejectMCPClient(c)
					continue
				}
				c.ClientCredentials = resolved
			}
			if c.AuthType == schemas.MCPAuthTypeTokenExchange {
				if isEnterprise, _ := ctx.Value(schemas.BifrostContextKeyIsEnterprise).(bool); !isEnterprise {
					logger.Error("skipping MCP client config %q from config file: auth_type 'token_exchange' is not supported", c.Name)
					continue
				}
			}
			// Refused before anything is written: storing the flag on a client it
			// cannot apply to would also apply what turning it on deletes.
			if err := mcp.ValidatePerUserDiscovery(c); err != nil {
				logger.Error("skipping MCP client config %q from config file: %v; an existing client keeps its stored configuration", c.Name, err)
				configData.rejectMCPClient(c)
				continue
			}
			// oauth_config_id is server-managed state — a credentials-row
			// reference produced by admin authorization — not a declarative
			// input. A file-supplied value is at best redundant (the sync
			// preserves the server-side link) and at worst repoints the
			// client at a stale or foreign-deployment row. Ignore it; the
			// synthesis below then parks unauthorized clients in
			// pending_verification, where the admin flow can mint a real one.
			if c.OauthConfigID != nil {
				logger.Warn("ignoring oauth_config_id on MCP client %q from config file: this field is managed by Bifrost and cannot be set via config.json", c.Name)
				c.OauthConfigID = nil
			}
			// OAuth-based auth types with no inline `oauth_config` still
			// need the bootstrap-pending marker so the client lands in
			// pending_verification and the initiate-verification endpoint
			// can run discovery + dynamic client registration off the
			// connection_string at admin-click time. Synthesize an empty
			// OAuth2Config so the runtime gate and the handler see the same
			// shape they do when the block was provided.
			if (c.AuthType == schemas.MCPAuthTypeOauth || c.AuthType == schemas.MCPAuthTypePerUserOauth) &&
				c.PendingOAuthConfig == nil {
				c.PendingOAuthConfig = &schemas.OAuth2Config{}
			}
			// A client declared here starts pending its one-time admin step
			// whenever its auth type has one: the OAuth sign-in above, or
			// verification of per-user headers or a token exchange (an openapi
			// client has nothing upstream to verify). A client already stored
			// keeps its own record instead (see pinMCPClientImmutableFields).
			c.PendingVerification = mcpClientStartsPendingVerification(c)
			if c.ConnectionType == schemas.MCPConnectionTypeOpenAPI {
				if err := prepareOpenAPIClientFromFile(c, config.ConfigDir(), mcpOpenAPIMaxSpecBytes(config.ClientConfig)); err != nil {
					logger.Error("skipping MCP client config %q from config file: %v; an existing client keeps its stored configuration", c.Name, err)
					configData.rejectMCPClient(c)
					continue
				}
			}
			valid = append(valid, c)
		}
		configData.MCP.ClientConfigs = valid
	}

	if storeErr == nil && tableMCPConfig != nil {
		config.MCPConfig = tableMCPConfig
	}

	if config.MCPConfig != nil {
		// Merge with config file if present
		if configData.MCP != nil {
			if configData.isConfigJSONSourceOfTruth() && configData.sectionPresent("mcp") {
				syncMCPConfigFromFile(ctx, config, configData, config.MCPConfig)
			} else {
				mergeMCPConfig(ctx, config, configData, config.MCPConfig)
			}
		}
	} else if configData.MCP != nil {
		// MCP config not in store, use config file
		logger.Debug("no MCP config found in store, processing from config file")
		config.MCPConfig = configData.MCP
		if config.ConfigStore != nil && config.MCPConfig != nil {
			logger.Debug("updating MCP config in store")
			for _, clientConfig := range config.MCPConfig.ClientConfigs {
				if clientConfig != nil {
					if clientConfig.ID == "" {
						clientConfig.ID = uuid.NewString()
					}
					createFileMCPClient(ctx, config.ConfigStore, clientConfig)
				}
			}
		}
	}
	applyMCPGlobalSettingsToClientConfig(ctx, config, configData.MCP, configData.isConfigJSONSourceOfTruth() && configData.sectionPresent("mcp"))

	// Reconcile Virtual MCPs declared under mcp.virtual_mcps. This runs after client configs are
	// synced so tool specs can resolve their source MCP clients by name. forceFileSync makes
	// config.json authoritative for the virtual_mcps subsection.
	if configData.MCP != nil {
		forceFileSync := configData.isConfigJSONSourceOfTruth() && configData.mcpSectionPresent("virtual_mcps")
		if err := reconcileVirtualMCPsConfig(ctx, config.ConfigStore, configData.MCP.VirtualMCPs, forceFileSync); err != nil {
			logger.Warn("failed to reconcile virtual MCPs from config.json: %v", err)
		}
		if forceFileSync {
			if err := pruneVirtualMCPsConfigToFile(ctx, config.ConfigStore, configData.MCP.VirtualMCPs); err != nil {
				logger.Warn("failed to prune virtual MCPs from config.json source of truth: %v", err)
			}
		}
	}
}

// unresolvedClientCredential names the first credential in cc that is declared
// but resolves to an empty value (an env. or vault. reference with nothing behind
// it), or returns "".
func unresolvedClientCredential(cc *schemas.MCPClientCredentialsConfig) string {
	if cc == nil {
		return ""
	}
	for _, field := range []struct {
		name  string
		value *schemas.SecretVar
	}{{"client_id", cc.ClientID}, {"client_secret", cc.ClientSecret}, {"private_key", cc.PrivateKey}} {
		if field.value.IsSet() && field.value.GetValue() == "" {
			return field.name
		}
	}
	return ""
}

// pinnedPerUserDiscoveryError checks fileClient's per_user_discovery against the
// auth and connection types its existing client keeps, which
// pinMCPClientImmutableFields will pin it to. Loading checked it against the
// types the file declares; a block that declares others would otherwise store
// the flag on a client it cannot apply to, which then fails to load at every
// boot. An unset flag stays valid: it keeps or clears the stored value.
func pinnedPerUserDiscoveryError(fileClient, existing *schemas.MCPClientConfig) error {
	return mcp.ValidatePerUserDiscovery(&schemas.MCPClientConfig{
		Name:             fileClient.Name,
		AuthType:         existing.AuthType,
		ConnectionType:   existing.ConnectionType,
		PerUserDiscovery: fileClient.PerUserDiscovery,
	})
}

// pinMCPClientImmutableFields rewrites a file-declared client so that fields
// which are immutable after creation keep their stored values, mirroring the
// update API: MCPClientUpdateRequest accepts none of these fields, so an API
// caller sending them has them silently dropped, and the file sync applies
// the same rule. It also carries server-side verification state that
// config.json cannot express (it is produced by admin verification at
// runtime):
//   - OauthConfigID links the oauth_configs row (token / provider config)
//     created by the admin's browser flow.
//   - DiscoveredTools is populated by the
//     one-time admin verification for per-user auth types.
//   - PendingOAuthConfig stays whatever the store holds: the stash declared
//     at creation while verification is pending, nil once the OAuth callback
//     has cleared it.
//
// The returned list names the immutable fields whose file values differ from
// the stored ones, for the caller's advisory log. authorizedOauth is the
// oauth_configs row backing an already-authorized client (nil when the client
// is unauthorized or the row is unavailable); it is only read, and only to
// detect oauth_config drift.
func pinMCPClientImmutableFields(fileClient, existing *schemas.MCPClientConfig) []string {
	if fileClient == nil || existing == nil {
		return nil
	}
	var changed []string

	fileAuth := fileClient.AuthType
	if fileAuth == "" {
		fileAuth = schemas.MCPAuthTypeHeaders
	}
	existingAuth := existing.AuthType
	if existingAuth == "" {
		existingAuth = schemas.MCPAuthTypeHeaders
	}
	if fileAuth != existingAuth {
		changed = append(changed, "auth_type")
	}
	fileClient.AuthType = existingAuth

	if fileClient.ConnectionType != existing.ConnectionType {
		changed = append(changed, "connection_type")
	}
	fileClient.ConnectionType = existing.ConnectionType

	if !fileClient.ConnectionString.Equals(existing.ConnectionString) {
		changed = append(changed, "connection_string")
	}
	fileClient.ConnectionString = existing.ConnectionString

	if !reflect.DeepEqual(fileClient.StdioConfig, existing.StdioConfig) {
		changed = append(changed, "stdio_config")
	}
	fileClient.StdioConfig = existing.StdioConfig

	if fileClient.EndpointSlug != "" && configstore.Slugify(fileClient.EndpointSlug) != existing.EndpointSlug {
		changed = append(changed, "endpoint_slug")
	}
	fileClient.EndpointSlug = existing.EndpointSlug

	// oauth_config drift is not pinned here: it is fully handled by
	// rotateMCPOauthConfigFromFile at the call sites below, which applies any
	// declared change (client_id/client_secret/authorize_url/token_url/
	// registration_url/resource/scopes) and cascades needs_reauth. Only the
	// pre-authorization pending stash is preserved here — once authorized,
	// PendingOAuthConfig is cleared and this is a no-op.
	fileClient.PendingOAuthConfig = existing.PendingOAuthConfig
	fileClient.PendingVerification = existing.PendingVerification

	// Not immutable, but a per_user_headers client must keep a non-empty key
	// schema — the update API rejects emptying it for the same reason.
	if fileClient.AuthType == schemas.MCPAuthTypePerUserHeaders &&
		len(fileClient.PerUserHeaderKeys) == 0 && len(existing.PerUserHeaderKeys) > 0 {
		logger.Warn("per_user_header_keys cannot be emptied for MCP client %q (auth_type 'per_user_headers'); keeping the stored keys", existing.Name)
		fileClient.PerUserHeaderKeys = existing.PerUserHeaderKeys
	}

	// Same rule for the token_exchange scoping block: audience/scopes edits
	// apply (the update API accepts them too), but a token_exchange client
	// must keep a block with a non-empty audience.
	if fileClient.AuthType == schemas.MCPAuthTypeTokenExchange &&
		(fileClient.TokenExchange == nil || strings.TrimSpace(fileClient.TokenExchange.Audience) == "") &&
		existing.TokenExchange != nil {
		logger.Warn("token_exchange cannot be emptied for MCP client %q (auth_type 'token_exchange'); keeping the stored block", existing.Name)
		fileClient.TokenExchange = existing.TokenExchange
	}
	if fileClient.AuthType == schemas.MCPAuthTypeClientCredentials && fileClient.ClientCredentials == nil && existing.ClientCredentials != nil {
		logger.Warn("client_credentials cannot be emptied for MCP client %q (auth_type 'client_credentials'); keeping the stored block", existing.Name)
		fileClient.ClientCredentials = existing.ClientCredentials
	}
	if fileClient.AuthType == schemas.MCPAuthTypeAWSSigV4 && fileClient.AWSSigV4 == nil && existing.AWSSigV4 != nil {
		logger.Warn("aws_sigv4 cannot be emptied for MCP client %q (auth_type 'aws_sigv4'); keeping the stored block", existing.Name)
		fileClient.AWSSigV4 = existing.AWSSigV4
	}

	fileClient.OauthConfigID = existing.OauthConfigID
	if len(fileClient.DiscoveredTools) == 0 {
		fileClient.DiscoveredTools = existing.DiscoveredTools
		fileClient.DiscoveredInstructions = existing.DiscoveredInstructions
	}
	if fileClient.DiscoveredResources == nil && fileClient.DiscoveredResourceTemplates == nil && fileClient.DiscoveredPrompts == nil {
		fileClient.DiscoveredResources = existing.DiscoveredResources
		fileClient.DiscoveredResourceTemplates = existing.DiscoveredResourceTemplates
		fileClient.DiscoveredPrompts = existing.DiscoveredPrompts
	}

	// Not immutable, and an explicit file declaration (true or false) is
	// honored same as the update API — but an undeclared (nil) file value
	// must not silently clear a stored true (set via the update API, or
	// backfilled by migration for pre-existing rows) back to per-call just
	// because a reconciliation pass fired for some unrelated field.
	if fileClient.NeedsSessionStickiness == nil {
		fileClient.NeedsSessionStickiness = existing.NeedsSessionStickiness
	}

	// A cap set in the UI or API stays until it is cleared there; an omitted file value does not clear it.
	if fileClient.MaxProtocolVersion == "" {
		fileClient.MaxProtocolVersion = existing.MaxProtocolVersion
	}
	// An omitted allow-list exposes everything, so it keeps the stored one rather than widening it;
	// the file opens it up with ["*"].
	if fileClient.PromptsToExpose == nil {
		fileClient.PromptsToExpose = existing.PromptsToExpose
	}
	if fileClient.ResourcesToExpose == nil {
		fileClient.ResourcesToExpose = existing.ResourcesToExpose
	}

	// A stored require_public_target records that the client was registered
	// with no credential check; a file entry that omits it must not lift the
	// dial-time restriction. Declaring it true in the file is honored.
	fileClient.RequirePublicTarget = fileClient.RequirePublicTarget || existing.RequirePublicTarget
	return changed
}

// rotateMCPOauthConfigFromFile applies any oauth_config drift declared in
// the file to the authorized oauth_configs row backing clientName, mirroring
// the update-MCP-client API's rotation via the same
// store.RotateMCPOAuthConfig: every field the file explicitly sets
// (client_id/client_secret/authorize_url/token_url/registration_url/
// resource/scopes) is resolved against what's stored, and if anything
// differs the row is updated in place and every token bound to it — shared,
// per-user, vk, session, admin alike — is cascaded to needs_reauth. Only
// fields the file explicitly sets participate: an absent field means "not
// declared" (e.g. filled in by discovery/dynamic registration at
// authorization time), not a request to clear it.
//
// No-op when authorizedOauth is nil — verification is still pending (no
// authorized row to rotate yet) or the client isn't OAuth-based; the pending
// stash case is handled separately by pinMCPClientImmutableFields preserving
// the stored PendingOAuthConfig.
//
// Returns incomplete=true when a declared client_id/client_secret secret
// reference failed to resolve, or when the stored row's scopes column isn't
// valid JSON, so a field was skipped rather than applied. Callers must not
// advance ConfigHash to this boot's file hash in that case:
// doing so would checkpoint a partially-applied rotation as fully synced,
// and the next boot's identical file content would hash-match and skip
// reconciliation entirely — even after the underlying secret becomes
// resolvable — until the file itself changes again.
func rotateMCPOauthConfigFromFile(ctx context.Context, store configstore.ConfigStore, clientName string, fileBlock *schemas.OAuth2Config, authorizedOauth *configstoreTables.TableOauthConfig) (incomplete bool) {
	if store == nil || fileBlock == nil || authorizedOauth == nil {
		return false
	}
	fields := configstore.MCPOAuthConfigFields{
		ClientID:     authorizedOauth.ClientID,
		ClientSecret: authorizedOauth.ClientSecret,
		AuthorizeURL: authorizedOauth.AuthorizeURL,
		TokenURL:     authorizedOauth.TokenURL,
		Resource:     authorizedOauth.Resource,
	}
	if authorizedOauth.RegistrationURL != nil {
		fields.RegistrationURL = *authorizedOauth.RegistrationURL
	}
	if authorizedOauth.Scopes != "" {
		if err := json.Unmarshal([]byte(authorizedOauth.Scopes), &fields.Scopes); err != nil {
			// A decode failure would otherwise silently collapse fields.Scopes
			// to nil — indistinguishable from "the file declared nothing about
			// scopes" — and a file that never mentions scopes would then look
			// like drift against the (unreadable) stored value, rotating and
			// cascading needs_reauth for a field it never touched. Skip this
			// rotation attempt instead so a later boot retries once the stored
			// row is repaired.
			logger.Warn("stored oauth scopes for MCP client %q are not valid JSON; skipping OAuth rotation: %v", clientName, err)
			return true
		}
	}
	// IsSet() is true for a declared env./vault. reference even when it
	// doesn't resolve (ref present, Val ""; see its own doc comment). Guard
	// against persisting that empty value on top of IsSet(): it would
	// silently blank a real stored credential and RotateMCPOAuthConfig would
	// see it as drift, cascading every bound token to needs_reauth over a
	// transient env var absence. Skip the field (keep the stored value) and
	// warn instead.
	if fileBlock.ClientID.IsSet() {
		if fileBlock.ClientID.GetValue() != "" {
			fields.ClientID = fileBlock.ClientID
		} else {
			logger.Warn("oauth client_id declared for MCP client %q resolves to an empty value; keeping the stored value", clientName)
			incomplete = true
		}
	}
	if fileBlock.ClientSecret.IsSet() {
		if fileBlock.ClientSecret.GetValue() != "" {
			fields.ClientSecret = fileBlock.ClientSecret
		} else {
			logger.Warn("oauth client_secret declared for MCP client %q resolves to an empty value; keeping the stored value", clientName)
			incomplete = true
		}
	}
	if fileBlock.AuthorizeURL != "" {
		fields.AuthorizeURL = fileBlock.AuthorizeURL
	}
	if fileBlock.TokenURL != "" {
		fields.TokenURL = fileBlock.TokenURL
	}
	if fileBlock.RegistrationURL != nil && *fileBlock.RegistrationURL != "" {
		fields.RegistrationURL = *fileBlock.RegistrationURL
	}
	if fileBlock.Resource != "" {
		fields.Resource = fileBlock.Resource
	}
	if fileBlock.Scopes != nil {
		fields.Scopes = fileBlock.Scopes
	}
	fields.KeepBinding(authorizedOauth)
	rotated, err := store.RotateMCPOAuthConfig(ctx, authorizedOauth, fields)
	if err != nil {
		logger.Warn("failed to rotate OAuth config for MCP client %q from config file: %v", clientName, err)
		return true
	}
	if rotated {
		logger.Warn("rotated OAuth config for MCP client %q from config file; existing sessions must re-authenticate", clientName)
	}
	return incomplete
}

// rotateMCPTokenExchangeConfigFromFile cascades needs_reauth on the retained
// admin exchange credential when a config.json edit changes the
// token_exchange scoping block (audience/client_id/client_secret/
// authorization_server_url/scopes), mirroring the update-MCP-client API's
// shouldMarkExchangeNeedsReauth path. Unlike oauth_config there is no
// separate table row to rotate — the block lives directly on the MCP
// client row and is already applied via
// mcpClientConfigToTable/applyMCPClientPinnedStateToRow; this only handles
// the reauth cascade side effect. No-op when the file doesn't declare a
// token_exchange block or nothing actually changed.
//
// Only fields the file explicitly sets participate in the diff — an
// absent/empty client_id or client_secret means "not declared" (e.g. still
// resolving from a secret ref), not a request to clear it, mirroring
// rotateMCPOauthConfigFromFile's treatment of oauth_config.client_id/
// client_secret. The resolved value (file-declared fields layered onto the
// stored ones) is what's diffed via MCPTokenExchangeConfig.DiffersFrom, the
// same method the update-MCP-client API uses against its own
// redaction-resolved request value.
func rotateMCPTokenExchangeConfigFromFile(ctx context.Context, store configstore.ConfigStore, clientID, clientName string, fileBlock, existing *schemas.MCPTokenExchangeConfig) {
	if store == nil || fileBlock == nil || existing == nil {
		return
	}
	resolved := *existing
	if fileBlock.Audience != "" {
		resolved.Audience = fileBlock.Audience
	}
	// Unlike Audience/ClientID/ClientSecret above, a plain bool has no
	// "not declared" signal to distinguish from a genuine false — and
	// mcpClientConfigToTable(fileClient), called by this reconciliation's
	// caller before this function runs, already persists fileBlock's literal
	// value regardless of what's computed here. So this must mirror that:
	// take the file's value unconditionally, or the diff below would miss a
	// true->false transition that's already been written to the stored row,
	// leaving a stale admin credential (minted under the old IdP identity)
	// un-reauthenticated.
	resolved.UseIdPCredentials = fileBlock.UseIdPCredentials
	if fileBlock.ClientID.IsSet() {
		if fileBlock.ClientID.GetValue() != "" {
			resolved.ClientID = fileBlock.ClientID
		} else {
			logger.Warn("token_exchange.client_id declared for MCP client %q resolves to an empty value; keeping the stored value", clientName)
		}
	}
	if fileBlock.ClientSecret.IsSet() {
		if fileBlock.ClientSecret.GetValue() != "" {
			resolved.ClientSecret = fileBlock.ClientSecret
		} else {
			logger.Warn("token_exchange.client_secret declared for MCP client %q resolves to an empty value; keeping the stored value", clientName)
		}
	}
	if fileBlock.AuthorizationServerURL != nil && *fileBlock.AuthorizationServerURL != "" {
		resolved.AuthorizationServerURL = fileBlock.AuthorizationServerURL
	}
	if len(fileBlock.Scopes) > 0 {
		resolved.Scopes = fileBlock.Scopes
	}
	// The id_jag fields. Like UseIdPCredentials above, the plain ones are
	// persisted from the file as written, so they are taken as written: an
	// absent profile is the direct one, and a removed endpoint or resource must
	// count as a change. The credentials follow client_id/client_secret: one
	// not declared, or that resolves to nothing, keeps the stored value. A block without id_jag
	// fields, such as an existing direct-profile deployment's, leaves them all
	// unchanged and marks nothing.
	resolved.Profile = fileBlock.Profile
	resolved.Resource = fileBlock.Resource
	resolved.ResourceTokenEndpoint = fileBlock.ResourceTokenEndpoint
	resolved.ResourceKeyID = fileBlock.ResourceKeyID
	resolved.ResourceSigningAlgorithm = fileBlock.ResourceSigningAlgorithm
	resolved.ResourceAssertionAudience = fileBlock.ResourceAssertionAudience
	resolved.ResourceClientAuthMethod = fileBlock.ResourceClientAuthMethod
	for _, field := range []struct {
		name         string
		file, stored **schemas.SecretVar
	}{
		{"resource_client_id", &fileBlock.ResourceClientID, &resolved.ResourceClientID},
		{"resource_client_secret", &fileBlock.ResourceClientSecret, &resolved.ResourceClientSecret},
		{"resource_private_key", &fileBlock.ResourcePrivateKey, &resolved.ResourcePrivateKey},
	} {
		switch {
		case !(*field.file).IsSet():
			// Not declared: keep the stored value, as for client_id/client_secret.
		case (*field.file).GetValue() != "":
			*field.stored = *field.file
		default:
			logger.Warn("token_exchange.%s declared for MCP client %q resolves to an empty value; keeping the stored value", field.name, clientName)
		}
	}

	if !existing.DiffersFrom(&resolved) {
		return
	}
	if err := store.MarkAdminExchangeTokenNeedsReauthByMCPClientID(ctx, clientID, "token exchange settings changed in config.json; the admin credential must be re-verified"); err != nil {
		logger.Warn("failed to mark admin exchange credential needs_reauth for MCP client %q from config file: %v", clientName, err)
		return
	}
	logger.Warn("rotated token_exchange config for MCP client %q from config file; admin exchange credential must be re-verified", clientName)
}

// authorizedOauthRowForComparison loads the oauth_configs row backing an
// already-authorized client so an edited file oauth_config block can be
// detected by pinMCPClientImmutableFields. Returns nil whenever there is
// nothing to compare (no file block, verification still pending, no store)
// or the lookup fails — pinning still applies either way, only the drift
// warning loses the oauth_config detail.
func authorizedOauthRowForComparison(ctx context.Context, store configstore.ConfigStore, fileClient, existing *schemas.MCPClientConfig) *configstoreTables.TableOauthConfig {
	if store == nil || fileClient == nil || existing == nil {
		return nil
	}
	if fileClient.PendingOAuthConfig == nil || existing.PendingVerification || existing.OauthConfigID == nil {
		return nil
	}
	row, err := store.GetOauthConfigByID(ctx, *existing.OauthConfigID)
	if err != nil {
		logger.Debug("failed to load oauth config %s for MCP client %q immutable-field check: %v", *existing.OauthConfigID, existing.Name, err)
		return nil
	}
	return row
}

// warnIgnoredImmutableMCPFields emits the advisory line for a config.json
// edit that touched fields which cannot change after creation. The update
// API drops the same fields silently (MCPClientUpdateRequest does not accept
// them); the file path gets this log line because a file editor has no
// response channel.
func warnIgnoredImmutableMCPFields(clientName string, fields []string) {
	if len(fields) == 0 {
		return
	}
	logger.Warn("ignoring changes to immutable fields [%s] on MCP client %q from config file: these cannot be changed after creation; delete and recreate the client to change them", strings.Join(fields, ", "), clientName)
}

// applyMCPClientPinnedStateToRow mirrors the pinned immutable fields and
// preserved server-side state onto the table row that will be persisted,
// keeping the row and the in-memory config consistent (the row was built
// from the raw file entry before pinning). The row's ConfigHash
// intentionally stays the raw-file hash: the stored hash always reflects
// the file entry as last synced, so the immutable-field warning fires once
// per file edit instead of on every boot.
func applyMCPClientPinnedStateToRow(row *configstoreTables.TableMCPClient, clientConfig *schemas.MCPClientConfig) {
	authType := string(clientConfig.AuthType)
	if authType == "" {
		authType = string(schemas.MCPAuthTypeHeaders)
	}
	row.AuthType = authType
	row.ConnectionType = string(clientConfig.ConnectionType)
	row.ConnectionString = clientConfig.ConnectionString
	row.StdioConfig = clientConfig.StdioConfig
	row.EndpointSlug = clientConfig.EndpointSlug
	row.PerUserHeaderKeys = mcputils.CanonicalizeHeaderKeys(clientConfig.PerUserHeaderKeys)
	row.TokenExchange = clientConfig.TokenExchange
	row.ClientCredentials = clientConfig.ClientCredentials
	row.AWSSigV4 = clientConfig.AWSSigV4
	row.OauthConfigID = clientConfig.OauthConfigID
	row.DiscoveredTools = clientConfig.DiscoveredTools
	row.DiscoveredInstructions = clientConfig.DiscoveredInstructions
	row.DiscoveredResources = clientConfig.DiscoveredResources
	row.DiscoveredResourceTemplates = clientConfig.DiscoveredResourceTemplates
	row.DiscoveredPrompts = clientConfig.DiscoveredPrompts
	row.PendingOAuthConfig = clientConfig.PendingOAuthConfig
	row.NeedsSessionStickiness = clientConfig.NeedsSessionStickiness
	row.RequirePublicTarget = clientConfig.RequirePublicTarget
	row.MaxProtocolVersion = clientConfig.MaxProtocolVersion
	row.PromptsToExpose = clientConfig.PromptsToExpose
	row.ResourcesToExpose = clientConfig.ResourcesToExpose
	row.PerUserDiscovery = clientConfig.PerUserDiscovery
}

// mcpClientPerUserDiscoveryOn reports whether c has per_user_discovery on.
func mcpClientPerUserDiscoveryOn(c *schemas.MCPClientConfig) bool {
	return c != nil && c.PerUserDiscovery != nil && *c.PerUserDiscovery
}

// readBackPerUserDiscoveryChange copies onto client what turning
// per_user_discovery on or off reset in its stored row (see the store's
// UpdateMCPClientConfig): the record of its admin step, and the stored tools it
// no longer has.
func readBackPerUserDiscoveryChange(ctx context.Context, store configstore.ConfigStore, client *schemas.MCPClientConfig) {
	stored, err := store.GetMCPClientConfigByID(ctx, client.ID)
	if err != nil {
		logger.Warn("failed to read back MCP client %q after per_user_discovery changed: %v", client.Name, err)
		return
	}
	client.PendingVerification = stored.PendingVerification
	client.DiscoveredTools = stored.DiscoveredTools
	client.DiscoveredInstructions = stored.DiscoveredInstructions
}

// mcpClientStartsPendingVerification reports whether a client declared in
// config.json, before any admin step ran for it, needs one: an OAuth sign-in,
// or verification of per-user headers or a token exchange. An openapi client's
// server is synthesized in-process, so there is nothing upstream to verify.
func mcpClientStartsPendingVerification(c *schemas.MCPClientConfig) bool {
	switch c.AuthType {
	case schemas.MCPAuthTypeOauth, schemas.MCPAuthTypePerUserOauth, schemas.MCPAuthTypePerUserHeaders, schemas.MCPAuthTypeTokenExchange:
		return c.ConnectionType != schemas.MCPConnectionTypeOpenAPI
	}
	return false
}

// mergeMCPConfig merges MCP config from file with store
func mergeMCPConfig(ctx context.Context, config *Config, configData *ConfigData, mcpConfig *schemas.MCPConfig) {
	logger.Debug("merging MCP config from config file with store")

	if configData.MCP == nil {
		return
	}
	tempMCPConfig := configData.MCP
	config.MCPConfig = tempMCPConfig
	// Merge client configs by name with hash-based reconciliation.
	clientConfigsToAdd := make([]*schemas.MCPClientConfig, 0)
	clientConfigsToUpdate := make([]configstoreTables.TableMCPClient, 0)
	perUserDiscoveryChanged := make(map[string]*schemas.MCPClientConfig)
	clientHashUpgrades := make(map[string][2]string) // client ID -> stored pre-code-mode hash and its current form
	for _, newClientConfig := range tempMCPConfig.ClientConfigs {
		if newClientConfig == nil {
			continue
		}
		if newClientConfig.ID == "" {
			newClientConfig.ID = uuid.NewString()
		}
		fileClientRow, err := mcpClientConfigToTable(newClientConfig)
		if err != nil {
			logger.Warn("invalid MCP client config for %q: %v", newClientConfig.Name, err)
			continue
		}
		fileHash, err := configstore.GenerateMCPClientHash(fileClientRow)
		if err != nil {
			logger.Warn("failed to generate MCP client hash for %q: %v", newClientConfig.Name, err)
			continue
		}
		newClientConfig.ConfigHash = fileHash
		fileClientRow.ConfigHash = fileHash

		found := false
		for i, existingClientConfig := range mcpConfig.ClientConfigs {
			if existingClientConfig == nil {
				continue
			}
			if newClientConfig.Name != "" && existingClientConfig.Name == newClientConfig.Name {
				found = true
				if existingClientConfig.ConfigHash != fileHash {
					if legacy, err := configstore.MCPClientHashMatchesLegacyCodeMode(fileClientRow, existingClientConfig.ConfigHash, existingClientConfig.IsCodeModeClient); err == nil && legacy {
						// Same file client, hashed before is_code_mode_client was: keep the stored edits and move the
						// stored hash to the current form so this runs once.
						logger.Debug("MCP client %q carries a pre-code-mode hash, keeping DB config", newClientConfig.Name)
						clientHashUpgrades[existingClientConfig.ID] = [2]string{existingClientConfig.ConfigHash, fileHash}
						existingClientConfig.ConfigHash = fileHash
						break
					}
					if err := pinnedPerUserDiscoveryError(newClientConfig, existingClientConfig); err != nil {
						logger.Error("skipping MCP client config %q from config file: %v; keeping the stored configuration", newClientConfig.Name, err)
						break
					}
					logger.Debug("config hash mismatch for MCP client %q, syncing from config file", newClientConfig.Name)
					noteConfigFileApplied("mcp_client", newClientConfig.Name)
					newClientConfig.ID = existingClientConfig.ID
					// Pin immutable fields to their stored values and carry
					// server-side verification state (authorized OAuth link,
					// discovered tools) the file cannot express, so a config
					// edit does not reset a verified client.
					authorizedOauth := authorizedOauthRowForComparison(ctx, config.ConfigStore, newClientConfig, existingClientConfig)
					incompleteRotation := rotateMCPOauthConfigFromFile(ctx, config.ConfigStore, existingClientConfig.Name, newClientConfig.PendingOAuthConfig, authorizedOauth)
					rotateMCPTokenExchangeConfigFromFile(ctx, config.ConfigStore, existingClientConfig.ID, existingClientConfig.Name, newClientConfig.TokenExchange, existingClientConfig.TokenExchange)
					warnIgnoredImmutableMCPFields(existingClientConfig.Name, pinMCPClientImmutableFields(newClientConfig, existingClientConfig))
					// The file only adds and edits here, so an entry that omits
					// per_user_discovery keeps the stored value.
					if newClientConfig.PerUserDiscovery == nil {
						newClientConfig.PerUserDiscovery = existingClientConfig.PerUserDiscovery
					}
					if mcpClientPerUserDiscoveryOn(newClientConfig) != mcpClientPerUserDiscoveryOn(existingClientConfig) {
						perUserDiscoveryChanged[existingClientConfig.ID] = newClientConfig
					}
					applyMCPClientPinnedStateToRow(&fileClientRow, newClientConfig)
					fileClientRow.ClientID = existingClientConfig.ID
					if incompleteRotation {
						// Keep the prior stored hash so this file version is
						// not checkpointed as fully synced — see
						// rotateMCPOauthConfigFromFile's doc comment.
						newClientConfig.ConfigHash = existingClientConfig.ConfigHash
						fileClientRow.ConfigHash = existingClientConfig.ConfigHash
					} else {
						newClientConfig.ConfigHash = fileHash
						fileClientRow.ConfigHash = fileHash
					}
					clientConfigsToUpdate = append(clientConfigsToUpdate, fileClientRow)
					mcpConfig.ClientConfigs[i] = newClientConfig
				} else {
					logger.Debug("config hash matches for MCP client %q, keeping DB config", newClientConfig.Name)
				}
				break
			}
		}
		if !found {
			clientConfigsToAdd = append(clientConfigsToAdd, newClientConfig)
		}
	}
	// Add new client configs to existing ones.
	config.MCPConfig.ClientConfigs = append(mcpConfig.ClientConfigs, clientConfigsToAdd...)
	if config.ConfigStore != nil {
		upgradeMCPClientConfigHashes(ctx, config.ConfigStore, clientHashUpgrades)
	}
	// Persist additions and config-driven updates.
	if config.ConfigStore != nil && (len(clientConfigsToAdd) > 0 || len(clientConfigsToUpdate) > 0) {
		logger.Debug("updating MCP config in store with %d new clients and %d updated clients", len(clientConfigsToAdd), len(clientConfigsToUpdate))
		for _, clientConfig := range clientConfigsToAdd {
			if clientConfig != nil {
				createFileMCPClient(ctx, config.ConfigStore, clientConfig)
			}
		}
		for i := range clientConfigsToUpdate {
			update := clientConfigsToUpdate[i]
			if err := config.ConfigStore.UpdateMCPClientConfig(ctx, update.ClientID, &update); err != nil {
				logger.Warn("failed to update MCP client config %q: %v", update.Name, err)
			} else if client := perUserDiscoveryChanged[update.ClientID]; client != nil {
				readBackPerUserDiscoveryChange(ctx, config.ConfigStore, client)
			}
		}
	}
}

// upgradeMCPClientConfigHashes moves each stored client's config_hash from its old form to the current one,
// writing nothing else. A hash another node has already moved is left alone.
func upgradeMCPClientConfigHashes(ctx context.Context, store configstore.ConfigStore, hashes map[string][2]string) {
	for id, hash := range hashes {
		if _, err := store.UpdateMCPClientConfigHash(ctx, id, hash[0], hash[1]); err != nil {
			logger.Warn("failed to upgrade config hash of MCP client %s: %v", id, err)
		}
	}
}

// createFileMCPClient stores a config.json MCP client. When a node booting at the same time stored it
// first, the client takes that row's ID and slug, so every node serves it under the same identity.
func createFileMCPClient(ctx context.Context, store configstore.ConfigStore, client *schemas.MCPClientConfig) {
	err := store.CreateMCPClientConfig(ctx, client)
	if err == nil {
		return
	}
	if stored, getErr := store.GetMCPClientByName(ctx, client.Name); getErr == nil && stored != nil && stored.ClientID != "" {
		logger.Info("MCP client %q was stored by another node; using its id %s", client.Name, stored.ClientID)
		client.ID = stored.ClientID
		client.EndpointSlug = stored.EndpointSlug
		return
	}
	logger.Warn("failed to create MCP client config: %v", err)
}

func applyMCPGlobalSettingsToClientConfig(ctx context.Context, config *Config, mcpCfg *schemas.MCPConfig, fileIsSourceOfTruth bool) {
	if config == nil || config.ClientConfig == nil || mcpCfg == nil {
		return
	}

	// Backfill MCPConfig.ToolManagerConfig from ClientConfig so bifrost.Init always receives
	// the authoritative values (which may be DB values preserved by hash reconciliation in
	// loadClientConfig, or file values applied there on hash mismatch).
	// Allocate if absent so bifrost.Init never falls back to hardcoded defaults.
	if mcpCfg.ToolManagerConfig == nil {
		mcpCfg.ToolManagerConfig = &schemas.MCPToolManagerConfig{}
	}
	mcpCfg.ToolManagerConfig.MaxAgentDepth = config.ClientConfig.MCPAgentDepth
	mcpCfg.ToolManagerConfig.ToolExecutionTimeout = schemas.Duration(
		time.Duration(config.ClientConfig.MCPToolExecutionTimeout) * time.Second,
	)
	mcpCfg.ToolManagerConfig.CodeModeBindingLevel = schemas.CodeModeBindingLevel(
		config.ClientConfig.MCPCodeModeBindingLevel,
	)
	mcpCfg.ToolManagerConfig.DisableAutoToolInject = config.ClientConfig.MCPDisableAutoToolInject
	mcpCfg.ToolManagerConfig.MaxInstructionsPerClient = config.ClientConfig.MCPMaxInstructionsPerClient
	mcpCfg.ToolManagerConfig.MaxInstructionsTotal = config.ClientConfig.MCPMaxInstructionsTotal
	mcpCfg.ToolManagerConfig.CodeModeLimits = config.ClientConfig.MCPCodeModeLimits
	mcpCfg.ToolManagerConfig.OAuthPrivateAllowlist = config.ClientConfig.MCPOAuthPrivateAllowlist

	persist := func() {
		if config.ConfigStore != nil {
			if err := config.ConfigStore.UpdateClientConfig(ctx, config.ClientConfig); err != nil {
				logger.Warn("failed to update client config with MCP global settings: %v", err)
			}
		}
	}
	protocolVersionChanged := applyMCPMaxProtocolVersion(config.ClientConfig, mcpCfg)

	// ToolSyncInterval is declared under the file's mcp section rather than
	// client_config, so it sits outside the hash-driven client config load and
	// is reconciled here. The stored setting is kept in whole minutes.
	invalid := false
	switch {
	case mcpCfg.ToolSyncInterval < 0:
		logger.Warn(
			"ignoring negative mcp.tool_sync_interval %q: use 0 for the default or a positive whole number of minutes",
			mcpCfg.ToolSyncInterval.String(),
		)
		invalid = true
	case mcpCfg.ToolSyncInterval > 0 && mcpCfg.ToolSyncInterval%time.Minute != 0:
		// The stored setting (whole minutes) is what every later runtime
		// re-timing applies (client config reload, cluster peers), so a
		// value the store cannot hold must not run either: it would
		// silently flip to the stored value on the first unrelated edit.
		logger.Warn(
			"ignoring mcp.tool_sync_interval %q: must be a whole number of minutes",
			mcpCfg.ToolSyncInterval.String(),
		)
		invalid = true
	}
	if invalid {
		// An invalid declaration is ignored, never applied: the stored
		// setting stays exactly as it is in both modes (ignoring must never
		// mean clearing), and it is what the runtime gets, as if the file had
		// declared nothing while the store was authoritative.
		mcpCfg.ToolSyncInterval = 0
		if config.ClientConfig.MCPToolSyncInterval > 0 {
			mcpCfg.ToolSyncInterval = time.Duration(config.ClientConfig.MCPToolSyncInterval) * time.Minute
		}
		if protocolVersionChanged {
			persist()
		}
		return
	}
	changed := protocolVersionChanged
	switch {
	case mcpCfg.ToolSyncInterval == 0:
		if fileIsSourceOfTruth {
			// The file is authoritative and declares no interval: clear the
			// stored value so the runtime and the UI both fall back to the
			// built-in default.
			if config.ClientConfig.MCPToolSyncInterval != 0 {
				config.ClientConfig.MCPToolSyncInterval = 0
				changed = true
			}
		} else if config.ClientConfig.MCPToolSyncInterval > 0 {
			// The store is authoritative: carry its value into the MCPConfig
			// bifrost.Init receives and leave the stored setting alone. An
			// absent file value is not an instruction to clear a UI edit.
			mcpCfg.ToolSyncInterval = time.Duration(config.ClientConfig.MCPToolSyncInterval) * time.Minute
		}
	case mcpCfg.ToolSyncInterval > 0:
		syncMinutes := int(mcpCfg.ToolSyncInterval / time.Minute)
		if config.ClientConfig.MCPToolSyncInterval != syncMinutes {
			config.ClientConfig.MCPToolSyncInterval = syncMinutes
			changed = true
		}
	}

	if changed {
		persist()
	}
}

// applyMCPMaxProtocolVersion reconciles mcp.max_protocol_version and mcp.server_max_protocol_version
// into the stored client config and hands the result on. An absent value keeps the stored one even
// when the file is the source of truth, so an upgrade never lifts the cap the migration set. Reports
// whether a stored value changed.
func applyMCPMaxProtocolVersion(cc *configstore.ClientConfig, mcpCfg *schemas.MCPConfig) bool {
	upstream := reconcileMCPProtocolCap("mcp.max_protocol_version", mcpCfg.MaxProtocolVersion, &cc.MCPMaxProtocolVersion)
	gateway := reconcileMCPProtocolCap("mcp.server_max_protocol_version", mcpCfg.ServerMaxProtocolVersion, &cc.MCPServerMaxProtocolVersion)
	mcpCfg.MaxProtocolVersion = cc.MCPMaxProtocolVersion
	mcpCfg.ServerMaxProtocolVersion = cc.MCPServerMaxProtocolVersion
	return upstream || gateway
}

// reconcileMCPProtocolCap stores a declared cap in stored and reports whether it changed. An absent
// or invalid declaration keeps the stored value.
func reconcileMCPProtocolCap(field, declared string, stored *string) bool {
	if declared == "" {
		return false
	}
	if err := schemas.ValidateMCPMaxProtocolVersion(field, declared); err != nil {
		logger.Warn("ignoring %v", err)
		return false
	}
	if declared == *stored {
		return false
	}
	*stored = declared
	return true
}

func mcpClientConfigToTable(clientConfig *schemas.MCPClientConfig) (configstoreTables.TableMCPClient, error) {
	if clientConfig == nil {
		return configstoreTables.TableMCPClient{}, nil
	}
	if clientConfig.ToolSyncInterval < 0 {
		return configstoreTables.TableMCPClient{}, fmt.Errorf(
			"tool_sync_interval must be 0 (use the global setting) or a positive duration, got %q",
			clientConfig.ToolSyncInterval.String(),
		)
	}
	if clientConfig.ToolSyncInterval%time.Second != 0 {
		return configstoreTables.TableMCPClient{}, fmt.Errorf(
			"tool_sync_interval must be a whole number of seconds, got %q",
			clientConfig.ToolSyncInterval.String(),
		)
	}
	if err := schemas.ValidateMCPMaxProtocolVersion("max_protocol_version", clientConfig.MaxProtocolVersion); err != nil {
		return configstoreTables.TableMCPClient{}, err
	}
	if err := clientConfig.PromptsToExpose.Validate(); clientConfig.PromptsToExpose != nil && err != nil {
		return configstoreTables.TableMCPClient{}, fmt.Errorf("invalid prompts_to_expose: %w", err)
	}
	if err := clientConfig.ResourcesToExpose.Validate(); clientConfig.ResourcesToExpose != nil && err != nil {
		return configstoreTables.TableMCPClient{}, fmt.Errorf("invalid resources_to_expose: %w", err)
	}
	if clientConfig.ToolExecutionTimeout < 0 {
		return configstoreTables.TableMCPClient{}, fmt.Errorf(
			"tool_execution_timeout must be >= 0, got %q",
			clientConfig.ToolExecutionTimeout.String(),
		)
	}
	authType := string(clientConfig.AuthType)
	if authType == "" {
		authType = string(schemas.MCPAuthTypeHeaders)
	}
	return configstoreTables.TableMCPClient{
		ClientID:               clientConfig.ID,
		Name:                   clientConfig.Name,
		Description:            clientConfig.Description,
		EndpointSlug:           clientConfig.EndpointSlug,
		IsCodeModeClient:       clientConfig.IsCodeModeClient,
		ServerTypeOnSlug:       clientConfig.ServerTypeOnSlug,
		ConnectionType:         string(clientConfig.ConnectionType),
		ConnectionString:       clientConfig.ConnectionString,
		StdioConfig:            clientConfig.StdioConfig,
		AuthType:               authType,
		OauthConfigID:          clientConfig.OauthConfigID,
		ToolsToExecute:         clientConfig.ToolsToExecute,
		ToolsToAutoExecute:     clientConfig.ToolsToAutoExecute,
		PromptsToExpose:        clientConfig.PromptsToExpose,
		ResourcesToExpose:      clientConfig.ResourcesToExpose,
		Headers:                clientConfig.Headers,
		AllowedExtraHeaders:    clientConfig.AllowedExtraHeaders,
		IsPingAvailable:        clientConfig.IsPingAvailable,
		NeedsSessionStickiness: clientConfig.NeedsSessionStickiness,
		RequirePublicTarget:    clientConfig.RequirePublicTarget,
		PerUserDiscovery:       clientConfig.PerUserDiscovery,
		ToolSyncInterval:       int(clientConfig.ToolSyncInterval / time.Second),
		MaxProtocolVersion:     clientConfig.MaxProtocolVersion,
		ToolExecutionTimeout:   int(math.Ceil(clientConfig.ToolExecutionTimeout.Seconds())),
		ToolPricing:            clientConfig.ToolPricing,
		AllowByDefault:         clientConfig.AllowByDefault,
		Disabled:               clientConfig.Disabled,
		DiscoveredTools:        clientConfig.DiscoveredTools,
		DiscoveredInstructions: clientConfig.DiscoveredInstructions,
		PerUserHeaderKeys:      mcputils.CanonicalizeHeaderKeys(clientConfig.PerUserHeaderKeys),
		TokenExchange:          clientConfig.TokenExchange,
		ClientCredentials:      clientConfig.ClientCredentials,
		AWSSigV4:               clientConfig.AWSSigV4,
		PendingOAuthConfig:     clientConfig.PendingOAuthConfig,
		OpenAPIConfig:          clientConfig.OpenAPIConfig,
		ConfigHash:             clientConfig.ConfigHash,

		DiscoveredResources:         clientConfig.DiscoveredResources,
		DiscoveredResourceTemplates: clientConfig.DiscoveredResourceTemplates,
		DiscoveredPrompts:           clientConfig.DiscoveredPrompts,
	}, nil
}

// syncMCPConfigFromFile replaces stored MCP clients with the clients declared in config.json.
//
// Unlike the provider/plugin/governance syncs, this reconciliation is intentionally
// best-effort rather than transactional: the MCP store methods (Create/Update/Delete
// MCPClientConfig) do not accept an enclosing tx, and each client is reconciled
// independently so a single malformed client only logs a warning instead of aborting
// startup. An all-or-nothing transaction is incompatible with that warn-and-continue
// behavior, and blocking boot on one bad MCP entry is the worse failure mode here.
func syncMCPConfigFromFile(ctx context.Context, config *Config, configData *ConfigData, mcpConfig *schemas.MCPConfig) {
	logger.Debug("source_of_truth=config.json: syncing MCP config exactly from config file")
	if configData.MCP == nil {
		return
	}
	fileMCPConfig := configData.MCP
	existingByName := make(map[string]*schemas.MCPClientConfig, len(mcpConfig.ClientConfigs))
	existingByID := make(map[string]*schemas.MCPClientConfig, len(mcpConfig.ClientConfigs))
	for _, existing := range mcpConfig.ClientConfigs {
		if existing == nil {
			continue
		}
		if existing.Name != "" {
			existingByName[existing.Name] = existing
		}
		if existing.ID != "" {
			existingByID[existing.ID] = existing
		}
	}

	keepIDs := make(map[string]bool, len(fileMCPConfig.ClientConfigs))
	// What the runtime is handed: accepted file declarations, plus the stored
	// configuration of any existing client whose file declaration was
	// rejected. A declaration the store refuses must never drive the runtime
	// (a sub-second interval, for one, would spin the checker).
	runtimeClients := make([]*schemas.MCPClientConfig, 0, len(fileMCPConfig.ClientConfigs))
	// A declaration dropped while loading (see rejectedMCPClients) is a
	// rejected declaration too: its existing client keeps its stored config.
	for name := range configData.rejectedMCPClients {
		if existing := existingByName[name]; existing != nil && existing.ID != "" && !keepIDs[existing.ID] {
			keepIDs[existing.ID] = true
			runtimeClients = append(runtimeClients, existing)
		}
	}
	for id := range configData.rejectedMCPClientIDs {
		if existing := existingByID[id]; existing != nil && !keepIDs[id] {
			keepIDs[id] = true
			runtimeClients = append(runtimeClients, existing)
		}
	}
	updates := make([]configstoreTables.TableMCPClient, 0)
	adds := make([]*schemas.MCPClientConfig, 0)
	perUserDiscoveryChanged := make(map[string]*schemas.MCPClientConfig)
	for _, fileClient := range fileMCPConfig.ClientConfigs {
		if fileClient == nil {
			continue
		}
		existing := existingByName[fileClient.Name]
		if existing == nil && fileClient.ID != "" {
			existing = existingByID[fileClient.ID]
		}
		// Mark the matched existing client as kept up-front so a later validation
		// failure (which `continue`s) does not cause the prune loop to delete it.
		if existing != nil && existing.ID != "" {
			keepIDs[existing.ID] = true
		}
		// A matched client keeps its stored ID, as under split. A different
		// declared ID can only have come from another client's block, and the
		// runtime client must never carry it: credentials are keyed by client
		// ID, so it would send that client's per-user credentials to this
		// client's URL.
		switch {
		case existing != nil && existing.ID != "":
			if fileClient.ID != "" && fileClient.ID != existing.ID {
				logger.Warn("MCP client %q in config.json declares id %q, but the stored client of that name has id %q; keeping the stored id", fileClient.Name, fileClient.ID, existing.ID)
			}
			fileClient.ID = existing.ID
		case fileClient.ID == "":
			fileClient.ID = uuid.NewString()
		}
		if existing != nil {
			if err := pinnedPerUserDiscoveryError(fileClient, existing); err != nil {
				logger.Error("skipping MCP client config %q from config file: %v; keeping the stored configuration", fileClient.Name, err)
				runtimeClients = append(runtimeClients, existing)
				continue
			}
		}
		fileRow, err := mcpClientConfigToTable(fileClient)
		if err != nil {
			if existing != nil {
				logger.Warn("invalid MCP client config for %q: %v; keeping the stored configuration", fileClient.Name, err)
				runtimeClients = append(runtimeClients, existing)
			} else {
				logger.Warn("invalid MCP client config for %q: %v", fileClient.Name, err)
			}
			continue
		}
		fileHash, err := configstore.GenerateMCPClientHash(fileRow)
		if err != nil {
			logger.Warn("failed to generate MCP client hash for %q: %v", fileClient.Name, err)
			if existing != nil {
				runtimeClients = append(runtimeClients, existing)
			}
			continue
		}
		fileClient.ConfigHash = fileHash
		fileRow.ConfigHash = fileHash
		keepIDs[fileClient.ID] = true
		runtimeClients = append(runtimeClients, fileClient)
		if existing == nil {
			adds = append(adds, fileClient)
		} else {
			// Pin immutable fields to their stored values and carry
			// server-side verification state (authorized OAuth link,
			// discovered tools) the file cannot express, so the every-boot
			// overwrite does not reset a verified client. The advisory log
			// is gated on the stored hash so it fires once per file edit,
			// not on every boot.
			fileEdited := existing.ConfigHash != fileHash
			if fileEdited {
				authorizedOauth := authorizedOauthRowForComparison(ctx, config.ConfigStore, fileClient, existing)
				if rotateMCPOauthConfigFromFile(ctx, config.ConfigStore, existing.Name, fileClient.PendingOAuthConfig, authorizedOauth) {
					// Keep the prior stored hash so this file version is not
					// checkpointed as fully synced — see
					// rotateMCPOauthConfigFromFile's doc comment.
					fileClient.ConfigHash = existing.ConfigHash
					fileRow.ConfigHash = existing.ConfigHash
				}
				rotateMCPTokenExchangeConfigFromFile(ctx, config.ConfigStore, existing.ID, existing.Name, fileClient.TokenExchange, existing.TokenExchange)
			}
			changedImmutable := pinMCPClientImmutableFields(fileClient, existing)
			if fileEdited {
				warnIgnoredImmutableMCPFields(existing.Name, changedImmutable)
			}
			// The file is the whole configuration here, so an entry that omits
			// per_user_discovery turns it off. Explicit, since the store keeps
			// the stored value for an unset one.
			if fileClient.PerUserDiscovery == nil {
				fileClient.PerUserDiscovery = schemas.Ptr(false)
			}
			if mcpClientPerUserDiscoveryOn(fileClient) != mcpClientPerUserDiscoveryOn(existing) {
				perUserDiscoveryChanged[existing.ID] = fileClient
			}
			applyMCPClientPinnedStateToRow(&fileRow, fileClient)
			fileRow.ClientID = existing.ID
			updates = append(updates, fileRow)
		}
	}

	if config.ConfigStore != nil {
		for _, existing := range mcpConfig.ClientConfigs {
			if existing == nil || existing.ID == "" || keepIDs[existing.ID] {
				continue
			}
			if err := config.ConfigStore.DeleteMCPClientConfig(ctx, existing.ID); err != nil {
				logger.Warn("failed to delete MCP client config %q: %v", existing.Name, err)
			}
		}
		for _, add := range adds {
			createFileMCPClient(ctx, config.ConfigStore, add)
		}
		for i := range updates {
			update := updates[i]
			if err := config.ConfigStore.UpdateMCPClientConfig(ctx, update.ClientID, &update); err != nil {
				logger.Warn("failed to update MCP client config %q: %v", update.Name, err)
			} else if client := perUserDiscoveryChanged[update.ClientID]; client != nil {
				readBackPerUserDiscoveryChange(ctx, config.ConfigStore, client)
			}
		}
	}
	fileMCPConfig.ClientConfigs = runtimeClients
	config.MCPConfig = fileMCPConfig
}

// loadWebhooksConfig loads webhook endpoints into memory and reconciles
// config.json declarations against the database, mirroring the MCP config
// flow: declarations are validated with a warn-and-skip policy, matched
// against database rows by name using the config hash for change detection,
// and pruned only when config.json is the source of truth and the section is
// physically present.
func loadWebhooksConfig(ctx context.Context, config *Config, configData *ConfigData) {
	fileEndpoints := make([]*configstoreTables.TableWebhookEndpoint, 0)
	// Every declared name, valid or not: an entry that fails validation must
	// still protect its existing database row from the source-of-truth prune —
	// a typo in one field must never delete a working endpoint.
	declaredNames := make(map[string]bool)
	if configData.Webhooks != nil {
		for _, declared := range configData.Webhooks {
			if declared == nil {
				continue
			}
			if declared.Name != "" {
				declaredNames[declared.Name] = true
			}
			endpoint := declared.toTable()
			if err := endpoint.Validate(); err != nil {
				logger.Warn("skipping webhook endpoint %q from config file: %v", declared.Name, err)
				continue
			}
			fileEndpoints = append(fileEndpoints, endpoint)
		}
	}

	if config.ConfigStore == nil {
		if len(fileEndpoints) > 0 {
			logger.Warn("config store is disabled - webhook endpoints from config file will not be available")
		}
		return
	}

	existing, err := config.ConfigStore.GetWebhookEndpoints(ctx)
	if err != nil {
		logger.Warn("failed to load webhook endpoints: %v", err)
		return
	}

	if configData.isConfigJSONSourceOfTruth() && configData.sectionPresent("webhooks") {
		syncWebhookEndpointsFromFile(ctx, config, fileEndpoints, declaredNames, existing)
	} else {
		mergeWebhookEndpoints(ctx, config, fileEndpoints, existing)
	}

	// Memory serves the final database state, whichever path produced it.
	final, err := config.ConfigStore.GetWebhookEndpoints(ctx)
	if err != nil {
		logger.Warn("failed to reload webhook endpoints: %v", err)
		return
	}
	config.replaceWebhookEndpoints(final)
}

// mergeWebhookEndpoints reconciles file declarations additively: new names
// are created, changed ones (by config hash) are updated, and database
// endpoints absent from the file are left alone. Best-effort with per-item
// warnings, matching the other config-section loaders.
func mergeWebhookEndpoints(ctx context.Context, config *Config, fileEndpoints []*configstoreTables.TableWebhookEndpoint, existing []configstoreTables.TableWebhookEndpoint) {
	existingByName := make(map[string]*configstoreTables.TableWebhookEndpoint, len(existing))
	for i := range existing {
		existingByName[existing[i].Name] = &existing[i]
	}
	for _, endpoint := range fileEndpoints {
		fileHash, err := configstore.GenerateWebhookEndpointHash(endpoint)
		if err != nil {
			logger.Warn("failed to hash webhook endpoint %q: %v", endpoint.Name, err)
			continue
		}
		endpoint.ConfigHash = fileHash
		if match, ok := existingByName[endpoint.Name]; ok {
			if match.ConfigHash == fileHash {
				continue
			}
			endpoint.ID = match.ID
			if err := config.ConfigStore.UpdateWebhookEndpoint(ctx, endpoint); err != nil {
				logger.Warn("failed to update webhook endpoint %q: %v", endpoint.Name, err)
			}
			continue
		}
		if endpoint.ID == "" {
			endpoint.ID = uuid.NewString()
		}
		if err := config.ConfigStore.CreateWebhookEndpoint(ctx, endpoint); err != nil {
			logger.Warn("failed to create webhook endpoint %q: %v", endpoint.Name, err)
		}
	}
}

// syncWebhookEndpointsFromFile makes the database mirror the config file:
// declarations are created or updated as in the merge path, and database
// endpoints not present in the file are deleted. Best-effort, non-
// transactional — each step warns and continues, and a later load converges.
// The prune fails safe: a row is only deleted when its name appears in
// NEITHER the applied set nor the declared set, so a declaration that failed
// validation or hashing keeps its existing endpoint instead of removing it.
func syncWebhookEndpointsFromFile(ctx context.Context, config *Config, fileEndpoints []*configstoreTables.TableWebhookEndpoint, declaredNames map[string]bool, existing []configstoreTables.TableWebhookEndpoint) {
	existingByName := make(map[string]*configstoreTables.TableWebhookEndpoint, len(existing))
	existingByID := make(map[string]*configstoreTables.TableWebhookEndpoint, len(existing))
	for i := range existing {
		existingByName[existing[i].Name] = &existing[i]
		existingByID[existing[i].ID] = &existing[i]
	}

	keepIDs := make(map[string]bool, len(fileEndpoints))
	for _, endpoint := range fileEndpoints {
		// Resolve the match before anything that can fail, so failures keep
		// the existing row rather than exposing it to the prune below.
		match := existingByName[endpoint.Name]
		if match == nil && endpoint.ID != "" {
			match = existingByID[endpoint.ID]
		}
		if match != nil {
			keepIDs[match.ID] = true
		}

		fileHash, err := configstore.GenerateWebhookEndpointHash(endpoint)
		if err != nil {
			logger.Warn("failed to hash webhook endpoint %q: %v", endpoint.Name, err)
			continue
		}
		endpoint.ConfigHash = fileHash

		if match != nil {
			if match.ConfigHash == fileHash {
				continue
			}
			endpoint.ID = match.ID
			if err := config.ConfigStore.UpdateWebhookEndpoint(ctx, endpoint); err != nil {
				logger.Warn("failed to update webhook endpoint %q: %v", endpoint.Name, err)
			}
			continue
		}
		if endpoint.ID == "" {
			endpoint.ID = uuid.NewString()
		}
		if err := config.ConfigStore.CreateWebhookEndpoint(ctx, endpoint); err != nil {
			logger.Warn("failed to create webhook endpoint %q: %v", endpoint.Name, err)
			continue
		}
		keepIDs[endpoint.ID] = true
	}

	for i := range existing {
		if keepIDs[existing[i].ID] || declaredNames[existing[i].Name] {
			continue
		}
		if err := config.ConfigStore.DeleteWebhookEndpoint(ctx, existing[i].ID); err != nil {
			logger.Warn("failed to delete webhook endpoint %q: %v", existing[i].Name, err)
		}
	}
}

// loadAgentsConfig reconciles Agent Gateway registrations declared under the
// top-level "agents" section against the config store, mirroring the webhook
// flow: declarations are validated with a warn-and-skip policy, matched
// against stored rows by name (the registration's primary key) using the
// config hash for change detection, and pruned only when config.json is the
// source of truth and the section is physically present. Only the store is
// written here: the agent manager does not exist yet at LoadConfig time and is
// built later (InitializeAgentGateway) from the reconciled rows. Writes go
// through the configstore CRUD so GORM hooks encrypt secrets and grant rows
// are kept transactional with their registration.
func loadAgentsConfig(ctx context.Context, config *Config, configData *ConfigData) {
	fileAgents := make([]*schemas.AgentRegistration, 0, len(configData.Agents))
	// Every declared name, valid or not: an entry that fails validation must
	// still protect its existing database row from the source-of-truth prune —
	// a typo in one field must never delete a working registration.
	declaredNames := make(map[string]bool)
	nameCounts := make(map[string]int)
	for _, declared := range configData.Agents {
		if declared == nil {
			continue
		}
		if name := strings.TrimSpace(declared.Name); name != "" {
			declaredNames[name] = true
			nameCounts[name]++
		}
	}
	for _, declared := range configData.Agents {
		if declared == nil {
			continue
		}
		name := strings.TrimSpace(declared.Name)
		if nameCounts[name] > 1 {
			logger.Warn("skipping duplicate agent registration %q from config file", name)
			continue
		}
		if err := declared.validate(); err != nil {
			logger.Warn("skipping agent registration %q from config file: %v", declared.Name, err)
			continue
		}
		fileAgents = append(fileAgents, declared.toRegistration())
	}

	if config.ConfigStore == nil {
		if len(fileAgents) > 0 {
			logger.Warn("config store is disabled - agent registrations from config file will not be available")
		}
		return
	}

	existing, err := config.ConfigStore.ListAgentRegistrations(ctx)
	if err != nil {
		logger.Warn("failed to load agent registrations: %v", err)
		return
	}

	if configData.isConfigJSONSourceOfTruth() && configData.sectionPresent("agents") {
		syncAgentRegistrationsFromFile(ctx, config, fileAgents, declaredNames, existing)
	} else {
		mergeAgentRegistrations(ctx, config, fileAgents, existing)
	}
}

// mergeAgentRegistrations reconciles file declarations additively: new names
// are created, changed ones (by config hash) are updated — grants included,
// since virtual_key_ids participates in the hash — and stored registrations
// absent from the file are left alone. Best-effort with per-item warnings,
// matching the other config-section loaders.
func mergeAgentRegistrations(ctx context.Context, config *Config, fileAgents []*schemas.AgentRegistration, existing []schemas.AgentRegistration) {
	existingByName := make(map[string]*schemas.AgentRegistration, len(existing))
	for i := range existing {
		existingByName[existing[i].Name] = &existing[i]
	}
	for _, agent := range fileAgents {
		fileHash, err := configstore.GenerateAgentRegistrationHash(agent)
		if err != nil {
			logger.Warn("failed to hash agent registration %q: %v", agent.Name, err)
			continue
		}
		agent.ConfigHash = fileHash
		if match, ok := existingByName[agent.Name]; ok {
			if match.ConfigHash == fileHash {
				continue
			}
			if err := config.ConfigStore.UpdateAgentRegistration(ctx, agent); err != nil {
				logger.Warn("failed to update agent registration %q: %v", agent.Name, err)
			}
			continue
		}
		if err := config.ConfigStore.CreateAgentRegistration(ctx, agent); err != nil {
			logger.Warn("failed to create agent registration %q: %v", agent.Name, err)
		}
	}
}

// syncAgentRegistrationsFromFile makes the database mirror the config file:
// declarations are created or updated as in the merge path, and stored
// registrations not present in the file — including API-created ones — are
// deleted, grants along with them (DeleteAgentRegistration removes the grant
// rows in the same transaction, backed by the FK cascade). Best-effort,
// non-transactional — each step warns and continues, and a later load
// converges. The prune fails safe: a row is only deleted when its name appears
// in NEITHER the applied set nor the declared set, so a declaration that
// failed validation or hashing keeps its existing registration instead of
// removing it.
func syncAgentRegistrationsFromFile(ctx context.Context, config *Config, fileAgents []*schemas.AgentRegistration, declaredNames map[string]bool, existing []schemas.AgentRegistration) {
	existingByName := make(map[string]*schemas.AgentRegistration, len(existing))
	for i := range existing {
		existingByName[existing[i].Name] = &existing[i]
	}

	keepNames := make(map[string]bool, len(fileAgents))
	for _, agent := range fileAgents {
		match := existingByName[agent.Name]
		// Mark the matched existing registration as kept before anything that
		// can fail, so failures keep the row rather than exposing it to the
		// prune below.
		if match != nil {
			keepNames[match.Name] = true
		}

		fileHash, err := configstore.GenerateAgentRegistrationHash(agent)
		if err != nil {
			logger.Warn("failed to hash agent registration %q: %v", agent.Name, err)
			continue
		}
		agent.ConfigHash = fileHash

		if match != nil {
			if match.ConfigHash == fileHash {
				continue
			}
			if err := config.ConfigStore.UpdateAgentRegistration(ctx, agent); err != nil {
				logger.Warn("failed to update agent registration %q: %v", agent.Name, err)
			}
			continue
		}
		if err := config.ConfigStore.CreateAgentRegistration(ctx, agent); err != nil {
			logger.Warn("failed to create agent registration %q: %v", agent.Name, err)
			continue
		}
		keepNames[agent.Name] = true
	}

	for i := range existing {
		if keepNames[existing[i].Name] || declaredNames[existing[i].Name] {
			continue
		}
		if err := config.ConfigStore.DeleteAgentRegistration(ctx, existing[i].Name); err != nil {
			logger.Warn("failed to delete agent registration %q: %v", existing[i].Name, err)
		}
	}
}

// loadGovernanceConfig loads and merges governance config from file. The sync is retried from an
// untouched copy of the file and a fresh store read when Postgres aborts it as a deadlock or
// serialization failure, which a usage dump on another node can cause; the last failure is fatal.
func loadGovernanceConfig(ctx context.Context, config *Config, configData *ConfigData) {
	if configData.Governance != nil {
		if err := resolveGovernanceKeyReferences(ctx, config, configData.Governance); err != nil {
			logger.Fatal("failed to resolve governance key references: %v", err)
		}
	}
	// The merge edits the file's entries in place, so a retry starts from this copy.
	var pristine *configstore.GovernanceConfig
	if config.ConfigStore != nil {
		pristine = cloneGovernanceConfig(configData.Governance)
	}
	for attempt := 1; ; attempt++ {
		if attempt > 1 {
			configData.Governance = cloneGovernanceConfig(pristine)
		}
		err := loadGovernanceConfigOnce(ctx, config, configData)
		if err == nil {
			return
		}
		if attempt >= governanceSyncAttempts || !configstore.IsRetryableTransactionError(err) {
			logger.Fatal("failed to sync governance config: %v", err)
			return
		}
		delay := governanceSyncRetryDelay(attempt)
		logger.Warn("governance config sync conflicted with another transaction (attempt %d of %d), retrying in %s: %v", attempt, governanceSyncAttempts, delay, err)
		select {
		case <-ctx.Done():
			logger.Fatal("failed to sync governance config: %v", ctx.Err())
			return
		case <-time.After(delay):
		}
	}
}

// governanceSyncAttempts bounds the startup governance sync retries.
const governanceSyncAttempts = 5

// governanceSyncRetryDelay is 100ms doubling per attempt with ±50% jitter, so nodes that conflicted
// once do not retry in lockstep.
func governanceSyncRetryDelay(attempt int) time.Duration {
	base := 100 * time.Millisecond << (attempt - 1)
	return base/2 + time.Duration(rand.Int64N(int64(base)))
}

// loadGovernanceConfigOnce runs one attempt of the governance sync: read the store, then merge the file
// into it.
func loadGovernanceConfigOnce(ctx context.Context, config *Config, configData *ConfigData) error {
	if config.ConfigStore != nil && configData.Governance != nil {
		// The merge reads the store inside its own transaction.
		return mergeGovernanceConfig(ctx, config, configData, nil)
	}
	var governanceConfig *configstore.GovernanceConfig
	var err error
	// Checking from the store
	if config.ConfigStore != nil {
		logger.Debug("getting governance config from store")
		governanceConfig, err = config.ConfigStore.GetGovernanceConfig(ctx)
		if err != nil {
			logger.Warn("failed to get governance config from store: %v", err)
		}
	} else {
		logger.Debug("config.ConfigStore is nil, skipping store lookup")
	}
	// Merging config
	if governanceConfig != nil {
		config.GovernanceConfig = governanceConfig
	} else if configData.Governance != nil {
		// No governance config in store, merge config file against an empty snapshot
		// so first import follows the same ID normalization and persistence path.
		logger.Debug("no governance config found in store, processing from config file")
		governanceConfig = &configstore.GovernanceConfig{
			AuthConfig: configData.Governance.AuthConfig,
		}
		config.GovernanceConfig = governanceConfig
		// Pricing overrides are loaded into ModelCatalog after initFrameworkConfig,
		// once ModelCatalog is initialized.
	} else {
		logger.Debug("no governance config in store or config file")
	}

	if governanceConfig != nil && configData.Governance != nil {
		return mergeGovernanceConfig(ctx, config, configData, governanceConfig)
	}
	return nil
}

// cloneGovernanceConfig deep-copies the file's governance section. A JSON round trip would drop the
// json:"-" fields the file carries, so it copies by reflection.
func cloneGovernanceConfig(in *configstore.GovernanceConfig) *configstore.GovernanceConfig {
	if in == nil {
		return nil
	}
	return deepCopyValue(reflect.ValueOf(in)).Interface().(*configstore.GovernanceConfig)
}

// deepCopyValue copies pointers, slices, maps and the exported fields of structs recursively.
// Unexported fields are copied by value with their struct.
func deepCopyValue(v reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type().Elem())
		out.Elem().Set(deepCopyValue(v.Elem()))
		return out
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(deepCopyValue(v.Index(i)))
		}
		return out
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		iter := v.MapRange()
		for iter.Next() {
			out.SetMapIndex(iter.Key(), deepCopyValue(iter.Value()))
		}
		return out
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(deepCopyValue(v.Elem()))
		return out
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		for i := 0; i < v.NumField(); i++ {
			if out.Field(i).CanSet() {
				out.Field(i).Set(deepCopyValue(v.Field(i)))
			}
		}
		return out
	default:
		return v
	}
}

func resolveGovernanceKeyReferences(ctx context.Context, config *Config, governanceConfig *configstore.GovernanceConfig) error {
	if governanceConfig == nil {
		return nil
	}

	usesNameRefs := false
	for i := range governanceConfig.RoutingRules {
		for j := range governanceConfig.RoutingRules[i].Targets {
			target := &governanceConfig.RoutingRules[i].Targets[j]
			if target.ProviderKeyName != nil && strings.TrimSpace(*target.ProviderKeyName) != "" {
				usesNameRefs = true
				break
			}
		}
		if !usesNameRefs {
			for j := range governanceConfig.RoutingRules[i].ParsedFallbacks {
				fallback := &governanceConfig.RoutingRules[i].ParsedFallbacks[j]
				if fallback.ProviderKeyName != nil && strings.TrimSpace(*fallback.ProviderKeyName) != "" {
					usesNameRefs = true
					break
				}
			}
		}
		if usesNameRefs {
			break
		}
	}
	if !usesNameRefs {
		for i := range governanceConfig.PricingOverrides {
			override := &governanceConfig.PricingOverrides[i]
			if override.ProviderKeyName != nil && strings.TrimSpace(*override.ProviderKeyName) != "" {
				usesNameRefs = true
				break
			}
		}
	}
	if !usesNameRefs {
		return nil
	}
	if config.ConfigStore == nil {
		return fmt.Errorf("provider_key_name references require config store for key lookup")
	}

	return config.ConfigStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		resolveProviderKeyIDByProviderAndName := func(provider string, keyName string) (string, error) {
			var key configstoreTables.TableKey
			err := tx.WithContext(ctx).
				Model(&configstoreTables.TableKey{}).
				Select("key_id").
				Where("LOWER(provider) = LOWER(?) AND name = ?", provider, keyName).
				First(&key).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return "", fmt.Errorf("provider key not found for provider=%q name=%q", provider, keyName)
			}
			if err != nil {
				return "", err
			}
			return key.KeyID, nil
		}

		resolveProviderKeyIDByName := func(keyName string) (string, error) {
			var key configstoreTables.TableKey
			err := tx.WithContext(ctx).
				Model(&configstoreTables.TableKey{}).
				Select("key_id").
				Where("name = ?", keyName).
				First(&key).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return "", fmt.Errorf("provider key not found for name=%q", keyName)
			}
			if err != nil {
				return "", err
			}
			return key.KeyID, nil
		}

		for i := range governanceConfig.RoutingRules {
			for j := range governanceConfig.RoutingRules[i].Targets {
				target := &governanceConfig.RoutingRules[i].Targets[j]
				keyName := ""
				if target.ProviderKeyName != nil {
					keyName = strings.TrimSpace(*target.ProviderKeyName)
				}
				if keyName == "" {
					target.ProviderKeyName = nil
					continue
				}
				if target.KeyID != nil && strings.TrimSpace(*target.KeyID) != "" {
					return fmt.Errorf("routing rule %s target cannot set key_id together with provider_key_name", routingRuleLabel(governanceConfig.RoutingRules[i]))
				}
				if target.Provider == nil || strings.TrimSpace(*target.Provider) == "" {
					return fmt.Errorf("routing rule %s target provider_key_name requires provider to be set", routingRuleLabel(governanceConfig.RoutingRules[i]))
				}

				keyID, err := resolveProviderKeyIDByProviderAndName(*target.Provider, keyName)
				if err != nil {
					return fmt.Errorf("routing rule %s target provider_key_name resolution failed: %w", routingRuleLabel(governanceConfig.RoutingRules[i]), err)
				}
				target.KeyID = bifrost.Ptr(keyID)
				target.ProviderKeyName = nil
			}

			for j := range governanceConfig.RoutingRules[i].ParsedFallbacks {
				fallback := &governanceConfig.RoutingRules[i].ParsedFallbacks[j]
				keyName := ""
				if fallback.ProviderKeyName != nil {
					keyName = strings.TrimSpace(*fallback.ProviderKeyName)
				}
				if keyName == "" {
					fallback.ProviderKeyName = nil
					continue
				}
				if strings.TrimSpace(fallback.KeyID) != "" {
					return fmt.Errorf("routing rule %s fallback cannot set key_id together with provider_key_name", routingRuleLabel(governanceConfig.RoutingRules[i]))
				}
				if strings.TrimSpace(string(fallback.Provider)) == "" {
					return fmt.Errorf("routing rule %s fallback provider_key_name requires provider to be set", routingRuleLabel(governanceConfig.RoutingRules[i]))
				}

				keyID, err := resolveProviderKeyIDByProviderAndName(string(fallback.Provider), keyName)
				if err != nil {
					return fmt.Errorf("routing rule %s fallback provider_key_name resolution failed: %w", routingRuleLabel(governanceConfig.RoutingRules[i]), err)
				}
				fallback.KeyID = keyID
				fallback.ProviderKeyName = nil
			}
		}

		for i := range governanceConfig.PricingOverrides {
			override := &governanceConfig.PricingOverrides[i]
			if override.ProviderKeyName == nil {
				continue
			}

			keyName := strings.TrimSpace(*override.ProviderKeyName)
			if keyName == "" {
				override.ProviderKeyName = nil
				continue
			}
			if override.ProviderKeyID != nil && strings.TrimSpace(*override.ProviderKeyID) != "" {
				return fmt.Errorf("pricing override %q cannot set both provider_key_id and provider_key_name", override.ID)
			}

			keyID, err := resolveProviderKeyIDByName(keyName)
			if err != nil {
				return fmt.Errorf("pricing override %q provider_key_name resolution failed: %w", override.ID, err)
			}
			override.ProviderKeyID = bifrost.Ptr(keyID)
			override.ProviderKeyName = nil
		}

		return nil
	})
}

// mergeGovernanceConfig merges governance config from file with store. With a config store the snapshot
// is read, and every write and delete made, in one transaction, and memory is read back from the store
// after it commits; governanceConfig is then ignored. A store error is returned, not fatal, so the caller
// can retry the sync.
func mergeGovernanceConfig(ctx context.Context, config *Config, configData *ConfigData, governanceConfig *configstore.GovernanceConfig) error {
	if config.ConfigStore == nil {
		if config.GovernanceConfig == nil {
			config.GovernanceConfig = governanceConfig
		}
		afterCommit, err := syncGovernanceConfig(ctx, config, configData, governanceConfig, nil)
		if err != nil {
			return err
		}
		afterCommit()
		return nil
	}
	var afterCommit func()
	firstImport := false
	err := config.ConfigStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		snapshot, err := config.ConfigStore.GetGovernanceConfig(ctx, tx)
		if err != nil {
			return fmt.Errorf("failed to read governance config from store: %w", err)
		}
		firstImport = snapshot == nil
		if snapshot == nil {
			// Nothing stored yet: merge against an empty snapshot so the first import follows the same
			// id normalization and persistence path.
			snapshot = &configstore.GovernanceConfig{AuthConfig: configData.Governance.AuthConfig}
		}
		config.GovernanceConfig = snapshot
		afterCommit, err = syncGovernanceConfig(ctx, config, configData, snapshot, tx)
		return err
	})
	if err != nil {
		return err
	}
	// Reported now: a retry after a failed read finds the rows stored and has nothing to report.
	afterCommit()
	// Memory is what the store holds, never assembled by hand: the writer derives rows (tiers, inline
	// budgets) and deletes cascade, which a copy built from the file misses.
	stored, err := config.ConfigStore.GetGovernanceConfig(ctx)
	if err != nil {
		return fmt.Errorf("failed to read governance config from store after the sync: %w", err)
	}
	if stored == nil {
		stored = &configstore.GovernanceConfig{}
	}
	// The file's auth config only on the first import, as in v2.9.2; loadAuthConfig settles it after.
	if stored.AuthConfig == nil && firstImport {
		stored.AuthConfig = configData.Governance.AuthConfig
	}
	config.GovernanceConfig = stored
	return nil
}

// syncGovernanceConfig diffs the file against the stored snapshot and, inside tx, writes the changes and
// prunes under source of truth. Without a config store tx is nil and only memory is merged. The returned
// func publishes what must wait for the commit.
func syncGovernanceConfig(ctx context.Context, config *Config, configData *ConfigData, governanceConfig *configstore.GovernanceConfig, tx *gorm.DB) (func(), error) {
	logger.Debug("merging governance config from config file with store")
	// Model configs aligned before this sync keep their windows when their key switches on: read before
	// the merge updates the snapshot in place.
	alignedBefore := map[string]bool{}
	// Each stored budget's owner before the sync, so a budget the file moves onto an aligned owner is found.
	budgetOwnerBefore := map[string]string{}
	for _, b := range governanceConfig.Budgets {
		budgetOwnerBefore[b.ID] = budgetOwnerKey(&b)
	}
	for _, mc := range governanceConfig.ModelConfigs {
		if mc.CalendarAligned {
			alignedBefore[mc.ID] = true
		}
	}
	tierSwitches := map[string]bool{}
	ctx = context.WithValue(ctx, tierAlignmentSwitchesKey{}, tierSwitches)
	protected := protectedVirtualKeysForSync(ctx, config.ConfigStore, governanceConfig, configData)
	plan := prepareGovernanceFile(configData, governanceConfig, protected, config.ConfigStore != nil, logger.Warn)
	warnUnlinkedLimits(ctx, config.ConfigStore, plan.unlinkedBudgets, plan.unlinkedRateLimits, logger.Warn)
	deleteGovernanceOwners, cascadedModelConfigs := planGovernanceOwnerDeletes(configData, governanceConfig, plan, protected)
	if len(cascadedModelConfigs) > 0 {
		// These go with their deleted key, so a file entry with one of their ids is written as new.
		governanceConfig.ModelConfigs = slices.DeleteFunc(slices.Clone(governanceConfig.ModelConfigs), func(mc configstoreTables.TableModelConfig) bool {
			return cascadedModelConfigs[mc.ID]
		})
	}
	// When config.json is the source of truth, file-present entities must be
	// re-synced even when the stored ConfigHash still matches the file. The stored
	// hash is not updated on UI/API edits, so a hash match cannot prove the DB row
	// is unchanged; forcing the sync reverts UI drift back to the file values.
	forceFileSync := configData.isConfigJSONSourceOfTruth()
	// Merge Budgets by ID with hash comparison
	budgetsToAdd := make([]configstoreTables.TableBudget, 0)
	budgetsToUpdate := make([]configstoreTables.TableBudget, 0)
	for i, newBudget := range configData.Governance.Budgets {
		// Stamped from the file as written by prepareGovernanceFile.
		fileBudgetHash := newBudget.ConfigHash
		configData.Governance.Budgets[i].ConfigHash = fileBudgetHash
		// Replacing budgets
		found := false
		for j, existingBudget := range governanceConfig.Budgets {
			if existingBudget.ID == newBudget.ID {
				found = true
				if forceFileSync || existingBudget.ConfigHash != fileBudgetHash {
					logger.Debug("config hash mismatch for budget %s, syncing from config file", newBudget.ID)
					configData.Governance.Budgets[i].ConfigHash = fileBudgetHash
					// config.json is authoritative for configuration, never for
					// accounting. The file row carries CurrentUsage=0 and a zero
					// LastReset because it declares neither, so adopt the persisted
					// values before any copy is taken. Mutating the source element
					// rather than the copies fixes all three consumers at once: the
					// row handed to UpdateBudget, the merged snapshot below, and
					// pruneGovernanceConfigToFile's wholesale replacement of
					// config.GovernanceConfig.Budgets, which runs after this and
					// would otherwise re-zero what we just repaired.
					configData.Governance.Budgets[i].CurrentUsage = existingBudget.CurrentUsage
					configData.Governance.Budgets[i].LastReset = existingBudget.LastReset
					budgetsToUpdate = append(budgetsToUpdate, configData.Governance.Budgets[i])
					governanceConfig.Budgets[j] = configData.Governance.Budgets[i]
				} else {
					logger.Debug("config hash matches for budget %s, keeping DB config", newBudget.ID)
				}
				break
			}
		}
		if !found {
			configData.Governance.Budgets[i].ConfigHash = fileBudgetHash
			budgetsToAdd = append(budgetsToAdd, configData.Governance.Budgets[i])
		}
	}
	// Merge RateLimits by ID with hash comparison
	rateLimitsToAdd := make([]configstoreTables.TableRateLimit, 0)
	rateLimitsToUpdate := make([]configstoreTables.TableRateLimit, 0)
	for i, newRateLimit := range configData.Governance.RateLimits {
		// Stamped from the file as written by prepareGovernanceFile.
		fileRLHash := newRateLimit.ConfigHash
		configData.Governance.RateLimits[i].ConfigHash = fileRLHash

		found := false
		for j, existingRateLimit := range governanceConfig.RateLimits {
			if existingRateLimit.ID == newRateLimit.ID {
				found = true
				if forceFileSync || existingRateLimit.ConfigHash != fileRLHash {
					logger.Debug("config hash mismatch for rate limit %s, syncing from config file", newRateLimit.ID)
					configData.Governance.RateLimits[i].ConfigHash = fileRLHash
					// Same ownership boundary as budgets above.
					configData.Governance.RateLimits[i].TokenCurrentUsage = existingRateLimit.TokenCurrentUsage
					configData.Governance.RateLimits[i].TokenLastReset = existingRateLimit.TokenLastReset
					configData.Governance.RateLimits[i].RequestCurrentUsage = existingRateLimit.RequestCurrentUsage
					configData.Governance.RateLimits[i].RequestLastReset = existingRateLimit.RequestLastReset
					rateLimitsToUpdate = append(rateLimitsToUpdate, configData.Governance.RateLimits[i])
					governanceConfig.RateLimits[j] = configData.Governance.RateLimits[i]
				} else {
					logger.Debug("config hash matches for rate limit %s, keeping DB config", newRateLimit.ID)
				}
				break
			}
		}
		if !found {
			configData.Governance.RateLimits[i].ConfigHash = fileRLHash
			rateLimitsToAdd = append(rateLimitsToAdd, configData.Governance.RateLimits[i])
		}
	}
	// Owners whose calendar_aligned the sync switches on, as "customer:<id>", "team:<id>", "key:<id>" or
	// "mc:<id>": their open windows are re-anchored once they are written.
	alignmentSwitchedOn := map[string]bool{}
	// Every owner this sync writes as aligned, switch or not: the switch is decided again under the lock.
	alignedWrites := map[string]bool{}
	// Merge Customers by ID with hash comparison
	customersToAdd := make([]configstoreTables.TableCustomer, 0)
	customersToUpdate := make([]configstoreTables.TableCustomer, 0)
	for i, newCustomer := range configData.Governance.Customers {
		if plan.skippedCustomers[newCustomer.ID] {
			continue
		}
		// Stamped from the file as written by prepareGovernanceFile.
		fileCustomerHash := newCustomer.ConfigHash
		configData.Governance.Customers[i].ConfigHash = fileCustomerHash

		found := false
		for j, existingCustomer := range governanceConfig.Customers {
			idMatch := existingCustomer.ID == newCustomer.ID
			nameMatch := newCustomer.ID == "" && existingCustomer.Name == newCustomer.Name
			if idMatch || nameMatch {
				if nameMatch {
					// Config file has no ID; adopt the DB record's ID so updates use the right primary key.
					configData.Governance.Customers[i].ID = existingCustomer.ID
				}
				found = true
				if forceFileSync || existingCustomer.ConfigHash != fileCustomerHash {
					logger.Debug("config hash mismatch for customer %s, syncing from config file", newCustomer.ID)
					configData.Governance.Customers[i].ConfigHash = fileCustomerHash
					if configData.Governance.Customers[i].CalendarAligned {
						alignedWrites["customer:"+existingCustomer.ID] = true
					}
					if !existingCustomer.CalendarAligned && configData.Governance.Customers[i].CalendarAligned {
						alignmentSwitchedOn["customer:"+existingCustomer.ID] = true
					}
					customersToUpdate = append(customersToUpdate, configData.Governance.Customers[i])
					governanceConfig.Customers[j] = configData.Governance.Customers[i]
				} else {
					logger.Debug("config hash matches for customer %s, keeping DB config", newCustomer.ID)
				}
				break
			}
		}
		if !found {
			configData.Governance.Customers[i].ConfigHash = fileCustomerHash
			if configData.Governance.Customers[i].ID == "" {
				configData.Governance.Customers[i].ID = uuid.NewString()
			}
			customersToAdd = append(customersToAdd, configData.Governance.Customers[i])
		}
	}
	// Merge Teams by ID with hash comparison
	teamsToAdd := make([]configstoreTables.TableTeam, 0)
	teamsToUpdate := make([]configstoreTables.TableTeam, 0)
	for i, newTeam := range configData.Governance.Teams {
		if plan.skippedTeams[newTeam.ID] {
			continue
		}
		// Stamped from the file as written by prepareGovernanceFile.
		fileTeamHash := newTeam.ConfigHash
		configData.Governance.Teams[i].ConfigHash = fileTeamHash

		found := false
		for j, existingTeam := range governanceConfig.Teams {
			idMatch := existingTeam.ID == newTeam.ID
			nameMatch := newTeam.ID == "" && existingTeam.Name == newTeam.Name
			if idMatch || nameMatch {
				if nameMatch {
					// Config file has no ID; adopt the DB record's ID so updates use the right primary key.
					configData.Governance.Teams[i].ID = existingTeam.ID
				}
				found = true
				if forceFileSync || existingTeam.ConfigHash != fileTeamHash {
					logger.Debug("config hash mismatch for team %s, syncing from config file", newTeam.ID)
					configData.Governance.Teams[i].ConfigHash = fileTeamHash
					if configData.Governance.Teams[i].CalendarAligned {
						alignedWrites["team:"+existingTeam.ID] = true
					}
					if !existingTeam.CalendarAligned && configData.Governance.Teams[i].CalendarAligned {
						alignmentSwitchedOn["team:"+existingTeam.ID] = true
					}
					teamsToUpdate = append(teamsToUpdate, configData.Governance.Teams[i])
					governanceConfig.Teams[j] = configData.Governance.Teams[i]
				} else {
					logger.Debug("config hash matches for team %s, keeping DB config", newTeam.ID)
				}
				break
			}
		}
		if !found {
			configData.Governance.Teams[i].ConfigHash = fileTeamHash
			if configData.Governance.Teams[i].ID == "" {
				configData.Governance.Teams[i].ID = uuid.NewString()
			}
			teamsToAdd = append(teamsToAdd, configData.Governance.Teams[i])
		}
	}
	// Merge VirtualKeys by ID with hash comparison
	virtualKeysToAdd := make([]configstoreTables.TableVirtualKey, 0)
	virtualKeysToUpdate := make([]configstoreTables.TableVirtualKey, 0)
	// skippedNewVirtualKeyIDs tracks brand-new VKs whose secret-backed Value failed
	// to resolve: an ID is assigned before that check runs, but the entry is never
	// added to virtualKeysToAdd, so it never gets a DB row. Existing VKs whose
	// update was skipped for the same reason aren't tracked here — their prior DB
	// row is untouched and still valid, so their ID stays a legitimate reference.
	skippedNewVirtualKeyIDs := make(map[string]bool)
	for i, newVirtualKey := range configData.Governance.VirtualKeys {
		if plan.skippedVirtualKeys[newVirtualKey.ID] {
			continue
		}
		// Stamped from the file as written by prepareGovernanceFile.
		fileVKHash := newVirtualKey.ConfigHash
		configData.Governance.VirtualKeys[i].ConfigHash = fileVKHash
		// Preparing hash
		found := false
		for j, existingVirtualKey := range governanceConfig.VirtualKeys {
			idMatch := existingVirtualKey.ID == newVirtualKey.ID
			nameMatch := newVirtualKey.ID == "" && existingVirtualKey.Name == newVirtualKey.Name
			if idMatch || nameMatch {
				if nameMatch {
					// Config file has no ID; adopt the DB record's ID so updates use the right primary key.
					configData.Governance.VirtualKeys[i].ID = existingVirtualKey.ID
				}
				found = true
				if forceFileSync || existingVirtualKey.ConfigHash != fileVKHash {
					logger.Debug("config hash mismatch for virtual key %s, syncing from config file", existingVirtualKey.ID)
					configData.Governance.VirtualKeys[i].ConfigHash = fileVKHash
					// Preserve stored value when config doesn't supply one
					if configData.Governance.VirtualKeys[i].Value.ShouldPreserveStored() && existingVirtualKey.Value.IsSet() {
						configData.Governance.VirtualKeys[i].Value = existingVirtualKey.Value
					}
					resolvedVal := configData.Governance.VirtualKeys[i].Value.GetValue()
					if resolvedVal == "" && configData.Governance.VirtualKeys[i].Value.IsFromSecret() {
						logger.Warn("virtual key %s: env/vault ref %q could not be resolved, skipping update", newVirtualKey.ID, configData.Governance.VirtualKeys[i].Value.GetRawRef())
						break
					}
					if !strings.HasPrefix(resolvedVal, governance.VirtualKeyPrefix) {
						logger.Warn("virtual key %s has a value in the config file that does not have %s prefix. We are generating a new one for you.", newVirtualKey.ID, governance.VirtualKeyPrefix)
						configData.Governance.VirtualKeys[i].Value = *schemas.NewSecretVar(governance.GenerateVirtualKey())
					}
					// Reconcile the file value against the stored rotation state.
					// ConfigHash stays fileVKHash (set above, derived from the raw
					// file struct) in every branch, so the next boot recomputes the
					// same hash and no-ops - even when the stored Value is kept in
					// place of the file's.
					finalVal := configData.Governance.VirtualKeys[i].Value.GetValue()
					currentVal := existingVirtualKey.Value.GetValue()
					// Carries the stored grace state onto the update struct so the
					// merged in-memory config (which seeds the governance store at
					// boot) keeps an in-flight grace window; the rotation branch
					// below overwrites it.
					carryRotationState := func() {
						configData.Governance.VirtualKeys[i].PreviousValue = existingVirtualKey.PreviousValue
						configData.Governance.VirtualKeys[i].PreviousValueHash = existingVirtualKey.PreviousValueHash
						configData.Governance.VirtualKeys[i].PreviousValueExpiresAt = existingVirtualKey.PreviousValueExpiresAt
						configData.Governance.VirtualKeys[i].RotatedAt = existingVirtualKey.RotatedAt
					}
					switch {
					case finalVal == currentVal:
						// Value unchanged; only other fields differ.
						carryRotationState()
					case existingVirtualKey.PreviousValueHash != "" && encrypt.HashSHA256(finalVal) == existingVirtualKey.PreviousValueHash:
						// The file still holds the pre-rotation value (rotated via
						// API/UI after the file was written): keep the active value,
						// no rotation.
						logger.Info("virtual key %s (%s): config.json value matches the previously rotated-out value; keeping the active value", existingVirtualKey.ID, existingVirtualKey.Name)
						configData.Governance.VirtualKeys[i].Value = existingVirtualKey.Value
						carryRotationState()
					default:
						// The file supplies a value that matches neither the active
						// nor the previous value: treat it as an explicit rotation.
						cooldown := time.Duration(0)
						if config.ClientConfig != nil {
							cooldown = config.ClientConfig.VKRotationCooldown.D()
						}
						logger.Warn("virtual key %s (%s): value in config.json differs from the active value; rotating - active value moves to previous (grace %s), config.json value is now active", existingVirtualKey.ID, existingVirtualKey.Name, cooldown)
						now := time.Now().UTC()
						configData.Governance.VirtualKeys[i].RotatedAt = &now
						if cooldown > 0 {
							configData.Governance.VirtualKeys[i].PreviousValue = existingVirtualKey.Value
							expiresAt := now.Add(cooldown)
							configData.Governance.VirtualKeys[i].PreviousValueExpiresAt = &expiresAt
						}
					}
					// Resolve MCP client names to IDs for config file mcp_configs
					configData.Governance.VirtualKeys[i].MCPConfigs = resolveMCPConfigClientIDs(
						ctx, config.ConfigStore, configData.Governance.VirtualKeys[i].MCPConfigs, newVirtualKey.ID)
					// An entry without a metadata field keeps the metadata already stored (set
					// through the API); only an explicit {} clears it. The store's UpdateVirtualKey
					// keeps it too, and carrying it here keeps the in-memory copy in step.
					if configData.Governance.VirtualKeys[i].Metadata == nil {
						configData.Governance.VirtualKeys[i].Metadata = existingVirtualKey.Metadata
					}
					if configData.Governance.VirtualKeys[i].CalendarAligned {
						alignedWrites["key:"+existingVirtualKey.ID] = true
					}
					if !existingVirtualKey.CalendarAligned && configData.Governance.VirtualKeys[i].CalendarAligned {
						alignmentSwitchedOn["key:"+existingVirtualKey.ID] = true
					}
					virtualKeysToUpdate = append(virtualKeysToUpdate, configData.Governance.VirtualKeys[i])
					// With a store the snapshot keeps the stored row: the writer orders renames by it, and
					// memory is read back after the commit.
					if config.ConfigStore == nil {
						governanceConfig.VirtualKeys[j] = configData.Governance.VirtualKeys[i]
					}
				} else {
					logger.Debug("config hash matches for virtual key %s, keeping DB config", newVirtualKey.ID)
				}
				break
			}
		}
		if !found {
			configData.Governance.VirtualKeys[i].ConfigHash = fileVKHash
			if configData.Governance.VirtualKeys[i].ID == "" {
				configData.Governance.VirtualKeys[i].ID = uuid.NewString()
			}
			resolvedVal := configData.Governance.VirtualKeys[i].Value.GetValue()
			if resolvedVal == "" && configData.Governance.VirtualKeys[i].Value.IsFromSecret() {
				logger.Warn("virtual key %s: env/vault ref %q could not be resolved, skipping", newVirtualKey.ID, configData.Governance.VirtualKeys[i].Value.GetRawRef())
				skippedNewVirtualKeyIDs[configData.Governance.VirtualKeys[i].ID] = true
				continue
			}
			if !strings.HasPrefix(resolvedVal, governance.VirtualKeyPrefix) {
				logger.Warn("virtual key %s has a value in the config file that does not have %s prefix. We are generating a new one for you.", newVirtualKey.ID, governance.VirtualKeyPrefix)
				configData.Governance.VirtualKeys[i].Value = *schemas.NewSecretVar(governance.GenerateVirtualKey())
			}
			// Resolve MCP client names to IDs for config file mcp_configs
			configData.Governance.VirtualKeys[i].MCPConfigs = resolveMCPConfigClientIDs(
				ctx, config.ConfigStore, configData.Governance.VirtualKeys[i].MCPConfigs, newVirtualKey.ID)
			virtualKeysToAdd = append(virtualKeysToAdd, configData.Governance.VirtualKeys[i])
		}
	}
	// Build the set of entity IDs each non-global scope may reference, so a routing
	// rule whose scope_id doesn't resolve (e.g. a name typed in place of an ID) is
	// rejected here instead of silently matching zero requests at eval time.
	//
	// Under source_of_truth=config.json, entities absent from the file are deleted
	// by the later prune step, so a currently-persisted entity that isn't in the
	// file is NOT a valid target — only file-declared IDs survive. Otherwise
	// (default merge mode, or the section is simply absent from this file) anything
	// already persisted, or being added by this same file, remains valid.
	// The rows that survive this boot, from the one survivors answer the link check used.
	teamScopeIDs := plan.survivingTeams
	customerScopeIDs := plan.survivingCustomers
	vkScopeIDs := plan.survivingVirtualKeys
	validRoutingScopeIDs := map[string]map[string]bool{
		"team":        teamScopeIDs,
		"customer":    customerScopeIDs,
		"virtual_key": vkScopeIDs,
	}

	// Normalize an omitted/empty scope to the canonical "global" value, matching
	// the HTTP API's write-time behavior (empty scope defaults to global there).
	// Without this, a config.json rule persists with Scope="" verbatim: the
	// routing engine's cache key is built from the literal scope string, and only
	// the literal "global" is ever looked up, so an unnormalized "" rule would
	// silently match zero requests — the same failure mode this validation exists
	// to prevent, via a different field. Also clear any stray scope_id once scope
	// is (or becomes) global, so it can never carry a dangling reference.
	for i := range configData.Governance.RoutingRules {
		if configData.Governance.RoutingRules[i].Scope == "" {
			configData.Governance.RoutingRules[i].Scope = "global"
		}
		if configData.Governance.RoutingRules[i].Scope == "global" {
			configData.Governance.RoutingRules[i].ScopeID = nil
		}
	}

	// Give ID-less file rules the ID of the stored rule with the same (name, scope,
	// scope_id), or a fresh one. Runs after scope normalization (the match key depends on
	// it) and before sanitization (its keep-persisted fallback looks rules up by ID).
	var routingRuleIDOmitted map[string]bool
	configData.Governance.RoutingRules, routingRuleIDOmitted = resolveRoutingRuleIDs(configData.Governance.RoutingRules, governanceConfig.RoutingRules)

	// Sanitize routing rules with an unresolvable scope_id BEFORE the merge loop
	// and before pruneGovernanceConfigToFile treats configData.Governance.RoutingRules
	// as the new authoritative snapshot (it both computes the prune keep-set from it
	// and assigns it verbatim to config.GovernanceConfig.RoutingRules). A brand-new
	// invalid rule is removed outright; an invalid edit to an existing rule falls back
	// to the last persisted version ONLY if that version's own scope target also
	// survives this sync — otherwise it's removed too, so the in-memory snapshot and
	// the prune keep-set never reflect a rule that was rejected, or one that would be
	// left dangling by the very entity deletions this same sync is about to perform.
	// routingScopeResolves reports whether rule's own scope target will still exist
	// after this sync (used both to reject an incoming file rule and to make sure
	// a fallback-to-persisted candidate isn't itself pointing at an about-to-be-pruned
	// entity — restoring a rule whose own scope_id won't survive just reproduces the
	// same dangling-rule bug one level down).
	routingScopeResolves := func(rule configstoreTables.TableRoutingRule) bool {
		if rule.Scope == "" || rule.Scope == "global" {
			return true
		}
		if rule.ScopeID == nil || *rule.ScopeID == "" {
			return false
		}
		return validRoutingScopeIDs[rule.Scope][*rule.ScopeID]
	}

	existingRoutingRulesByID := make(map[string]configstoreTables.TableRoutingRule, len(governanceConfig.RoutingRules))
	for _, r := range governanceConfig.RoutingRules {
		existingRoutingRulesByID[r.ID] = r
	}
	sanitizedRoutingRules := make([]configstoreTables.TableRoutingRule, 0, len(configData.Governance.RoutingRules))
	for _, rule := range configData.Governance.RoutingRules {
		if !routingScopeResolves(rule) {
			scopeID := ""
			if rule.ScopeID != nil {
				scopeID = *rule.ScopeID
			}
			if existing, ok := existingRoutingRulesByID[rule.ID]; ok && routingScopeResolves(existing) {
				logger.Warn("routing rule %s: scope_id %q does not resolve to an existing %s (use the entity's id, not its name); keeping last persisted version", routingRuleLabel(rule), scopeID, rule.Scope)
				sanitizedRoutingRules = append(sanitizedRoutingRules, existing)
			} else {
				logger.Warn("routing rule %s: scope_id %q does not resolve to an existing %s (use the entity's id, not its name); removing rule", routingRuleLabel(rule), scopeID, rule.Scope)
			}
			continue
		}
		sanitizedRoutingRules = append(sanitizedRoutingRules, rule)
	}
	configData.Governance.RoutingRules = sanitizedRoutingRules

	// Merge RoutingRules by ID with hash comparison
	routingRulesToAdd := make([]configstoreTables.TableRoutingRule, 0)
	routingRulesToUpdate := make([]configstoreTables.TableRoutingRule, 0)
	for i, newRoutingRule := range configData.Governance.RoutingRules {
		// A rule declared without an id is hashed as written (ID ""), never with the ID it
		// adopted, so the stored hash stays the same across restarts.
		hashInput := newRoutingRule
		if routingRuleIDOmitted[hashInput.ID] {
			hashInput.ID = ""
		}
		fileRoutingRuleHash, err := configstore.GenerateRoutingRuleHash(hashInput)
		if err != nil {
			logger.Warn("failed to generate routing rule hash for %s: %v", newRoutingRule.ID, err)
			continue
		}
		configData.Governance.RoutingRules[i].ConfigHash = fileRoutingRuleHash

		found := false
		for j, existingRoutingRule := range governanceConfig.RoutingRules {
			if existingRoutingRule.ID == newRoutingRule.ID {
				found = true
				if forceFileSync || existingRoutingRule.ConfigHash != fileRoutingRuleHash {
					logger.Debug("config hash mismatch for routing rule %s, syncing from config file", newRoutingRule.ID)
					configData.Governance.RoutingRules[i].ConfigHash = fileRoutingRuleHash
					routingRulesToUpdate = append(routingRulesToUpdate, configData.Governance.RoutingRules[i])
					governanceConfig.RoutingRules[j] = configData.Governance.RoutingRules[i]
				} else {
					logger.Debug("config hash matches for routing rule %s, keeping DB config", newRoutingRule.ID)
				}
				break
			}
		}
		if !found {
			configData.Governance.RoutingRules[i].ConfigHash = fileRoutingRuleHash
			routingRulesToAdd = append(routingRulesToAdd, configData.Governance.RoutingRules[i])
		}
	}

	routingRulesToDelete := routingRulePruneCandidates(governanceConfig.RoutingRules, configData)
	routingRulesToAdd, routingRulesToUpdate = dropRoutingRulePriorityConflicts(
		governanceConfig.RoutingRules, existingRoutingRulesByID, configData.Governance.RoutingRules,
		routingRulesToAdd, routingRulesToUpdate, routingRulesToDelete)
	// Merge PricingOverrides by ID with hash comparison
	pricingOverridesToAdd := make([]configstoreTables.TablePricingOverride, 0)
	pricingOverridesToUpdate := make([]configstoreTables.TablePricingOverride, 0)
	for i, newOverride := range configData.Governance.PricingOverrides {
		if len(newOverride.RequestTypes) > 0 {
			b, err := json.Marshal(newOverride.RequestTypes)
			if err != nil {
				logger.Warn("failed to serialize request_types for pricing override %s: %v", newOverride.ID, err)
				continue
			}
			configData.Governance.PricingOverrides[i].RequestTypesJSON = string(b)
		} else {
			configData.Governance.PricingOverrides[i].RequestTypesJSON = "[]"
		}
		fileHash, err := configstore.GeneratePricingOverrideHash(configData.Governance.PricingOverrides[i])
		if err != nil {
			logger.Warn("failed to generate pricing override hash for %s: %v", newOverride.ID, err)
			continue
		}
		configData.Governance.PricingOverrides[i].ConfigHash = fileHash

		found := false
		for j, existing := range governanceConfig.PricingOverrides {
			if existing.ID == newOverride.ID {
				found = true
				if forceFileSync || existing.ConfigHash != fileHash {
					logger.Debug("config hash mismatch for pricing override %s, syncing from config file", newOverride.ID)
					pricingOverridesToUpdate = append(pricingOverridesToUpdate, configData.Governance.PricingOverrides[i])
					governanceConfig.PricingOverrides[j] = configData.Governance.PricingOverrides[i]
				} else {
					logger.Debug("config hash matches for pricing override %s, keeping DB config", newOverride.ID)
				}
				break
			}
		}
		if !found {
			pricingOverridesToAdd = append(pricingOverridesToAdd, configData.Governance.PricingOverrides[i])
		}
	}
	// Merge ModelConfigs by ID (governance model-level budget/rate-limit bindings)
	modelConfigsToAdd := make([]configstoreTables.TableModelConfig, 0)
	modelConfigsToUpdate := make([]configstoreTables.TableModelConfig, 0)
	for i, newModelConfig := range configData.Governance.ModelConfigs {
		// Stamped from the file as written by prepareGovernanceFile.
		fileModelConfigHash := newModelConfig.ConfigHash
		configData.Governance.ModelConfigs[i].ConfigHash = fileModelConfigHash

		found := false
		for j, existingModelConfig := range governanceConfig.ModelConfigs {
			if existingModelConfig.ID == newModelConfig.ID {
				found = true
				if forceFileSync || existingModelConfig.ConfigHash != fileModelConfigHash {
					logger.Debug("config hash mismatch for model config %s, syncing from config file", newModelConfig.ID)
					if configData.Governance.ModelConfigs[i].CalendarAligned {
						alignedWrites["mc:"+existingModelConfig.ID] = true
					}
					if !existingModelConfig.CalendarAligned && configData.Governance.ModelConfigs[i].CalendarAligned {
						alignmentSwitchedOn["mc:"+existingModelConfig.ID] = true
					}
					modelConfigsToUpdate = append(modelConfigsToUpdate, configData.Governance.ModelConfigs[i])
					governanceConfig.ModelConfigs[j] = configData.Governance.ModelConfigs[i]
				} else {
					logger.Debug("config hash matches for model config %s, keeping DB config", newModelConfig.ID)
				}
				break
			}
		}
		if !found {
			// A tier carries a generated id, so a file declaring its shape is naming it, not adding one.
			if j, adopted := virtualKeyTierIndex(governanceConfig.ModelConfigs, newModelConfig); adopted {
				// The declared id is never written, so anything the file pointed at it must follow.
				remapModelConfigBudgetRefs(newModelConfig.ID, governanceConfig.ModelConfigs[j].ID,
					configData.Governance.Budgets, budgetsToAdd, budgetsToUpdate)
				adoptedHash := governanceConfig.ModelConfigs[j].ConfigHash
				configData.Governance.ModelConfigs[i].ID = governanceConfig.ModelConfigs[j].ID
				// The id never matches, so without the hash check every boot would rewrite the row
				// from the file and revert what the dashboard changed.
				if forceFileSync || adoptedHash != fileModelConfigHash {
					if configData.Governance.ModelConfigs[i].CalendarAligned {
						alignedWrites["mc:"+governanceConfig.ModelConfigs[j].ID] = true
					}
					if !governanceConfig.ModelConfigs[j].CalendarAligned && configData.Governance.ModelConfigs[i].CalendarAligned {
						alignmentSwitchedOn["mc:"+governanceConfig.ModelConfigs[j].ID] = true
					}
					modelConfigsToUpdate = append(modelConfigsToUpdate, configData.Governance.ModelConfigs[i])
					governanceConfig.ModelConfigs[j] = configData.Governance.ModelConfigs[i]
				}
			} else {
				modelConfigsToAdd = append(modelConfigsToAdd, configData.Governance.ModelConfigs[i])
			}
		}
	}
	// Merge provider governance bindings by provider name.
	providersToAdd := make([]configstoreTables.TableProvider, 0)
	providersToUpdate := make([]configstoreTables.TableProvider, 0)
	for i, newProvider := range configData.Governance.Providers {
		fileProviderGovHash, err := configstore.GenerateProviderGovernanceHash(newProvider)
		if err != nil {
			logger.Warn("failed to generate provider governance hash for %s: %v", newProvider.Name, err)
			continue
		}
		found := false
		for j, existingProvider := range governanceConfig.Providers {
			if existingProvider.Name == newProvider.Name {
				found = true
				existingProviderGovHash, err := configstore.GenerateProviderGovernanceHash(existingProvider)
				if err != nil {
					logger.Warn("failed to generate existing provider governance hash for %s: %v", existingProvider.Name, err)
					existingProviderGovHash = ""
				}
				if existingProviderGovHash != fileProviderGovHash {
					logger.Debug("config hash mismatch for provider governance %s, syncing from config file", newProvider.Name)
					providersToUpdate = append(providersToUpdate, configData.Governance.Providers[i])
					governanceConfig.Providers[j] = configData.Governance.Providers[i]
				} else {
					logger.Debug("config hash matches for provider governance %s, keeping DB config", newProvider.Name)
				}
				break
			}
		}
		if !found {
			providersToAdd = append(providersToAdd, configData.Governance.Providers[i])
		}
	}
	// Without a store, memory is the merged file. With one, it is read back from the store after commit.
	if config.ConfigStore == nil {
		config.GovernanceConfig.Budgets = append(governanceConfig.Budgets, budgetsToAdd...)
		config.GovernanceConfig.RateLimits = append(governanceConfig.RateLimits, rateLimitsToAdd...)
		config.GovernanceConfig.Customers = append(governanceConfig.Customers, customersToAdd...)
		config.GovernanceConfig.Teams = append(governanceConfig.Teams, teamsToAdd...)
		config.GovernanceConfig.VirtualKeys = append(governanceConfig.VirtualKeys, virtualKeysToAdd...)
		config.GovernanceConfig.RoutingRules = dropRoutingRulesByID(append(governanceConfig.RoutingRules, routingRulesToAdd...), routingRulesToDelete)
		config.GovernanceConfig.PricingOverrides = append(governanceConfig.PricingOverrides, pricingOverridesToAdd...)
		config.GovernanceConfig.ModelConfigs = append(governanceConfig.ModelConfigs, modelConfigsToAdd...)
		config.GovernanceConfig.Providers = append(governanceConfig.Providers, providersToAdd...)
	}
	complexityAnalyzerConfigToUpdate := planComplexityAnalyzerConfigUpdate(config, configData)
	// Update store with merged config items
	hasChanges := len(budgetsToAdd) > 0 || len(budgetsToUpdate) > 0 ||
		len(rateLimitsToAdd) > 0 || len(rateLimitsToUpdate) > 0 ||
		len(customersToAdd) > 0 || len(customersToUpdate) > 0 ||
		len(teamsToAdd) > 0 || len(teamsToUpdate) > 0 ||
		len(virtualKeysToAdd) > 0 || len(virtualKeysToUpdate) > 0 ||
		len(routingRulesToAdd) > 0 || len(routingRulesToUpdate) > 0 || len(routingRulesToDelete) > 0 ||
		len(pricingOverridesToAdd) > 0 || len(pricingOverridesToUpdate) > 0 ||
		len(modelConfigsToAdd) > 0 || len(modelConfigsToUpdate) > 0 ||
		len(providersToAdd) > 0 || len(providersToUpdate) > 0 ||
		complexityAnalyzerConfigToUpdate != nil
	if config.ConfigStore == nil && complexityAnalyzerConfigToUpdate != nil {
		config.GovernanceConfig.ComplexityAnalyzerConfig = complexityAnalyzerConfigToUpdate
	}
	if tx != nil {
		// Every limit the sync may touch is locked first, then the owners the file dropped are deleted
		// before any write, so a replacement can reuse a name, value or id they held.
		if err := lockGovernanceLimits(ctx, config.ConfigStore, tx, config.GovernanceConfig, configData.Governance); err != nil {
			return nil, err
		}
		if err := settleAlignmentSwitches(ctx, config.ConfigStore, tx, alignedWrites, alignmentSwitchedOn, alignedBefore); err != nil {
			return nil, err
		}
		if err := deleteGovernanceOwners(ctx, config.ConfigStore, tx); err != nil {
			return nil, err
		}
	}
	var fileSync *GovernanceFileSync
	if config.ConfigStore != nil && hasChanges {
		// Taken before the write, which strips the customers' inline budgets in place.
		fileSync = &GovernanceFileSync{
			Teams:     append(append([]configstoreTables.TableTeam{}, teamsToAdd...), teamsToUpdate...),
			Customers: append(append([]configstoreTables.TableCustomer{}, customersToAdd...), customersToUpdate...),
		}
		err := updateGovernanceConfigInStore(ctx, config, tx,
			budgetsToAdd, budgetsToUpdate,
			rateLimitsToAdd, rateLimitsToUpdate,
			customersToAdd, customersToUpdate,
			teamsToAdd, teamsToUpdate,
			virtualKeysToAdd, virtualKeysToUpdate,
			routingRulesToAdd, routingRulesToUpdate, routingRulesToDelete,
			pricingOverridesToAdd, pricingOverridesToUpdate,
			modelConfigsToAdd, modelConfigsToUpdate,
			providersToAdd, providersToUpdate,
			complexityAnalyzerConfigToUpdate,
			forceFileSync,
			declaredBudgetIDs(configData.Governance.Budgets),
			configData.Governance,
			plan.clearedBudgetOwners,
			plan.budgetListsDeclared,
			plan.refusedBudgetLinks,
			alignmentSwitchedOn)
		if err != nil {
			return nil, err
		}
	}
	if configData.isConfigJSONSourceOfTruth() && tx != nil {
		if err := applyFileBudgetOwners(ctx, config.ConfigStore, tx, configData.Governance, plan); err != nil {
			return nil, err
		}
	}
	if configData.isConfigJSONSourceOfTruth() {
		if err := pruneGovernanceConfigToFile(ctx, config, configData, tx, plan, protected); err != nil {
			return nil, fmt.Errorf("failed to prune governance config: %w", err)
		}
		if err := linkBudgetsAfterPrune(ctx, config.ConfigStore, tx, plan.linkAfterPrune); err != nil {
			return nil, err
		}
	}
	// Owners whose calendar_aligned was switched on keep their spend: each open window moves onto the
	// calendar boundary, as the API does. Run after the prune, which can still move budgets, so a budget is
	// re-anchored only for the owner that ends up holding it. Left behind, the first reset sweep would clear
	// the spend. One instant for both passes, so a budget in both moves to the same boundary.
	adoptAt := time.Now()
	if tx != nil && config.ConfigStore != nil && len(alignmentSwitchedOn) > 0 {
		if err := adoptCalendarAlignmentFromFile(ctx, config.ConfigStore, tx, alignmentSwitchedOn, alignedBefore, adoptAt); err != nil {
			return nil, err
		}
	}
	// A tier the writer or the prune switched on without an owner switch above (a budget-only edit on an
	// aligned key, a key whose row was skipped) gets the same re-anchor.
	if tx != nil && config.ConfigStore != nil && len(tierSwitches) > 0 {
		if err := adoptTierCalendarAlignment(ctx, config.ConfigStore, tx, tierSwitches, alignedBefore, adoptAt); err != nil {
			return nil, err
		}
	}

	// A budget the file moved onto an owner that was already aligned gets the same re-anchor.
	if tx != nil && config.ConfigStore != nil && configData.Governance != nil {
		declared, _ := declaredGovernanceLimits(configData.Governance)
		if err := adoptBudgetsMovedOntoAlignedOwners(ctx, config.ConfigStore, tx, declared, budgetOwnerBefore, adoptAt); err != nil {
			return nil, err
		}
	}

	pricingRows := make([]*configstoreTables.TablePricingOverride, 0, len(pricingOverridesToAdd)+len(pricingOverridesToUpdate))
	for i := range pricingOverridesToAdd {
		pricingRows = append(pricingRows, &pricingOverridesToAdd[i])
	}
	for i := range pricingOverridesToUpdate {
		pricingRows = append(pricingRows, &pricingOverridesToUpdate[i])
	}
	return func() {
		if fileSync != nil {
			config.GovernanceFileSync = *fileSync
		}
		// Sync pricing overrides into the model catalog in one batch to avoid
		// rebuilding the lookup map on every iteration.
		if config.ModelCatalog != nil && len(pricingRows) > 0 {
			if err := config.ModelCatalog.UpsertPricingOverrides(pricingRows...); err != nil {
				logger.Error("failed to upsert pricing overrides into model catalog: %v", err)
			}
		}
	}, nil
}

// governanceFilePlan is what prepareGovernanceFile settled about config.json before the diff: the entries
// it left out, which the prune must keep, and the limits whose stored rows go even if a keep rule would
// hold them.
type governanceFilePlan struct {
	// Skipped entries. Their stored rows are left as they are, under source of truth too.
	skippedVirtualKeys  map[string]bool
	skippedTeams        map[string]bool
	skippedCustomers    map[string]bool
	skippedModelConfigs map[string]bool
	// Limits of skipped entries, which the prune keeps for the same reason.
	keepBudgets    map[string]bool
	keepRateLimits map[string]bool
	// Owners prepareGovernanceFile cleared from a budget, by budget id. The governed-entity check reads
	// them, so a budget of a key an access profile governs is still held back.
	clearedBudgetOwners map[string]configstoreTables.TableBudget
	// Budget links the writer refused on v2.9.2's ownership checks, so the final owner pass leaves them
	// out: "model config\x00<id>\x00<budget>" and "customer\x00<id>\x00<budget>".
	refusedBudgetLinks map[string]bool
	// Declared limits nothing links, under source of truth; warned about unless something else owns them.
	unlinkedBudgets    []string
	unlinkedRateLimits []string
	// Model configs whose budget_ids the file declares, taken before any id is dropped: a list that loses
	// every id still replaces the stored links, as the file says.
	budgetListsDeclared map[string]bool
	// Budgets naming a provider config only the prune writes (a key whose value does not resolve, under
	// source of truth), linked to it once the prune has run.
	linkAfterPrune map[string]uint
	// Survivors are the rows that exist after this boot, by kind.
	survivingVirtualKeys  map[string]bool
	survivingTeams        map[string]bool
	survivingCustomers    map[string]bool
	survivingModelConfigs map[string]bool
	// storedOwnerKept holds budgets whose stored owner is a skipped key (on its tier) or a skipped model
	// config: that owner stays as stored, so its budgets keep it.
	storedOwnerKept map[string]bool
}

// protectedVirtualKeysForSync asks the virtual key prune guard, once per sync attempt, about every stored
// key a source-of-truth file does not list, so the collision check and the prune read the same answer. A
// retried attempt asks again, because it also reads the stored keys again.
func protectedVirtualKeysForSync(ctx context.Context, store configstore.ConfigStore, stored *configstore.GovernanceConfig, configData *ConfigData) map[string]bool {
	protected := map[string]bool{}
	if store == nil || stored == nil || !configData.isConfigJSONSourceOfTruth() {
		return protected
	}
	maps.Copy(protected, resolveProtectedVirtualKeys(ctx, store, virtualKeyPruneCandidates(stored.VirtualKeys, configData)))
	return protected
}

// warnUnlinkedLimits warns about declared budgets and rate limits nothing links, which have no effect,
// unless the limit prune guard reports an owner outside config.json for them.
func warnUnlinkedLimits(ctx context.Context, store configstore.ConfigStore, budgetIDs, rateLimitIDs []string, warn func(string, ...any)) {
	if len(budgetIDs) == 0 && len(rateLimitIDs) == 0 {
		return
	}
	governanceLimitPruneGuardMu.RLock()
	guard := governanceLimitPruneGuard
	governanceLimitPruneGuardMu.RUnlock()
	ownedBudgets, ownedRateLimits := map[string]bool{}, map[string]bool{}
	if guard != nil && store != nil {
		var err error
		if ownedBudgets, ownedRateLimits, err = guard(ctx, store, budgetIDs, rateLimitIDs); err != nil {
			// Unknown owner: say nothing rather than warn about a row something may use.
			return
		}
	}
	for _, id := range budgetIDs {
		if !ownedBudgets[id] {
			warn("budget %q in config.json is not linked to any virtual key, team, customer, model config or provider, so it has no effect", id)
		}
	}
	for _, id := range rateLimitIDs {
		if !ownedRateLimits[id] {
			warn("rate limit %q in config.json is not linked to any virtual key, team, customer, model config or provider, so it has no effect", id)
		}
	}
}

// unsetBlankID clears a pointer id the file set to "" so it reads as unset.
func unsetBlankID(id **string) {
	if *id != nil && strings.TrimSpace(**id) == "" {
		*id = nil
	}
}

// blankGovernanceIDs makes every empty-string id in the file unset: budget_id, rate_limit_id, the owner
// ids on a budget and the entries of budget_ids.
func blankGovernanceIDs(gov *configstore.GovernanceConfig) {
	budgetOwners := func(budgets []configstoreTables.TableBudget) {
		for i := range budgets {
			b := &budgets[i]
			unsetBlankID(&b.TeamID)
			unsetBlankID(&b.VirtualKeyID)
			unsetBlankID(&b.ModelConfigID)
			unsetBlankID(&b.CustomerID)
			unsetBlankID(&b.BusinessUnitID)
		}
	}
	budgetOwners(gov.Budgets)
	for i := range gov.VirtualKeys {
		vk := &gov.VirtualKeys[i]
		unsetBlankID(&vk.RateLimitID)
		unsetBlankID(&vk.TeamID)
		unsetBlankID(&vk.CustomerID)
		budgetOwners(vk.Budgets)
		for j := range vk.ProviderConfigs {
			unsetBlankID(&vk.ProviderConfigs[j].RateLimitID)
			budgetOwners(vk.ProviderConfigs[j].Budgets)
		}
	}
	for i := range gov.Teams {
		unsetBlankID(&gov.Teams[i].RateLimitID)
		unsetBlankID(&gov.Teams[i].CustomerID)
		budgetOwners(gov.Teams[i].Budgets)
	}
	for i := range gov.Customers {
		unsetBlankID(&gov.Customers[i].RateLimitID)
		unsetBlankID(&gov.Customers[i].BudgetID)
		budgetOwners(gov.Customers[i].Budgets)
	}
	for i := range gov.ModelConfigs {
		mc := &gov.ModelConfigs[i]
		unsetBlankID(&mc.BudgetID)
		unsetBlankID(&mc.RateLimitID)
		for j := range mc.BudgetIDs {
			mc.BudgetIDs[j] = strings.TrimSpace(mc.BudgetIDs[j])
		}
		mc.BudgetIDs = slices.DeleteFunc(mc.BudgetIDs, func(id string) bool { return id == "" })
		budgetOwners(mc.Budgets)
	}
	for i := range gov.Providers {
		unsetBlankID(&gov.Providers[i].BudgetID)
		unsetBlankID(&gov.Providers[i].RateLimitID)
	}
}

// adoptStoredIDsByName gives each file row without an id the id of the stored row with its name, or a new
// one. A stored id another file row already uses, by its own id or an earlier adoption, is not adopted
// again: two rows sharing it would collapse to the last one, so an unchanged file would replace what the
// first boot kept. The row then collides on the name and is skipped, as on the first boot.
func adoptStoredIDsByName[T any](rows, stored []T, id func(*T) *string, name func(*T) string) {
	used := map[string]bool{}
	for i := range rows {
		if *id(&rows[i]) != "" {
			used[*id(&rows[i])] = true
		}
	}
	for i := range rows {
		if *id(&rows[i]) != "" {
			continue
		}
		*id(&rows[i]) = uuid.NewString()
		for j := range stored {
			if name(&stored[j]) == name(&rows[i]) && !used[*id(&stored[j])] {
				*id(&rows[i]) = *id(&stored[j])
				used[*id(&stored[j])] = true
				break
			}
		}
	}
}

// dropRepeatedIDs keeps the last entry with each id, as v2.9.2 did by writing each one over the one
// before, and skips the earlier ones with a warning. Entries without an id are left for the caller to
// resolve.
func dropRepeatedIDs[T any](rows []T, id func(*T) string, kind string, warn func(string, ...any)) []T {
	last := make(map[string]int, len(rows))
	for i := range rows {
		last[id(&rows[i])] = i
	}
	kept := rows[:0]
	for i := range rows {
		rowID := id(&rows[i])
		if rowID != "" && last[rowID] != i {
			warn("%s %q appears more than once in config.json; the last entry is used and this one is skipped", kind, rowID)
			continue
		}
		kept = append(kept, rows[i])
	}
	return kept
}

// skipNameCollisions returns the file entries (teams or customers) to skip because a value of one of
// their unique fields (name, source_id) is held by a stored row that stays or by an earlier entry that is
// written. All fields are checked in one pass, so an entry skipped for one field holds none of its values.
// A stored row holds its current values even when the file changes them, because the writer creates before
// it updates; only a row a source-of-truth file (pruned) drops releases them. The exception is the name
// (field 0): a stored row the file renames releases its name to another renamed stored row, since the
// writer orders those updates and parks one of a swap under a stand-in. A blank value holds nothing.
func skipNameCollisions(kind string, fields []string, fileIDs []string, fileValues [][]string, syncing func(int) bool, storedIDs []string, storedValues [][]string, pruned bool, warn func(string, ...any)) map[string]bool {
	inFile := map[string]int{}
	for i, id := range fileIDs {
		inFile[id] = i
	}
	stored := map[string]bool{}
	storedName := map[string]string{}
	for i, id := range storedIDs {
		stored[id] = true
		storedName[id] = storedValues[0][i]
	}
	// releases reports whether stored row id gives up its name this boot: listed, written and renamed.
	releases := func(id string, skipped map[string]bool) bool {
		i, listed := inFile[id]
		return listed && !skipped[id] && syncing(i) && fileValues[0][i] != storedName[id]
	}
	type warning struct {
		format string
		args   []any
	}
	// One pass under a guess of which entries are skipped; repeated until the guess holds, so a name is
	// only released by an entry that is really written. Skips only grow, so this ends.
	pass := func(guess map[string]bool) (map[string]bool, []warning) {
		skipped := map[string]bool{}
		var warnings []warning
		holders := make([]map[string]string, len(fields))
		for f := range fields {
			holders[f] = map[string]string{}
			for i, id := range storedIDs {
				if _, listed := inFile[id]; (pruned && !listed) || storedValues[f][i] == "" {
					continue
				}
				holders[f][storedValues[f][i]] = id
			}
		}
		for i, id := range fileIDs {
			if !syncing(i) {
				continue
			}
			collided := false
			for f, field := range fields {
				value := fileValues[f][i]
				if value == "" {
					continue
				}
				other, taken := holders[f][value]
				if !taken || other == id {
					continue
				}
				if f == 0 && stored[id] && !guess[id] && stored[other] && storedName[other] == value && releases(other, guess) {
					continue
				}
				where := "stored " + kind + " " + strconv.Quote(other)
				if _, listed := inFile[other]; listed {
					where = kind + " " + strconv.Quote(other) + " in config.json"
				}
				warnings = append(warnings, warning{"%s %q from config.json: %s %q is already held by %s; skipping this %s. Give each %s its own %s, or remove the other one",
					[]any{kind, id, field, value, where, kind, kind, field}})
				collided = true
				break
			}
			if collided {
				skipped[id] = true
				continue
			}
			for f := range fields {
				if value := fileValues[f][i]; value != "" {
					holders[f][value] = id
				}
			}
		}
		return skipped, warnings
	}
	guess := map[string]bool{}
	for range len(fileIDs) + 1 {
		skipped, warnings := pass(guess)
		grown := false
		for id := range skipped {
			if !guess[id] {
				guess[id], grown = true, true
			}
		}
		if !grown {
			for _, w := range warnings {
				warn(w.format, w.args...)
			}
			return skipped
		}
	}
	skipped, warnings := pass(guess)
	for _, w := range warnings {
		warn(w.format, w.args...)
	}
	return skipped
}

// orderTeamRenames returns the order to write team updates in, parking one team of a name swap first.
func orderTeamRenames(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, teams []configstoreTables.TableTeam) ([]int, error) {
	ids, names := make([]string, len(teams)), make([]string, len(teams))
	for i := range teams {
		ids[i], names[i] = teams[i].ID, teams[i].Name
	}
	return orderAndParkRenames(ctx, store, tx, &configstoreTables.TableTeam{}, "team", ids, names)
}

// orderCustomerRenames returns the order to write customer updates in, parking one of a name swap first.
func orderCustomerRenames(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, customers []configstoreTables.TableCustomer) ([]int, error) {
	ids, names := make([]string, len(customers)), make([]string, len(customers))
	for i := range customers {
		ids[i], names[i] = customers[i].ID, customers[i].Name
	}
	return orderAndParkRenames(ctx, store, tx, &configstoreTables.TableCustomer{}, "customer", ids, names)
}

// orderAndParkRenames reads the rows' stored names, orders the updates and writes each parked stand-in.
func orderAndParkRenames(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, model any, kind string, ids, names []string) ([]int, error) {
	order := make([]int, len(ids))
	for i := range ids {
		order[i] = i
	}
	if store == nil || tx == nil || len(ids) == 0 {
		return order, nil
	}
	storedNames, err := store.RowNames(ctx, model, ids, tx)
	if err != nil {
		return nil, fmt.Errorf("failed to read the names of %ss: %w", kind, err)
	}
	order, parked := orderRenames(ids, names, storedNames)
	for _, id := range slices.Sorted(maps.Keys(parked)) {
		if err := store.ParkRowName(ctx, model, id, parked[id], tx); err != nil {
			return nil, fmt.Errorf("failed to free the name of %s %s: %w", kind, id, err)
		}
	}
	return order, nil
}

// orderRenames orders a batch of updates so a row taking a name another row in the batch gives up is
// written after it. A cycle (two rows swapping names) is broken by parking one row under a stand-in name
// first, returned in parked; the stand-in matches no current or wanted name.
func orderRenames(ids, newNames []string, storedNames map[string]string) (order []int, parked map[string]string) {
	parked = map[string]string{}
	current := map[string]string{}
	inUse := map[string]bool{}
	for i, id := range ids {
		current[id] = storedNames[id]
		inUse[storedNames[id]], inUse[newNames[i]] = true, true
	}
	done := make([]bool, len(ids))
	blocked := func(i int) bool {
		for j, other := range ids {
			if j != i && !done[j] && current[other] == newNames[i] {
				return true
			}
		}
		return false
	}
	for len(order) < len(ids) {
		progressed := false
		for i := range ids {
			if !done[i] && !blocked(i) {
				done[i], progressed = true, true
				current[ids[i]] = newNames[i]
				order = append(order, i)
			}
		}
		if progressed {
			continue
		}
		for i, id := range ids {
			if done[i] {
				continue
			}
			standIn := "parked-" + id
			for n := 1; inUse[standIn]; n++ {
				standIn = fmt.Sprintf("parked-%s-%d", id, n)
			}
			inUse[standIn] = true
			parked[id] = standIn
			current[id] = standIn
			break
		}
	}
	return order, parked
}

// virtualKeyActiveValue is the active value a file key will have after the sync, the way the merge
// decides it. ok is false when an env or vault reference did not resolve; known is false when the value
// will be generated, so it can hold nothing yet.
func virtualKeyActiveValue(file *configstoreTables.TableVirtualKey, stored *configstoreTables.TableVirtualKey) (value string, known, ok bool) {
	if stored != nil && file.Value.ShouldPreserveStored() && stored.Value.IsSet() {
		return stored.Value.GetValue(), true, true
	}
	value = file.Value.GetValue()
	if value == "" && file.Value.IsFromSecret() {
		return "", false, false
	}
	if !strings.HasPrefix(value, governance.VirtualKeyPrefix) {
		return "", false, true
	}
	if stored != nil && stored.PreviousValueHash != "" && encrypt.HashSHA256(value) == stored.PreviousValueHash {
		return stored.Value.GetValue(), true, true
	}
	return value, true, true
}

// prepareGovernanceFile makes config.json's governance section valid before it is compared with the
// store, so a mistake that can be skipped is skipped with a warning instead of failing the sync. It edits
// configData.Governance in place and reads nothing but its arguments. In order:
//
//   - stamp each entry's ConfigHash from the file as written, so nothing edited below changes a hash;
//   - read empty-string ids as unset;
//   - give id-less keys, teams and customers their stored id by name, or a new one, and skip repeated ids;
//   - decide which entries sync (new, hash differs, or source of truth); only those are checked;
//   - skip keys whose env or vault value does not resolve, or whose name or value a key that stays holds;
//   - compute which rows survive this boot;
//   - unlink a budget from an owner that does not survive, drop links to limits that do not survive, and
//     settle a limit two owners claim by a fixed priority.
func prepareGovernanceFile(configData *ConfigData, stored *configstore.GovernanceConfig, protected map[string]bool, hasStore bool, warn func(string, ...any)) governanceFilePlan {
	plan := governanceFilePlan{
		skippedVirtualKeys: map[string]bool{}, skippedModelConfigs: map[string]bool{},
		skippedTeams: map[string]bool{}, skippedCustomers: map[string]bool{},
		keepBudgets: map[string]bool{}, keepRateLimits: map[string]bool{}, storedOwnerKept: map[string]bool{},
		clearedBudgetOwners: map[string]configstoreTables.TableBudget{}, budgetListsDeclared: map[string]bool{}, linkAfterPrune: map[string]uint{},
		refusedBudgetLinks:   map[string]bool{},
		survivingVirtualKeys: map[string]bool{}, survivingTeams: map[string]bool{},
		survivingCustomers: map[string]bool{}, survivingModelConfigs: map[string]bool{},
	}
	if configData == nil || configData.Governance == nil {
		return plan
	}
	if stored == nil {
		stored = &configstore.GovernanceConfig{}
	}
	gov := configData.Governance
	sourceOfTruth := configData.isConfigJSONSourceOfTruth()

	// Hashes first, from the file as written. An entry whose hash cannot be computed is skipped, as the
	// merge loops did.
	stamp := func(kind, id string, hash func() (string, error), set func(string)) bool {
		h, err := hash()
		if err != nil {
			warn("failed to generate %s hash for %s: %v", kind, id, err)
			return false
		}
		set(h)
		return true
	}
	for i := 0; i < len(gov.Budgets); i++ {
		b := &gov.Budgets[i]
		if !stamp("budget", b.ID, func() (string, error) { return configstore.GenerateBudgetHash(*b) }, func(h string) { b.ConfigHash = h }) {
			gov.Budgets = slices.Delete(gov.Budgets, i, i+1)
			i--
		}
	}
	for i := 0; i < len(gov.RateLimits); i++ {
		rl := &gov.RateLimits[i]
		if !stamp("rate limit", rl.ID, func() (string, error) { return configstore.GenerateRateLimitHash(*rl) }, func(h string) { rl.ConfigHash = h }) {
			gov.RateLimits = slices.Delete(gov.RateLimits, i, i+1)
			i--
		}
	}
	for i := 0; i < len(gov.Customers); i++ {
		c := &gov.Customers[i]
		if !stamp("customer", c.ID, func() (string, error) { return configstore.GenerateCustomerHash(*c) }, func(h string) { c.ConfigHash = h }) {
			gov.Customers = slices.Delete(gov.Customers, i, i+1)
			i--
		}
	}
	for i := 0; i < len(gov.Teams); i++ {
		tm := &gov.Teams[i]
		if !stamp("team", tm.ID, func() (string, error) { return configstore.GenerateTeamHash(*tm) }, func(h string) { tm.ConfigHash = h }) {
			gov.Teams = slices.Delete(gov.Teams, i, i+1)
			i--
		}
	}
	for i := 0; i < len(gov.VirtualKeys); i++ {
		vk := &gov.VirtualKeys[i]
		if !stamp("virtual key", vk.ID, func() (string, error) { return configstore.GenerateVirtualKeyHash(*vk) }, func(h string) { vk.ConfigHash = h }) {
			gov.VirtualKeys = slices.Delete(gov.VirtualKeys, i, i+1)
			i--
			continue
		}
		// Hashed as written; from here on the key's relay access is one list.
		vk.PromoteDeprecatedRelayGrants()
	}
	for i := 0; i < len(gov.ModelConfigs); i++ {
		mc := &gov.ModelConfigs[i]
		if !stamp("model config", mc.ID, func() (string, error) { return configstore.GenerateModelConfigHash(*mc) }, func(h string) { mc.ConfigHash = h }) {
			gov.ModelConfigs = slices.Delete(gov.ModelConfigs, i, i+1)
			i--
		}
	}

	blankGovernanceIDs(gov)

	// Id-less keys, teams and customers take their stored id by name, or a new one.
	storedKeysByID := map[string]*configstoreTables.TableVirtualKey{}
	for i := range stored.VirtualKeys {
		storedKeysByID[stored.VirtualKeys[i].ID] = &stored.VirtualKeys[i]
	}
	adoptStoredIDsByName(gov.VirtualKeys, stored.VirtualKeys,
		func(v *configstoreTables.TableVirtualKey) *string { return &v.ID }, func(v *configstoreTables.TableVirtualKey) string { return v.Name })
	adoptStoredIDsByName(gov.Teams, stored.Teams,
		func(v *configstoreTables.TableTeam) *string { return &v.ID }, func(v *configstoreTables.TableTeam) string { return v.Name })
	adoptStoredIDsByName(gov.Customers, stored.Customers,
		func(v *configstoreTables.TableCustomer) *string { return &v.ID }, func(v *configstoreTables.TableCustomer) string { return v.Name })
	gov.VirtualKeys = dropRepeatedIDs(gov.VirtualKeys, func(v *configstoreTables.TableVirtualKey) string { return v.ID }, "virtual key", warn)
	gov.Teams = dropRepeatedIDs(gov.Teams, func(v *configstoreTables.TableTeam) string { return v.ID }, "team", warn)
	gov.Customers = dropRepeatedIDs(gov.Customers, func(v *configstoreTables.TableCustomer) string { return v.ID }, "customer", warn)
	gov.Budgets = dropRepeatedIDs(gov.Budgets, func(v *configstoreTables.TableBudget) string { return v.ID }, "budget", warn)
	gov.RateLimits = dropRepeatedIDs(gov.RateLimits, func(v *configstoreTables.TableRateLimit) string { return v.ID }, "rate limit", warn)
	gov.ModelConfigs = dropRepeatedIDs(gov.ModelConfigs, func(v *configstoreTables.TableModelConfig) string { return v.ID }, "model config", warn)
	// A provider config id is one row: the first key declaring it keeps it, and a later key's provider
	// config is written with an id of its own instead of colliding on insert.
	providerConfigIDHolder := map[uint]string{}
	for i := range gov.VirtualKeys {
		vk := &gov.VirtualKeys[i]
		for j := range vk.ProviderConfigs {
			pc := &vk.ProviderConfigs[j]
			if pc.ID == 0 {
				continue
			}
			if holder, taken := providerConfigIDHolder[pc.ID]; taken && holder != vk.ID {
				warn("virtual key %q in config.json: provider config id %d is already declared by virtual key %q; this %s provider config gets an id of its own", vk.ID, pc.ID, holder, pc.Provider)
				pc.ID = 0
				continue
			}
			providerConfigIDHolder[pc.ID] = vk.ID
		}
	}

	// Which entries sync this boot: new, hash differs, or source of truth. Only those are checked.
	storedHash := func(rows map[string]string, id, hash string) bool {
		h, found := rows[id]
		return sourceOfTruth || !found || h != hash
	}
	hashes := func(n int, at func(int) (string, string)) map[string]string {
		out := make(map[string]string, n)
		for i := 0; i < n; i++ {
			id, h := at(i)
			out[id] = h
		}
		return out
	}
	storedKeyHashes := hashes(len(stored.VirtualKeys), func(i int) (string, string) { return stored.VirtualKeys[i].ID, stored.VirtualKeys[i].ConfigHash })
	storedTeamHashes := hashes(len(stored.Teams), func(i int) (string, string) { return stored.Teams[i].ID, stored.Teams[i].ConfigHash })
	storedCustomerHashes := hashes(len(stored.Customers), func(i int) (string, string) { return stored.Customers[i].ID, stored.Customers[i].ConfigHash })
	storedBudgetHashes := hashes(len(stored.Budgets), func(i int) (string, string) { return stored.Budgets[i].ID, stored.Budgets[i].ConfigHash })
	storedModelConfigHashes := hashes(len(stored.ModelConfigs), func(i int) (string, string) { return stored.ModelConfigs[i].ID, stored.ModelConfigs[i].ConfigHash })
	storedProviderHashes := map[string]string{}
	for _, p := range stored.Providers {
		h, err := configstore.GenerateProviderGovernanceHash(p)
		if err == nil {
			storedProviderHashes[p.Name] = h
		}
	}
	// Stored keys whose env or vault value does not resolve: their own row is left as stored, as in
	// v2.9.2, and in default mode nothing of theirs is rewritten.
	unresolvedStoredKeys := map[string]bool{}
	keySyncs := func(vk *configstoreTables.TableVirtualKey) bool {
		if unresolvedStoredKeys[vk.ID] && !sourceOfTruth {
			return false
		}
		return storedHash(storedKeyHashes, vk.ID, vk.ConfigHash)
	}
	teamSyncs := func(t *configstoreTables.TableTeam) bool { return storedHash(storedTeamHashes, t.ID, t.ConfigHash) }
	customerSyncs := func(c *configstoreTables.TableCustomer) bool {
		return storedHash(storedCustomerHashes, c.ID, c.ConfigHash)
	}
	budgetSyncs := func(b *configstoreTables.TableBudget) bool { return storedHash(storedBudgetHashes, b.ID, b.ConfigHash) }
	modelConfigSyncs := func(mc *configstoreTables.TableModelConfig) bool {
		if storedHash(storedModelConfigHashes, mc.ID, mc.ConfigHash) {
			// A declared tier adopts the stored row of its shape, whose hash is the one compared.
			if j, adopted := virtualKeyTierIndex(stored.ModelConfigs, *mc); adopted && stored.ModelConfigs[j].ID != mc.ID {
				return sourceOfTruth || stored.ModelConfigs[j].ConfigHash != mc.ConfigHash
			}
			return true
		}
		return false
	}
	providerSyncs := func(p *configstoreTables.TableProvider) bool {
		h, err := configstore.GenerateProviderGovernanceHash(*p)
		stored, found := storedProviderHashes[p.Name]
		return err != nil || !found || stored != h
	}

	// Keys. A key that stays holds its name and active value; a syncing file key that would take one is
	// skipped. Stored keys a source-of-truth file drops are deleted, unless a guard protects them.
	vkSectionPruned := sourceOfTruth && configData.governanceSectionPresent("virtual_keys")
	inFile := map[string]bool{}
	for i := range gov.VirtualKeys {
		inFile[gov.VirtualKeys[i].ID] = true
	}
	skipKey := func(i int, format string, args ...any) {
		vk := gov.VirtualKeys[i]
		warn(format, args...)
		plan.skippedVirtualKeys[vk.ID] = true
		for _, b := range vk.Budgets {
			plan.keepBudgets[b.ID] = true
		}
		if vk.RateLimitID != nil {
			plan.keepRateLimits[*vk.RateLimitID] = true
		}
		if vk.RateLimit != nil {
			plan.keepRateLimits[vk.RateLimit.ID] = true
		}
		for _, pc := range vk.ProviderConfigs {
			for _, b := range pc.Budgets {
				plan.keepBudgets[b.ID] = true
			}
			if pc.RateLimitID != nil {
				plan.keepRateLimits[*pc.RateLimitID] = true
			}
			if pc.RateLimit != nil {
				plan.keepRateLimits[pc.RateLimit.ID] = true
			}
		}
	}
	for i := range gov.VirtualKeys {
		vk := &gov.VirtualKeys[i]
		if !keySyncs(vk) {
			continue
		}
		if _, _, ok := virtualKeyActiveValue(vk, storedKeysByID[vk.ID]); !ok {
			if storedKeysByID[vk.ID] != nil {
				unresolvedStoredKeys[vk.ID] = true // the merge warns and skips the row's update
				continue
			}
			skipKey(i, "virtual key %s: env/vault ref %q could not be resolved, skipping it", vk.ID, vk.Value.GetRawRef())
		}
	}
	keyLabel := func(id string) string {
		if inFile[id] {
			return fmt.Sprintf("virtual key %q in config.json", id)
		}
		return fmt.Sprintf("stored virtual key %q, which is not in config.json", id)
	}
	// Names and values are unique only in a config store; without one, duplicates load as in v2.9.2.
	for hasStore {
		// What each key that stays holds: a key that is not rewritten holds its stored name and value.
		holderOfName, holderOfValue := map[string]string{}, map[string]string{}
		for _, s := range stored.VirtualKeys {
			rewritten := false
			if inFile[s.ID] && !plan.skippedVirtualKeys[s.ID] {
				for i := range gov.VirtualKeys {
					if gov.VirtualKeys[i].ID == s.ID {
						rewritten = keySyncs(&gov.VirtualKeys[i]) && !unresolvedStoredKeys[s.ID]
						break
					}
				}
			}
			if rewritten || (vkSectionPruned && !inFile[s.ID] && !protected[s.ID]) {
				continue
			}
			holderOfName[s.Name] = s.ID
			holderOfValue[s.Value.GetValue()] = s.ID
		}
		changed := false
		for i := range gov.VirtualKeys {
			vk := &gov.VirtualKeys[i]
			if plan.skippedVirtualKeys[vk.ID] || !keySyncs(vk) || unresolvedStoredKeys[vk.ID] {
				continue
			}
			value, known, _ := virtualKeyActiveValue(vk, storedKeysByID[vk.ID])
			if holder, taken := holderOfName[vk.Name]; taken && holder != vk.ID {
				skipKey(i, "virtual key %q from config.json: name %q is already held by %s; skipping this key. Give each key its own name, or remove the other key", vk.ID, vk.Name, keyLabel(holder))
				changed = true
				continue
			}
			if holder, taken := holderOfValue[value]; known && taken && holder != vk.ID {
				skipKey(i, "virtual key %q from config.json: its value is already held by %s; skipping this key. Give each key its own value, or remove the other key", vk.ID, keyLabel(holder))
				changed = true
				continue
			}
			holderOfName[vk.Name] = vk.ID
			if known {
				holderOfValue[value] = vk.ID
			}
		}
		if !changed {
			break
		}
	}
	// Skipped keys stay in the file's slice, marked, so the prune keeps their stored rows and limits.

	// Survivors: under source of truth with the section present, the file's rows plus guarded and
	// skipped stored ones; otherwise every stored row plus the file's.
	for _, s := range stored.VirtualKeys {
		if !vkSectionPruned || inFile[s.ID] || protected[s.ID] {
			if !plan.skippedVirtualKeys[s.ID] || storedKeysByID[s.ID] != nil {
				plan.survivingVirtualKeys[s.ID] = true
			}
		}
	}
	for _, vk := range gov.VirtualKeys {
		if !plan.skippedVirtualKeys[vk.ID] {
			plan.survivingVirtualKeys[vk.ID] = true
		}
	}
	survivors := func(present bool, storedIDs, fileIDs []string) map[string]bool {
		out := map[string]bool{}
		if !(sourceOfTruth && present) {
			for _, id := range storedIDs {
				out[id] = true
			}
		}
		for _, id := range fileIDs {
			out[id] = true
		}
		return out
	}
	idsOf := func(n int, at func(int) string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = at(i)
		}
		return out
	}
	// Teams and customers: a name a stored row that stays holds is not taken by another entry.
	teamsPruned := sourceOfTruth && configData.governanceSectionPresent("teams")
	// source_id is unique too, compared the way the team's save trims it.
	sourceID := func(id *string) string {
		if id == nil {
			return ""
		}
		return strings.TrimSpace(*id)
	}
	plan.skippedTeams, plan.skippedCustomers = map[string]bool{}, map[string]bool{}
	if hasStore {
		plan.skippedTeams = skipNameCollisions("team", []string{"name", "source_id"},
			idsOf(len(gov.Teams), func(i int) string { return gov.Teams[i].ID }),
			[][]string{
				idsOf(len(gov.Teams), func(i int) string { return gov.Teams[i].Name }),
				idsOf(len(gov.Teams), func(i int) string { return sourceID(gov.Teams[i].SourceID) }),
			},
			func(i int) bool { return teamSyncs(&gov.Teams[i]) },
			idsOf(len(stored.Teams), func(i int) string { return stored.Teams[i].ID }),
			[][]string{
				idsOf(len(stored.Teams), func(i int) string { return stored.Teams[i].Name }),
				idsOf(len(stored.Teams), func(i int) string { return sourceID(stored.Teams[i].SourceID) }),
			},
			teamsPruned, warn)
		customersPruned := sourceOfTruth && configData.governanceSectionPresent("customers")
		plan.skippedCustomers = skipNameCollisions("customer", []string{"name"},
			idsOf(len(gov.Customers), func(i int) string { return gov.Customers[i].ID }),
			[][]string{idsOf(len(gov.Customers), func(i int) string { return gov.Customers[i].Name })},
			func(i int) bool { return customerSyncs(&gov.Customers[i]) },
			idsOf(len(stored.Customers), func(i int) string { return stored.Customers[i].ID }),
			[][]string{idsOf(len(stored.Customers), func(i int) string { return stored.Customers[i].Name })},
			customersPruned, warn)
	}
	for _, t := range gov.Teams {
		if plan.skippedTeams[t.ID] {
			for _, b := range t.Budgets {
				plan.keepBudgets[b.ID] = true
			}
			if t.RateLimitID != nil {
				plan.keepRateLimits[*t.RateLimitID] = true
			}
		}
	}
	for _, c := range gov.Customers {
		if plan.skippedCustomers[c.ID] {
			for _, b := range c.Budgets {
				plan.keepBudgets[b.ID] = true
			}
			if c.RateLimitID != nil {
				plan.keepRateLimits[*c.RateLimitID] = true
			}
		}
	}
	// A skipped team or customer stays as stored, so its stored limits stay too: the skipped entry may not
	// name them (budgets: [] for one), and the prune would otherwise delete them with their spend.
	for _, b := range stored.Budgets {
		if (b.TeamID != nil && plan.skippedTeams[*b.TeamID]) || (b.CustomerID != nil && plan.skippedCustomers[*b.CustomerID]) {
			plan.keepBudgets[b.ID] = true
		}
	}

	for _, t := range stored.Teams {
		if plan.skippedTeams[t.ID] && t.RateLimitID != nil {
			plan.keepRateLimits[*t.RateLimitID] = true
		}
	}
	for _, c := range stored.Customers {
		if !plan.skippedCustomers[c.ID] {
			continue
		}
		if c.RateLimitID != nil {
			plan.keepRateLimits[*c.RateLimitID] = true
		}
		if c.BudgetID != nil {
			plan.keepBudgets[*c.BudgetID] = true
		}
	}
	notSkipped := func(ids []string, skipped map[string]bool, storedIDs []string) []string {
		storedSet := map[string]bool{}
		for _, id := range storedIDs {
			storedSet[id] = true
		}
		return slices.DeleteFunc(ids, func(id string) bool { return skipped[id] && !storedSet[id] })
	}
	storedTeamIDs := idsOf(len(stored.Teams), func(i int) string { return stored.Teams[i].ID })
	storedCustomerIDs := idsOf(len(stored.Customers), func(i int) string { return stored.Customers[i].ID })
	plan.survivingTeams = survivors(configData.governanceSectionPresent("teams"), storedTeamIDs,
		notSkipped(idsOf(len(gov.Teams), func(i int) string { return gov.Teams[i].ID }), plan.skippedTeams, storedTeamIDs))
	plan.survivingCustomers = survivors(configData.governanceSectionPresent("customers"), storedCustomerIDs,
		notSkipped(idsOf(len(gov.Customers), func(i int) string { return gov.Customers[i].ID }), plan.skippedCustomers, storedCustomerIDs))
	// An owner reference to a team or customer that does not survive, or is skipped, is dropped. A link the
	// stored child already has to a skipped parent that stays as stored is kept: only the parent's own edit
	// is skipped.
	unlinkOwner := func(field **string, storedValue *string, kind, from string, survives, skipped map[string]bool) {
		if *field == nil || (survives[**field] && !skipped[**field]) {
			return
		}
		if survives[**field] && storedValue != nil && *storedValue == **field {
			return
		}
		warn("%s in config.json names %s %q, which does not exist or is skipped this boot; the link is dropped", from, kind, **field)
		*field = nil
	}
	storedTeamsByID := map[string]*configstoreTables.TableTeam{}
	for i := range stored.Teams {
		storedTeamsByID[stored.Teams[i].ID] = &stored.Teams[i]
	}
	for i := range gov.VirtualKeys {
		vk := &gov.VirtualKeys[i]
		if plan.skippedVirtualKeys[vk.ID] || !keySyncs(vk) {
			continue
		}
		var storedTeam, storedCustomer *string
		if s := storedKeysByID[vk.ID]; s != nil {
			storedTeam, storedCustomer = s.TeamID, s.CustomerID
		}
		label := fmt.Sprintf("virtual key %q", vk.ID)
		unlinkOwner(&vk.TeamID, storedTeam, "team", label, plan.survivingTeams, plan.skippedTeams)
		unlinkOwner(&vk.CustomerID, storedCustomer, "customer", label, plan.survivingCustomers, plan.skippedCustomers)
	}
	for i := range gov.Teams {
		t := &gov.Teams[i]
		if plan.skippedTeams[t.ID] || !teamSyncs(t) {
			continue
		}
		var storedCustomer *string
		if s := storedTeamsByID[t.ID]; s != nil {
			storedCustomer = s.CustomerID
		}
		unlinkOwner(&t.CustomerID, storedCustomer, "customer", fmt.Sprintf("team %q", t.ID), plan.survivingCustomers, plan.skippedCustomers)
	}

	// Model configs the save would reject, and ones scoped to a key that does not survive or is skipped,
	// are skipped. The checks are the save's own: a blank scope is global there, so it is here. Blank link
	// ids were already unset above.
	for i := range gov.ModelConfigs {
		mc := &gov.ModelConfigs[i]
		if !modelConfigSyncs(mc) {
			continue
		}
		scoped := strings.TrimSpace(mc.Scope) != "" && mc.Scope != configstoreTables.ModelConfigScopeGlobal
		switch {
		case strings.TrimSpace(mc.ModelName) == "":
			warn("model config %q in config.json has no model_name; skipping the model config", mc.ID)
			plan.skippedModelConfigs[mc.ID] = true
			continue
		case scoped && !configstoreTables.IsValidModelConfigScope(mc.Scope):
			warn("model config %q in config.json has scope %q, which is not a model config scope; skipping the model config", mc.ID, mc.Scope)
			plan.skippedModelConfigs[mc.ID] = true
			continue
		case mc.Provider != nil && strings.TrimSpace(*mc.Provider) == "":
			warn("model config %q in config.json has an empty provider; skipping the model config", mc.ID)
			plan.skippedModelConfigs[mc.ID] = true
			continue
		case scoped && (mc.ScopeID == nil || strings.TrimSpace(*mc.ScopeID) == ""):
			warn("model config %q in config.json has scope %s but no scope_id; skipping the model config", mc.ID, mc.Scope)
			plan.skippedModelConfigs[mc.ID] = true
			continue
		}
		if mc.Scope != configstoreTables.ModelConfigScopeVirtualKey {
			continue
		}
		switch {
		case plan.skippedVirtualKeys[*mc.ScopeID]:
			warn("model config %q in config.json is scoped to virtual key %q, which is skipped this boot; skipping the model config", mc.ID, *mc.ScopeID)
			plan.skippedModelConfigs[mc.ID] = true
		case !plan.survivingVirtualKeys[*mc.ScopeID]:
			warn("model config %q in config.json is scoped to virtual key %q, which does not exist; skipping the model config", mc.ID, *mc.ScopeID)
			plan.skippedModelConfigs[mc.ID] = true
		}
	}
	for id := range plan.skippedModelConfigs {
		for _, mc := range gov.ModelConfigs {
			if mc.ID != id {
				continue
			}
			if mc.BudgetID != nil {
				plan.keepBudgets[*mc.BudgetID] = true
			}
			for _, b := range mc.BudgetIDs {
				plan.keepBudgets[b] = true
			}
			for _, b := range mc.Budgets {
				plan.keepBudgets[b.ID] = true
			}
			if mc.RateLimitID != nil {
				plan.keepRateLimits[*mc.RateLimitID] = true
			}
		}
	}
	// A skipped key (whose budgets sit on its tiers) or skipped model config stays as stored, so its stored
	// budgets stay too, as for a skipped team or customer above.
	skippedKeyTier := map[string]bool{}
	for _, mc := range stored.ModelConfigs {
		if _, tier := virtualKeyTierKey(mc); tier && plan.skippedVirtualKeys[*mc.ScopeID] {
			skippedKeyTier[mc.ID] = true
		}
	}
	for _, b := range stored.Budgets {
		if (b.ModelConfigID != nil && (skippedKeyTier[*b.ModelConfigID] || plan.skippedModelConfigs[*b.ModelConfigID])) ||
			(b.VirtualKeyID != nil && plan.skippedVirtualKeys[*b.VirtualKeyID]) {
			plan.keepBudgets[b.ID] = true
			plan.storedOwnerKept[b.ID] = true
		}
	}
	// A budget a model config names in its legacy budget_id keeps its stored owner: v2.9.2's update keeps the
	// stored model_config_id, which upgrades set from that column.
	for _, mc := range gov.ModelConfigs {
		if mc.BudgetID != nil {
			plan.storedOwnerKept[*mc.BudgetID] = true
		}
	}
	for id := range plan.storedOwnerKept {
		plan.refusedBudgetLinks["keep owner\x00"+id] = true
	}
	gov.ModelConfigs = slices.DeleteFunc(gov.ModelConfigs, func(mc configstoreTables.TableModelConfig) bool { return plan.skippedModelConfigs[mc.ID] })
	mcSectionPruned := sourceOfTruth && configData.governanceSectionPresent("model_configs")
	for _, mc := range stored.ModelConfigs {
		if mc.Scope == configstoreTables.ModelConfigScopeVirtualKey && mc.ScopeID != nil && !plan.survivingVirtualKeys[*mc.ScopeID] {
			continue // deleted with its key
		}
		if !mcSectionPruned || !fileManagedModelConfigScope(mc.Scope) || plan.skippedModelConfigs[mc.ID] || virtualKeyTierKeyOK(mc) {
			// Tiers are kept or pruned by their own rule; for links they stay with their key.
			plan.survivingModelConfigs[mc.ID] = true
		}
	}
	for _, mc := range gov.ModelConfigs {
		plan.survivingModelConfigs[mc.ID] = true
	}

	// Provider configs that survive: a key not rewritten keeps its stored ones; a rewritten key keeps the
	// stored ones for providers the file still lists.
	providerConfigTier := map[uint]string{}
	survivingProviderConfigs := map[uint]bool{}
	fileProviders := map[string]map[string]bool{}
	rewrittenKeys := map[string]bool{}
	for i := range gov.VirtualKeys {
		vk := &gov.VirtualKeys[i]
		rewrittenKeys[vk.ID] = keySyncs(vk) && !plan.skippedVirtualKeys[vk.ID]
		fileProviders[vk.ID] = map[string]bool{}
		for _, pc := range vk.ProviderConfigs {
			fileProviders[vk.ID][pc.Provider] = true
		}
	}
	for _, s := range stored.VirtualKeys {
		for _, pc := range s.ProviderConfigs {
			providerConfigTier[pc.ID] = s.ID + "\x00" + pc.Provider
			if plan.survivingVirtualKeys[s.ID] && (!rewrittenKeys[s.ID] || fileProviders[s.ID][pc.Provider]) {
				survivingProviderConfigs[pc.ID] = true
			}
		}
	}
	// A provider's tier goes with its provider config when a rewritten key drops that provider, so a link
	// naming it would point at a deleted row.
	inFileModelConfigs := map[string]bool{}
	for _, mc := range gov.ModelConfigs {
		inFileModelConfigs[mc.ID] = true
	}
	// Only a provider config the key really has is removed, and a tier goes only with one.
	storedKeyProviders := map[string]bool{}
	for _, s := range stored.VirtualKeys {
		for _, pc := range s.ProviderConfigs {
			storedKeyProviders[s.ID+"\x00"+pc.Provider] = true
		}
	}
	for _, mc := range stored.ModelConfigs {
		if _, tier := virtualKeyTierKey(mc); tier && mc.Provider != nil && !inFileModelConfigs[mc.ID] &&
			rewrittenKeys[*mc.ScopeID] && !fileProviders[*mc.ScopeID][*mc.Provider] && storedKeyProviders[*mc.ScopeID+"\x00"+*mc.Provider] {
			delete(plan.survivingModelConfigs, mc.ID)
		}
	}
	// A provider config the file gives an id is written with it, unless the key already has one for that
	// provider: the writer updates that row, which keeps its stored id. A key whose value does not resolve
	// has its provider configs written by the prune instead, after the budgets; see linkAfterPrune.
	storedProviderConfig := map[string]bool{}
	prunedProviderConfigs := map[uint]bool{} // written by the prune, after the budgets
	for _, s := range stored.VirtualKeys {
		for _, pc := range s.ProviderConfigs {
			storedProviderConfig[s.ID+"\x00"+pc.Provider] = true
		}
	}
	for _, vk := range gov.VirtualKeys {
		for _, pc := range vk.ProviderConfigs {
			if pc.ID == 0 || !rewrittenKeys[vk.ID] || !plan.survivingVirtualKeys[vk.ID] || storedProviderConfig[vk.ID+"\x00"+pc.Provider] {
				continue
			}
			providerConfigTier[pc.ID] = vk.ID + "\x00" + pc.Provider
			if unresolvedStoredKeys[vk.ID] {
				prunedProviderConfigs[pc.ID] = true
				continue
			}
			survivingProviderConfigs[pc.ID] = true
		}
	}

	// Budgets and rate limits a link can name: ones this boot writes and stored ones. Under source of truth
	// the prune then decides a stored row the file does not declare, as in v2.9.2.
	declaredBudgets, declaredRateLimits := map[string]bool{}, map[string]bool{}
	for _, b := range gov.Budgets {
		declaredBudgets[b.ID] = true
	}
	for _, rl := range gov.RateLimits {
		declaredRateLimits[rl.ID] = true
	}
	inlineBudgets := func(rows []configstoreTables.TableBudget) {
		for _, b := range rows {
			declaredBudgets[b.ID] = true
		}
	}
	inlineRateLimit := func(rl *configstoreTables.TableRateLimit) {
		if rl != nil && rl.ID != "" {
			declaredRateLimits[rl.ID] = true
		}
	}
	// A skipped entry's inline rows are not written, so they are not link targets unless stored.
	for _, vk := range gov.VirtualKeys {
		if plan.skippedVirtualKeys[vk.ID] {
			continue
		}
		inlineBudgets(vk.Budgets)
		inlineRateLimit(vk.RateLimit)
		for _, pc := range vk.ProviderConfigs {
			inlineBudgets(pc.Budgets)
			inlineRateLimit(pc.RateLimit)
		}
	}
	for _, t := range gov.Teams {
		if plan.skippedTeams[t.ID] {
			continue
		}
		inlineBudgets(t.Budgets)
		inlineRateLimit(t.RateLimit)
	}
	for _, c := range gov.Customers {
		if plan.skippedCustomers[c.ID] {
			continue
		}
		inlineBudgets(c.Budgets)
		inlineRateLimit(c.RateLimit)
	}
	for _, mc := range gov.ModelConfigs {
		inlineBudgets(mc.Budgets)
		inlineRateLimit(mc.RateLimit)
	}
	budgetSurvives := func(id string) bool {
		if declaredBudgets[id] {
			return true
		}
		_, found := storedBudgetHashes[id]
		return found
	}
	storedRateLimits := map[string]bool{}
	for _, rl := range stored.RateLimits {
		storedRateLimits[rl.ID] = true
	}
	rateLimitSurvives := func(id string) bool {
		return declaredRateLimits[id] || storedRateLimits[id]
	}

	// A syncing budget whose owner does not survive is written without that owner.
	recordClearedOwner := func(b *configstoreTables.TableBudget) {
		if _, recorded := plan.clearedBudgetOwners[b.ID]; !recorded {
			plan.clearedBudgetOwners[b.ID] = configstoreTables.TableBudget{TeamID: b.TeamID, VirtualKeyID: b.VirtualKeyID,
				ProviderConfigID: b.ProviderConfigID, ModelConfigID: b.ModelConfigID, CustomerID: b.CustomerID}
		}
	}
	storedBudgetByID := map[string]*configstoreTables.TableBudget{}
	for i := range stored.Budgets {
		storedBudgetByID[stored.Budgets[i].ID] = &stored.Budgets[i]
	}
	// A key's budgets sit on its tiers, so a budget on a key's tier is that key's.
	keyOfTier := map[string]string{}
	for _, mc := range stored.ModelConfigs {
		if _, tier := virtualKeyTierKey(mc); tier {
			keyOfTier[mc.ID] = *mc.ScopeID
		}
	}
	storedKeyOwner := func(sb *configstoreTables.TableBudget) *string {
		if sb.VirtualKeyID != nil {
			return sb.VirtualKeyID
		}
		if sb.ModelConfigID != nil {
			if key, ok := keyOfTier[*sb.ModelConfigID]; ok {
				return &key
			}
		}
		return nil
	}
	for i := range gov.Budgets {
		b := &gov.Budgets[i]
		if !budgetSyncs(b) {
			continue
		}
		// storedOwner is the budget's current owner of that kind: a skipped owner that already holds the
		// budget keeps it, since only its own edit is skipped.
		check := func(field **string, kind string, survives map[string]bool, skipped map[string]bool, storedOwner func(*configstoreTables.TableBudget) *string) {
			if *field == nil {
				return
			}
			switch {
			case skipped != nil && skipped[**field]:
				if sb := storedBudgetByID[b.ID]; sb != nil && storedOwner(sb) != nil && *storedOwner(sb) == **field {
					return
				}
				warn("budget %q in config.json names %s %q, which is skipped this boot; the budget is kept without an owner", b.ID, kind, **field)
			case !survives[**field]:
				warn("budget %q in config.json names %s %q, which does not exist; the budget is kept without an owner", b.ID, kind, **field)
			default:
				return
			}
			recordClearedOwner(b)
			*field = nil
		}
		check(&b.VirtualKeyID, "virtual key", plan.survivingVirtualKeys, plan.skippedVirtualKeys, storedKeyOwner)
		check(&b.TeamID, "team", plan.survivingTeams, plan.skippedTeams, func(sb *configstoreTables.TableBudget) *string { return sb.TeamID })
		check(&b.CustomerID, "customer", plan.survivingCustomers, plan.skippedCustomers, func(sb *configstoreTables.TableBudget) *string { return sb.CustomerID })
		check(&b.ModelConfigID, "model config", plan.survivingModelConfigs, plan.skippedModelConfigs, func(sb *configstoreTables.TableBudget) *string { return sb.ModelConfigID })
		if b.ProviderConfigID != nil && prunedProviderConfigs[*b.ProviderConfigID] {
			// The prune writes this provider config, so the budget is written without it and linked after.
			plan.linkAfterPrune[b.ID] = *b.ProviderConfigID
			recordClearedOwner(b)
			b.ProviderConfigID = nil
		} else if b.ProviderConfigID != nil && !survivingProviderConfigs[*b.ProviderConfigID] {
			if tier, found := providerConfigTier[*b.ProviderConfigID]; found {
				warn("budget %q in config.json names provider config %d, which virtual key %q no longer has; the budget is kept without an owner", b.ID, *b.ProviderConfigID, strings.SplitN(tier, "\x00", 2)[0])
			} else {
				warn("budget %q in config.json names provider config %d, which does not exist; the budget is kept without an owner", b.ID, *b.ProviderConfigID)
			}
			recordClearedOwner(b)
			b.ProviderConfigID = nil
		}
	}

	// Links from syncing owners to budgets and rate limits, and which owner each belongs to. Two links
	// from the same owner (a key and its own tier, say) are one owner.
	tierOf := map[string]string{}
	for _, mc := range stored.ModelConfigs {
		if key, ok := virtualKeyTierKey(mc); ok {
			tierOf[mc.ID] = "tier " + key
		}
	}
	for _, mc := range gov.ModelConfigs {
		if key, ok := virtualKeyTierKey(mc); ok {
			tierOf[mc.ID] = "tier " + key
		}
	}
	modelConfigOwner := func(id string) string {
		if tier, ok := tierOf[id]; ok {
			return tier
		}
		return "model config " + id
	}
	// claim says whether a budget link makes its owner the budget's owner (an owner column) and of which
	// kind; link-style references (a provider's or customer's budget_id, a model config's legacy budget_id)
	// sit side by side, as v2.9.2 allows, and claim nothing. Rate limits are shared and claim nothing.
	const (
		claimNone = iota
		claimTeamOrCustomer
		claimKey
		claimModelConfig
	)
	type limitLink struct {
		budget   bool
		id       string
		owner    string // normalized owner, equal for every surface of one owner
		label    string // the owner as config.json names it
		claim    int
		syncing  bool
		fallback bool // a key's own rate limit, which its explicit all-models tier can override
		dropLink func()
	}
	var links []limitLink
	add := func(budget bool, id *string, owner, label string, claim int, syncing bool, drop func()) {
		if id == nil || *id == "" {
			return
		}
		links = append(links, limitLink{budget: budget, id: *id, owner: owner, label: label, claim: claim, syncing: syncing, dropLink: drop})
	}
	claimOfOwner := func(owner string) int {
		switch {
		case strings.HasPrefix(owner, "team "), strings.HasPrefix(owner, "customer "):
			return claimTeamOrCustomer
		case strings.HasPrefix(owner, "tier "):
			return claimKey
		default:
			return claimModelConfig
		}
	}
	for i := range gov.Budgets {
		b := &gov.Budgets[i]
		syncing := budgetSyncs(b)
		owner, label := "", ""
		switch {
		case b.VirtualKeyID != nil:
			owner, label = "tier "+*b.VirtualKeyID+"\x00", fmt.Sprintf("virtual key %q", *b.VirtualKeyID)
		case b.ProviderConfigID != nil:
			owner, label = "tier "+providerConfigTier[*b.ProviderConfigID], fmt.Sprintf("provider config %d", *b.ProviderConfigID)
		case b.ModelConfigID != nil:
			owner, label = modelConfigOwner(*b.ModelConfigID), fmt.Sprintf("model config %q", *b.ModelConfigID)
		case b.TeamID != nil:
			owner, label = "team "+*b.TeamID, fmt.Sprintf("team %q", *b.TeamID)
		case b.CustomerID != nil:
			owner, label = "customer "+*b.CustomerID, fmt.Sprintf("customer %q", *b.CustomerID)
		default:
			continue
		}
		id := b.ID
		add(true, &id, owner, label+" (named on the budget)", claimOfOwner(owner), syncing, func() {
			b.VirtualKeyID, b.ProviderConfigID, b.ModelConfigID, b.TeamID, b.CustomerID = nil, nil, nil, nil, nil
		})
	}
	for i := range gov.VirtualKeys {
		vk := &gov.VirtualKeys[i]
		if plan.skippedVirtualKeys[vk.ID] {
			continue
		}
		syncing := keySyncs(vk)
		keyOwner, keyLabel := "tier "+vk.ID+"\x00", fmt.Sprintf("virtual key %q", vk.ID)
		for j := range vk.Budgets {
			id := vk.Budgets[j].ID
			add(true, &id, keyOwner, keyLabel, claimKey, syncing, func() {
				vk.Budgets = slices.DeleteFunc(vk.Budgets, func(b configstoreTables.TableBudget) bool { return b.ID == id })
			})
		}
		add(false, vk.RateLimitID, keyOwner, keyLabel, claimNone, syncing, func() { vk.RateLimitID = nil })
		if vk.RateLimitID != nil && *vk.RateLimitID != "" {
			links[len(links)-1].fallback = true
		}
		for j := range vk.ProviderConfigs {
			pc := &vk.ProviderConfigs[j]
			pcOwner, pcLabel := "tier "+vk.ID+"\x00"+pc.Provider, fmt.Sprintf("virtual key %q provider %q", vk.ID, pc.Provider)
			for k := range pc.Budgets {
				id := pc.Budgets[k].ID
				add(true, &id, pcOwner, pcLabel, claimKey, syncing, func() {
					pc.Budgets = slices.DeleteFunc(pc.Budgets, func(b configstoreTables.TableBudget) bool { return b.ID == id })
				})
			}
			add(false, pc.RateLimitID, pcOwner, pcLabel, claimNone, syncing, func() { pc.RateLimitID = nil })
		}
	}
	for i := range gov.Teams {
		t := &gov.Teams[i]
		if plan.skippedTeams[t.ID] {
			continue
		}
		syncing := teamSyncs(t)
		owner, label := "team "+t.ID, fmt.Sprintf("team %q", t.ID)
		for j := range t.Budgets {
			id := t.Budgets[j].ID
			add(true, &id, owner, label, claimTeamOrCustomer, syncing, func() {
				t.Budgets = slices.DeleteFunc(t.Budgets, func(b configstoreTables.TableBudget) bool { return b.ID == id })
			})
		}
		add(false, t.RateLimitID, owner, label, claimNone, syncing, func() { t.RateLimitID = nil })
	}
	for i := range gov.Customers {
		c := &gov.Customers[i]
		if plan.skippedCustomers[c.ID] {
			continue
		}
		syncing := customerSyncs(c)
		owner, label := "customer "+c.ID, fmt.Sprintf("customer %q", c.ID)
		for j := range c.Budgets {
			id := c.Budgets[j].ID
			add(true, &id, owner, label, claimTeamOrCustomer, syncing, func() {
				c.Budgets = slices.DeleteFunc(c.Budgets, func(b configstoreTables.TableBudget) bool { return b.ID == id })
			})
		}
		add(true, c.BudgetID, owner, label, claimNone, syncing, func() { c.BudgetID = nil })
		add(false, c.RateLimitID, owner, label, claimNone, syncing, func() { c.RateLimitID = nil })
	}
	for i := range gov.ModelConfigs {
		mc := &gov.ModelConfigs[i]
		syncing := modelConfigSyncs(mc)
		if syncing && len(mc.BudgetIDs) > 0 {
			plan.budgetListsDeclared[mc.ID] = true
		}
		owner, label := modelConfigOwner(mc.ID), fmt.Sprintf("model config %q", mc.ID)
		add(true, mc.BudgetID, owner, label, claimNone, syncing, func() { mc.BudgetID = nil })
		for j := range mc.BudgetIDs {
			id := mc.BudgetIDs[j]
			add(true, &id, owner, label, claimOfOwner(owner), syncing, func() {
				mc.BudgetIDs = slices.DeleteFunc(mc.BudgetIDs, func(b string) bool { return b == id })
			})
		}
		add(false, mc.RateLimitID, owner, label, claimNone, syncing, func() { mc.RateLimitID = nil })
	}
	for i := range gov.Providers {
		p := &gov.Providers[i]
		syncing := providerSyncs(p)
		owner, label := "provider "+p.Name, fmt.Sprintf("provider %q", p.Name)
		add(true, p.BudgetID, owner, label, claimNone, syncing, func() { p.BudgetID = nil })
		add(false, p.RateLimitID, owner, label, claimNone, syncing, func() { p.RateLimitID = nil })
	}

	// A link to a limit that does not exist is dropped; the owner is kept.
	kept := links[:0]
	for _, l := range links {
		survives := rateLimitSurvives
		kind := "rate limit"
		if l.budget {
			survives, kind = budgetSurvives, "budget"
		}
		if survives(l.id) {
			kept = append(kept, l)
			continue
		}
		if l.syncing {
			warn("%s in config.json links %s %q, which no budget or rate limit entry declares; the link is dropped", l.label, kind, l.id)
			l.dropLink()
		}
	}
	links = kept

	// One budget has one owner. When owners of different kinds claim it, a team or customer keeps it, then
	// a key, then a model config, as v2.9.2's writes leave it; the other claims are dropped with one
	// warning. Owners of the same kind are left to the writer, as in v2.9.2.
	claims := map[string][]int{}
	for i, l := range links {
		if l.budget && l.claim != claimNone {
			claims[l.id] = append(claims[l.id], i)
		}
	}
	dropped := map[int]bool{}
	for _, id := range slices.Sorted(maps.Keys(claims)) {
		best, syncing := -1, false
		for _, i := range claims[id] {
			if best < 0 || links[i].claim < links[best].claim {
				best = i
			}
			syncing = syncing || links[i].syncing
		}
		var losers []string
		for _, i := range claims[id] {
			if links[i].claim > links[best].claim && links[i].owner != links[best].owner {
				losers = append(losers, links[i].label)
				dropped[i] = true
			}
		}
		if len(losers) == 0 {
			continue
		}
		if syncing {
			warn("budget %q in config.json is claimed by %s and by %s; a budget has one owner, so %s keeps it and the other link is dropped", id, links[best].label, strings.Join(losers, ", "), links[best].label)
		}
		for _, i := range claims[id] {
			if dropped[i] {
				links[i].dropLink()
			}
		}
	}
	if len(dropped) > 0 {
		kept := links[:0]
		for i, l := range links {
			if !dropped[i] {
				kept = append(kept, l)
			}
		}
		links = kept
	}
	// A model config whose declared budget_ids lost every id is unlinked from the budgets it had, as the
	// file says; the warning names them, so a mistyped id reads as a model config with no budget limit.
	storedBudgetsOf := map[string][]string{}
	for _, b := range stored.Budgets {
		if b.ModelConfigID != nil {
			storedBudgetsOf[*b.ModelConfigID] = append(storedBudgetsOf[*b.ModelConfigID], b.ID)
		}
	}
	for _, mc := range gov.ModelConfigs {
		if plan.budgetListsDeclared[mc.ID] && len(mc.BudgetIDs) == 0 && len(storedBudgetsOf[mc.ID]) > 0 {
			had := slices.Sorted(slices.Values(storedBudgetsOf[mc.ID]))
			warn("model config %q in config.json: none of its budget_ids can be linked; its previous budgets %q are unlinked and it has no budget limit", mc.ID, had)
		}
	}

	// Links are made as v2.9.2 makes them: the writer runs v2.9.2's ownership checks, and drops a link one
	// refuses with a warning where v2.9.2 failed the sync. A key's own rate limit counts only when its
	// explicit all-models tier does not name another one, which is the one enforced.
	overridden := map[string]bool{}
	for _, l := range links {
		if !l.budget && !l.fallback && strings.HasPrefix(l.owner, "tier ") {
			overridden[l.owner] = true
		}
	}
	linked := map[string]bool{}
	for _, l := range links {
		if l.fallback && overridden[l.owner] {
			continue
		}
		linked[fmt.Sprintf("%t\x00%s", l.budget, l.id)] = true
	}

	// Stored owners the sync leaves as they are keep their links: a section the file leaves out, an entry
	// skipped this boot, a key the prune guard protects.
	keepsStored := func(section string, id string, inFile, skipped map[string]bool) bool {
		return !configData.governanceSectionPresent(section) || skipped[id] || (!inFile[id] && section == "virtual_keys" && protected[id])
	}
	idSet := func(n int, id func(int) string) map[string]bool {
		set := map[string]bool{}
		for i := 0; i < n; i++ {
			set[id(i)] = true
		}
		return set
	}
	linkStored := func(budget bool, id *string) {
		if id != nil && *id != "" {
			linked[fmt.Sprintf("%t\x00%s", budget, *id)] = true
		}
	}
	fileTeams := idSet(len(gov.Teams), func(i int) string { return gov.Teams[i].ID })
	for _, t := range stored.Teams {
		if keepsStored("teams", t.ID, fileTeams, plan.skippedTeams) {
			linkStored(false, t.RateLimitID)
		}
	}
	fileCustomers := idSet(len(gov.Customers), func(i int) string { return gov.Customers[i].ID })
	for _, c := range stored.Customers {
		if keepsStored("customers", c.ID, fileCustomers, plan.skippedCustomers) {
			linkStored(false, c.RateLimitID)
			linkStored(true, c.BudgetID)
		}
	}
	fileKeys := idSet(len(gov.VirtualKeys), func(i int) string { return gov.VirtualKeys[i].ID })
	for _, vk := range stored.VirtualKeys {
		if keepsStored("virtual_keys", vk.ID, fileKeys, plan.skippedVirtualKeys) {
			linkStored(false, vk.RateLimitID)
			for _, pc := range vk.ProviderConfigs {
				linkStored(false, pc.RateLimitID)
			}
		}
	}
	fileModelConfigs := idSet(len(gov.ModelConfigs), func(i int) string { return gov.ModelConfigs[i].ID })
	for _, mc := range stored.ModelConfigs {
		if keepsStored("model_configs", mc.ID, fileModelConfigs, plan.skippedModelConfigs) {
			linkStored(true, mc.BudgetID)
			linkStored(false, mc.RateLimitID)
		}
	}
	fileProviderNames := idSet(len(gov.Providers), func(i int) string { return gov.Providers[i].Name })
	for _, p := range stored.Providers {
		if keepsStored("providers", p.Name, fileProviderNames, nil) {
			linkStored(true, p.BudgetID)
			linkStored(false, p.RateLimitID)
		}
	}

	// Source of truth: a declared limit that nothing links has no effect, unless something outside
	// config.json owns it.
	if sourceOfTruth {
		for _, b := range gov.Budgets {
			if !linked[fmt.Sprintf("%t\x00%s", true, b.ID)] && b.BusinessUnitID == nil {
				plan.unlinkedBudgets = append(plan.unlinkedBudgets, b.ID)
			}
		}
		for _, rl := range gov.RateLimits {
			if !linked[fmt.Sprintf("%t\x00%s", false, rl.ID)] {
				plan.unlinkedRateLimits = append(plan.unlinkedRateLimits, rl.ID)
			}
		}
	}
	return plan
}

// virtualKeyTierKeyOK reports whether a model config is one of a key's all-models tiers.
func virtualKeyTierKeyOK(mc configstoreTables.TableModelConfig) bool {
	_, ok := virtualKeyTierKey(mc)
	return ok
}

// declaredGovernanceLimits lists the budgets and rate limits config.json declares, top level or inline on
// an owner: the ones that survive a source-of-truth boot.
func declaredGovernanceLimits(gov *configstore.GovernanceConfig) (budgets, rateLimits map[string]bool) {
	budgets, rateLimits = map[string]bool{}, map[string]bool{}
	if gov == nil {
		return budgets, rateLimits
	}
	for _, b := range gov.Budgets {
		budgets[b.ID] = true
	}
	for _, rl := range gov.RateLimits {
		rateLimits[rl.ID] = true
	}
	markInlineGovernanceLimits(gov, budgets, rateLimits)
	for _, mc := range gov.ModelConfigs {
		for _, b := range mc.Budgets {
			budgets[b.ID] = true
		}
		if mc.RateLimit != nil && mc.RateLimit.ID != "" {
			rateLimits[mc.RateLimit.ID] = true
		}
	}
	return budgets, rateLimits
}

// planGovernanceOwnerDeletes decides, under source of truth, which stored keys, model configs, teams,
// customers, pricing overrides and provider links the file dropped, and returns the step that deletes
// them at the start of the sync's transaction, before any write, so a replacement can take a name, value
// or id they held. Each owner's surviving budgets and rate limits are detached first, so the delete's
// cascade does not take their spend. It also returns the stored model configs that go with a deleted
// key, which the diff must treat as new.
func planGovernanceOwnerDeletes(configData *ConfigData, stored *configstore.GovernanceConfig, plan governanceFilePlan, protected map[string]bool) (func(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB) error, map[string]bool) {
	cascaded := map[string]bool{}
	if !configData.isConfigJSONSourceOfTruth() || stored == nil || configData.Governance == nil {
		return func(context.Context, configstore.ConfigStore, *gorm.DB) error { return nil }, cascaded
	}
	gov := configData.Governance
	keepBudgets, keepRateLimits := declaredGovernanceLimits(gov)
	maps.Copy(keepBudgets, plan.keepBudgets)
	maps.Copy(keepRateLimits, plan.keepRateLimits)

	var deleteKeys, deleteModelConfigs, deleteTeams, deleteCustomers, deletePricing, clearProviders []string
	held := map[string]bool{} // owner ("key:<id>", "mc:<id>", "team:<id>", "customer:<id>") being deleted
	if configData.governanceSectionPresent("virtual_keys") {
		for _, vkID := range virtualKeyPruneCandidates(stored.VirtualKeys, configData) {
			if protected[vkID] || plan.skippedVirtualKeys[vkID] {
				continue
			}
			deleteKeys = append(deleteKeys, vkID)
			held["key:"+vkID] = true
		}
	}
	for _, mc := range stored.ModelConfigs {
		if mc.Scope == configstoreTables.ModelConfigScopeVirtualKey && mc.ScopeID != nil && held["key:"+*mc.ScopeID] {
			cascaded[mc.ID] = true
			held["mc:"+mc.ID] = true
		}
	}
	if configData.governanceSectionPresent("model_configs") {
		keep := maps.Clone(plan.skippedModelConfigs)
		// The rows the merge compares against: a model config deleted with its key is not among them.
		storedModelConfigIDs := map[string]bool{}
		for _, mc := range stored.ModelConfigs {
			if !cascaded[mc.ID] {
				storedModelConfigIDs[mc.ID] = true
			}
		}
		for _, row := range gov.ModelConfigs {
			keep[row.ID] = true
			// A declared tier updates the stored tier of its shape, as the merge does: only when no stored
			// row it compares against has the declared id, since the merge matches by id first.
			if j, adopted := virtualKeyTierIndex(stored.ModelConfigs, row); adopted && !storedModelConfigIDs[row.ID] {
				keep[stored.ModelConfigs[j].ID] = true
			}
		}
		tierOfProviderConfig := map[uint]string{}
		for _, vk := range stored.VirtualKeys {
			for _, pc := range vk.ProviderConfigs {
				tierOfProviderConfig[pc.ID] = vk.ID + "\x00" + pc.Provider
			}
		}
		allProtected := maps.Clone(protected)
		maps.Copy(allProtected, plan.skippedVirtualKeys)
		keyLimits := virtualKeyLimitModelConfigs(stored, configData, allProtected, tierOfProviderConfig, true)
		for _, mc := range stored.ModelConfigs {
			if mc.ID == "" || keep[mc.ID] || cascaded[mc.ID] || !fileManagedModelConfigScope(mc.Scope) || keyLimits[mc.ID] {
				continue
			}
			deleteModelConfigs = append(deleteModelConfigs, mc.ID)
			held["mc:"+mc.ID] = true
		}
	}
	if configData.governanceSectionPresent("teams") {
		for _, t := range stored.Teams {
			if !plan.survivingTeams[t.ID] {
				deleteTeams = append(deleteTeams, t.ID)
				held["team:"+t.ID] = true
			}
		}
	}
	if configData.governanceSectionPresent("customers") {
		for _, c := range stored.Customers {
			if !plan.survivingCustomers[c.ID] {
				deleteCustomers = append(deleteCustomers, c.ID)
				held["customer:"+c.ID] = true
			}
		}
	}
	if configData.governanceSectionPresent("pricing_overrides") {
		keep := map[string]bool{}
		for _, row := range gov.PricingOverrides {
			keep[row.ID] = true
		}
		for _, existing := range stored.PricingOverrides {
			if existing.ID != "" && !keep[existing.ID] {
				deletePricing = append(deletePricing, existing.ID)
			}
		}
	}
	if configData.governanceSectionPresent("providers") {
		keep := map[string]bool{}
		for _, row := range gov.Providers {
			keep[row.Name] = true
		}
		for _, existing := range stored.Providers {
			if existing.Name != "" && !keep[existing.Name] {
				clearProviders = append(clearProviders, existing.Name)
			}
		}
	}

	// A rate limit an owner that stays still links survives too, declared or not.
	survivingLink := func(id *string) {
		if id != nil {
			keepRateLimits[*id] = true
		}
	}
	for _, vk := range stored.VirtualKeys {
		if held["key:"+vk.ID] {
			continue
		}
		survivingLink(vk.RateLimitID)
		for _, pc := range vk.ProviderConfigs {
			survivingLink(pc.RateLimitID)
		}
	}
	for _, mc := range stored.ModelConfigs {
		if !held["mc:"+mc.ID] {
			survivingLink(mc.RateLimitID)
		}
	}
	for _, t := range stored.Teams {
		if !held["team:"+t.ID] {
			survivingLink(t.RateLimitID)
		}
	}
	for _, c := range stored.Customers {
		if !held["customer:"+c.ID] {
			survivingLink(c.RateLimitID)
		}
	}
	for _, p := range stored.Providers {
		survivingLink(p.RateLimitID)
	}
	// A budget a provider that stays still names survives too, so deleting another owner of it does not
	// take it: the provider's link would otherwise block the delete.
	clearedProvider := map[string]bool{}
	for _, name := range clearProviders {
		clearedProvider[name] = true
	}
	for _, p := range stored.Providers {
		if !clearedProvider[p.Name] && p.BudgetID != nil {
			keepBudgets[*p.BudgetID] = true
		}
	}
	for _, p := range gov.Providers {
		if p.BudgetID != nil {
			keepBudgets[*p.BudgetID] = true
		}
	}

	// The limits those owners hold that survive the boot: detached before the deletes.
	providerConfigKey := map[uint]string{}
	for _, vk := range stored.VirtualKeys {
		for _, pc := range vk.ProviderConfigs {
			providerConfigKey[pc.ID] = vk.ID
		}
		if held["key:"+vk.ID] {
			if vk.RateLimitID != nil && keepRateLimits[*vk.RateLimitID] {
				held["rl:"+*vk.RateLimitID] = true
			}
			for _, pc := range vk.ProviderConfigs {
				if pc.RateLimitID != nil && keepRateLimits[*pc.RateLimitID] {
					held["rl:"+*pc.RateLimitID] = true
				}
			}
		}
	}
	for _, mc := range stored.ModelConfigs {
		if !held["mc:"+mc.ID] {
			continue
		}
		if mc.RateLimitID != nil && keepRateLimits[*mc.RateLimitID] {
			held["rl:"+*mc.RateLimitID] = true
		}
		if mc.BudgetID != nil && keepBudgets[*mc.BudgetID] {
			held["b:"+*mc.BudgetID] = true
		}
	}
	for _, t := range stored.Teams {
		if held["team:"+t.ID] && t.RateLimitID != nil && keepRateLimits[*t.RateLimitID] {
			held["rl:"+*t.RateLimitID] = true
		}
	}
	for _, c := range stored.Customers {
		if held["customer:"+c.ID] && c.RateLimitID != nil && keepRateLimits[*c.RateLimitID] {
			held["rl:"+*c.RateLimitID] = true
		}
	}
	for _, b := range stored.Budgets {
		if !keepBudgets[b.ID] {
			continue
		}
		onDeleted := (b.VirtualKeyID != nil && held["key:"+*b.VirtualKeyID]) ||
			(b.ProviderConfigID != nil && held["key:"+providerConfigKey[*b.ProviderConfigID]]) ||
			(b.ModelConfigID != nil && held["mc:"+*b.ModelConfigID]) ||
			(b.TeamID != nil && held["team:"+*b.TeamID]) ||
			(b.CustomerID != nil && held["customer:"+*b.CustomerID])
		if onDeleted {
			held["b:"+b.ID] = true
		}
	}
	var heldModelConfigs, heldTeams, heldCustomers []string
	for k := range held {
		switch {
		case strings.HasPrefix(k, "mc:"):
			heldModelConfigs = append(heldModelConfigs, strings.TrimPrefix(k, "mc:"))
		case strings.HasPrefix(k, "team:"):
			heldTeams = append(heldTeams, strings.TrimPrefix(k, "team:"))
		case strings.HasPrefix(k, "customer:"):
			heldCustomers = append(heldCustomers, strings.TrimPrefix(k, "customer:"))
		}
	}
	var rescueBudgets, rescueRateLimits []string
	for k := range held {
		switch {
		case strings.HasPrefix(k, "b:"):
			rescueBudgets = append(rescueBudgets, strings.TrimPrefix(k, "b:"))
		case strings.HasPrefix(k, "rl:"):
			rescueRateLimits = append(rescueRateLimits, strings.TrimPrefix(k, "rl:"))
		}
	}
	slices.Sort(rescueBudgets)
	slices.Sort(rescueRateLimits)

	return func(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB) error {
		if err := store.DetachBudgets(ctx, rescueBudgets, heldModelConfigs, tx); err != nil {
			return fmt.Errorf("failed to detach budgets from owners config.json dropped: %w", err)
		}
		for _, owner := range []struct {
			model any
			ids   []string
		}{
			{&configstoreTables.TableVirtualKey{}, deleteKeys},
			{&configstoreTables.TableVirtualKeyProviderConfig{}, deleteKeys},
			{&configstoreTables.TableModelConfig{}, heldModelConfigs},
			{&configstoreTables.TableTeam{}, heldTeams},
			{&configstoreTables.TableCustomer{}, heldCustomers},
		} {
			if err := store.DetachRateLimits(ctx, rescueRateLimits, owner.model, owner.ids, tx); err != nil {
				return fmt.Errorf("failed to detach rate limits from owners config.json dropped: %w", err)
			}
		}
		for _, vkID := range deleteKeys {
			if err := store.DeleteVirtualKey(ctx, vkID, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return fmt.Errorf("failed to delete virtual key %s: %w", vkID, err)
			}
		}
		for _, id := range deleteModelConfigs {
			if err := store.DeleteModelConfig(ctx, id, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return fmt.Errorf("failed to delete model config %s: %w", id, err)
			}
		}
		for _, id := range deleteTeams {
			if err := store.DeleteTeam(ctx, id, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return fmt.Errorf("failed to delete team %s: %w", id, err)
			}
		}
		for _, id := range deleteCustomers {
			if err := store.DeleteCustomer(ctx, id, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return fmt.Errorf("failed to delete customer %s: %w", id, err)
			}
		}
		for _, id := range deletePricing {
			if err := store.DeletePricingOverride(ctx, id, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return fmt.Errorf("failed to delete pricing override %s: %w", id, err)
			}
		}
		for _, name := range clearProviders {
			if err := store.ClearProviderGovernance(ctx, name, tx); err != nil {
				return fmt.Errorf("failed to clear provider governance mapping for %s: %w", name, err)
			}
		}
		return nil
	}, cascaded
}

// applyFileBudgetOwners gives every budget declared at the top level of a source-of-truth file exactly the
// owner the file states, or none: the writes only add owners, and UpdateBudget keeps a stored model
// config, so a budget moved or unlinked in the file would otherwise keep its old owner. Budgets a key or
// provider config holds are on its tier, which the tier writer sets.
func applyFileBudgetOwners(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, gov *configstore.GovernanceConfig, plan governanceFilePlan) error {
	onTier := map[string]bool{}
	for _, vk := range gov.VirtualKeys {
		if plan.skippedVirtualKeys[vk.ID] {
			continue
		}
		for _, b := range vk.Budgets {
			onTier[b.ID] = true
		}
		for _, pc := range vk.ProviderConfigs {
			for _, b := range pc.Budgets {
				onTier[b.ID] = true
			}
		}
	}
	// A model config's budget_ids owns the row, the last one listing it as in v2.9.2's write order.
	linkedBy := map[string]*configstoreTables.TableBudget{}
	// Budgets listed by a model config edit the writer skipped stay as stored, and so do budgets whose
	// stored owner is skipped. A budget a model config names in its legacy budget_id keeps its stored
	// owner too: v2.9.2's update keeps the stored model_config_id, which upgrades set from that column.
	leaveAlone := maps.Clone(plan.storedOwnerKept)
	for _, mc := range gov.ModelConfigs {
		mcID := mc.ID
		skipped := plan.refusedBudgetLinks["skipped model config\x00"+mcID]
		for _, id := range mc.BudgetIDs {
			if skipped {
				leaveAlone[id] = true
				continue
			}
			if !plan.refusedBudgetLinks["model config\x00"+mcID+"\x00"+id] {
				linkedBy[id] = &configstoreTables.TableBudget{ModelConfigID: &mcID}
			}
		}
	}
	for _, c := range gov.Customers {
		if c.BudgetID != nil && linkedBy[*c.BudgetID] == nil && !plan.skippedCustomers[c.ID] && !plan.refusedBudgetLinks["customer\x00"+c.ID+"\x00"+*c.BudgetID] {
			cID := c.ID
			linkedBy[*c.BudgetID] = &configstoreTables.TableBudget{CustomerID: &cID}
		}
	}
	for _, b := range gov.Budgets {
		if onTier[b.ID] || b.VirtualKeyID != nil || b.ProviderConfigID != nil {
			continue
		}
		var owner *configstoreTables.TableBudget
		switch {
		case b.TeamID != nil:
			owner = &configstoreTables.TableBudget{TeamID: b.TeamID}
		case b.CustomerID != nil:
			owner = &configstoreTables.TableBudget{CustomerID: b.CustomerID}
		case b.ModelConfigID != nil:
			owner = &configstoreTables.TableBudget{ModelConfigID: b.ModelConfigID}
		default:
			owner = linkedBy[b.ID]
			if owner == nil && leaveAlone[b.ID] {
				continue
			}
		}
		if err := store.SetBudgetOwner(ctx, b.ID, owner, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
			return fmt.Errorf("failed to set the owner of budget %s: %w", b.ID, err)
		}
	}
	return nil
}

// planComplexityAnalyzerConfigUpdate applies config.json complexity analyzer
// reconciliation rules and returns the next singleton config when it should be
// persisted. Store writes happen in updateGovernanceConfigInStore with the rest
// of the planned governance updates.
//
// In split mode, unchanged section hashes preserve runtime UI/API edits. When a
// section changes in config.json, tier boundaries are replaced and keyword lists
// are merged additively with the stored runtime lists.
func planComplexityAnalyzerConfigUpdate(config *Config, configData *ConfigData) *configstore.ComplexityAnalyzerConfig {
	if config == nil || configData == nil || configData.Governance == nil || configData.Governance.ComplexityAnalyzerConfig == nil {
		return nil
	}
	if config.GovernanceConfig == nil {
		config.GovernanceConfig = &configstore.GovernanceConfig{}
	}

	fileConfig, fileAsWritten, fileHashes, ok := complexityAnalyzerConfigFromFile("complexity analyzer config", configData.Governance.ComplexityAnalyzerConfig)
	if !ok {
		return nil
	}
	current := config.GovernanceConfig.ComplexityAnalyzerConfig
	if configData.isConfigJSONSourceOfTruth() {
		if current != nil && reflect.DeepEqual(current, fileConfig) {
			return nil
		}
		return fileConfig
	}
	if current != nil && current.ConfigHashes.Equal(fileHashes) {
		logger.Debug("complexity analyzer config section hashes match, keeping DB config")
		return nil
	}

	merged, err := mergeComplexityAnalyzerConfigFromFile(current, fileAsWritten)
	if err != nil {
		logger.Warn("failed to merge complexity analyzer config from config file: %v", err)
		return nil
	}
	if current != nil && reflect.DeepEqual(current, merged) {
		return nil
	}
	return merged
}

// complexityAnalyzerConfigFromFile validates a file-backed analyzer config (label
// names it in logs) and returns the normalized config (what source-of-truth mode persists), the file as
// written (what the split-mode merge reads), and the canonical section hashes used
// to detect whether config.json changed. Hashes and the merge take presence from
// the file as written: GenerateComplexityAnalyzerConfigHashes and
// MergeComplexityAnalyzerConfigByHashes treat an omitted classifier, decision or
// semantic section as "no opinion", and normalizing first would hand them a default
// classifier, hash it, and then apply it over the one chosen in the dashboard.
func complexityAnalyzerConfigFromFile(label string, raw *configstore.ComplexityAnalyzerConfig) (normalized, asWritten *configstore.ComplexityAnalyzerConfig, hashes configstore.ComplexityAnalyzerConfigHashes, ok bool) {
	fileConfig, err := complexity.ValidateAndNormalize(raw)
	if err != nil {
		logger.Error("invalid %s in config file: %v", label, err)
		return nil, nil, configstore.ComplexityAnalyzerConfigHashes{}, false
	}
	fileHashes, err := configstore.GenerateComplexityAnalyzerConfigHashes(raw)
	if err != nil {
		logger.Warn("failed to generate %s hashes: %v", label, err)
		return nil, nil, configstore.ComplexityAnalyzerConfigHashes{}, false
	}
	fileConfig.ConfigHashes = fileHashes
	fileCopy := *raw
	fileCopy.ConfigHashes = fileHashes
	return fileConfig, &fileCopy, fileHashes, true
}

// mergeComplexityAnalyzerConfigFromFile uses defaults as the first split-mode
// base so config.json seeds do not erase built-in keyword coverage.
func mergeComplexityAnalyzerConfigFromFile(current, fileConfig *configstore.ComplexityAnalyzerConfig) (*configstore.ComplexityAnalyzerConfig, error) {
	base := current
	if base == nil {
		defaults := complexity.DefaultAnalyzerConfig()
		base = &defaults
	}
	return configstore.MergeComplexityAnalyzerConfigByHashes(base, fileConfig)
}

// VirtualKeyPruneGuard reports which of the candidate virtual keys must survive
// config.json reconciliation even though the file no longer lists them. Enterprise
// registers one so keys attached to a user who holds an access profile are never
// pruned - those keys are materialised from the access profile, not authored in
// config.json, and deleting them revokes live access. It takes the store because it
// runs inside LoadConfig, before any wrapper around the store exists. Nil in OSS
// (nothing to guard).
type VirtualKeyPruneGuard func(ctx context.Context, store configstore.ConfigStore, virtualKeyIDs []string) (map[string]bool, error)

var (
	virtualKeyPruneGuardMu sync.RWMutex
	virtualKeyPruneGuard   VirtualKeyPruneGuard
)

// RegisterVirtualKeyPruneGuard installs the guard consulted by
// pruneGovernanceConfigToFile before deleting virtual keys. Must be called before
// LoadConfig.
func RegisterVirtualKeyPruneGuard(fn VirtualKeyPruneGuard) {
	virtualKeyPruneGuardMu.Lock()
	virtualKeyPruneGuard = fn
	virtualKeyPruneGuardMu.Unlock()
}

// GovernanceLimitPruneGuard reports which of the candidate budgets and rate limits must survive the
// source_of_truth config.json prune although governance.budgets and governance.rate_limits do not
// declare them: rows another owner holds, such as the enterprise build's access profiles, which their
// own section of config.json governs. Any error keeps every candidate for this boot.
type GovernanceLimitPruneGuard func(ctx context.Context, store configstore.ConfigStore, budgetIDs, rateLimitIDs []string) (budgets, rateLimits map[string]bool, err error)

var (
	governanceLimitPruneGuardMu sync.RWMutex
	governanceLimitPruneGuard   GovernanceLimitPruneGuard
)

// RegisterGovernanceLimitPruneGuard installs the guard consulted by pruneGovernanceConfigToFile
// before deleting budgets and rate limits. Must be called before LoadConfig. Passing nil clears it.
func RegisterGovernanceLimitPruneGuard(fn GovernanceLimitPruneGuard) {
	governanceLimitPruneGuardMu.Lock()
	governanceLimitPruneGuard = fn
	governanceLimitPruneGuardMu.Unlock()
}

// ConfigStoreReadyHook runs once LoadConfig has opened the config store, before anything from
// config.json is written to it. Enterprise registers one to install the governance plugin's legacy
// limit guard against this store, so the governance reconcile below can already tell which teams and
// customers an access profile governs; the enterprise store wrapper does not exist yet at this point.
// Nil in OSS.
type ConfigStoreReadyHook func(ctx context.Context, store configstore.ConfigStore)

var (
	configStoreReadyHookMu sync.RWMutex
	configStoreReadyHook   ConfigStoreReadyHook
)

// RegisterConfigStoreReadyHook installs the hook LoadConfig calls once its config store is open.
// Must be called before LoadConfig. Passing nil clears it.
func RegisterConfigStoreReadyHook(fn ConfigStoreReadyHook) {
	configStoreReadyHookMu.Lock()
	configStoreReadyHook = fn
	configStoreReadyHookMu.Unlock()
}

// runConfigStoreReadyHook calls the registered hook with the store LoadConfig just opened.
func runConfigStoreReadyHook(ctx context.Context, store configstore.ConfigStore) {
	configStoreReadyHookMu.RLock()
	hook := configStoreReadyHook
	configStoreReadyHookMu.RUnlock()
	if hook == nil || store == nil {
		return
	}
	hook(ctx, store)
}

// resolveProtectedVirtualKeys asks the registered guard which of the virtual keys
// missing from config.json must be kept. Resolved before the prune transaction
// opens, since the guard reads through the store's own connection. A guard error
// protects every candidate: deleting keys we cannot classify is unrecoverable,
// while keeping a stale key is fixed by the next reload.
func resolveProtectedVirtualKeys(ctx context.Context, store configstore.ConfigStore, candidates []string) map[string]bool {
	virtualKeyPruneGuardMu.RLock()
	guard := virtualKeyPruneGuard
	virtualKeyPruneGuardMu.RUnlock()
	if guard == nil || len(candidates) == 0 {
		return nil
	}
	protected, err := guard(ctx, store, candidates)
	if err != nil {
		logger.Error("failed to resolve protected virtual keys, skipping virtual key pruning: %v", err)
		protected = make(map[string]bool, len(candidates))
		for _, vkID := range candidates {
			protected[vkID] = true
		}
	}
	return protected
}

// virtualKeyPruneCandidates lists the in-memory virtual keys config.json no longer
// declares - the rows the prune would delete before the guard has its say. Nil when
// the file declares no virtual_keys section at all, since nothing is pruned then.
func virtualKeyPruneCandidates(existing []configstoreTables.TableVirtualKey, configData *ConfigData) []string {
	if !configData.governanceSectionPresent("virtual_keys") {
		return nil
	}
	keep := make(map[string]bool, len(configData.Governance.VirtualKeys))
	for _, vk := range configData.Governance.VirtualKeys {
		keep[vk.ID] = true
	}
	candidates := make([]string, 0, len(existing))
	for _, vk := range existing {
		if vk.ID != "" && !keep[vk.ID] {
			candidates = append(candidates, vk.ID)
		}
	}
	return candidates
}

// fileManagedModelConfigScope reports whether config.json can declare a model config of this scope -
// "global" and "virtual_key" - which is what makes a stored row of that scope the file's to prune. A
// row of any other scope belongs to whatever registered the scope, such as the enterprise build's
// per-model limits for an access profile, and is pruned with its owner instead.
func fileManagedModelConfigScope(scope string) bool {
	return scope == "" || scope == configstoreTables.ModelConfigScopeGlobal || scope == configstoreTables.ModelConfigScopeVirtualKey
}

// remapModelConfigBudgetRefs repoints budgets naming a declared model config at the row adopted in
// its place.
func remapModelConfigBudgetRefs(declaredID, adoptedID string, sets ...[]configstoreTables.TableBudget) {
	if declaredID == adoptedID {
		return
	}
	for _, set := range sets {
		for i := range set {
			if set[i].ModelConfigID != nil && *set[i].ModelConfigID == declaredID {
				set[i].ModelConfigID = &adoptedID
			}
		}
	}
}

// fileGovernanceDeclarations are the rows config.json declares. Read from the file, not from the
// change sets: a row whose hash matches is in neither, and is still declared.
type fileGovernanceDeclarations struct {
	modelConfigIDs map[string]bool
	rateLimitIDs   map[string]bool
	tiers          map[string]*configstoreTables.TableModelConfig
}

func declarationsInFile(governance *configstore.GovernanceConfig) fileGovernanceDeclarations {
	d := fileGovernanceDeclarations{
		modelConfigIDs: map[string]bool{},
		rateLimitIDs:   map[string]bool{},
		tiers:          map[string]*configstoreTables.TableModelConfig{},
	}
	if governance == nil {
		return d
	}
	for i := range governance.ModelConfigs {
		mc := governance.ModelConfigs[i]
		d.modelConfigIDs[mc.ID] = true
		if key, ok := virtualKeyTierKey(mc); ok {
			declared := mc
			d.tiers[key] = &declared
		}
	}
	for _, rl := range governance.RateLimits {
		d.rateLimitIDs[rl.ID] = true
	}
	return d
}

// virtualKeyTierKey identifies the tier a model config is, when it is one of a key's all-models rows.
func virtualKeyTierKey(mc configstoreTables.TableModelConfig) (string, bool) {
	if mc.Scope != configstoreTables.ModelConfigScopeVirtualKey ||
		mc.ModelName != configstoreTables.ModelConfigAllModels || mc.ScopeID == nil {
		return "", false
	}
	provider := ""
	if mc.Provider != nil {
		provider = *mc.Provider
	}
	return *mc.ScopeID + "\x00" + provider, true
}

// declaredTier is the file's declaration of one tier, or nil when it declares none.
func declaredTier(tiers map[string]*configstoreTables.TableModelConfig, vkID string, provider *string) *configstoreTables.TableModelConfig {
	name := ""
	if provider != nil {
		name = *provider
	}
	return tiers[vkID+"\x00"+name]
}

// virtualKeyTierIndex finds the stored all-models tier idx_model_scope_provider would collide with.
func virtualKeyTierIndex(stored []configstoreTables.TableModelConfig, declared configstoreTables.TableModelConfig) (int, bool) {
	if declared.Scope != configstoreTables.ModelConfigScopeVirtualKey ||
		declared.ModelName != configstoreTables.ModelConfigAllModels || declared.ScopeID == nil {
		return 0, false
	}
	for i, mc := range stored {
		if mc.Scope != declared.Scope || mc.ModelName != declared.ModelName ||
			mc.ScopeID == nil || *mc.ScopeID != *declared.ScopeID {
			continue
		}
		if (mc.Provider == nil) != (declared.Provider == nil) {
			continue
		}
		if mc.Provider != nil && *mc.Provider != *declared.Provider {
			continue
		}
		return i, true
	}
	return 0, false
}

// providerConfigTiers maps each stored provider config id to the tier it belongs to, read through the
// sync's transaction so provider configs it created are included. The second result is false when the
// mapping is unknown, which must not be read as "nothing is declared".
func providerConfigTiers(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB) (map[uint]string, bool, error) {
	tiers := map[uint]string{}
	if store == nil {
		return tiers, false, nil
	}
	// A failed read inside the transaction aborts it on Postgres, so it is returned for the sync to retry.
	stored, err := store.GetGovernanceConfig(ctx, tx)
	if err != nil {
		return nil, false, fmt.Errorf("failed to read provider configs: %w", err)
	}
	if stored == nil {
		return tiers, true, nil
	}
	for _, vk := range stored.VirtualKeys {
		for _, pc := range vk.ProviderConfigs {
			tiers[pc.ID] = vk.ID + "\x00" + pc.Provider
		}
	}
	return tiers, true, nil
}

// virtualKeyLimitModelConfigs names the tiers holding limits config.json declares, which the prune keeps.
func virtualKeyLimitModelConfigs(existing *configstore.GovernanceConfig, configData *ConfigData, protected map[string]bool, tierOfProviderConfig map[uint]string, tiersKnown bool) map[string]bool {
	kept := map[string]bool{}
	if existing == nil || configData == nil || configData.Governance == nil {
		return kept
	}
	// An omitted section is no statement about a key's limits, and only virtual_keys and budgets carry
	// those declarations, so without both the tiers are not the file's to drop.
	fileSpeaksForLimits := configData.governanceSectionPresent("virtual_keys") &&
		configData.governanceSectionPresent("budgets") && tiersKnown
	declared := map[string]bool{}
	for _, vk := range configData.Governance.VirtualKeys {
		if vk.ID == "" {
			continue
		}
		if len(vk.Budgets) > 0 || vk.RateLimitID != nil {
			declared[vk.ID+"\x00"] = true
		}
		for _, pc := range vk.ProviderConfigs {
			if len(pc.Budgets) > 0 || pc.RateLimitID != nil {
				declared[vk.ID+"\x00"+pc.Provider] = true
			}
		}
	}
	declaredByID := map[string]bool{}
	for _, budget := range configData.Governance.Budgets {
		switch {
		case budget.ModelConfigID != nil:
			// The file names the row itself, which keeps it whatever the key says.
			declaredByID[*budget.ModelConfigID] = true
		case budget.VirtualKeyID != nil:
			declared[*budget.VirtualKeyID+"\x00"] = true
		case budget.ProviderConfigID != nil:
			if tier, found := tierOfProviderConfig[*budget.ProviderConfigID]; found {
				declared[tier] = true
			}
		}
	}
	for _, mc := range existing.ModelConfigs {
		if mc.ID == "" || mc.Scope != configstoreTables.ModelConfigScopeVirtualKey ||
			mc.ModelName != configstoreTables.ModelConfigAllModels || mc.ScopeID == nil {
			continue
		}
		// A guarded key keeps its tiers.
		if !fileSpeaksForLimits || protected[*mc.ScopeID] {
			kept[mc.ID] = true
			continue
		}
		provider := ""
		if mc.Provider != nil {
			provider = *mc.Provider
		}
		if declaredByID[mc.ID] || declared[*mc.ScopeID+"\x00"+provider] {
			kept[mc.ID] = true
		}
	}
	return kept
}

// governanceLimitsToKeep names the budgets and rate limits config.json no longer declares that the
// prune must still keep, because something the file does not govern through governance.budgets or
// governance.rate_limits owns them:
//
//   - a model config of a scope the file does not manage (fileManagedModelConfigScope), which is kept
//     itself, so the budgets and rate limit it owns stay with it
//   - a row declared inline on a team, customer, virtual key or provider config in the file
//     (markInlineGovernanceLimits)
//   - whatever the registered GovernanceLimitPruneGuard claims, such as an access profile's rows
//
// Resolved before the prune transaction opens, since the guard reads through the store's own
// connection. A guard error keeps every candidate this boot: the rows are left for the next boot to
// prune rather than deleted while something may still use them.
func governanceLimitsToKeep(ctx context.Context, store configstore.ConfigStore, existing *configstore.GovernanceConfig, configData *ConfigData, protected map[string]bool, tierOfProviderConfig map[uint]string, tiersKnown bool) (budgets, rateLimits map[string]bool) {
	budgets, rateLimits = map[string]bool{}, map[string]bool{}
	ownedByKeptModelConfig := virtualKeyLimitModelConfigs(existing, configData, protected, tierOfProviderConfig, tiersKnown)
	for _, mc := range existing.ModelConfigs {
		if fileManagedModelConfigScope(mc.Scope) && !ownedByKeptModelConfig[mc.ID] {
			continue
		}
		ownedByKeptModelConfig[mc.ID] = true
		if mc.BudgetID != nil {
			budgets[*mc.BudgetID] = true
		}
		if mc.RateLimitID != nil {
			rateLimits[*mc.RateLimitID] = true
		}
	}
	markInlineGovernanceLimits(configData.Governance, budgets, rateLimits)

	var budgetCandidates, rateLimitCandidates []string
	if configData.governanceSectionPresent("budgets") {
		declared := make(map[string]bool, len(configData.Governance.Budgets))
		for _, budget := range configData.Governance.Budgets {
			declared[budget.ID] = true
		}
		for _, budget := range existing.Budgets {
			if budget.ModelConfigID != nil && ownedByKeptModelConfig[*budget.ModelConfigID] {
				budgets[budget.ID] = true
			}
			if budget.ID != "" && !declared[budget.ID] && !budgets[budget.ID] {
				budgetCandidates = append(budgetCandidates, budget.ID)
			}
		}
	}
	if configData.governanceSectionPresent("rate_limits") {
		declared := make(map[string]bool, len(configData.Governance.RateLimits))
		for _, rateLimit := range configData.Governance.RateLimits {
			declared[rateLimit.ID] = true
		}
		for _, rateLimit := range existing.RateLimits {
			if rateLimit.ID != "" && !declared[rateLimit.ID] && !rateLimits[rateLimit.ID] {
				rateLimitCandidates = append(rateLimitCandidates, rateLimit.ID)
			}
		}
	}

	governanceLimitPruneGuardMu.RLock()
	guard := governanceLimitPruneGuard
	governanceLimitPruneGuardMu.RUnlock()
	if guard == nil || (len(budgetCandidates) == 0 && len(rateLimitCandidates) == 0) {
		return budgets, rateLimits
	}
	guardedBudgets, guardedRateLimits, err := guard(ctx, store, budgetCandidates, rateLimitCandidates)
	if err != nil {
		logger.Error("failed to resolve which budgets and rate limits are owned outside config.json, skipping their pruning this boot: %v", err)
		guardedBudgets, guardedRateLimits = map[string]bool{}, map[string]bool{}
		for _, id := range budgetCandidates {
			guardedBudgets[id] = true
		}
		for _, id := range rateLimitCandidates {
			guardedRateLimits[id] = true
		}
	}
	maps.Copy(budgets, guardedBudgets)
	maps.Copy(rateLimits, guardedRateLimits)
	return budgets, rateLimits
}

// markInlineGovernanceLimits adds to budgets and rateLimits the ids config.json declares inline on its
// teams, customers, virtual keys and their provider configs. Their owner's save writes those rows, and
// they are never listed under governance.budgets or governance.rate_limits, so a prune keyed on those
// sections alone deletes them, leaving the owner unfunded on every other boot.
func markInlineGovernanceLimits(governance *configstore.GovernanceConfig, budgets, rateLimits map[string]bool) {
	if governance == nil {
		return
	}
	markBudgets := func(rows []configstoreTables.TableBudget) {
		for _, budget := range rows {
			if budget.ID != "" {
				budgets[budget.ID] = true
			}
		}
	}
	markRateLimit := func(rateLimit *configstoreTables.TableRateLimit) {
		if rateLimit != nil && rateLimit.ID != "" {
			rateLimits[rateLimit.ID] = true
		}
	}
	for _, team := range governance.Teams {
		markBudgets(team.Budgets)
		markRateLimit(team.RateLimit)
	}
	for _, customer := range governance.Customers {
		markBudgets(customer.Budgets)
		markRateLimit(customer.RateLimit)
	}
	for _, vk := range governance.VirtualKeys {
		markBudgets(vk.Budgets)
		markRateLimit(vk.RateLimit)
		for _, pc := range vk.ProviderConfigs {
			markBudgets(pc.Budgets)
			markRateLimit(pc.RateLimit)
		}
	}
}

// routingRulePruneCandidates returns the IDs of stored routing rules a present config.json
// section no longer declares. Mirrors virtualKeyPruneCandidates, but carries the
// source-of-truth check itself because it is called from the merge path rather than from
// pruneGovernanceConfigToFile, which is already gated.
//
// Routing rules are the only governance collection with a cross-row invariant: one rule per
// (scope, scope_id, priority). Rule IDs usually encode the model, so swapping a model mints a
// new ID that reuses the priority the old row is vacating. Pruning them in
// pruneGovernanceConfigToFile would delete in a later transaction, after the inserts have
// already collided with the rows being removed - so these are deleted in the sync transaction
// instead. The prune condition is unchanged: split keeps DB-only rows, only ordering differs.
func routingRulePruneCandidates(existing []configstoreTables.TableRoutingRule, configData *ConfigData) []string {
	if !configData.isConfigJSONSourceOfTruth() || !configData.governanceSectionPresent("routing_rules") {
		return nil
	}
	keep := make(map[string]bool, len(configData.Governance.RoutingRules))
	for _, rule := range configData.Governance.RoutingRules {
		keep[rule.ID] = true
	}
	candidates := make([]string, 0, len(existing))
	for _, rule := range existing {
		if rule.ID != "" && !keep[rule.ID] {
			candidates = append(candidates, rule.ID)
		}
	}
	return candidates
}

// dropRoutingRulesByID returns rules minus the given IDs, keeping the in-memory governance
// snapshot consistent with the deletes applied to the store in the same sync. The governance
// store is seeded from this slice, so a rule left here after being deleted from the DB would
// keep routing traffic until the next restart.
func dropRoutingRulesByID(rules []configstoreTables.TableRoutingRule, ids []string) []configstoreTables.TableRoutingRule {
	if len(ids) == 0 {
		return rules
	}
	removed := make(map[string]bool, len(ids))
	for _, id := range ids {
		removed[id] = true
	}
	kept := make([]configstoreTables.TableRoutingRule, 0, len(rules))
	for _, rule := range rules {
		if removed[rule.ID] {
			continue
		}
		kept = append(kept, rule)
	}
	return kept
}

// routingRuleLabel names a routing rule in logs and errors. Rules declared in config.json
// without an id have none until resolveRoutingRuleIDs runs, so they are named by name and scope.
func routingRuleLabel(rule configstoreTables.TableRoutingRule) string {
	if rule.ID != "" {
		return strconv.Quote(rule.ID)
	}
	return fmt.Sprintf("%q (%s, no id)", rule.Name, routingRuleScopeLabel(rule))
}

// routingRuleScopeLabel renders a rule's scope for log messages, e.g. `scope global` or `scope team "t1"`.
func routingRuleScopeLabel(rule configstoreTables.TableRoutingRule) string {
	scope := rule.Scope
	if scope == "" {
		scope = "global"
	}
	if rule.ScopeID == nil || *rule.ScopeID == "" {
		return "scope " + scope
	}
	return fmt.Sprintf("scope %s %q", scope, *rule.ScopeID)
}

// routingRuleNameKey is the identity of a config.json routing rule declared without an id:
// (scope, scope_id, name), the columns of the idx_routing_rule_scope_name unique index.
func routingRuleNameKey(rule configstoreTables.TableRoutingRule) string {
	scopeID := ""
	if rule.ScopeID != nil {
		scopeID = *rule.ScopeID
	}
	return rule.Scope + "\x00" + scopeID + "\x00" + rule.Name
}

// resolveRoutingRuleIDs assigns IDs to config.json routing rules that omit one. A rule with an
// id keeps it and is matched by ID as before. A rule without one adopts the ID of the stored
// rule with the same (scope, scope_id, name), or gets a new UUID when none exists, so editing
// such a rule updates it in place instead of inserting a second row at the same priority.
//
// It returns the rules to merge and the set of IDs that were filled in here. The caller hashes
// those rules with an empty ID, which keeps their stored config hash stable across restarts
// and leaves the hash of every rule that declares an id unchanged.
//
// A rule without an id is skipped with a warning when its name is ambiguous: another rule in
// the file has the same (scope, scope_id, name), or more than one stored rule does (possible
// only for global rules, whose NULL scope_id the unique index does not compare).
func resolveRoutingRuleIDs(fileRules, existing []configstoreTables.TableRoutingRule) ([]configstoreTables.TableRoutingRule, map[string]bool) {
	hasIDLess := false
	for _, rule := range fileRules {
		if rule.ID == "" {
			hasIDLess = true
			break
		}
	}
	if !hasIDLess {
		return fileRules, nil
	}

	// Drop file rules that share a name key with an ID-less rule declared before them, and
	// ID-less rules that share one with any earlier rule. Keys held only by rules with ids
	// keep today's behavior.
	seen := make(map[string]configstoreTables.TableRoutingRule, len(fileRules))
	seenIDLess := make(map[string]bool)
	kept := make([]configstoreTables.TableRoutingRule, 0, len(fileRules))
	for _, rule := range fileRules {
		key := routingRuleNameKey(rule)
		if first, ok := seen[key]; ok && (rule.ID == "" || seenIDLess[key]) {
			logger.Warn("routing rule %s: rule %s in config.json already uses name %q in %s; a rule without an id is matched by its name, so names must be unique within a scope. Skipping this rule", routingRuleLabel(rule), routingRuleLabel(first), rule.Name, routingRuleScopeLabel(rule))
			continue
		}
		if _, ok := seen[key]; !ok {
			seen[key] = rule
		}
		if rule.ID == "" {
			seenIDLess[key] = true
		}
		kept = append(kept, rule)
	}

	// A stored rule claimed by an explicit id in the file is never a name match.
	claimed := make(map[string]bool, len(kept))
	for _, rule := range kept {
		if rule.ID != "" {
			claimed[rule.ID] = true
		}
	}
	candidates := make(map[string][]string)
	for _, rule := range existing {
		if claimed[rule.ID] {
			continue
		}
		key := routingRuleNameKey(rule)
		candidates[key] = append(candidates[key], rule.ID)
	}

	resolved := make([]configstoreTables.TableRoutingRule, 0, len(kept))
	idOmitted := make(map[string]bool)
	for _, rule := range kept {
		if rule.ID != "" {
			resolved = append(resolved, rule)
			continue
		}
		matches := candidates[routingRuleNameKey(rule)]
		switch len(matches) {
		case 0:
			rule.ID = uuid.NewString()
		case 1:
			rule.ID = matches[0]
		default:
			logger.Warn("routing rule %s: %d stored rules (%s) share this name in %s, so the rule cannot be matched without an id. Add the id of the rule to update to config.json, or delete the duplicates. Skipping this rule", routingRuleLabel(rule), len(matches), strings.Join(matches, ", "), routingRuleScopeLabel(rule))
			continue
		}
		idOmitted[rule.ID] = true
		resolved = append(resolved, rule)
	}
	return resolved, idOmitted
}

// dropRoutingRulePriorityConflicts removes config.json routing rule adds and updates that would
// leave two rules at the same (scope, scope_id, priority), which SyncRoutingRules rejects and
// which would otherwise fail the whole governance sync and stop startup. The usual cause is a
// rule whose id (or, without an id, whose name) changed: in split mode the old row is not
// pruned and still holds the priority.
//
// The check runs on the state after the sync: stored rules minus deletes, with updates applied,
// plus adds. Rules the sync leaves as they are win over rules it would write; among rules it
// would write, the one declared first in config.json wins. A skipped add is not written; a
// skipped update leaves the stored version in place, restored into stored from storedByID (the
// pre-merge snapshot). Restoring can move a rule back onto a priority another write now takes,
// so the check repeats until nothing more is skipped.
func dropRoutingRulePriorityConflicts(
	stored []configstoreTables.TableRoutingRule,
	storedByID map[string]configstoreTables.TableRoutingRule,
	fileRules []configstoreTables.TableRoutingRule,
	toAdd, toUpdate []configstoreTables.TableRoutingRule,
	toDelete []string,
) ([]configstoreTables.TableRoutingRule, []configstoreTables.TableRoutingRule) {
	if len(toAdd) == 0 && len(toUpdate) == 0 {
		return toAdd, toUpdate
	}
	fileOrder := make(map[string]int, len(fileRules))
	for i, rule := range fileRules {
		fileOrder[rule.ID] = i
	}
	deleted := make(map[string]bool, len(toDelete))
	for _, id := range toDelete {
		deleted[id] = true
	}
	storedIndex := make(map[string]int, len(stored))
	for j, rule := range stored {
		storedIndex[rule.ID] = j
	}
	pending := make(map[string]bool, len(toAdd)+len(toUpdate))
	for _, rule := range toAdd {
		pending[rule.ID] = true
	}
	for _, rule := range toUpdate {
		pending[rule.ID] = true
	}
	skipped := make(map[string]bool)

	priorityKey := func(rule configstoreTables.TableRoutingRule) string {
		scopeID := ""
		if rule.ScopeID != nil {
			scopeID = *rule.ScopeID
		}
		return rule.Scope + "\x00" + scopeID + "\x00" + strconv.Itoa(rule.Priority)
	}
	skip := func(rule configstoreTables.TableRoutingRule, holder configstoreTables.TableRoutingRule) {
		pending[rule.ID] = false
		skipped[rule.ID] = true
		action := "not adding it"
		if j, ok := storedIndex[rule.ID]; ok {
			stored[j] = storedByID[rule.ID]
			action = "keeping its last persisted version"
		}
		if _, inFile := fileOrder[holder.ID]; inFile {
			logger.Warn("routing rule %s (%q) from config.json: priority %d in %s is also set on rule %s (%q) in config.json; %s. Give each rule in a scope its own priority", routingRuleLabel(rule), rule.Name, rule.Priority, routingRuleScopeLabel(rule), routingRuleLabel(holder), holder.Name, action)
			return
		}
		logger.Warn("routing rule %s (%q) from config.json: priority %d in %s is already held by stored rule %s (%q), which is not in config.json; %s. Delete rule %s, or restore the id or name the config entry had before, to apply it", routingRuleLabel(rule), rule.Name, rule.Priority, routingRuleScopeLabel(rule), routingRuleLabel(holder), holder.Name, action, routingRuleLabel(holder))
	}

	for {
		groups := make(map[string][]configstoreTables.TableRoutingRule)
		var order []string
		addToGroup := func(rule configstoreTables.TableRoutingRule) {
			key := priorityKey(rule)
			if _, ok := groups[key]; !ok {
				order = append(order, key)
			}
			groups[key] = append(groups[key], rule)
		}
		for _, rule := range stored {
			if !deleted[rule.ID] {
				addToGroup(rule)
			}
		}
		for _, rule := range toAdd {
			if pending[rule.ID] {
				addToGroup(rule)
			}
		}

		changed := false
		for _, key := range order {
			group := groups[key]
			if len(group) < 2 {
				continue
			}
			var writes, settled []configstoreTables.TableRoutingRule
			for _, rule := range group {
				if pending[rule.ID] {
					writes = append(writes, rule)
				} else {
					settled = append(settled, rule)
				}
			}
			if len(writes) == 0 {
				continue
			}
			if len(settled) > 0 {
				for _, rule := range writes {
					skip(rule, settled[0])
				}
				changed = true
				continue
			}
			sort.SliceStable(writes, func(a, b int) bool { return fileOrder[writes[a].ID] < fileOrder[writes[b].ID] })
			for _, rule := range writes[1:] {
				skip(rule, writes[0])
			}
			changed = true
		}
		if !changed {
			break
		}
	}

	if len(skipped) == 0 {
		return toAdd, toUpdate
	}
	keptAdds := make([]configstoreTables.TableRoutingRule, 0, len(toAdd))
	for _, rule := range toAdd {
		if !skipped[rule.ID] {
			keptAdds = append(keptAdds, rule)
		}
	}
	keptUpdates := make([]configstoreTables.TableRoutingRule, 0, len(toUpdate))
	for _, rule := range toUpdate {
		if !skipped[rule.ID] {
			keptUpdates = append(keptUpdates, rule)
		}
	}
	return keptAdds, keptUpdates
}

// pruneGovernanceConfigToFile removes DB-only governance rows for file-present collections, as the last
// step of the sync's transaction tx. Its error is returned so the caller can retry the sync.
func pruneGovernanceConfigToFile(ctx context.Context, config *Config, configData *ConfigData, tx *gorm.DB, plan governanceFilePlan, guardedKeys map[string]bool) error {
	if config.ConfigStore == nil || config.GovernanceConfig == nil || configData.Governance == nil {
		return nil
	}
	logger.Debug("source_of_truth=config.json: pruning governance rows not present in config file")
	// The guard was asked once this attempt, before the file was prepared; a skipped key is kept like a guarded one.
	protected := maps.Clone(guardedKeys)
	maps.Copy(protected, plan.skippedVirtualKeys)
	// From the store: the merged entries came from the file, which carries no provider-config ids.
	tierOfProviderConfig, tiersKnown, err := providerConfigTiers(ctx, config.ConfigStore, tx)
	if err != nil {
		return err
	}
	keepBudgets, keepRateLimits := governanceLimitsToKeep(ctx, config.ConfigStore, config.GovernanceConfig, configData, protected, tierOfProviderConfig, tiersKnown)
	maps.Copy(keepBudgets, plan.keepBudgets)
	maps.Copy(keepRateLimits, plan.keepRateLimits)
	budgetIDsInConfigJSON := declaredBudgetIDs(configData.Governance.Budgets)
	pruneDeclarations := declarationsInFile(configData.Governance)
	prunedFileModelConfigIDs := pruneDeclarations.modelConfigIDs
	prunedFileRateLimitIDs := pruneDeclarations.rateLimitIDs
	prunedFileTiers := pruneDeclarations.tiers
	fileBudgetIDs, _ := declaredGovernanceLimits(configData.Governance)
	err = func() error {
		if err := lockGovernanceLimits(ctx, config.ConfigStore, tx, config.GovernanceConfig, configData.Governance); err != nil {
			return err
		}
		if configData.governanceSectionPresent("virtual_keys") {
			keep := make(map[string]bool, len(configData.Governance.VirtualKeys))
			for i := range configData.Governance.VirtualKeys {
				vk := &configData.Governance.VirtualKeys[i]
				keep[vk.ID] = true
				// A skipped entry leaves its key as stored.
				if plan.skippedVirtualKeys[vk.ID] {
					continue
				}
				// Unchanged VKs never went through resolveMCPConfigClientIDs in
				// mergeGovernanceConfig, so their MCPConfigs may still carry
				// mcp_client_name with MCPClientID==0. Resolve before reconciling
				// to avoid creating/deleting client-id 0 associations.
				vk.MCPConfigs = resolveMCPConfigClientIDs(ctx, config.ConfigStore, vk.MCPConfigs, vk.ID)
				if err := reconcileVirtualKeyAssociations(ctx, config.ConfigStore, tx, vk.ID, vk.Budgets, vk.RateLimitID, vk.CalendarAligned, func(pending virtualKeyTierState) error {
					return writeVirtualKeyTierLimits(ctx, config.ConfigStore, tx, pending, prunedFileRateLimitIDs)
				}, prunedFileModelConfigIDs, prunedFileTiers, prunedFileRateLimitIDs, true, vk.ProviderConfigs, vk.MCPConfigs, budgetIDsInConfigJSON, fileBudgetIDs); err != nil {
					return fmt.Errorf("failed to reconcile associations for virtual key %s: %w", vk.ID, err)
				}
			}
		}
		// Keys, model configs, teams, customers, pricing overrides and provider links the file dropped
		// were deleted before the writes, by deleteGovernanceOwners; only undeclared limits go here.
		if configData.governanceSectionPresent("budgets") {
			keep := make(map[string]bool, len(configData.Governance.Budgets))
			for _, row := range configData.Governance.Budgets {
				keep[row.ID] = true
			}
			for _, existing := range config.GovernanceConfig.Budgets {
				if existing.ID == "" || keep[existing.ID] {
					continue
				}
				if keepBudgets[existing.ID] {
					continue
				}
				if err := config.ConfigStore.DeleteBudget(ctx, existing.ID, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
					return fmt.Errorf("failed to delete budget %s: %w", existing.ID, err)
				}
			}
		}
		if configData.governanceSectionPresent("rate_limits") {
			keep := make(map[string]bool, len(configData.Governance.RateLimits))
			for _, row := range configData.Governance.RateLimits {
				keep[row.ID] = true
			}
			for _, existing := range config.GovernanceConfig.RateLimits {
				if existing.ID == "" || keep[existing.ID] {
					continue
				}
				if keepRateLimits[existing.ID] {
					continue
				}
				if err := tx.Exec(
					"UPDATE governance_model_configs SET rate_limit_id = NULL WHERE rate_limit_id = ?",
					existing.ID,
				).Error; err != nil {
					return fmt.Errorf("failed to unlink rate limit %s from model configs: %w", existing.ID, err)
				}
				if err := config.ConfigStore.DeleteRateLimit(ctx, existing.ID, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
					return fmt.Errorf("failed to delete rate limit %s: %w", existing.ID, err)
				}
			}
		}
		return nil
	}()
	return err
}

// updateGovernanceConfigInStore updates governance config items in the store, inside the sync's
// transaction tx. governanceInConfigJSON is
// everything config.json declares, changed or not, which decides what a governed key owns and which
// limits the file states for each virtual key tier.
func updateGovernanceConfigInStore(
	ctx context.Context,
	config *Config,
	tx *gorm.DB,
	budgetsToAdd []configstoreTables.TableBudget,
	budgetsToUpdate []configstoreTables.TableBudget,
	rateLimitsToAdd []configstoreTables.TableRateLimit,
	rateLimitsToUpdate []configstoreTables.TableRateLimit,
	customersToAdd []configstoreTables.TableCustomer,
	customersToUpdate []configstoreTables.TableCustomer,
	teamsToAdd []configstoreTables.TableTeam,
	teamsToUpdate []configstoreTables.TableTeam,
	virtualKeysToAdd []configstoreTables.TableVirtualKey,
	virtualKeysToUpdate []configstoreTables.TableVirtualKey,
	routingRulesToAdd []configstoreTables.TableRoutingRule,
	routingRulesToUpdate []configstoreTables.TableRoutingRule,
	routingRulesToDelete []string,
	pricingOverridesToAdd []configstoreTables.TablePricingOverride,
	pricingOverridesToUpdate []configstoreTables.TablePricingOverride,
	modelConfigsToAdd []configstoreTables.TableModelConfig,
	modelConfigsToUpdate []configstoreTables.TableModelConfig,
	providersToAdd []configstoreTables.TableProvider,
	providersToUpdate []configstoreTables.TableProvider,
	complexityAnalyzerConfigToUpdate *configstore.ComplexityAnalyzerConfig,
	isConfigJSONSourceOfTruth bool,
	budgetIDsInConfigJSON map[string]bool,
	governanceInConfigJSON *configstore.GovernanceConfig,
	// clearedBudgetOwners are the owners prepareGovernanceFile took off budgets, read only to hold back
	// the budgets of an entity an access profile governs, as before.
	clearedBudgetOwners map[string]configstoreTables.TableBudget,
	// budgetListsDeclared are the model configs whose file budget_ids replace their stored links even when
	// no id survives.
	budgetListsDeclared map[string]bool,
	// refusedBudgetLinks collects the budget links an ownership check refused; nil records nothing.
	refusedBudgetLinks map[string]bool,
	// alignmentSwitchedOn are the owners whose calendar_aligned this sync turns on, re-anchored at the end.
	alignmentSwitchedOn map[string]bool,
) error {
	logger.Debug("updating governance config in store with merged items")
	err := func() error {
		// Owner-scoped budgets require owner rows to exist first:
		// - team_id -> governance_teams
		// - virtual_key_id -> governance_virtual_keys
		// - provider_config_id -> governance_virtual_key_provider_configs
		// - customer_id -> governance_customers
		pendingTeamBudgetsToAdd := make([]configstoreTables.TableBudget, 0)
		pendingVirtualKeyBudgetsToAdd := make([]configstoreTables.TableBudget, 0)
		pendingProviderConfigBudgetsToAdd := make([]configstoreTables.TableBudget, 0)
		pendingCustomerBudgetsToAdd := make([]configstoreTables.TableBudget, 0)
		pendingTeamBudgetsToUpdate := make([]configstoreTables.TableBudget, 0)
		pendingVirtualKeyBudgetsToUpdate := make([]configstoreTables.TableBudget, 0)
		pendingProviderConfigBudgetsToUpdate := make([]configstoreTables.TableBudget, 0)
		pendingCustomerBudgetsToUpdate := make([]configstoreTables.TableBudget, 0)
		pendingVKLimits := make([]virtualKeyTierState, 0)
		if err := lockGovernanceLimits(ctx, config.ConfigStore, tx, config.GovernanceConfig, governanceInConfigJSON); err != nil {
			return err
		}
		// Read from the file rather than the change sets, which hold only what changed.
		declarations := declarationsInFile(governanceInConfigJSON)
		fileModelConfigIDs := declarations.modelConfigIDs
		fileRateLimitIDs := declarations.rateLimitIDs
		fileTiers := declarations.tiers
		fileBudgetIDs, _ := declaredGovernanceLimits(governanceInConfigJSON)

		// Which teams, customers and virtual keys an access profile governs, settled before the first
		// limit is written: the rate-limit rows below are shared by id, so a governed entity's row has
		// to be known before the file's version of it is applied.
		withOwnersAsDeclared := func(budgets []configstoreTables.TableBudget) []configstoreTables.TableBudget {
			out := slices.Clone(budgets)
			for i := range out {
				if owner, cleared := clearedBudgetOwners[out[i].ID]; cleared {
					out[i].TeamID, out[i].VirtualKeyID, out[i].ProviderConfigID = owner.TeamID, owner.VirtualKeyID, owner.ProviderConfigID
					out[i].ModelConfigID, out[i].CustomerID = owner.ModelConfigID, owner.CustomerID
				}
			}
			return out
		}
		governed, err := governedEntitiesInConfig(ctx, config, tx, isConfigJSONSourceOfTruth,
			rateLimitsToAdd, rateLimitsToUpdate, customersToAdd, customersToUpdate, teamsToAdd, teamsToUpdate,
			governanceInConfigJSON, virtualKeysToAdd, virtualKeysToUpdate, withOwnersAsDeclared(budgetsToAdd), withOwnersAsDeclared(budgetsToUpdate), modelConfigsToAdd, modelConfigsToUpdate)
		if err != nil {
			return err
		}

		// A budget naming a model config this sync creates is written without it and linked once the
		// model config exists.
		modelConfigsBeingAdded := map[string]bool{}
		for _, mc := range modelConfigsToAdd {
			modelConfigsBeingAdded[mc.ID] = true
		}
		linkAfterModelConfigs := map[string]string{}
		// Budgets with no owner, or a model config owner, are written in the sorted pass after teams.
		pendingStandaloneBudgetsToAdd := make([]configstoreTables.TableBudget, 0)
		pendingStandaloneBudgetsToUpdate := make([]configstoreTables.TableBudget, 0)
		// A budget whose owner was cleared is still held back when that owner is governed.
		heldBackWithClearedOwner := func(budgetID string) bool {
			owner, cleared := clearedBudgetOwners[budgetID]
			switch {
			case !cleared:
				return false
			case owner.VirtualKeyID != nil:
				return governed.skipKeyLimits(*owner.VirtualKeyID)
			case owner.ProviderConfigID != nil:
				return governed.skipProviderConfigBudget(*owner.ProviderConfigID)
			case owner.TeamID != nil:
				return governed.skipBudget(ctx, governance.LegacyLimitHolderTeam, owner.TeamID, budgetID)
			case owner.CustomerID != nil:
				return governed.skipBudget(ctx, governance.LegacyLimitHolderCustomer, owner.CustomerID, budgetID)
			}
			return false
		}
		for _, budget := range budgetsToAdd {
			if governed.modelConfigBudgets[budget.ID] || heldBackWithClearedOwner(budget.ID) {
				continue
			}
			switch {
			case budget.TeamID != nil:
				pendingTeamBudgetsToAdd = append(pendingTeamBudgetsToAdd, budget)
			case budget.VirtualKeyID != nil:
				pendingVirtualKeyBudgetsToAdd = append(pendingVirtualKeyBudgetsToAdd, budget)
			case budget.ProviderConfigID != nil:
				pendingProviderConfigBudgetsToAdd = append(pendingProviderConfigBudgetsToAdd, budget)
			case budget.CustomerID != nil:
				pendingCustomerBudgetsToAdd = append(pendingCustomerBudgetsToAdd, budget)
			default:
				if budget.ModelConfigID != nil && modelConfigsBeingAdded[*budget.ModelConfigID] {
					linkAfterModelConfigs[budget.ID] = *budget.ModelConfigID
					budget.ModelConfigID = nil
				}
				pendingStandaloneBudgetsToAdd = append(pendingStandaloneBudgetsToAdd, budget)
			}
		}
		for _, budget := range budgetsToUpdate {
			if governed.modelConfigBudgets[budget.ID] || heldBackWithClearedOwner(budget.ID) {
				continue
			}
			switch {
			case budget.TeamID != nil:
				pendingTeamBudgetsToUpdate = append(pendingTeamBudgetsToUpdate, budget)
			case budget.VirtualKeyID != nil:
				pendingVirtualKeyBudgetsToUpdate = append(pendingVirtualKeyBudgetsToUpdate, budget)
			case budget.ProviderConfigID != nil:
				pendingProviderConfigBudgetsToUpdate = append(pendingProviderConfigBudgetsToUpdate, budget)
			case budget.CustomerID != nil:
				pendingCustomerBudgetsToUpdate = append(pendingCustomerBudgetsToUpdate, budget)
			default:
				if budget.ModelConfigID != nil && modelConfigsBeingAdded[*budget.ModelConfigID] {
					linkAfterModelConfigs[budget.ID] = *budget.ModelConfigID
					budget.ModelConfigID = nil
				}
				pendingStandaloneBudgetsToUpdate = append(pendingStandaloneBudgetsToUpdate, budget)
			}
		}

		// Rate limits in id order, the order the usage dump locks them in.
		rateLimitsToAdd = slices.Clone(rateLimitsToAdd)
		slices.SortStableFunc(rateLimitsToAdd, func(a, b configstoreTables.TableRateLimit) int { return strings.Compare(a.ID, b.ID) })
		rateLimitsToUpdate = slices.Clone(rateLimitsToUpdate)
		slices.SortStableFunc(rateLimitsToUpdate, func(a, b configstoreTables.TableRateLimit) int { return strings.Compare(a.ID, b.ID) })

		// Create rate limits
		for _, rateLimit := range rateLimitsToAdd {
			if governed.rateLimits[rateLimit.ID] {
				continue
			}
			if err := config.ConfigStore.CreateRateLimit(ctx, &rateLimit, tx); err != nil {
				return fmt.Errorf("failed to create rate limit %s: %w", rateLimit.ID, err)
			}
		}

		// Update rate limits (config.json changed)
		for _, rateLimit := range rateLimitsToUpdate {
			// The row a governed team or customer links keeps the numbers it has. Its link is preserved
			// below, and writing the file's numbers onto it would apply the limits that preservation
			// exists to keep out.
			if governed.rateLimits[rateLimit.ID] {
				continue
			}
			if err := config.ConfigStore.UpdateRateLimit(ctx, &rateLimit, tx); err != nil {
				return fmt.Errorf("failed to update rate limit %s: %w", rateLimit.ID, err)
			}
		}

		// Create customers — strip inline Budgets first; created explicitly after the row exists.
		for i := range customersToAdd {
			customer := &customersToAdd[i]
			if governed.customers[customer.ID] {
				customer.RateLimitID = governed.rateLimitOfCustomer[customer.ID]
				customer.RateLimit = nil
				if governed.limitsUnknown["customer:"+customer.ID] {
					customer.ConfigHash = ""
				}
				// Nothing the file says about this customer's budgets is applied: not the ones declared
				// inline, and not the link named by budget_id, which the loops below leave alone.
				customer.Budgets = nil
			}
			for j := range customer.Budgets {
				cid := customer.ID
				customer.Budgets[j].CustomerID = &cid
				pendingCustomerBudgetsToAdd = append(pendingCustomerBudgetsToAdd, customer.Budgets[j])
			}
			customer.Budgets = nil
			if err := config.ConfigStore.CreateCustomer(ctx, customer, tx); err != nil {
				return fmt.Errorf("failed to create customer %s: %w", customer.ID, err)
			}
		}

		// Update customers (config.json changed), a customer giving up a name before the one that takes it.
		customerOrder, err := orderCustomerRenames(ctx, config.ConfigStore, tx, customersToUpdate)
		if err != nil {
			return err
		}
		for _, i := range customerOrder {
			customer := &customersToUpdate[i]
			if governed.customers[customer.ID] {
				customer.RateLimitID = governed.rateLimitOfCustomer[customer.ID]
				customer.RateLimit = nil
				if governed.limitsUnknown["customer:"+customer.ID] {
					customer.ConfigHash = ""
				}
				// Emptied before the reconcile below reads it, so a governed customer's stored budgets are
				// neither rewritten nor deleted as stale: the file's list is not the desired state while a
				// profile governs the customer, so nothing may be compared against it.
				customer.Budgets = nil
			}
			if customer.Budgets != nil {
				// Fetch existing budget IDs for this customer so we can route
				// to add vs update — avoids INSERT conflicts on second sync.
				var existingIDs []string
				if err := tx.Model(&configstoreTables.TableBudget{}).
					Where("customer_id = ?", customer.ID).
					Pluck("id", &existingIDs).Error; err != nil {
					return fmt.Errorf("failed to query existing budgets for customer %s: %w", customer.ID, err)
				}
				existingSet := make(map[string]bool, len(existingIDs))
				for _, id := range existingIDs {
					existingSet[id] = true
				}
				desiredSet := make(map[string]bool, len(customer.Budgets))
				for j := range customer.Budgets {
					cid := customer.ID
					customer.Budgets[j].CustomerID = &cid
					desiredSet[customer.Budgets[j].ID] = true
					if existingSet[customer.Budgets[j].ID] {
						pendingCustomerBudgetsToUpdate = append(pendingCustomerBudgetsToUpdate, customer.Budgets[j])
					} else {
						pendingCustomerBudgetsToAdd = append(pendingCustomerBudgetsToAdd, customer.Budgets[j])
					}
				}
				// Delete stale budgets one by one — mirrors the team/VK reconcile pattern. A budget
				// governance.budgets declares is not stale: the customer links it by budget_id, and the
				// budget pass below rewrites it.
				for _, existingID := range existingIDs {
					if !desiredSet[existingID] && !budgetIDsInConfigJSON[existingID] {
						if err := config.ConfigStore.DeleteBudget(ctx, existingID, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
							return fmt.Errorf("failed to delete stale budget %s for customer %s: %w", existingID, customer.ID, err)
						}
					}
				}
			}
			customer.Budgets = nil
			if err := config.ConfigStore.UpdateCustomer(ctx, customer, tx); err != nil {
				return fmt.Errorf("failed to update customer %s: %w", customer.ID, err)
			}
		}

		// Create teams
		for _, team := range teamsToAdd {
			if governed.teams[team.ID] {
				team.RateLimitID = governed.rateLimitOfTeam[team.ID]
				team.RateLimit = nil
				if governed.limitsUnknown["team:"+team.ID] {
					team.ConfigHash = ""
				}
				// The save writes the inline budgets as associations, which would hand a governed team
				// budgets of its own beside the profile's.
				team.Budgets = nil
			}
			if err := config.ConfigStore.CreateTeam(ctx, &team, tx); err != nil {
				return fmt.Errorf("failed to create team %s: %w", team.ID, err)
			}
		}

		// Update teams (config.json changed), a team giving up a name before the team that takes it.
		teamOrder, err := orderTeamRenames(ctx, config.ConfigStore, tx, teamsToUpdate)
		if err != nil {
			return err
		}
		for _, idx := range teamOrder {
			team := teamsToUpdate[idx]
			if governed.teams[team.ID] {
				team.RateLimitID = governed.rateLimitOfTeam[team.ID]
				team.RateLimit = nil
				if governed.limitsUnknown["team:"+team.ID] {
					team.ConfigHash = ""
				}
				// Same as the create above: Save upserts the inline budgets as the team's own.
				team.Budgets = nil
			}
			if err := config.ConfigStore.UpdateTeam(ctx, &team, tx); err != nil {
				return fmt.Errorf("failed to update team %s: %w", team.ID, err)
			}
		}

		// Standalone, team and customer budgets in one pass in id order, after their owners exist: the
		// usage dump locks budget rows in id order, so writing them in file order could deadlock with it.
		type budgetWrite = struct {
			budget     configstoreTables.TableBudget
			create     bool
			holderKind string
			holderID   *string
		}
		budgetWrites := make([]budgetWrite, 0)
		for _, budget := range pendingStandaloneBudgetsToAdd {
			budgetWrites = append(budgetWrites, budgetWrite{budget: budget, create: true})
		}
		for _, budget := range pendingStandaloneBudgetsToUpdate {
			budgetWrites = append(budgetWrites, budgetWrite{budget: budget})
		}
		for _, budget := range pendingTeamBudgetsToAdd {
			budgetWrites = append(budgetWrites, budgetWrite{budget: budget, create: true, holderKind: governance.LegacyLimitHolderTeam, holderID: budget.TeamID})
		}
		for _, budget := range pendingTeamBudgetsToUpdate {
			budgetWrites = append(budgetWrites, budgetWrite{budget: budget, holderKind: governance.LegacyLimitHolderTeam, holderID: budget.TeamID})
		}
		for _, budget := range pendingCustomerBudgetsToAdd {
			budgetWrites = append(budgetWrites, budgetWrite{budget: budget, create: true, holderKind: governance.LegacyLimitHolderCustomer, holderID: budget.CustomerID})
		}
		for _, budget := range pendingCustomerBudgetsToUpdate {
			budgetWrites = append(budgetWrites, budgetWrite{budget: budget, holderKind: governance.LegacyLimitHolderCustomer, holderID: budget.CustomerID})
		}
		slices.SortStableFunc(budgetWrites, func(a, b budgetWrite) int { return strings.Compare(a.budget.ID, b.budget.ID) })
		// An inline budget declared on a new owner may still exist: the owner it replaced was deleted, and
		// its budgets detached, before any write. That row is updated in place, so it keeps its spend.
		var createIDs []string
		for _, write := range budgetWrites {
			if write.create {
				createIDs = append(createIDs, write.budget.ID)
			}
		}
		if len(createIDs) > 0 {
			existing, err := config.ConfigStore.BudgetIDsThatExist(ctx, createIDs, tx)
			if err != nil {
				return fmt.Errorf("failed to check budgets before creating them: %w", err)
			}
			exists := map[string]bool{}
			for _, id := range existing {
				exists[id] = true
			}
			for i := range budgetWrites {
				if budgetWrites[i].create && exists[budgetWrites[i].budget.ID] {
					budgetWrites[i].create = false
				}
			}
		}
		// The customer links below must not unlink what this pass just wrote for the customer, nor a
		// governance.budgets entry naming the customer, which is not rewritten when its hash is unchanged.
		writtenCustomerBudgets := map[string][]string{}
		if governanceInConfigJSON != nil {
			for _, budget := range governanceInConfigJSON.Budgets {
				if budget.CustomerID != nil && *budget.CustomerID != "" {
					writtenCustomerBudgets[*budget.CustomerID] = append(writtenCustomerBudgets[*budget.CustomerID], budget.ID)
				}
			}
		}
		for _, write := range budgetWrites {
			budget := write.budget
			if write.holderKind != "" && governed.skipBudget(ctx, write.holderKind, write.holderID, budget.ID) {
				continue
			}
			if budget.CustomerID != nil {
				writtenCustomerBudgets[*budget.CustomerID] = append(writtenCustomerBudgets[*budget.CustomerID], budget.ID)
			}
			if write.create {
				if err := config.ConfigStore.CreateBudget(ctx, &budget, tx); err != nil {
					return fmt.Errorf("failed to create budget %s: %w", budget.ID, err)
				}
				continue
			}
			// An edited budget takes the owner the file names, or none when it names none under source of truth
			// or the one it named was rejected; UpdateBudget alone keeps the stored owner.
			named := budget.TeamID != nil || budget.CustomerID != nil || budget.ModelConfigID != nil
			_, rejected := clearedBudgetOwners[budget.ID]
			keepStored := !named && !rejected && refusedBudgetLinks["keep owner\x00"+budget.ID]
			if named || rejected || (isConfigJSONSourceOfTruth && !keepStored) {
				var owner *configstoreTables.TableBudget
				if named {
					owner = &configstoreTables.TableBudget{TeamID: budget.TeamID, CustomerID: budget.CustomerID, ModelConfigID: budget.ModelConfigID}
				}
				if err := config.ConfigStore.SetBudgetOwner(ctx, budget.ID, owner, tx); err != nil {
					return fmt.Errorf("failed to set the owner of budget %s: %w", budget.ID, err)
				}
			}
			if err := config.ConfigStore.UpdateBudget(ctx, &budget, tx); err != nil {
				return fmt.Errorf("failed to update budget %s: %w", budget.ID, err)
			}
		}

		// Link budget_id references: validate ownership and set customer_id.
		// For adds: verify the budget is unowned before taking it.
		// For updates: also clear any stale link from the old budget_id.
		for _, customer := range customersToAdd {
			if governed.customers[customer.ID] || customer.BudgetID == nil {
				continue
			}
			if err := linkCustomerBudgetID(ctx, config.ConfigStore, tx, customer.ID, *customer.BudgetID, false, nil); ownershipRefused(err) {
				logger.Warn("customer %q in config.json links budget %q: %v; the link is dropped", customer.ID, *customer.BudgetID, err)
				if refusedBudgetLinks != nil {
					refusedBudgetLinks["customer\x00"+customer.ID+"\x00"+*customer.BudgetID] = true
				}
			} else if err != nil {
				return fmt.Errorf("failed to link budget %s to customer %s: %w", *customer.BudgetID, customer.ID, err)
			}
		}
		for _, customer := range customersToUpdate {
			// A governed customer keeps the links it has. Falling through would take the branch below on
			// the file's silence and unlink the budgets the profile's arrival left in place.
			if governed.customers[customer.ID] {
				continue
			}
			// unlinkStale takes off the customer every budget the file no longer gives it.
			unlinkStale := func() error {
				if err := config.ConfigStore.UnlinkCustomerBudgets(ctx, customer.ID, writtenCustomerBudgets[customer.ID], tx); err != nil {
					return fmt.Errorf("failed to unlink stale budgets from customer %s: %w", customer.ID, err)
				}
				return nil
			}
			if customer.BudgetID == nil {
				// budget_id removed — unlink any budget previously owned via this path.
				if err := unlinkStale(); err != nil {
					return err
				}
				continue
			}
			if err := linkCustomerBudgetID(ctx, config.ConfigStore, tx, customer.ID, *customer.BudgetID, true, writtenCustomerBudgets[customer.ID]); ownershipRefused(err) {
				logger.Warn("customer %q in config.json links budget %q: %v; the link is dropped", customer.ID, *customer.BudgetID, err)
				if refusedBudgetLinks != nil {
					refusedBudgetLinks["customer\x00"+customer.ID+"\x00"+*customer.BudgetID] = true
				}
				// The budget the file replaced still goes, as when the link succeeds.
				if err := unlinkStale(); err != nil {
					return err
				}
			} else if err != nil {
				return fmt.Errorf("failed to link budget %s to customer %s: %w", *customer.BudgetID, customer.ID, err)
			}
		}

		// The relays the file could grant, loaded once on first use: declared grants are checked
		// against them, so a typo in one key's relay_configs is skipped with a warning rather than
		// failing the sync.
		var storedRelayNames map[string][]string
		relayNamesForGrants := func() (map[string][]string, error) {
			if storedRelayNames != nil {
				return storedRelayNames, nil
			}
			relays, err := config.ConfigStore.ListRelays(ctx)
			if err != nil {
				return nil, err
			}
			storedRelayNames = make(map[string][]string, len(relays))
			for _, r := range relays {
				routeIDs := make([]string, 0, len(r.Routes))
				for _, route := range r.Routes {
					routeIDs = append(routeIDs, route.ID)
				}
				storedRelayNames[r.Name] = routeIDs
			}
			return storedRelayNames, nil
		}

		// Update virtual keys (config.json changed), before the creates and in an order where a key that
		// gives up a name or value is saved before the one that takes it, so a replacement never meets the
		// row it replaces.
		var storedKeys []configstoreTables.TableVirtualKey
		if config.GovernanceConfig != nil {
			storedKeys = config.GovernanceConfig.VirtualKeys
		}
		// Provider configs the file drops go before any key is written, so an id one of them held is free
		// for whichever key now declares it.
		for _, vk := range virtualKeysToUpdate {
			if governed.keys[vk.ID] == governorUnknown || governed.skipKeyLimits(vk.ID) {
				continue
			}
			if err := dropUndeclaredProviderConfigs(ctx, config.ConfigStore, tx, vk.ID, vk.Budgets, vk.ProviderConfigs, fileModelConfigIDs, fileRateLimitIDs, budgetIDsInConfigJSON, fileBudgetIDs); err != nil {
				return fmt.Errorf("failed to drop provider configs of virtual key %s: %w", vk.ID, err)
			}
		}
		// Keys whose access-profile check failed are left as stored, so they are known before any key is
		// parked: a held-back key must never be left under a stand-in name or value.
		heldBackKeys := map[string]bool{}
		for _, vk := range virtualKeysToUpdate {
			if governed.keys[vk.ID] == governorUnknown {
				heldBackKeys[vk.ID] = true
			}
		}
		orderedKeyUpdates, parkedNames, parkedValues := orderVirtualKeyUpdates(virtualKeysToUpdate, storedKeys, heldBackKeys)
		for _, id := range slices.Sorted(maps.Keys(parkedNames)) {
			if err := config.ConfigStore.ParkRowName(ctx, &configstoreTables.TableVirtualKey{}, id, parkedNames[id], tx); err != nil {
				return fmt.Errorf("failed to free the name of virtual key %s: %w", id, err)
			}
		}
		for _, id := range slices.Sorted(maps.Keys(parkedValues)) {
			logger.Warn("virtual key %q from config.json takes the value of another key in config.json that takes its value; the two keys swap values", id)
			if err := config.ConfigStore.ParkVirtualKeyValue(ctx, id, parkedValues[id], tx); err != nil {
				return fmt.Errorf("failed to free the value of virtual key %s: %w", id, err)
			}
		}
		for _, id := range slices.Sorted(maps.Keys(heldBackKeys)) {
			governed.skipKeyUpdate(id)
		}
		for _, virtualKey := range orderedKeyUpdates {
			if governed.skipKeyLimits(virtualKey.ID) {
				// The associations are left as they stand - the profile's adopt has already cleared them,
				// or will - and the save keeps the links the row has, like a governed team's.
				virtualKey.RateLimitID = governed.rateLimitOfKey[virtualKey.ID]
				virtualKey.AllowAllProviders = false
			} else if err := reconcileVirtualKeyAssociations(ctx, config.ConfigStore, tx, virtualKey.ID, virtualKey.Budgets, virtualKey.RateLimitID, virtualKey.CalendarAligned, func(pending virtualKeyTierState) error {
				pendingVKLimits = append(pendingVKLimits, pending)
				return nil
			}, fileModelConfigIDs, fileTiers, fileRateLimitIDs, isConfigJSONSourceOfTruth, virtualKey.ProviderConfigs, virtualKey.MCPConfigs, budgetIDsInConfigJSON, fileBudgetIDs); err != nil {
				return fmt.Errorf("failed to reconcile associations for virtual key %s: %w", virtualKey.ID, err)
			}
			if err := config.ConfigStore.UpdateVirtualKey(ctx, &virtualKey, tx); err != nil {
				return fmt.Errorf("failed to update virtual key %s: %w", virtualKey.ID, err)
			}
			// UpdateVirtualKey writes scalar columns only. A key synced from the file takes the file's
			// declaration as a whole, as its provider and MCP configs do: the grants it lists replace the
			// stored ones, and a key that lists none is left with none.
			if !governed.skipKeyLimits(virtualKey.ID) {
				grants := []configstoreTables.TableVirtualKeyRelayGrant{}
				if len(virtualKey.RelayConfigs) > 0 {
					stored, err := relayNamesForGrants()
					if err != nil {
						return fmt.Errorf("failed to list relays for virtual key relay grants: %w", err)
					}
					grants = grantableRelayGrants(virtualKey.RelayConfigs, stored, virtualKey.ID, virtualKey.Name)
				}
				if err := config.ConfigStore.ReplaceVirtualKeyRelayGrants(ctx, virtualKey.ID, grants, tx); err != nil {
					return fmt.Errorf("failed to update relay grants for virtual key %s: %w", virtualKey.ID, err)
				}
			}
		}

		// A new key wanting a name or value a held-back key keeps, or one an update fell back to, is skipped
		// with a warning: creating it would collide. Its limits and scoped model configs are skipped with it.
		keptNames, keptValues := map[string]string{}, map[string]string{}
		for _, vk := range storedKeys {
			if heldBackKeys[vk.ID] {
				keptNames[vk.Name], keptValues[vk.Value.GetValue()] = vk.ID, vk.ID
			}
		}
		for _, vk := range orderedKeyUpdates {
			keptNames[vk.Name], keptValues[vk.Value.GetValue()] = vk.ID, vk.ID
		}
		skippedCreates := map[string]bool{}
		providerConfigOfSkippedCreate := map[uint]bool{}
		for _, vk := range virtualKeysToAdd {
			holder, taken := keptNames[vk.Name]
			if !taken {
				holder, taken = keptValues[vk.Value.GetValue()]
			}
			if !taken || holder == vk.ID {
				continue
			}
			logger.Warn("virtual key %q from config.json: its name or value is still held by virtual key %q this boot; skipping this key", vk.ID, holder)
			skippedCreates[vk.ID] = true
			for _, pc := range vk.ProviderConfigs {
				if pc.ID != 0 {
					providerConfigOfSkippedCreate[pc.ID] = true
				}
			}
		}

		// Create virtual keys with explicit association handling
		for i := range virtualKeysToAdd {
			virtualKey := &virtualKeysToAdd[i]
			if skippedCreates[virtualKey.ID] {
				continue
			}
			if governed.skipKeyLimits(virtualKey.ID) {
				// Created as the profile's: nothing of its own, the state an adopt leaves a key in.
				virtualKey.Budgets = nil
				virtualKey.ProviderConfigs = nil
				virtualKey.MCPConfigs = nil
				virtualKey.RateLimitID = nil
				virtualKey.AllowAllProviders = false
				if governed.keys[virtualKey.ID] == governorUnknown {
					virtualKey.ConfigHash = ""
				}
			}
			providerConfigs := virtualKey.ProviderConfigs
			mcpConfigs := virtualKey.MCPConfigs
			// Written to the key's tier below; left here the save would cascade them as the key's own.
			inlineBudgets := virtualKey.Budgets
			rateLimitID := virtualKey.RateLimitID
			// Grants are written after the key, through the same checks an update uses: left here the
			// save would cascade them, and one name with no stored relay or agent fails the whole sync.
			relayGrants := virtualKey.RelayConfigs
			agentGrants := virtualKey.AgentGrants
			virtualKey.ProviderConfigs = nil
			virtualKey.MCPConfigs = nil
			virtualKey.Budgets = nil
			virtualKey.RateLimitID = nil
			virtualKey.RelayConfigs = nil
			virtualKey.AgentGrants = nil
			// Here we wll filter provider / keys that are not available
			if err := config.ConfigStore.CreateVirtualKey(ctx, virtualKey, tx); err != nil {
				return fmt.Errorf("failed to create virtual key %s: %w", virtualKey.ID, err)
			}
			virtualKey.RelayConfigs = relayGrants
			virtualKey.AgentGrants = agentGrants
			if len(relayGrants) > 0 && !governed.skipKeyLimits(virtualKey.ID) {
				stored, err := relayNamesForGrants()
				if err != nil {
					return fmt.Errorf("failed to list relays for virtual key relay grants: %w", err)
				}
				if grants := grantableRelayGrants(relayGrants, stored, virtualKey.ID, virtualKey.Name); len(grants) > 0 {
					if err := config.ConfigStore.ReplaceVirtualKeyRelayGrants(ctx, virtualKey.ID, grants, tx); err != nil {
						return fmt.Errorf("failed to create relay grants for virtual key %s: %w", virtualKey.ID, err)
					}
				}
			}
			if len(agentGrants) > 0 {
				names, err := grantableAgentNames(ctx, config.ConfigStore, agentGrants, virtualKey.ID, virtualKey.Name)
				if err != nil {
					return fmt.Errorf("failed to list agents for virtual key agent grants: %w", err)
				}
				if len(names) > 0 {
					if err := config.ConfigStore.ReplaceVirtualKeyAgentGrants(ctx, virtualKey.ID, names, tx); err != nil {
						return fmt.Errorf("failed to create agent grants for virtual key %s: %w", virtualKey.ID, err)
					}
				}
			}
			pendingVKLimits = append(pendingVKLimits, virtualKeyTierState{
				vkID: virtualKey.ID, budgets: inlineBudgets,
				keyRateLimitID: rateLimitID, keyRateLimitStated: true,
				keyCalendarAligned: &virtualKey.CalendarAligned,
				declared:           declaredTier(fileTiers, virtualKey.ID, nil),
			})
			for j := range providerConfigs {
				providerConfigs[j].VirtualKeyID = virtualKey.ID
				// As above.
				pcBudgets := providerConfigs[j].Budgets
				pcRateLimitID := providerConfigs[j].RateLimitID
				providerConfigs[j].Budgets = nil
				providerConfigs[j].RateLimitID = nil
				if err := config.ConfigStore.CreateVirtualKeyProviderConfig(ctx, &providerConfigs[j], tx); err != nil {
					return fmt.Errorf("failed to create provider config for virtual key %s: %w", virtualKey.ID, err)
				}
				provider := providerConfigs[j].Provider
				pendingVKLimits = append(pendingVKLimits, virtualKeyTierState{
					vkID: virtualKey.ID, provider: &provider, budgets: pcBudgets,
					keyRateLimitID: pcRateLimitID, keyRateLimitStated: true,
					keyCalendarAligned: &virtualKey.CalendarAligned,
					declared:           declaredTier(fileTiers, virtualKey.ID, &provider),
				})
				// The file's own slice: restore it, or the prune reads the blanks as declared absence.
				providerConfigs[j].Budgets = pcBudgets
				providerConfigs[j].RateLimitID = pcRateLimitID
			}
			for j := range mcpConfigs {
				mcpConfigs[j].VirtualKeyID = virtualKey.ID
				if err := config.ConfigStore.CreateVirtualKeyMCPConfig(ctx, &mcpConfigs[j], tx); err != nil {
					return fmt.Errorf("failed to create MCP config for virtual key %s: %w", virtualKey.ID, err)
				}
			}

			virtualKey.ProviderConfigs = providerConfigs
			virtualKey.MCPConfigs = mcpConfigs
		}

		// virtual_key_id names the key a budget funds; the key's tier owns the row.
		for _, budget := range pendingVirtualKeyBudgetsToAdd {
			if governed.skipKeyLimits(*budget.VirtualKeyID) || skippedCreates[*budget.VirtualKeyID] {
				continue
			}
			pendingVKLimits = append(pendingVKLimits, virtualKeyTierState{
				vkID: *budget.VirtualKeyID, budgets: []configstoreTables.TableBudget{budget},
				declared: declaredTier(fileTiers, *budget.VirtualKeyID, nil),
			})
		}

		// Existing rows take the same path, which moves a directly owned one onto the tier.
		for _, budget := range pendingVirtualKeyBudgetsToUpdate {
			if governed.skipKeyLimits(*budget.VirtualKeyID) || skippedCreates[*budget.VirtualKeyID] {
				continue
			}
			pendingVKLimits = append(pendingVKLimits, virtualKeyTierState{
				vkID: *budget.VirtualKeyID, budgets: []configstoreTables.TableBudget{budget},
				declared: declaredTier(fileTiers, *budget.VirtualKeyID, nil),
			})
		}

		// As above, keyed by provider_config_id.
		for _, budget := range pendingProviderConfigBudgetsToAdd {
			if governed.skipProviderConfigBudget(*budget.ProviderConfigID) || providerConfigOfSkippedCreate[*budget.ProviderConfigID] {
				continue
			}
			vkID, provider, err := providerConfigLimitOwner(ctx, tx, *budget.ProviderConfigID)
			if err != nil {
				return fmt.Errorf("failed to resolve provider config %d of budget %s: %w", *budget.ProviderConfigID, budget.ID, err)
			}
			pendingVKLimits = append(pendingVKLimits, virtualKeyTierState{
				vkID: vkID, provider: &provider, budgets: []configstoreTables.TableBudget{budget},
				declared: declaredTier(fileTiers, vkID, &provider),
			})
		}

		// As above.
		for _, budget := range pendingProviderConfigBudgetsToUpdate {
			if governed.skipProviderConfigBudget(*budget.ProviderConfigID) || providerConfigOfSkippedCreate[*budget.ProviderConfigID] {
				continue
			}
			vkID, provider, err := providerConfigLimitOwner(ctx, tx, *budget.ProviderConfigID)
			if err != nil {
				return fmt.Errorf("failed to resolve provider config %d of budget %s: %w", *budget.ProviderConfigID, budget.ID, err)
			}
			pendingVKLimits = append(pendingVKLimits, virtualKeyTierState{
				vkID: vkID, provider: &provider, budgets: []configstoreTables.TableBudget{budget},
				declared: declaredTier(fileTiers, vkID, &provider),
			})
		}

		// Delete before the writes below: a replacement rule usually reuses the priority the
		// obsolete one is vacating, so inserting first would collide with a row we're removing.
		for _, ruleID := range routingRulesToDelete {
			if err := config.ConfigStore.DeleteRoutingRule(ctx, ruleID, tx); err != nil {
				if errors.Is(err, configstore.ErrNotFound) {
					continue
				}
				return fmt.Errorf("failed to delete routing rule %s: %w", ruleID, err)
			}
		}

		// Apply routing rules as a batch so the unique-priority-per-scope check runs against
		// the final state, not intermediate steps. A valid permutation (e.g. swapping two
		// rules' priorities) transiently duplicates a priority mid-sync but is not a real
		// conflict; a genuine end-state duplicate still errors.
		if err := config.ConfigStore.SyncRoutingRules(ctx, routingRulesToAdd, routingRulesToUpdate, tx); err != nil {
			return fmt.Errorf("failed to sync routing rules: %w", err)
		}

		// Create pricing overrides (new from config.json)
		for _, override := range pricingOverridesToAdd {
			if err := config.ConfigStore.CreatePricingOverride(ctx, &override, tx); err != nil {
				return fmt.Errorf("failed to create pricing override %s: %w", override.ID, err)
			}
		}

		// Update pricing overrides (config.json changed)
		for _, override := range pricingOverridesToUpdate {
			if err := config.ConfigStore.UpdatePricingOverride(ctx, &override, tx); err != nil {
				return fmt.Errorf("failed to update pricing override %s: %w", override.ID, err)
			}
		}
		// A governance.budgets entry naming a model config stays on it when the model config's budget_ids
		// are rewritten: the entry is not written again while its hash is unchanged.
		budgetsNamingModelConfig := map[string][]string{}
		if governanceInConfigJSON != nil {
			for _, budget := range governanceInConfigJSON.Budgets {
				if budget.ModelConfigID != nil && *budget.ModelConfigID != "" {
					budgetsNamingModelConfig[*budget.ModelConfigID] = append(budgetsNamingModelConfig[*budget.ModelConfigID], budget.ID)
				}
			}
		}
		// Create model configs (new from config.json)
		modelConfigsCreated := map[string]bool{}
		for _, modelConfig := range modelConfigsToAdd {
			if governed.skipModelConfig(&modelConfig) || (modelConfig.Scope == configstoreTables.ModelConfigScopeVirtualKey && modelConfig.ScopeID != nil && skippedCreates[*modelConfig.ScopeID]) {
				continue
			}
			declaredRateLimit := modelConfig.RateLimitID
			if err := dropRefusedModelConfigLinks(tx, &modelConfig, refusedBudgetLinks); err != nil {
				return err
			}
			if declaredRateLimit != nil && modelConfig.RateLimitID == nil {
				forgetRefusedRateLimit(governanceInConfigJSON, fileTiers, modelConfig.ID)
			}
			if err := config.ConfigStore.CreateModelConfig(ctx, &modelConfig, tx); err != nil {
				return fmt.Errorf("failed to create model config %s: %w", modelConfig.ID, err)
			}
			modelConfigsCreated[modelConfig.ID] = true
			if len(modelConfig.BudgetIDs) > 0 {
				if err := linkModelConfigBudgets(tx, modelConfig.ID, modelConfig.BudgetIDs, budgetsNamingModelConfig[modelConfig.ID]); err != nil {
					return err
				}
			}
		}

		// Update model configs (config.json changed)
		for _, modelConfig := range modelConfigsToUpdate {
			if governed.skipModelConfig(&modelConfig) || (modelConfig.Scope == configstoreTables.ModelConfigScopeVirtualKey && modelConfig.ScopeID != nil && skippedCreates[*modelConfig.ScopeID]) {
				continue
			}
			if holder, err := config.ConfigStore.ModelConfigIDWithShape(ctx, &modelConfig, tx); err != nil {
				return fmt.Errorf("failed to check the scope of model config %s: %w", modelConfig.ID, err)
			} else if holder != "" {
				logger.Warn("model config %q from config.json: model config %q already has its scope, model and provider; skipping this model config. Remove one of them", modelConfig.ID, holder)
				// The owner pass leaves the budgets this edit lists alone, as the edit is not applied.
				if refusedBudgetLinks != nil {
					refusedBudgetLinks["skipped model config\x00"+modelConfig.ID] = true
				}
				continue
			}
			declaredRateLimit := modelConfig.RateLimitID
			// Taken before any id is dropped, here or while the file was prepared: a list that loses every id
			// still unlinks the stored ones, as the file says, and the warning names what was unlinked.
			declaresBudgetIDs := len(modelConfig.BudgetIDs) > 0 || budgetListsDeclared[modelConfig.ID]
			listedBeforeChecks := len(modelConfig.BudgetIDs) > 0
			if err := dropRefusedModelConfigLinks(tx, &modelConfig, refusedBudgetLinks); err != nil {
				return err
			}
			if declaredRateLimit != nil && modelConfig.RateLimitID == nil {
				forgetRefusedRateLimit(governanceInConfigJSON, fileTiers, modelConfig.ID)
			}
			if err := config.ConfigStore.UpdateModelConfig(ctx, &modelConfig, tx); err != nil {
				return fmt.Errorf("failed to update model config %s: %w", modelConfig.ID, err)
			}
			// A list the ownership checks emptied here; one emptied while the file was prepared was warned there.
			if listedBeforeChecks && len(modelConfig.BudgetIDs) == 0 {
				if err := warnBudgetListEmptied(ctx, config.ConfigStore, tx, modelConfig.ID); err != nil {
					return err
				}
			}
			if declaresBudgetIDs {
				if err := linkModelConfigBudgets(tx, modelConfig.ID, modelConfig.BudgetIDs, budgetsNamingModelConfig[modelConfig.ID]); err != nil {
					return err
				}
			}
		}

		for _, budgetID := range slices.Sorted(maps.Keys(linkAfterModelConfigs)) {
			mcID := linkAfterModelConfigs[budgetID]
			if !modelConfigsCreated[mcID] {
				continue
			}
			if err := config.ConfigStore.SetBudgetOwner(ctx, budgetID, &configstoreTables.TableBudget{ModelConfigID: &mcID}, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return fmt.Errorf("failed to link budget %s to model config %s: %w", budgetID, mcID, err)
			}
			// The model config is the budget's one owner, as v2.9.2's save of the file's row left it.
			if err := config.ConfigStore.ClearBudgetBusinessUnit(ctx, budgetID, tx); err != nil {
				return fmt.Errorf("failed to link budget %s to model config %s: %w", budgetID, mcID, err)
			}
		}

		// Held back until the file's own model configs exist, so find-or-create resolves to them.
		for _, pending := range pendingVKLimits {
			// A governed key's tier is the profile's: creating one here would restore by another route
			// the rows governedEntitiesInConfig holds back, for the next adopt to strip again.
			if governed.skipKeyLimits(pending.vkID) {
				continue
			}
			if err := writeVirtualKeyTierLimits(ctx, config.ConfigStore, tx, pending, fileRateLimitIDs); err != nil {
				return fmt.Errorf("failed to write limits of virtual key %s: %w", pending.vkID, err)
			}
		}

		// Upsert provider governance links (budget_id/rate_limit_id) for newly added mappings.
		for _, provider := range providersToAdd {
			if provider.Name == "" {
				continue
			}
			if err := dropRefusedProviderLinks(tx, &provider); err != nil {
				return err
			}
			updates := map[string]interface{}{
				"budget_id":     provider.BudgetID,
				"rate_limit_id": provider.RateLimitID,
			}
			result := tx.Model(&configstoreTables.TableProvider{}).
				Where("name = ?", provider.Name).
				Select("budget_id", "rate_limit_id").
				Updates(updates)
			if result.Error != nil {
				return fmt.Errorf("failed to create provider governance mapping for %s: %w", provider.Name, result.Error)
			}
			if result.RowsAffected == 0 {
				return fmt.Errorf(
					"failed to create provider governance mapping for %s: no provider row found (budget_id=%v, rate_limit_id=%v)",
					provider.Name,
					provider.BudgetID,
					provider.RateLimitID,
				)
			}
		}

		// Update provider governance links when config file values changed.
		for _, provider := range providersToUpdate {
			if provider.Name == "" {
				continue
			}
			if err := dropRefusedProviderLinks(tx, &provider); err != nil {
				return err
			}
			updates := map[string]interface{}{
				"budget_id":     provider.BudgetID,
				"rate_limit_id": provider.RateLimitID,
			}
			result := tx.Model(&configstoreTables.TableProvider{}).
				Where("name = ?", provider.Name).
				Select("budget_id", "rate_limit_id").
				Updates(updates)
			if result.Error != nil {
				return fmt.Errorf("failed to update provider governance mapping for %s: %w", provider.Name, result.Error)
			}
			if result.RowsAffected == 0 {
				return fmt.Errorf(
					"failed to update provider governance mapping for %s: no provider row found (budget_id=%v, rate_limit_id=%v)",
					provider.Name,
					provider.BudgetID,
					provider.RateLimitID,
				)
			}
		}

		// Owners left as stored this boot are not re-anchored; the rest are, once every owner is final.
		for id := range alignmentSwitchedOn {
			if key, ok := strings.CutPrefix(id, "key:"); ok && governed.keys[key] == governorUnknown {
				delete(alignmentSwitchedOn, id)
			}
		}
		for _, mc := range modelConfigsToUpdate {
			if governed.skipModelConfig(&mc) {
				delete(alignmentSwitchedOn, "mc:"+mc.ID)
			}
		}

		if complexityAnalyzerConfigToUpdate != nil {
			// Returned, not logged: the update takes a row lock that inserts both
			// complexity rows before it writes either of them, so swallowing a
			// failure here commits whatever part of it landed. Every other branch
			// in this transaction fails the same way.
			if err := config.ConfigStore.UpdateComplexityAnalyzerConfig(ctx, complexityAnalyzerConfigToUpdate, tx); err != nil {
				return fmt.Errorf("failed to sync complexity analyzer config from config file: %w", err)
			}
		}

		return nil
	}()
	// Memory, the complexity config included, is read back from the store once the sync commits.
	return err
}

// lockGovernanceLimits locks, in id order, every budget and rate limit the given governance configs hold
// or link, before the sync writes any of them. Later passes reach these rows in another order (tier
// budgets, cascades of a delete), and the usage dump locks them in id order.
func lockGovernanceLimits(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, govs ...*configstore.GovernanceConfig) error {
	budgets, rateLimits := governanceLimitIDs(govs...)
	if err := store.LockBudgetsForUpdate(ctx, budgets, tx); err != nil {
		return err
	}
	return store.LockRateLimitsForUpdate(ctx, rateLimits, tx)
}

// governanceLimitIDs lists the budget and rate limit ids the configs declare or link, inline or by id.
func governanceLimitIDs(govs ...*configstore.GovernanceConfig) (budgets, rateLimits []string) {
	budgetSet, rateLimitSet := map[string]bool{}, map[string]bool{}
	addBudget := func(id *string) {
		if id != nil && *id != "" {
			budgetSet[*id] = true
		}
	}
	addBudgets := func(rows []configstoreTables.TableBudget) {
		for i := range rows {
			addBudget(&rows[i].ID)
		}
	}
	addRateLimit := func(id *string, row *configstoreTables.TableRateLimit) {
		if id != nil && *id != "" {
			rateLimitSet[*id] = true
		}
		if row != nil && row.ID != "" {
			rateLimitSet[row.ID] = true
		}
	}
	for _, gov := range govs {
		if gov == nil {
			continue
		}
		addBudgets(gov.Budgets)
		for i := range gov.RateLimits {
			addRateLimit(&gov.RateLimits[i].ID, nil)
		}
		for i := range gov.Teams {
			addBudgets(gov.Teams[i].Budgets)
			addRateLimit(gov.Teams[i].RateLimitID, gov.Teams[i].RateLimit)
		}
		for i := range gov.Customers {
			addBudgets(gov.Customers[i].Budgets)
			addBudget(gov.Customers[i].BudgetID)
			addRateLimit(gov.Customers[i].RateLimitID, gov.Customers[i].RateLimit)
		}
		for i := range gov.VirtualKeys {
			vk := &gov.VirtualKeys[i]
			addBudgets(vk.Budgets)
			addRateLimit(vk.RateLimitID, vk.RateLimit)
			for j := range vk.ProviderConfigs {
				addBudgets(vk.ProviderConfigs[j].Budgets)
				addRateLimit(vk.ProviderConfigs[j].RateLimitID, vk.ProviderConfigs[j].RateLimit)
			}
		}
		for i := range gov.ModelConfigs {
			addBudget(gov.ModelConfigs[i].BudgetID)
			for j := range gov.ModelConfigs[i].BudgetIDs {
				addBudget(&gov.ModelConfigs[i].BudgetIDs[j])
			}
			addRateLimit(gov.ModelConfigs[i].RateLimitID, nil)
		}
		for i := range gov.Providers {
			addBudget(gov.Providers[i].BudgetID)
			addRateLimit(gov.Providers[i].RateLimitID, nil)
		}
	}
	budgets = slices.Sorted(maps.Keys(budgetSet))
	rateLimits = slices.Sorted(maps.Keys(rateLimitSet))
	return budgets, rateLimits
}

// ownershipRefused reports whether a link check refused the link rather than failing to read the store:
// a refusal is a plain error, a store failure wraps its cause.
func ownershipRefused(err error) bool {
	return err != nil && errors.Unwrap(err) == nil
}

// forgetRefusedRateLimit clears a rate limit the ownership check refused from the file's model config and
// from the tier declarations read from it, so the key's tier write later in the sync does not attach it.
func forgetRefusedRateLimit(gov *configstore.GovernanceConfig, tiers map[string]*configstoreTables.TableModelConfig, modelConfigID string) {
	if gov != nil {
		for i := range gov.ModelConfigs {
			if gov.ModelConfigs[i].ID == modelConfigID {
				gov.ModelConfigs[i].RateLimitID = nil
			}
		}
	}
	for _, tier := range tiers {
		if tier.ID == modelConfigID {
			tier.RateLimitID = nil
		}
	}
}

// dropRefusedModelConfigLinks runs v2.9.2's ownership checks on a model config's links and drops each one
// they refuse with a warning, where v2.9.2 failed the sync.
func dropRefusedModelConfigLinks(tx *gorm.DB, modelConfig *configstoreTables.TableModelConfig, refusedLinks map[string]bool) error {
	refused := func(err error) (bool, error) {
		if ownershipRefused(err) {
			logger.Warn("model config %q in config.json: %v; the link is dropped", modelConfig.ID, err)
			return true, nil
		}
		return false, err
	}
	if drop, err := refused(validateBudgetLinkOwnership(tx, modelConfig.BudgetID, "model config", modelConfig.ID)); err != nil {
		return err
	} else if drop {
		modelConfig.BudgetID = nil
	}
	if drop, err := refused(validateRateLimitLinkOwnership(tx, modelConfig.RateLimitID, "model config", modelConfig.ID)); err != nil {
		return err
	} else if drop {
		modelConfig.RateLimitID = nil
	}
	kept := modelConfig.BudgetIDs[:0]
	for _, budgetID := range modelConfig.BudgetIDs {
		id := budgetID
		drop, err := refused(validateBudgetLinkOwnership(tx, &id, "model config", modelConfig.ID))
		if err != nil {
			return err
		}
		if !drop {
			kept = append(kept, budgetID)
		} else if refusedLinks != nil {
			refusedLinks["model config\x00"+modelConfig.ID+"\x00"+budgetID] = true
		}
	}
	modelConfig.BudgetIDs = kept
	return nil
}

// linkCustomerBudgetID sets customer_id on the referenced budget row, verifying that the budget
// is either unowned or already owned by this customer. When clearStale is true it also
// unlinks any other budget previously owned by the customer (handles budget_id changes),
// except keep: the budgets the sync just wrote for the customer.
func linkCustomerBudgetID(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, customerID, budgetID string, clearStale bool, keep []string) error {
	var existing configstoreTables.TableBudget
	if err := tx.Select("id", "customer_id", "team_id", "virtual_key_id", "provider_config_id", "model_config_id").
		First(&existing, "id = ?", budgetID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("budget %s not found", budgetID)
		}
		return fmt.Errorf("failed to check budget ownership: %w", err)
	}
	if (existing.CustomerID != nil && *existing.CustomerID != customerID) ||
		existing.TeamID != nil || existing.VirtualKeyID != nil ||
		existing.ProviderConfigID != nil || existing.ModelConfigID != nil {
		return fmt.Errorf("budget %s is already owned by another entity", budgetID)
	}
	if clearStale {
		if err := store.UnlinkCustomerBudgets(ctx, customerID, append([]string{budgetID}, keep...), tx); err != nil {
			return fmt.Errorf("failed to unlink stale budget from customer %s: %w", customerID, err)
		}
	}
	result := tx.Model(&configstoreTables.TableBudget{}).
		Where("id = ?", budgetID).
		UpdateColumn("customer_id", customerID)
	if result.Error != nil {
		return fmt.Errorf("failed to link budget %s to customer %s: %w", budgetID, customerID, result.Error)
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("failed to link budget %s to customer %s: no row updated", budgetID, customerID)
	}
	return nil
}

// linkBudgetsAfterPrune places each budget on the tier of the provider config the prune wrote for it. A
// provider config the prune did not write leaves the budget without an owner, with a warning.
func linkBudgetsAfterPrune(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, links map[string]uint) error {
	if store == nil || tx == nil {
		return nil
	}
	for _, budgetID := range slices.Sorted(maps.Keys(links)) {
		pcID := links[budgetID]
		vkID, provider, err := providerConfigLimitOwner(ctx, tx, pcID)
		if errors.Is(err, configstore.ErrNotFound) {
			logger.Warn("budget %q in config.json names provider config %d, which was not written; the budget is kept without an owner", budgetID, pcID)
			continue
		} else if err != nil {
			return fmt.Errorf("failed to resolve provider config %d of budget %s: %w", pcID, budgetID, err)
		}
		budget, err := store.GetBudget(ctx, budgetID, tx)
		if errors.Is(err, configstore.ErrNotFound) {
			continue
		} else if err != nil {
			return fmt.Errorf("failed to read budget %s: %w", budgetID, err)
		}
		// The provider's tier holds the budget, the way the writer places a budget naming a provider config.
		state := virtualKeyTierState{vkID: vkID, provider: &provider, budgets: []configstoreTables.TableBudget{*budget}}
		if err := writeVirtualKeyTierLimits(ctx, store, tx, state, nil); err != nil {
			return fmt.Errorf("failed to link budget %s to provider config %d: %w", budgetID, pcID, err)
		}
	}
	return nil
}

// warnBudgetListEmptied warns that a model config whose file budget_ids lost every id is unlinked from
// the budgets it had, so a mistyped id shows up as a model config with no budget limit.
func warnBudgetListEmptied(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, mcID string) error {
	had, err := store.BudgetIDsOfModelConfig(ctx, mcID, tx)
	if err != nil {
		return fmt.Errorf("failed to read budgets of model config %s: %w", mcID, err)
	}
	if len(had) > 0 {
		logger.Warn("model config %q in config.json: none of its budget_ids can be linked; its previous budgets %q are unlinked and it has no budget limit", mcID, had)
	}
	return nil
}

// linkModelConfigBudgets sets model_config_id on each budget in budgetIDs, and clears it from
// any budgets previously owned by mcID that are no longer in the list, except those in keep.
func linkModelConfigBudgets(tx *gorm.DB, mcID string, budgetIDs, keep []string) error {
	// Normalize: trim whitespace and deduplicate.
	seen := make(map[string]struct{}, len(budgetIDs))
	normalized := make([]string, 0, len(budgetIDs))
	for _, raw := range budgetIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		normalized = append(normalized, id)
	}

	// Clear ownership from budgets that are no longer referenced.
	unlinkQ := tx.Model(&configstoreTables.TableBudget{}).
		Where("model_config_id = ?", mcID)
	if unlinkKeeps := append(slices.Clone(normalized), keep...); len(unlinkKeeps) > 0 {
		unlinkQ = unlinkQ.Where("id NOT IN ?", unlinkKeeps)
	}
	if err := unlinkQ.UpdateColumn("model_config_id", nil).Error; err != nil {
		return fmt.Errorf("failed to unlink stale budgets from model config %q: %w", mcID, err)
	}
	// Link the declared budgets.
	for _, id := range normalized {
		if err := tx.Model(&configstoreTables.TableBudget{}).
			Where("id = ?", id).
			UpdateColumn("model_config_id", mcID).Error; err != nil {
			return fmt.Errorf("failed to link budget %q to model config %q: %w", id, mcID, err)
		}
	}
	return nil
}

// dropRefusedProviderLinks runs v2.9.2's ownership checks on a provider's links and drops each one they
// refuse with a warning, where v2.9.2 failed the sync.
func dropRefusedProviderLinks(tx *gorm.DB, provider *configstoreTables.TableProvider) error {
	if err := validateBudgetLinkOwnership(tx, provider.BudgetID, "provider", provider.Name); ownershipRefused(err) {
		logger.Warn("provider %q in config.json: %v; the link is dropped", provider.Name, err)
		provider.BudgetID = nil
	} else if err != nil {
		return err
	}
	if err := validateRateLimitLinkOwnership(tx, provider.RateLimitID, "provider", provider.Name); ownershipRefused(err) {
		logger.Warn("provider %q in config.json: %v; the link is dropped", provider.Name, err)
		provider.RateLimitID = nil
	} else if err != nil {
		return err
	}
	return nil
}

func validateBudgetLinkOwnership(tx *gorm.DB, budgetID *string, ownerType, ownerID string) error {
	if budgetID == nil {
		return nil
	}
	id := strings.TrimSpace(*budgetID)
	if id == "" {
		return nil
	}

	var budget configstoreTables.TableBudget
	if err := tx.Select("id", "team_id", "virtual_key_id", "provider_config_id").Where("id = ?", id).First(&budget).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("budget_id %q referenced by %s %q does not exist", id, ownerType, ownerID)
		}
		return fmt.Errorf("failed to validate budget ownership for %s %q: %w", ownerType, ownerID, err)
	}

	if budget.TeamID != nil || budget.VirtualKeyID != nil || budget.ProviderConfigID != nil {
		return fmt.Errorf("budget_id %q is already owned by another governance entity and cannot be linked to %s %q", id, ownerType, ownerID)
	}

	modelQuery := tx.Model(&configstoreTables.TableModelConfig{}).Where("budget_id = ?", id)
	if ownerType == "model config" {
		modelQuery = modelQuery.Where("id <> ?", ownerID)
	}
	var modelOwner configstoreTables.TableModelConfig
	if err := modelQuery.Select("id").First(&modelOwner).Error; err == nil {
		return fmt.Errorf("budget_id %q is already linked to model config %q; cannot link to %s %q", id, modelOwner.ID, ownerType, ownerID)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("failed to validate budget ownership for %s %q: %w", ownerType, ownerID, err)
	}

	providerQuery := tx.Model(&configstoreTables.TableProvider{}).Where("budget_id = ?", id)
	if ownerType == "provider" {
		providerQuery = providerQuery.Where("name <> ?", ownerID)
	}
	var providerOwner configstoreTables.TableProvider
	if err := providerQuery.Select("name").First(&providerOwner).Error; err == nil {
		return fmt.Errorf("budget_id %q is already linked to provider %q; cannot link to %s %q", id, providerOwner.Name, ownerType, ownerID)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("failed to validate budget ownership for %s %q: %w", ownerType, ownerID, err)
	}

	return nil
}

func validateRateLimitLinkOwnership(tx *gorm.DB, rateLimitID *string, ownerType, ownerID string) error {
	if rateLimitID == nil {
		return nil
	}
	id := strings.TrimSpace(*rateLimitID)
	if id == "" {
		return nil
	}

	var rateLimit configstoreTables.TableRateLimit
	if err := tx.Select("id").Where("id = ?", id).First(&rateLimit).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("rate_limit_id %q referenced by %s %q does not exist", id, ownerType, ownerID)
		}
		return fmt.Errorf("failed to validate rate_limit ownership for %s %q: %w", ownerType, ownerID, err)
	}

	modelQuery := tx.Model(&configstoreTables.TableModelConfig{}).Where("rate_limit_id = ?", id)
	if ownerType == "model config" {
		modelQuery = modelQuery.Where("id <> ?", ownerID)
	}
	var modelOwner configstoreTables.TableModelConfig
	if err := modelQuery.Select("id").First(&modelOwner).Error; err == nil {
		return fmt.Errorf("rate_limit_id %q is already linked to model config %q; cannot link to %s %q", id, modelOwner.ID, ownerType, ownerID)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("failed to validate rate_limit ownership for %s %q: %w", ownerType, ownerID, err)
	}

	providerQuery := tx.Model(&configstoreTables.TableProvider{}).Where("rate_limit_id = ?", id)
	if ownerType == "provider" {
		providerQuery = providerQuery.Where("name <> ?", ownerID)
	}
	var providerOwner configstoreTables.TableProvider
	if err := providerQuery.Select("name").First(&providerOwner).Error; err == nil {
		return fmt.Errorf("rate_limit_id %q is already linked to provider %q; cannot link to %s %q", id, providerOwner.Name, ownerType, ownerID)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("failed to validate rate_limit ownership for %s %q: %w", ownerType, ownerID, err)
	}

	var teamOwner configstoreTables.TableTeam
	if err := tx.Model(&configstoreTables.TableTeam{}).
		Where("rate_limit_id = ?", id).
		Select("id").
		First(&teamOwner).Error; err == nil {
		return fmt.Errorf("rate_limit_id %q is already linked to team %q; cannot link to %s %q", id, teamOwner.ID, ownerType, ownerID)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("failed to validate rate_limit ownership for %s %q: %w", ownerType, ownerID, err)
	}

	var vkOwner configstoreTables.TableVirtualKeyProviderConfig
	if err := tx.Model(&configstoreTables.TableVirtualKeyProviderConfig{}).
		Where("rate_limit_id = ?", id).
		Select("id").
		First(&vkOwner).Error; err == nil {
		return fmt.Errorf("rate_limit_id %q is already linked to virtual-key provider config %d; cannot link to %s %q", id, vkOwner.ID, ownerType, ownerID)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("failed to validate rate_limit ownership for %s %q: %w", ownerType, ownerID, err)
	}

	return nil
}

// isPasswordHash checks if a string is already a password hash (PBKDF2 or bcrypt)
// rather than a plaintext password.
func isPasswordHash(s string) bool {
	return encrypt.IsPasswordHash(s)
}

// preserveSecretVar returns a new SecretVar with the given value but preserving
// env var metadata (SecretVar reference and FromEnv flag) from the source.
// This allows the hashed password to be used as the value while retaining
// the original env var reference for display in the UI.
func preserveSecretVar(source *schemas.SecretVar, value string) *schemas.SecretVar {
	if source == nil {
		return schemas.NewSecretVar(value)
	}
	if source.IsFromSecret() {
		sv := *source
		sv.Val = value
		return &sv
	}
	return &schemas.SecretVar{Val: value}
}

// loadAuthConfig loads auth config from file.
// File config (configData) always takes precedence over DB config.
func loadAuthConfig(ctx context.Context, config *Config, configData *ConfigData) error {
	hasFileConfig := configData != nil && (configData.AuthConfig != nil || (configData.Governance != nil && configData.Governance.AuthConfig != nil))
	if !hasFileConfig && (config.GovernanceConfig == nil || config.GovernanceConfig.AuthConfig == nil) {
		return nil
	}
	// Ensure GovernanceConfig is initialized
	if config.GovernanceConfig == nil {
		config.GovernanceConfig = &configstore.GovernanceConfig{}
	}
	if config.ConfigStore == nil {
		logger.Warn("config store is required to load auth config from file")
		if hasFileConfig {
			config.GovernanceConfig.AuthConfig = configData.AuthConfig
		}
		return nil
	}
	// Load existing auth config from DB
	dbAuthConfig, err := config.ConfigStore.GetAuthConfig(ctx)
	if err != nil && !errors.Is(err, configstore.ErrNotFound) {
		return fmt.Errorf("failed to get auth config from store: %w", err)
	}
	// If no file config, use DB config and return (no write needed)
	if !hasFileConfig {
		if dbAuthConfig != nil {
			config.GovernanceConfig.AuthConfig = dbAuthConfig
		}
		return nil
	}
	var authConfig *configstore.AuthConfig
	if configData.Governance != nil && configData.Governance.AuthConfig != nil {
		authConfig = configData.Governance.AuthConfig
	} else if configData.AuthConfig != nil {
		authConfig = configData.AuthConfig
	}
	if authConfig == nil {
		return nil
	}
	// Fail-closed: if env/vault reference is unresolved, don't persist empty credentials.
	if authConfig.AdminUserName != nil && authConfig.AdminUserName.GetValue() == "" && authConfig.AdminUserName.IsFromSecret() {
		logger.Warn("username set with external reference but value is empty: %s", authConfig.AdminUserName.GetRawRef())
	}
	if authConfig.AdminPassword != nil && authConfig.AdminPassword.GetValue() == "" && authConfig.AdminPassword.IsFromSecret() {
		logger.Warn("password set with external reference but value is empty: %s", authConfig.AdminPassword.GetRawRef())
	}
	if authConfig.AdminPassword == nil || authConfig.AdminUserName == nil {
		logger.Warn("auth config is missing admin_username or admin_password, skipping auth config processing")
		return nil
	}
	filePassword := authConfig.AdminPassword.GetValue()
	// If DB already matches file config, skip hashing and DB write
	if dbAuthConfig != nil {
		usernameMatch := dbAuthConfig.AdminUserName.GetValue() == authConfig.AdminUserName.GetValue()
		boolsMatch := dbAuthConfig.IsEnabled == authConfig.IsEnabled
		var passwordMatch bool
		if filePassword == "" {
			passwordMatch = dbAuthConfig.AdminPassword.GetValue() == ""
		} else if isPasswordHash(filePassword) {
			passwordMatch = dbAuthConfig.AdminPassword.GetValue() == filePassword
		} else {
			passwordMatch, _ = encrypt.CompareHash(dbAuthConfig.AdminPassword.GetValue(), filePassword)
		}
		if usernameMatch && passwordMatch && boolsMatch {
			// DB matches file -- use DB hash but preserve file env var references
			config.GovernanceConfig.AuthConfig = &configstore.AuthConfig{
				AdminUserName: authConfig.AdminUserName,
				AdminPassword: preserveSecretVar(authConfig.AdminPassword, dbAuthConfig.AdminPassword.GetValue()),
				IsEnabled:     authConfig.IsEnabled,
			}
			return nil
		}
		if !passwordMatch {
			// Here we nuke all sessions
			if err := config.ConfigStore.FlushSessions(ctx); err != nil {
				return fmt.Errorf("failed to flush sessions: %w", err)
			}
		}
	}
	// Hash password if it is plaintext (not already a PBKDF2 or bcrypt hash)
	hashedPassword := filePassword
	if hashedPassword != "" && !isPasswordHash(hashedPassword) {
		var err error
		hashedPassword, err = encrypt.Hash(hashedPassword)
		if err != nil {
			return fmt.Errorf("failed to hash auth password: %w", err)
		}
	}
	// Build auth config with hashed password but preserve env var references
	config.GovernanceConfig.AuthConfig = &configstore.AuthConfig{
		AdminUserName: authConfig.AdminUserName,
		AdminPassword: preserveSecretVar(authConfig.AdminPassword, hashedPassword),
		IsEnabled:     authConfig.IsEnabled,
	}
	// Persist to config store
	if err := config.ConfigStore.UpdateAuthConfig(ctx, config.GovernanceConfig.AuthConfig); err != nil {
		return fmt.Errorf("failed to update auth config: %w", err)
	}
	return nil
}

// loadPlugins loads and merges plugins from file
func loadPlugins(ctx context.Context, config *Config, configData *ConfigData) {
	// Hash of config.json recorded at each stored plugin's last sync, keyed by plugin name.
	storedPluginHashes := make(map[string]string)
	// First load plugins from DB
	if config.ConfigStore != nil {
		logger.Debug("getting plugins from store")
		plugins, err := config.ConfigStore.GetPlugins(ctx)
		if err != nil {
			logger.Warn("failed to get plugins from store: %v", err)
		}
		if plugins != nil {
			config.PluginConfigs = make([]*schemas.PluginConfig, len(plugins))
			for i, plugin := range plugins {
				pluginConfig := &schemas.PluginConfig{
					Name:      plugin.Name,
					Enabled:   plugin.Enabled,
					Config:    plugin.Config,
					Path:      plugin.Path,
					Version:   bifrost.Ptr(plugin.Version),
					Placement: plugin.Placement,
					Order:     plugin.Order,
				}
				if plugin.Name == semanticcache.PluginName {
					if err := config.ValidateSemanticCacheConfig(pluginConfig); err != nil {
						logger.Warn("failed to validate semantic cache config: %v", err)
					}
				}
				storedPluginHashes[plugin.Name] = plugin.ConfigHash
				config.PluginConfigs[i] = pluginConfig
			}
		}
	}

	// Merge with config file plugins
	if len(configData.Plugins) > 0 {
		if configData.isConfigJSONSourceOfTruth() && configData.sectionPresent("plugins") {
			syncPluginsFromFile(ctx, config, configData)
		} else {
			mergePlugins(ctx, config, configData, storedPluginHashes)
		}
	} else if configData.isConfigJSONSourceOfTruth() && configData.sectionPresent("plugins") {
		syncPluginsFromFile(ctx, config, configData)
	}
}

// defaultPluginVersion mirrors the version column default, so a config.json entry that
// omits version hashes identically to the row stored for it.
const defaultPluginVersion int16 = 1

// pluginVersionOrDefault resolves an optional config.json plugin version.
func pluginVersionOrDefault(v *int16) int16 {
	if v == nil || *v == 0 {
		return defaultPluginVersion
	}
	return *v
}

// generatePluginConfigHash hashes a plugin entry as declared in config.json, used to
// detect file edits across restarts. It goes through configstore.GeneratePluginHash so a
// file entry hashes exactly like the stored row the config_hash migration pre-populated.
func generatePluginConfigHash(p *schemas.PluginConfig) (string, error) {
	if p == nil {
		return "", fmt.Errorf("nil plugin config")
	}
	return configstore.GeneratePluginHash(configstoreTables.TablePlugin{
		Name:      p.Name,
		Enabled:   p.Enabled,
		Path:      p.Path,
		Config:    p.Config,
		Version:   pluginVersionOrDefault(p.Version),
		Placement: p.Placement,
		Order:     p.Order,
	})
}

// carryPluginOrderingFields fills in the DB-only placement and order that config.json does
// not declare, from the stored row. Declaring either is a file edit - both are hashed when
// present - so this only ever supplies what the file left out, keeping a plugin's ordering
// with the database when config.json says nothing about it.
func carryPluginOrderingFields(file *schemas.PluginConfig, stored *schemas.PluginConfig) {
	if file == nil || stored == nil {
		return
	}
	if file.Placement == nil {
		file.Placement = stored.Placement
	}
	if file.Order == nil {
		file.Order = stored.Order
	}
}

// mergePlugins merges config.json plugins into the plugins already loaded from the store,
// using hash-based reconciliation. storedHashes holds the hash of config.json recorded at
// each stored plugin's last sync: a mismatch means the file changed since then and takes
// precedence, while a match keeps the stored row so UI/API edits survive. A row with no
// stored hash has no baseline yet and is kept too, with this boot's file hash recorded as
// its baseline - see migrationClearPluginConfigHashes for why rows arrive in that state.
func mergePlugins(ctx context.Context, config *Config, configData *ConfigData, storedHashes map[string]string) {
	logger.Debug("processing plugins from config file")
	// File hashes reconciled this run, by plugin name, to persist as the new baseline.
	syncedHashes := make(map[string]string, len(configData.Plugins))
	if len(config.PluginConfigs) == 0 {
		logger.Debug("no plugins found in store, using plugins from config file")
		config.PluginConfigs = make([]*schemas.PluginConfig, 0, len(configData.Plugins))
		for _, plugin := range configData.Plugins {
			if plugin == nil {
				continue
			}
			config.PluginConfigs = append(config.PluginConfigs, plugin)
			fileHash, err := generatePluginConfigHash(plugin)
			if err != nil {
				logger.Warn("failed to generate config hash for plugin %s: %v", plugin.Name, err)
				continue
			}
			syncedHashes[plugin.Name] = fileHash
		}
	} else {
		for _, plugin := range configData.Plugins {
			if plugin == nil {
				continue
			}
			fileHash, err := generatePluginConfigHash(plugin)
			if err != nil {
				// Fall through to a file-wins sync, but leave the stored hash alone so the
				// next startup re-evaluates instead of persisting an empty hash.
				logger.Warn("failed to generate config hash for plugin %s: %v", plugin.Name, err)
			}
			existingIdx := slices.IndexFunc(config.PluginConfigs, func(p *schemas.PluginConfig) bool {
				return p.Name == plugin.Name
			})
			if existingIdx == -1 {
				logger.Debug("adding new plugin %s to config.PluginConfigs", plugin.Name)
				config.PluginConfigs = append(config.PluginConfigs, plugin)
				if err == nil {
					syncedHashes[plugin.Name] = fileHash
				}
				continue
			}
			// An empty stored hash means no config.json baseline was ever recorded for this
			// row - the state migrationClearPluginConfigHashes normalizes every pre-existing
			// row into. Nothing says the file changed, so keep the stored config and let the
			// write-back below record this boot's file hash as the baseline; from then on a
			// real file edit is what syncs.
			storedHash := storedHashes[plugin.Name]
			if err == nil && (storedHash == fileHash || storedHash == "") {
				logger.Debug("no config file change for plugin %s, keeping stored config", plugin.Name)
				// semaphore_size and inject_timeout are declared in config.json but not
				// persisted on the plugin row, so carry them over rather than dropping
				// them along with the file entry.
				config.PluginConfigs[existingIdx].SemaphoreSize = plugin.SemaphoreSize
				config.PluginConfigs[existingIdx].InjectTimeout = plugin.InjectTimeout
				syncedHashes[plugin.Name] = fileHash
				continue
			}
			logger.Debug("config hash mismatch for plugin %s, syncing from config file", plugin.Name)
			carryPluginOrderingFields(plugin, config.PluginConfigs[existingIdx])
			config.PluginConfigs[existingIdx] = plugin
			if err == nil {
				syncedHashes[plugin.Name] = fileHash
			}
		}
	}

	// Update store
	if config.ConfigStore != nil {
		logger.Debug("updating plugins in store")
		for _, plugin := range config.PluginConfigs {
			pluginConfigCopy, err := DeepCopy(plugin.Config)
			if err != nil {
				logger.Warn("failed to deep copy plugin config, skipping database update: %v", err)
				continue
			}
			// Plugins not synced from the file this run keep the hash already stored,
			// so writing them back does not look like a file change next startup.
			configHash, ok := syncedHashes[plugin.Name]
			if !ok {
				configHash = storedHashes[plugin.Name]
			}
			pluginConfig := &configstoreTables.TablePlugin{
				Name:       plugin.Name,
				Enabled:    plugin.Enabled,
				Config:     pluginConfigCopy,
				Path:       plugin.Path,
				Version:    pluginVersionOrDefault(plugin.Version),
				Placement:  plugin.Placement,
				Order:      plugin.Order,
				ConfigHash: configHash,
			}
			if err := config.ConfigStore.UpsertPlugin(ctx, pluginConfig); err != nil {
				logger.Warn("failed to update plugin: %v", err)
			}
		}
	}
}

// syncPluginsFromFile replaces stored plugin configs with the plugins declared in config.json.
func syncPluginsFromFile(ctx context.Context, config *Config, configData *ConfigData) {
	logger.Debug("source_of_truth=config.json: syncing plugins exactly from config file")
	if config.ConfigStore == nil {
		// No store to reconcile against, so in-memory cannot diverge from the DB.
		config.PluginConfigs = configData.Plugins
		return
	}
	keep := make(map[string]bool, len(configData.Plugins))
	for _, plugin := range configData.Plugins {
		if plugin == nil {
			continue
		}
		keep[plugin.Name] = true
	}
	err := config.ConfigStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		existing, err := config.ConfigStore.GetPlugins(ctx)
		if err != nil {
			return fmt.Errorf("failed to get plugins from store: %w", err)
		}
		storedOrdering := make(map[string]*schemas.PluginConfig, len(existing))
		for _, plugin := range existing {
			if plugin == nil {
				continue
			}
			if !keep[plugin.Name] {
				if err := config.ConfigStore.DeletePlugin(ctx, plugin.Name, tx); err != nil {
					return fmt.Errorf("failed to delete plugin %s: %w", plugin.Name, err)
				}
				continue
			}
			storedOrdering[plugin.Name] = &schemas.PluginConfig{Placement: plugin.Placement, Order: plugin.Order}
		}
		for _, plugin := range configData.Plugins {
			if plugin == nil {
				continue
			}
			configHash, err := generatePluginConfigHash(plugin)
			if err != nil {
				logger.Warn("failed to generate config hash for plugin %s: %v", plugin.Name, err)
			}
			// Same rule as the merge path: config.json owns what it declares, the stored
			// row keeps whatever it leaves out.
			carryPluginOrderingFields(plugin, storedOrdering[plugin.Name])
			pluginConfigCopy, err := DeepCopy(plugin.Config)
			if err != nil {
				return fmt.Errorf("failed to deep copy plugin config for %s: %w", plugin.Name, err)
			}
			tablePlugin := &configstoreTables.TablePlugin{
				Name:       plugin.Name,
				Enabled:    plugin.Enabled,
				Config:     pluginConfigCopy,
				Path:       plugin.Path,
				Version:    pluginVersionOrDefault(plugin.Version),
				Placement:  plugin.Placement,
				Order:      plugin.Order,
				ConfigHash: configHash,
			}
			if err := config.ConfigStore.UpdatePlugin(ctx, tablePlugin, tx); err != nil {
				return fmt.Errorf("failed to update plugin %s: %w", plugin.Name, err)
			}
		}
		return nil
	})
	if err != nil {
		// Leave config.PluginConfigs untouched so in-memory state stays consistent
		// with the DB, which rolled back on failure.
		logger.Warn("failed to sync plugins from config file: %v", err)
		return
	}
	// Only adopt the file-declared plugins in memory after the durable commit.
	config.PluginConfigs = configData.Plugins
}

// buildMCPPricingDataFromStore builds MCP pricing data from the config store
func buildMCPPricingDataFromStore(ctx context.Context, configStore configstore.ConfigStore) mcpcatalog.MCPPricingData {
	mcpPricingData := mcpcatalog.MCPPricingData{}
	mcpConfig, err := configStore.GetMCPConfig(ctx)
	if err != nil {
		logger.Warn("failed to get MCP config from store: %v", err)
		return mcpPricingData
	}
	if mcpConfig != nil {
		for _, clientConfig := range mcpConfig.ClientConfigs {
			dbClientConfig, err := configStore.GetMCPClientByName(ctx, clientConfig.Name)
			if err != nil {
				logger.Warn("failed to get MCP client config from store: %v", err)
				continue
			}
			if dbClientConfig == nil {
				logger.Warn("MCP client config is nil for client: %s", clientConfig.Name)
				continue
			}
			for toolName, costPerExecution := range dbClientConfig.ToolPricing {
				// Tool names in the DB are stored without the client/server prefix.
				// Build the key using fmt.Sprintf("%s/%s", clientName, toolName) to match
				// buildMCPPricingDataFromConfig and EditMCPClient patterns.
				mcpPricingData[fmt.Sprintf("%s/%s", dbClientConfig.Name, toolName)] = mcpcatalog.PricingEntry{
					Server:           dbClientConfig.Name,
					ToolName:         toolName,
					CostPerExecution: costPerExecution,
				}
			}
		}
	}
	return mcpPricingData
}

func buildMCPPricingDataFromConfig(ctx context.Context, configData *ConfigData) mcpcatalog.MCPPricingData {
	mcpPricingData := mcpcatalog.MCPPricingData{}
	if configData == nil || configData.MCP == nil {
		return mcpPricingData
	}
	for _, clientConfig := range configData.MCP.ClientConfigs {
		for toolName, costPerExecution := range clientConfig.ToolPricing {
			mcpPricingData[fmt.Sprintf("%s/%s", clientConfig.Name, toolName)] = mcpcatalog.PricingEntry{
				Server:           clientConfig.Name,
				ToolName:         toolName,
				CostPerExecution: costPerExecution,
			}
		}
	}
	return mcpPricingData
}

// ResolveFrameworkPricingConfig resolves framework pricing configuration.
//
// Precedence order (highest → lowest): DB > config.json > built-in defaults.
//
// DB values are authoritative once written — this allows runtime changes via the
// management API to persist across restarts without requiring a config.json edit.
// When the DB is absent or contains a corrupted/zero value the file config is used,
// with the DB backfilled so the next startup finds a valid value.
//
// pricing_url supports the "env.VAR_NAME" prefix for full-string env substitution.
// The check is explicit (strings.HasPrefix "env.") so that non-prefixed URLs are
// never passed through the env lookup — partial/embedded references such as
// "https://host/env.PATH" are treated as plain strings without any expansion.
//
// NOTE on pricingSyncInterval naming:
// Despite its name, pricingSyncInterval is NOT a scheduling frequency.
// It defines the minimum allowed elapsed time between sync executions.
// The actual check occurs on a fixed ticker (syncWorkerTickerPeriod).
// Effective sync frequency = max(syncWorkerTickerPeriod, pricingSyncInterval).
func ResolveFrameworkPricingConfig(
	dbConfig *configstoreTables.TableFrameworkConfig,
	fileConfig *framework.FrameworkConfig,
) (*configstoreTables.TableFrameworkConfig, *modelcatalog.Config, bool) {
	defaultPricingURL := modelcatalog.DefaultPricingURL
	defaultModelParametersURL := modelcatalog.DefaultModelParametersURL
	defaultSyncSeconds := int64(modelcatalog.DefaultSyncInterval.Seconds())
	defaultLiveModelsSyncSeconds := int64(modelcatalog.DefaultLiveModelsSyncInterval.Seconds())

	filePricingURL := (*string)(nil)
	fileModelParametersURL := (*string)(nil)
	fileSyncSeconds := (*int64)(nil)
	fileMCPLibraryURL := (*string)(nil)
	fileMCPLibrarySyncSeconds := (*int64)(nil)
	fileLiveModelsSyncSeconds := (*int64)(nil)
	fileOpenAPIURL := (*string)(nil)
	skipURLBackfill := false // prevent DB backfill of unresolved env references
	skipModelParamsURLBackfill := false
	skipMCPLibraryURLBackfill := false
	if fileConfig != nil && fileConfig.Pricing != nil {
		if fileConfig.Pricing.PricingURL != nil {
			raw := *fileConfig.Pricing.PricingURL
			if strings.HasPrefix(raw, "env.") {
				resolvedURL, err := envutils.ProcessEnvValue(raw)
				if err != nil {
					logger.Warn("pricing_url: env variable not found (%v); keeping original value %q", err, raw)
					filePricingURL = fileConfig.Pricing.PricingURL
					skipURLBackfill = true
				} else {
					filePricingURL = &resolvedURL
				}
			} else {
				filePricingURL = &raw
			}
		}
		if fileConfig.Pricing.ModelParametersURL != nil {
			raw := strings.TrimSpace(*fileConfig.Pricing.ModelParametersURL)
			if raw == "" {
				// Blank is treated as "not set"; fall back to default.
			} else if strings.HasPrefix(raw, "env.") {
				resolvedURL, err := envutils.ProcessEnvValue(raw)
				if err != nil {
					logger.Warn("model_parameters_url: env variable not found (%v); keeping original value %q", err, raw)
					fileModelParametersURL = fileConfig.Pricing.ModelParametersURL
					skipModelParamsURLBackfill = true
				} else {
					resolved := strings.TrimSpace(resolvedURL)
					if resolved != "" {
						fileModelParametersURL = &resolved
					}
				}
			} else {
				fileModelParametersURL = &raw
			}
		}
		if fileConfig.Pricing.PricingSyncInterval != nil {
			val := *fileConfig.Pricing.PricingSyncInterval
			switch {
			case val <= 0:
				logger.Warn("pricing_sync_interval in config.json is invalid (%d seconds), ignoring — using default (%d seconds)", val, defaultSyncSeconds)
			case val < modelcatalog.MinimumPricingSyncIntervalSec:
				clamped := modelcatalog.MinimumPricingSyncIntervalSec
				logger.Warn("pricing_sync_interval in config.json is below minimum (%d seconds), clamping to %d seconds", val, clamped)
				fileSyncSeconds = &clamped
			default:
				fileSyncSeconds = &val
			}
		}
		if fileConfig.Pricing.MCPLibraryURL != nil {
			raw := strings.TrimSpace(*fileConfig.Pricing.MCPLibraryURL)
			if raw == "" {
				// Blank is treated as "not set"; fall back to default.
			} else if strings.HasPrefix(raw, "env.") {
				resolvedURL, err := envutils.ProcessEnvValue(raw)
				if err != nil {
					logger.Warn("mcp_library_url: env variable not found (%v); keeping original value %q", err, raw)
					fileMCPLibraryURL = &raw
					skipMCPLibraryURLBackfill = true
				} else {
					resolved := strings.TrimSpace(resolvedURL)
					if resolved != "" {
						fileMCPLibraryURL = &resolved
					}
				}
			} else {
				fileMCPLibraryURL = &raw
			}
		}
		if fileConfig.Pricing.MCPLibrarySyncInterval != nil {
			val := *fileConfig.Pricing.MCPLibrarySyncInterval
			switch {
			case val == modelcatalog.MCPLibrarySyncDisabled:
				// Explicit opt-out (air-gapped deployments with no local catalog
				// file), not corruption. Passed through untouched so Phase 3 does
				// not "repair" it back to the default.
				disabled := modelcatalog.MCPLibrarySyncDisabled
				fileMCPLibrarySyncSeconds = &disabled
			case val < 0:
				logger.Warn("mcp_library_sync_interval in config.json is invalid (%d seconds), ignoring — using default (%d seconds)", val, defaultSyncSeconds)
			case val < modelcatalog.MinimumPricingSyncIntervalSec:
				clamped := modelcatalog.MinimumPricingSyncIntervalSec
				logger.Warn("mcp_library_sync_interval in config.json is below minimum (%d seconds), clamping to %d seconds", val, clamped)
				fileMCPLibrarySyncSeconds = &clamped
			default:
				fileMCPLibrarySyncSeconds = &val
			}
		}
		// openapi_url has no default to backfill: unset reads the build's spec. An env
		// reference that does not resolve, or a value outside the app directory, is
		// ignored with a warning. An explicit "" is kept: it chooses the build's spec,
		// so it enters the hash and, once the file changes, clears a stored override.
		if fileConfig.Pricing.OpenAPIURL != nil {
			raw := strings.TrimSpace(*fileConfig.Pricing.OpenAPIURL)
			unresolved := false
			if strings.HasPrefix(raw, "env.") {
				resolvedURL, err := envutils.ProcessEnvValue(raw)
				if err != nil {
					logger.Warn("openapi_url: env variable not found (%v); using the build's default spec", err)
					unresolved = true
				} else {
					raw = strings.TrimSpace(resolvedURL)
				}
			}
			if !unresolved {
				if err := configstore.ValidateOpenAPIURL(raw); err != nil {
					logger.Warn("openapi_url %v; using the build's default spec", err)
				} else {
					fileOpenAPIURL = &raw
				}
			}
		}
		if fileConfig.Pricing.LiveModelsSyncInterval != nil {
			val := *fileConfig.Pricing.LiveModelsSyncInterval
			switch {
			case val == modelcatalog.LiveModelsSyncDisabled:
				// Explicit opt-out, not corruption. Passed through untouched so
				// Phase 3 does not "repair" it back to the default.
				disabled := modelcatalog.LiveModelsSyncDisabled
				fileLiveModelsSyncSeconds = &disabled
			case val < 0:
				logger.Warn("live_models_sync_interval in config.json is invalid (%d seconds), ignoring — using default (%d seconds)", val, defaultLiveModelsSyncSeconds)
			case val < modelcatalog.MinimumLiveModelsSyncIntervalSec:
				clamped := modelcatalog.MinimumLiveModelsSyncIntervalSec
				logger.Warn("live_models_sync_interval in config.json is below minimum (%d seconds), clamping to %d seconds", val, clamped)
				fileLiveModelsSyncSeconds = &clamped
			default:
				fileLiveModelsSyncSeconds = &val
			}
		}
	}

	// --- Phase 2: apply file config over defaults ---

	resolvedPricingURL := &defaultPricingURL
	resolvedModelParametersURL := &defaultModelParametersURL
	resolvedSyncSeconds := &defaultSyncSeconds

	defaultMCPLibraryURL := modelcatalog.DefaultMCPLibraryURL
	defaultMCPLibrarySyncSeconds := int64(modelcatalog.DefaultSyncInterval.Seconds())
	resolvedMCPLibraryURL := &defaultMCPLibraryURL
	resolvedMCPLibrarySyncInterval := &defaultMCPLibrarySyncSeconds
	resolvedLiveModelsSyncInterval := &defaultLiveModelsSyncSeconds
	resolvedOpenAPIURL := nonEmptyOpenAPIURL(fileOpenAPIURL)

	if filePricingURL != nil {
		resolvedPricingURL = filePricingURL
		logger.Debug("pricing_url resolved from file")
	}
	if fileModelParametersURL != nil {
		resolvedModelParametersURL = fileModelParametersURL
		logger.Debug("model_parameters_url resolved from file")
	}
	if fileSyncSeconds != nil {
		resolvedSyncSeconds = fileSyncSeconds
		logger.Debug("pricing_sync_interval resolved from file: %d seconds", *fileSyncSeconds)
	}

	// MCP library catalog sync source mirrors the datasheet URL handling for
	// defaults, env substitution, interval validation, and hash-gated config.json
	// changes. DB precedence is applied in Phase 3 below.
	if fileMCPLibraryURL != nil {
		resolvedMCPLibraryURL = fileMCPLibraryURL
	}
	if fileMCPLibrarySyncSeconds != nil {
		resolvedMCPLibrarySyncInterval = fileMCPLibrarySyncSeconds
	}
	if fileLiveModelsSyncSeconds != nil {
		resolvedLiveModelsSyncInterval = fileLiveModelsSyncSeconds
		logger.Debug("live_models_sync_interval resolved from file: %d seconds", *fileLiveModelsSyncSeconds)
	}

	// --- Phase 3: DB values applied; file wins on hash mismatch (file changed since last write) ---

	needsDBUpdate := false
	configID := uint(0)

	// Hash the file-resolved values; skip if nothing valid survived Phase 1.
	fileHash := ""
	fileHasHashableMCPConfig := (fileMCPLibraryURL != nil && !skipMCPLibraryURLBackfill) || fileMCPLibrarySyncSeconds != nil
	// Folded into the same predicate so a config.json edit that touches only
	// live_models_sync_interval still registers as a file change.
	fileHasHashableOptionalConfig := fileHasHashableMCPConfig || fileLiveModelsSyncSeconds != nil || fileOpenAPIURL != nil
	if fileConfig != nil && fileConfig.Pricing != nil && !skipURLBackfill && (filePricingURL != nil || (fileModelParametersURL != nil && !skipModelParamsURLBackfill) || fileSyncSeconds != nil || fileHasHashableOptionalConfig) {
		var h string
		var err error
		if fileHasHashableOptionalConfig {
			mcpHashURL := fileMCPLibraryURL
			if skipMCPLibraryURLBackfill {
				mcpHashURL = nil
			}
			h, err = configstore.GenerateFrameworkConfigHash(filePricingURL, fileModelParametersURL, fileSyncSeconds, configstore.FrameworkConfigHashOptions{
				MCPLibraryURL:          mcpHashURL,
				MCPLibrarySyncInterval: fileMCPLibrarySyncSeconds,
				LiveModelsSyncInterval: fileLiveModelsSyncSeconds,
				OpenAPIURL:             fileOpenAPIURL,
			})
		} else {
			h, err = configstore.GenerateFrameworkConfigHash(filePricingURL, fileModelParametersURL, fileSyncSeconds)
		}
		if err != nil {
			logger.Warn("failed to compute framework config hash: %v", err)
		} else {
			fileHash = h
		}
	}

	storedHash := ""
	if dbConfig != nil {
		storedHash = dbConfig.ConfigHash
	}
	fileChanged := fileHash != "" && fileHash != storedHash

	if dbConfig != nil {
		configID = dbConfig.ID

		if dbConfig.PricingURL != nil {
			if fileChanged && filePricingURL != nil {
				logger.Info("pricing_url from config.json overrides DB (file hash changed) — updating DB")
				needsDBUpdate = true
			} else {
				resolvedPricingURL = dbConfig.PricingURL
			}
		} else if !skipURLBackfill {
			needsDBUpdate = true
		}
		if dbConfig.ModelParametersURL != nil && *dbConfig.ModelParametersURL != "" {
			if fileChanged && fileModelParametersURL != nil && !skipModelParamsURLBackfill {
				logger.Info("model_parameters_url from config.json overrides DB (file hash changed) — updating DB")
				needsDBUpdate = true
			} else {
				resolvedModelParametersURL = dbConfig.ModelParametersURL
			}
		} else if !skipModelParamsURLBackfill {
			needsDBUpdate = true
		}

		if dbConfig.PricingSyncInterval != nil {
			val := *dbConfig.PricingSyncInterval
			if val <= 0 {
				logger.Warn("pricing_sync_interval in DB is corrupted (%d seconds), ignoring — backfilling with %d seconds", val, *resolvedSyncSeconds)
				needsDBUpdate = true
			} else if val < modelcatalog.MinimumPricingSyncIntervalSec {
				logger.Warn("pricing_sync_interval in DB is below minimum (%d seconds) — backfilling", val)
				if !fileChanged || fileSyncSeconds == nil {
					clamped := modelcatalog.MinimumPricingSyncIntervalSec
					resolvedSyncSeconds = &clamped
				}
				needsDBUpdate = true
			} else if fileChanged && fileSyncSeconds != nil {
				logger.Info("pricing_sync_interval from config.json overrides DB (file hash changed): file=%d db=%d seconds — updating DB", *fileSyncSeconds, val)
				needsDBUpdate = true
			} else {
				resolvedSyncSeconds = dbConfig.PricingSyncInterval
			}
		} else {
			needsDBUpdate = true
		}

		// MCP library config follows the same hash-gated config.json precedence as
		// datasheet config: DB wins while the file is unchanged; file wins and is
		// backfilled when the file changed since the last persisted hash.
		if dbConfig.MCPLibraryURL != nil {
			if trimmed := strings.TrimSpace(*dbConfig.MCPLibraryURL); trimmed != "" {
				if fileChanged && fileMCPLibraryURL != nil && !skipMCPLibraryURLBackfill {
					logger.Info("mcp_library_url from config.json overrides DB (file hash changed) — updating DB")
					needsDBUpdate = true
				} else {
					resolvedMCPLibraryURL = &trimmed
				}
			} else if !skipMCPLibraryURLBackfill {
				needsDBUpdate = true
			}
		} else if !skipMCPLibraryURLBackfill {
			needsDBUpdate = true
		}
		if dbConfig.MCPLibrarySyncInterval != nil {
			val := *dbConfig.MCPLibrarySyncInterval
			switch {
			case val == modelcatalog.MCPLibrarySyncDisabled:
				// 0 is a deliberate opt-out rather than corruption, so it is
				// honoured instead of being backfilled with the default.
				if fileChanged && fileMCPLibrarySyncSeconds != nil {
					logger.Info("mcp_library_sync_interval from config.json overrides DB (file hash changed): file=%d db=disabled — updating DB", *fileMCPLibrarySyncSeconds)
					needsDBUpdate = true
				} else {
					resolvedMCPLibrarySyncInterval = dbConfig.MCPLibrarySyncInterval
				}
			case val < 0:
				logger.Warn("mcp_library_sync_interval in DB is corrupted (%d seconds), ignoring — backfilling with %d seconds", val, *resolvedMCPLibrarySyncInterval)
				needsDBUpdate = true
			case val < modelcatalog.MinimumPricingSyncIntervalSec:
				logger.Warn("mcp_library_sync_interval in DB is below minimum (%d seconds) — backfilling", val)
				if !fileChanged || fileMCPLibrarySyncSeconds == nil {
					clamped := modelcatalog.MinimumPricingSyncIntervalSec
					resolvedMCPLibrarySyncInterval = &clamped
				}
				needsDBUpdate = true
			default:
				if fileChanged && fileMCPLibrarySyncSeconds != nil {
					logger.Info("mcp_library_sync_interval from config.json overrides DB (file hash changed): file=%d db=%d seconds — updating DB", *fileMCPLibrarySyncSeconds, val)
					needsDBUpdate = true
				} else {
					resolvedMCPLibrarySyncInterval = dbConfig.MCPLibrarySyncInterval
				}
			}
		} else {
			needsDBUpdate = true
		}

		// Live models refresh interval. Same hash-gated precedence as above,
		// with one carve-out: 0 is a deliberate opt-out rather than corruption,
		// so it is honoured instead of being backfilled with the default.
		if dbConfig.LiveModelsSyncInterval != nil {
			val := *dbConfig.LiveModelsSyncInterval
			switch {
			case val == modelcatalog.LiveModelsSyncDisabled:
				if fileChanged && fileLiveModelsSyncSeconds != nil {
					logger.Info("live_models_sync_interval from config.json overrides DB (file hash changed): file=%d db=disabled — updating DB", *fileLiveModelsSyncSeconds)
					needsDBUpdate = true
				} else {
					resolvedLiveModelsSyncInterval = dbConfig.LiveModelsSyncInterval
				}
			case val < 0:
				logger.Warn("live_models_sync_interval in DB is corrupted (%d seconds), ignoring — backfilling with %d seconds", val, *resolvedLiveModelsSyncInterval)
				needsDBUpdate = true
			case val < modelcatalog.MinimumLiveModelsSyncIntervalSec:
				logger.Warn("live_models_sync_interval in DB is below minimum (%d seconds) — backfilling", val)
				if !fileChanged || fileLiveModelsSyncSeconds == nil {
					clamped := modelcatalog.MinimumLiveModelsSyncIntervalSec
					resolvedLiveModelsSyncInterval = &clamped
				}
				needsDBUpdate = true
			default:
				if fileChanged && fileLiveModelsSyncSeconds != nil {
					logger.Info("live_models_sync_interval from config.json overrides DB (file hash changed): file=%d db=%d seconds — updating DB", *fileLiveModelsSyncSeconds, val)
					needsDBUpdate = true
				} else {
					resolvedLiveModelsSyncInterval = dbConfig.LiveModelsSyncInterval
				}
			}
		} else {
			needsDBUpdate = true
		}

		// openapi_url: the stored value (empty included, the build's default) wins
		// while the file is unchanged; a changed file that sets it wins and is saved.
		resolvedOpenAPIURL = nil
		if dbConfig.OpenAPIURL != nil {
			if trimmed := strings.TrimSpace(*dbConfig.OpenAPIURL); trimmed != "" {
				resolvedOpenAPIURL = &trimmed
			}
		}
		if fileChanged && fileOpenAPIURL != nil {
			logger.Info("openapi_url from config.json overrides DB (file hash changed) — updating DB")
			resolvedOpenAPIURL = nonEmptyOpenAPIURL(fileOpenAPIURL)
			needsDBUpdate = true
		}
	}

	// --- Phase 4: nil guard ---
	if resolvedPricingURL == nil {
		logger.Warn("invariant violation: pricing_url resolved to nil — falling back to default %q", defaultPricingURL)
		resolvedPricingURL = &defaultPricingURL
	}
	if resolvedModelParametersURL == nil {
		logger.Warn("invariant violation: model_parameters_url resolved to nil — falling back to default %q", defaultModelParametersURL)
		resolvedModelParametersURL = &defaultModelParametersURL
	}
	if resolvedSyncSeconds == nil {
		logger.Warn("invariant violation: pricing_sync_interval resolved to nil — falling back to default %d seconds", defaultSyncSeconds)
		resolvedSyncSeconds = &defaultSyncSeconds
	}
	if resolvedMCPLibraryURL == nil {
		resolvedMCPLibraryURL = &defaultMCPLibraryURL
	}
	if resolvedMCPLibrarySyncInterval == nil {
		resolvedMCPLibrarySyncInterval = &defaultMCPLibrarySyncSeconds
	}
	if resolvedLiveModelsSyncInterval == nil {
		resolvedLiveModelsSyncInterval = &defaultLiveModelsSyncSeconds
	}

	// Only update the stored hash when the file actually changed; preserve the
	// existing hash for correction-only DB updates (null backfill, corruption fix).
	persistedHash := ""
	if dbConfig != nil {
		persistedHash = dbConfig.ConfigHash
	}
	if fileChanged {
		persistedHash = fileHash
	}

	return &configstoreTables.TableFrameworkConfig{
		ID:                     configID,
		PricingURL:             resolvedPricingURL,
		PricingSyncInterval:    resolvedSyncSeconds,
		ModelParametersURL:     resolvedModelParametersURL,
		MCPLibraryURL:          resolvedMCPLibraryURL,
		MCPLibrarySyncInterval: resolvedMCPLibrarySyncInterval,
		LiveModelsSyncInterval: resolvedLiveModelsSyncInterval,
		OpenAPIURL:             resolvedOpenAPIURL,
		ConfigHash:             persistedHash,
	}, &modelcatalog.Config{
		PricingURL:             resolvedPricingURL,
		PricingSyncInterval:    resolvedSyncSeconds,
		ModelParametersURL:     resolvedModelParametersURL,
		MCPLibraryURL:          resolvedMCPLibraryURL,
		MCPLibrarySyncInterval: resolvedMCPLibrarySyncInterval,
		LiveModelsSyncInterval: resolvedLiveModelsSyncInterval,
		OpenAPIURL:             resolvedOpenAPIURL,
	}, needsDBUpdate
}

// nonEmptyOpenAPIURL is the stored form of an openapi_url: nil for the build's
// default, which an explicit "" in config.json also chooses.
func nonEmptyOpenAPIURL(value *string) *string {
	if value == nil || *value == "" {
		return nil
	}
	return value
}

// initFrameworkConfig initializes framework config and pricing manager from file
func initFrameworkConfig(ctx context.Context, config *Config, configData *ConfigData) {
	mcpPricingConfig := &mcpcatalog.Config{}
	var frameworkConfigFromDB *configstoreTables.TableFrameworkConfig
	if config.ConfigStore != nil {
		frameworkConfig, err := config.ConfigStore.GetFrameworkConfig(ctx)
		if err != nil {
			logger.Warn("failed to get framework config from store: %v", err)
		}
		frameworkConfigFromDB = frameworkConfig
		mcpPricingConfig.PricingData = buildMCPPricingDataFromStore(ctx, config.ConfigStore)
	}
	var fileFrameworkConfig *framework.FrameworkConfig
	if configData != nil {
		fileFrameworkConfig = configData.FrameworkConfig
	}
	normalizedFrameworkConfig, pricingConfig, needsFrameworkBackfill := ResolveFrameworkPricingConfig(frameworkConfigFromDB, fileFrameworkConfig)
	if config.ConfigStore != nil && (frameworkConfigFromDB == nil || needsFrameworkBackfill) {
		if err := config.ConfigStore.UpdateFrameworkConfig(ctx, normalizedFrameworkConfig); err != nil {
			logger.Warn("failed to normalize framework config in store: %v", err)
		}
	}

	// Initialize OAuth provider
	config.OAuthProvider = oauth2.NewOAuth2Provider(config.ConfigStore, logger)
	// Initialize per-user-headers credential provider. Storage parallel of
	// OAuthProvider for MCPAuthTypePerUserHeaders clients.
	config.MCPHeadersProvider = mcp_headers.NewProvider(config.ConfigStore, logger)
	// Discovery stores: shared clients' tools, written to their rows in the
	// background, and per_user_discovery clients' tools, one set per caller
	// read through a bounded cache.
	config.MCPSharedDiscoveryStore = mcpdiscovery.NewSharedStore(config.ConfigStore, logger)
	config.MCPPerUserDiscoveryStore = mcpdiscovery.NewPerUserStore(config.ConfigStore, logger)

	// Construct the OAuth token refresh worker, but don't start it here: Start
	// runs an immediate refresh sweep synchronously with launching its
	// goroutine, and this point in startup is well before any MCP client is
	// dialed or the server's SetOnTokenRefreshed reconnect callback is wired
	// up (see its registration in server.go). A refresh landing in that gap
	// would leave nothing to trigger the affected client's reconnect until
	// the next scheduled sweep or a call happens to fail — the server starts
	// the worker itself, right after that callback is installed.
	config.OAuthTokenRefreshWorker = oauth2.NewOAuthTokenRefreshWorker(config.OAuthProvider, logger)

	// Start per-user OAuth sweep worker: expires stale pending flows and reaps
	// long-orphaned token rows. Orphan retention defaults to 30 days.
	config.OAuthSweepWorker = oauth2.NewPerUserOAuthSweepWorker(config.OAuthProvider, 30*24*time.Hour, logger)
	if config.OAuthSweepWorker != nil {
		config.OAuthSweepWorker.Start(ctx)
	}

	// Start per-user headers credential sweep worker. Parallel of the OAuth
	// sweep but only reaps orphaned credential rows (no flow table to sweep).
	// Same 30-day retention so admin expectations stay uniform across the two
	// per-user auth surfaces.
	config.MCPHeadersSweepWorker = mcp_headers.NewCredentialSweepWorker(config.MCPHeadersProvider, 30*24*time.Hour, logger)
	if config.MCPHeadersSweepWorker != nil {
		config.MCPHeadersSweepWorker.Start(ctx)
	}

	config.FrameworkConfig = &framework.FrameworkConfig{
		Pricing: pricingConfig,
	}

	// Use default modelcatalog initialization when no enterprise overrides are provided
	pricingManager, err := modelcatalog.Init(ctx, pricingConfig, config.ConfigStore, logger)
	if err != nil {
		logger.Fatal("failed to initialize pricing manager: %v", err)
	}
	config.ModelCatalog = pricingManager

	// Initialize MCP catalog
	// Merge file-based pricing into mcpPricingConfig (DB data already loaded above).
	// File config is used as fallback; DB values take precedence via the merge order.
	if mcpPricingConfig.PricingData == nil {
		mcpPricingConfig.PricingData = mcpcatalog.MCPPricingData{}
	}
	for k, v := range buildMCPPricingDataFromConfig(ctx, configData) {
		if _, exists := mcpPricingConfig.PricingData[k]; !exists {
			mcpPricingConfig.PricingData[k] = v
		}
	}
	mcpCatalog, err := mcpcatalog.Init(ctx, mcpPricingConfig, logger)
	if err != nil {
		logger.Warn("failed to initialize MCP catalog: %v", err)
	}
	config.MCPCatalog = mcpCatalog

	// ModelCatalog is now initialized; replay pricing overrides for the no-store path.
	// loadGovernanceConfig ran before ModelCatalog existed, so the in-memory
	// load was skipped. Do it here now that ModelCatalog is available.
	if config.ModelCatalog != nil && config.GovernanceConfig != nil && len(config.GovernanceConfig.PricingOverrides) > 0 {
		if err := config.ModelCatalog.SetPricingOverrides(config.GovernanceConfig.PricingOverrides); err != nil {
			logger.Warn("failed to set pricing overrides from config file: %v", err)
		}
	}

	loadDatasheetOverridesFromFile(ctx, config, configData)
}

// initEncryption initializes encryption from config data or environment variables.
// When configData.EncryptionKey is nil (no config file), falls through to env var check.
func initEncryption(configData *ConfigData) error {
	if configData.EncryptionKey == nil || configData.EncryptionKey.GetValue() == "" {
		// Checking if BIFROST_ENCRYPTION_KEY environment variable is set
		if os.Getenv("BIFROST_ENCRYPTION_KEY") != "" {
			configData.EncryptionKey = schemas.NewSecretVar("env.BIFROST_ENCRYPTION_KEY")
		}
	}
	// Checking if encryption key is set
	if configData.EncryptionKey != nil && configData.EncryptionKey.GetValue() != "" {
		encrypt.Init(configData.EncryptionKey.GetValue(), logger)
	}
	return nil
}

// initVault is a no-op stub at the OSS level.
// Vault initialization is performed by the enterprise layer via config_store.vault_store.
func initVault(_ *ConfigData) {}

// resolveSetupToken resolves the bootstrap setup token required to create the very
// first admin account from config data or the BIFROST_SETUP_TOKEN environment
// variable. Returns "" when neither is set — callers must then fail closed rather
// than fall back to generating and logging a token, since a per-process generated
// value would differ across nodes in a multi-node deployment. Whitespace-only
// values are treated as unset so an accidental " " doesn't become a guessable token.
func resolveSetupToken(configData *ConfigData) string {
	configured := ""
	if configData.SetupToken != nil {
		configured = strings.TrimSpace(configData.SetupToken.GetValue())
	}
	if configured == "" {
		return strings.TrimSpace(os.Getenv("BIFROST_SETUP_TOKEN"))
	}
	return configured
}

// syncEncryption encrypts all plaintext rows in the config store if encryption is enabled.
// Called during bootup after encryption key is initialized and all config data has been loaded.
func syncEncryption(ctx context.Context, config *Config) {
	if !encrypt.IsEnabled() || config.ConfigStore == nil {
		return
	}
	if err := config.ConfigStore.EncryptPlaintextRows(ctx); err != nil {
		logger.Error("failed to sync encryption for plaintext rows: %v", err)
	}
}

// resolveMCPConfigClientIDs resolves MCPClientName to MCPClientID for each MCP config.
// This is needed when parsing virtual keys from config.json, which uses "mcp_client_name"
// instead of "mcp_client_id". The function looks up each MCP client by name and sets the
// corresponding MCPClientID. Configs with unresolvable names are logged and skipped.
// Returns the filtered slice containing only configs with valid MCPClientIDs.
func resolveMCPConfigClientIDs(
	ctx context.Context,
	store configstore.ConfigStore,
	mcpConfigs []configstoreTables.TableVirtualKeyMCPConfig,
	virtualKeyID string,
) []configstoreTables.TableVirtualKeyMCPConfig {
	if store == nil || len(mcpConfigs) == 0 {
		return mcpConfigs
	}

	resolvedConfigs := make([]configstoreTables.TableVirtualKeyMCPConfig, 0, len(mcpConfigs))

	for i := range mcpConfigs {
		mc := &mcpConfigs[i]

		// If MCPClientID is already set (e.g., from database or direct construction), keep it
		if mc.MCPClientID != 0 {
			resolvedConfigs = append(resolvedConfigs, *mc)
			continue
		}

		// If MCPClientName is set (from config.json parsing), resolve it to MCPClientID
		if mc.MCPClientName != "" {
			mcpClient, err := store.GetMCPClientByName(ctx, mc.MCPClientName)
			if err != nil {
				logger.Warn("virtual key %s: failed to resolve MCP client '%s': %v (skipping this MCP config)",
					virtualKeyID, mc.MCPClientName, err)
				continue
			}
			if mcpClient == nil {
				logger.Warn("virtual key %s: MCP client '%s' not found (skipping this MCP config)",
					virtualKeyID, mc.MCPClientName)
				continue
			}
			mc.MCPClientID = mcpClient.ID
			resolvedConfigs = append(resolvedConfigs, *mc)
			continue
		}

		// Neither MCPClientID nor MCPClientName is set - skip this config
		logger.Warn("virtual key %s: MCP config has neither mcp_client_id nor mcp_client_name set (skipping)",
			virtualKeyID)
	}

	return resolvedConfigs
}

// settleAlignmentSwitches decides, under a row lock held to commit, which owners this sync switches to
// calendar-aligned. The plan read a snapshot taken before the lock, so it can be stale either way: a switch
// another replica already applied is dropped (re-anchoring again would move its windows to a later boundary
// with the earlier usage), and an owner an API write turned off since is recorded (the sync writes the
// file's aligned flag, so its windows must be re-anchored). Model configs aligned by then join
// alignedBefore. Owners are locked per table in id order, after the limits.
func settleAlignmentSwitches(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, alignedWrites, switched, alignedBefore map[string]bool) error {
	owners := maps.Clone(alignedWrites)
	maps.Copy(owners, switched)
	byKind := map[string][]string{}
	for _, owner := range slices.Sorted(maps.Keys(owners)) {
		kind, id, _ := strings.Cut(owner, ":")
		byKind[kind] = append(byKind[kind], id)
	}
	models := []struct {
		kind  string
		model any
	}{
		{"team", &configstoreTables.TableTeam{}},
		{"customer", &configstoreTables.TableCustomer{}},
		{"key", &configstoreTables.TableVirtualKey{}},
		{"mc", &configstoreTables.TableModelConfig{}},
	}
	for _, m := range models {
		ids := byKind[m.kind]
		if len(ids) == 0 {
			continue
		}
		rows, err := store.CalendarAlignedForUpdate(ctx, m.model, ids, tx)
		if err != nil {
			return fmt.Errorf("failed to read calendar_aligned of %s rows: %w", m.kind, err)
		}
		for _, id := range slices.Sorted(maps.Keys(rows)) {
			if rows[id] {
				delete(switched, m.kind+":"+id)
			} else {
				switched[m.kind+":"+id] = true
			}
		}
	}
	alignedNow, err := store.CalendarAlignedModelConfigIDs(ctx, tx)
	if err != nil {
		return fmt.Errorf("failed to read aligned model configs: %w", err)
	}
	for _, id := range alignedNow {
		alignedBefore[id] = true
	}
	return nil
}

// budgetOwnerKey names a budget's owner as "kind:id" ("team", "customer", "key", "mc"), or "" for none.
func budgetOwnerKey(b *configstoreTables.TableBudget) string {
	switch {
	case b.TeamID != nil:
		return "team:" + *b.TeamID
	case b.CustomerID != nil:
		return "customer:" + *b.CustomerID
	case b.VirtualKeyID != nil:
		return "key:" + *b.VirtualKeyID
	case b.ModelConfigID != nil:
		return "mc:" + *b.ModelConfigID
	}
	return ""
}

// adoptBudgetsMovedOntoAlignedOwners re-anchors each declared budget the sync moved to an owner that is
// calendar-aligned, as a switch to aligned does: its open window moves onto the boundary with its usage.
// A budget that stayed on its owner, or moved onto a rolling one, is left as it is.
func adoptBudgetsMovedOntoAlignedOwners(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, declared map[string]bool, ownerBefore map[string]string, now time.Time) error {
	var ids []string
	for id := range declared {
		if _, stored := ownerBefore[id]; stored {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	budgets, err := store.GetBudgetsByIDs(ctx, ids, tx)
	if err != nil {
		return fmt.Errorf("failed to read moved budgets: %w", err)
	}
	moved := map[string][]string{} // owner key -> budget ids
	for i := range budgets {
		owner := budgetOwnerKey(&budgets[i])
		if owner != "" && owner != ownerBefore[budgets[i].ID] {
			moved[owner] = append(moved[owner], budgets[i].ID)
		}
	}
	models := map[string]any{
		"team":     &configstoreTables.TableTeam{},
		"customer": &configstoreTables.TableCustomer{},
		"key":      &configstoreTables.TableVirtualKey{},
		"mc":       &configstoreTables.TableModelConfig{},
	}
	byKind := map[string][]string{}
	for _, owner := range slices.Sorted(maps.Keys(moved)) {
		kind, id, _ := strings.Cut(owner, ":")
		byKind[kind] = append(byKind[kind], id)
	}
	for _, kind := range slices.Sorted(maps.Keys(byKind)) {
		aligned, err := store.CalendarAligned(ctx, models[kind], byKind[kind], tx)
		if err != nil {
			return fmt.Errorf("failed to read calendar_aligned of %s rows: %w", kind, err)
		}
		for _, ownerID := range byKind[kind] {
			if !aligned[ownerID] {
				continue
			}
			for _, budgetID := range moved[kind+":"+ownerID] {
				if _, err := store.AdoptBudgetCalendarAlignment(ctx, budgetID, now, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
					return fmt.Errorf("failed to re-anchor budget %s on its calendar boundary: %w", budgetID, err)
				}
			}
		}
	}
	return nil
}

// adoptTierCalendarAlignment re-anchors the budgets and rate limit of each tier the sync switched to
// calendar-aligned, except one aligned before the sync, whose windows already follow the calendar, and one
// a later step of the same sync set back to rolling: like the API turning alignment off, that leaves its
// windows as they are.
func adoptTierCalendarAlignment(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, tiers, alignedBefore map[string]bool, now time.Time) error {
	for _, id := range slices.Sorted(maps.Keys(tiers)) {
		if alignedBefore[id] {
			continue
		}
		found, err := store.GetModelConfigsByIDs(ctx, []string{id}, tx)
		if err != nil {
			return fmt.Errorf("failed to read model config %s: %w", id, err)
		}
		if len(found) == 0 || !found[0].CalendarAligned {
			continue
		}
		tier := found[0]
		budgetIDs, err := store.BudgetIDsOfModelConfig(ctx, id, tx)
		if err != nil {
			return fmt.Errorf("failed to read budgets of model config %s: %w", id, err)
		}
		for _, budgetID := range budgetIDs {
			if _, err := store.AdoptBudgetCalendarAlignment(ctx, budgetID, now, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return fmt.Errorf("failed to re-anchor budget %s on its calendar boundary: %w", budgetID, err)
			}
		}
		if tier.RateLimitID != nil && *tier.RateLimitID != "" {
			if _, err := store.AdoptRateLimitCalendarAlignment(ctx, *tier.RateLimitID, now, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return fmt.Errorf("failed to re-anchor rate limit %s on its calendar boundaries: %w", *tier.RateLimitID, err)
			}
		}
	}
	return nil
}

// adoptCalendarAlignmentFromFile re-anchors the budgets and rate limits of owners whose calendar_aligned
// the sync switched on, in the sync's transaction, covering what the API does for the same switch: a key's
// own limits and those of every model config scoped to it, a team's, a customer's, a model config's.
func adoptCalendarAlignmentFromFile(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, owners, alignedBefore map[string]bool, now time.Time) error {
	budgetIDs, rateLimitIDs := map[string]bool{}, map[string]bool{}
	addBudgets := func(budgets []configstoreTables.TableBudget) {
		for _, b := range budgets {
			budgetIDs[b.ID] = true
		}
	}
	addRateLimit := func(id *string) {
		if id != nil && *id != "" {
			rateLimitIDs[*id] = true
		}
	}
	addModelConfigs := func(modelConfigs []configstoreTables.TableModelConfig) {
		for _, mc := range modelConfigs {
			// A model config that stays rolling (a key's tier declared so) is left alone, and so is one that
			// was aligned before this sync: its window already follows the calendar.
			if !mc.CalendarAligned || alignedBefore[mc.ID] {
				continue
			}
			// The legacy budget_id column is not enforced, so only the budgets naming the model config.
			addBudgets(mc.Budgets)
			addRateLimit(mc.RateLimitID)
		}
	}
	var modelConfigIDs []string
	for _, owner := range slices.Sorted(maps.Keys(owners)) {
		kind, id, _ := strings.Cut(owner, ":")
		switch kind {
		case "key":
			held, err := store.GetVirtualKeyBudgets(ctx, id, tx)
			if err != nil {
				return fmt.Errorf("failed to read budgets of virtual key %s: %w", id, err)
			}
			addBudgets(held)
			// The key row's own link, which enforcement reads; the file's moves to the key's tier.
			keyRateLimit, err := store.VirtualKeyRateLimitID(ctx, id, tx)
			if err != nil {
				return fmt.Errorf("failed to read rate limit of virtual key %s: %w", id, err)
			}
			addRateLimit(keyRateLimit)
			providerConfigs, err := store.GetVirtualKeyProviderConfigs(ctx, id, tx)
			if err != nil {
				return fmt.Errorf("failed to read provider configs of virtual key %s: %w", id, err)
			}
			for _, pc := range providerConfigs {
				pcBudgets, err := store.GetVirtualKeyProviderConfigBudgets(ctx, pc.ID, tx)
				if err != nil {
					return fmt.Errorf("failed to read budgets of provider config %d: %w", pc.ID, err)
				}
				addBudgets(pcBudgets)
				addRateLimit(pc.RateLimitID)
			}
			scoped, err := store.GetModelConfigsByScopeAndScopeIDs(ctx, configstoreTables.ModelConfigScopeVirtualKey, []string{id}, tx)
			if err != nil {
				return fmt.Errorf("failed to read model configs of virtual key %s: %w", id, err)
			}
			addModelConfigs(scoped)
		case "team":
			team, err := store.GetTeam(ctx, id, tx)
			if err != nil {
				return fmt.Errorf("failed to read team %s: %w", id, err)
			}
			addBudgets(team.Budgets)
			addRateLimit(team.RateLimitID)
		case "customer":
			customer, err := store.GetCustomer(ctx, id, tx)
			if err != nil {
				return fmt.Errorf("failed to read customer %s: %w", id, err)
			}
			addBudgets(customer.Budgets)
			addRateLimit(customer.RateLimitID)
		case "mc":
			modelConfigIDs = append(modelConfigIDs, id)
		}
	}
	modelConfigs, err := store.GetModelConfigsByIDs(ctx, modelConfigIDs, tx)
	if err != nil {
		return fmt.Errorf("failed to read model configs: %w", err)
	}
	addModelConfigs(modelConfigs)
	for _, id := range slices.Sorted(maps.Keys(budgetIDs)) {
		if _, err := store.AdoptBudgetCalendarAlignment(ctx, id, now, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
			return fmt.Errorf("failed to re-anchor budget %s on its calendar boundary: %w", id, err)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(rateLimitIDs)) {
		if _, err := store.AdoptRateLimitCalendarAlignment(ctx, id, now, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
			return fmt.Errorf("failed to re-anchor rate limit %s on its calendar boundaries: %w", id, err)
		}
	}
	return nil
}

// orderVirtualKeyUpdates orders key updates so one that releases a stored name or active value comes
// before the one that takes it. A cycle (two keys swapping names or values) is broken by parking one key
// under a stand-in name or value first (parkedNames, parkedValues), which its own update then replaces.
// heldBack keys are not written this boot and keep their stored name and value. A key that wants a name
// or value such a key keeps, or one another key fell back to, keeps its own stored one with a warning and
// gets the rest of its update; that is settled before anything is parked, so no key keeps a stand-in.
func orderVirtualKeyUpdates(updates []configstoreTables.TableVirtualKey, stored []configstoreTables.TableVirtualKey, heldBack map[string]bool) (ordered []configstoreTables.TableVirtualKey, parkedNames, parkedValues map[string]string) {
	parkedNames, parkedValues = map[string]string{}, map[string]string{}
	storedByID := make(map[string]*configstoreTables.TableVirtualKey, len(stored))
	// currentName and currentValue track the rows as the writes so far leave them, parking included.
	currentName, currentValue := map[string]string{}, map[string]string{}
	for i := range stored {
		storedByID[stored[i].ID] = &stored[i]
		currentName[stored[i].ID] = stored[i].Name
		currentValue[stored[i].ID] = stored[i].Value.GetValue()
	}
	ordered = make([]configstoreTables.TableVirtualKey, 0, len(updates))
	var pending []configstoreTables.TableVirtualKey
	for _, vk := range updates {
		if !heldBack[vk.ID] {
			pending = append(pending, vk)
		}
	}
	// settled holds the keys whose final name and value are known: held back, or already ordered.
	// keepsName and keepsValue hold pending keys that fell back on that field: it is theirs to keep, so it
	// is never parked and nobody else can take it.
	settled := map[string]bool{}
	keepsName, keepsValue := map[string]bool{}, map[string]bool{}
	for id := range heldBack {
		settled[id] = true
	}
	// Each pass orders, falls back or parks one key, so this bounds the loop; past it the rest go in file
	// order and the write reports what still collides.
	for passes := 0; len(pending) > 0; passes++ {
		if passes > 4*len(updates)+4 {
			return append(ordered, pending...), parkedNames, parkedValues
		}
		// holders maps a name or value to the key that holds it: a settled key its final one, a pending key
		// its current row's.
		holders := map[string]string{}
		for id := range heldBack {
			if _, ok := currentName[id]; ok {
				holders["name:"+currentName[id]] = id
				holders["value:"+currentValue[id]] = id
			}
		}
		for _, vk := range ordered {
			holders["name:"+vk.Name] = vk.ID
			holders["value:"+vk.Value.GetValue()] = vk.ID
		}
		for _, vk := range pending {
			if name, ok := currentName[vk.ID]; ok {
				holders["name:"+name] = vk.ID
				holders["value:"+currentValue[vk.ID]] = vk.ID
			}
		}
		blockedBy := func(vk configstoreTables.TableVirtualKey) (byName, byValue string) {
			if h := holders["name:"+vk.Name]; h != vk.ID {
				byName = h
			}
			if h := holders["value:"+vk.Value.GetValue()]; h != vk.ID {
				byValue = h
			}
			return byName, byValue
		}
		next := -1
		for i, vk := range pending {
			if byName, byValue := blockedBy(vk); byName == "" && byValue == "" {
				next = i
				break
			}
		}
		if next >= 0 {
			settled[pending[next].ID] = true
			ordered = append(ordered, pending[next])
			pending = slices.Delete(pending, next, next+1)
			continue
		}
		// A key waiting on a settled key can never get what it wants this boot: it keeps its own.
		fellBack := false
		for i := range pending {
			vk := &pending[i]
			s := storedByID[vk.ID]
			byName, byValue := blockedBy(*vk)
			if byName != "" && (settled[byName] || keepsName[byName]) && s != nil {
				logger.Warn("virtual key %q from config.json: name %q is still held by virtual key %q, which keeps it this boot; %q keeps its name %q this boot", vk.ID, vk.Name, byName, vk.ID, s.Name)
				vk.Name, vk.ConfigHash, fellBack = s.Name, "", true
				keepsName[vk.ID] = true
				break
			}
			if byValue != "" && (settled[byValue] || keepsValue[byValue]) && s != nil {
				logger.Warn("virtual key %q from config.json: its value is still held by virtual key %q, which keeps it this boot; %q keeps its value this boot", vk.ID, byValue, vk.ID)
				vk.Value, vk.PreviousValue, vk.PreviousValueHash = s.Value, s.PreviousValue, s.PreviousValueHash
				vk.PreviousValueExpiresAt, vk.RotatedAt = s.PreviousValueExpiresAt, s.RotatedAt
				vk.ConfigHash, fellBack = "", true
				keepsValue[vk.ID] = true
				break
			}
		}
		if fellBack {
			continue
		}
		// Only pending keys are in each other's way: a cycle, broken by parking the key in the way.
		byName, byValue := blockedBy(pending[0])
		if byName != "" {
			parkedNames[byName] = "parked-" + byName
			currentName[byName] = parkedNames[byName]
		} else {
			parkedValues[byValue] = "parked-" + byValue
			currentValue[byValue] = parkedValues[byValue]
		}
	}
	return ordered, parkedNames, parkedValues
}

// tierAlignmentSwitchesKey carries, on the sync's context, the tiers the sync switched to calendar-aligned,
// so their open windows are re-anchored like an owner's switch.
type tierAlignmentSwitchesKey struct{}

// virtualKeyLimitModelConfigID find-or-creates a key's all-models tier, for a provider or the key itself.
func virtualKeyLimitModelConfigID(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, vkID string, provider *string, calendarAligned *bool) (string, error) {
	q := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).
		Where("scope = ? AND scope_id = ? AND model_name = ?",
			configstoreTables.ModelConfigScopeVirtualKey, vkID, configstoreTables.ModelConfigAllModels)
	if provider == nil {
		q = q.Where("provider IS NULL")
	} else {
		q = q.Where("provider = ?", *provider)
	}
	var ids []string
	if err := q.Limit(1).Pluck("id", &ids).Error; err != nil {
		return "", fmt.Errorf("failed to look up model config of virtual key %s: %w", vkID, err)
	}
	aligned := calendarAligned
	if aligned == nil {
		// The caller has no declaration to apply: describe the tier by the stored key.
		var stored []bool
		if err := tx.WithContext(ctx).Model(&configstoreTables.TableVirtualKey{}).
			Where("id = ?", vkID).Limit(1).Pluck("calendar_aligned", &stored).Error; err != nil {
			return "", fmt.Errorf("failed to read calendar alignment of virtual key %s: %w", vkID, err)
		}
		if len(stored) == 0 {
			return "", fmt.Errorf("failed to describe model config of virtual key %s: %w", vkID, configstore.ErrNotFound)
		}
		aligned = &stored[0]
	}
	if len(ids) > 0 {
		// The reset window the tier's budgets are judged on is the key's to change.
		result := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).
			Where("id = ? AND calendar_aligned <> ?", ids[0], *aligned).
			UpdateColumn("calendar_aligned", *aligned)
		if result.Error != nil {
			return "", fmt.Errorf("failed to sync calendar alignment of model config %s: %w", ids[0], result.Error)
		}
		if *aligned && result.RowsAffected > 0 {
			if switched, ok := ctx.Value(tierAlignmentSwitchesKey{}).(map[string]bool); ok {
				switched[ids[0]] = true
			}
		}
		return ids[0], nil
	}
	now := time.Now()
	mc := configstoreTables.TableModelConfig{
		ID:              uuid.NewString(),
		ModelName:       configstoreTables.ModelConfigAllModels,
		Provider:        provider,
		Scope:           configstoreTables.ModelConfigScopeVirtualKey,
		ScopeID:         &vkID,
		CalendarAligned: *aligned,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := store.CreateModelConfig(ctx, &mc, tx); err != nil {
		return "", fmt.Errorf("failed to create model config for virtual key %s: %w", vkID, err)
	}
	return mc.ID, nil
}

// virtualKeyTierState is one tier's desired state from both surfaces that declare it: the key's
// inline limits, and the governance.model_configs entry for the row itself.
type virtualKeyTierState struct {
	vkID     string
	provider *string
	budgets  []configstoreTables.TableBudget
	// What the key implies, used only where the declaration below is silent.
	keyRateLimitID     *string
	keyRateLimitStated bool
	keyCalendarAligned *bool
	// The file's own declaration of this row. It owns every field it states.
	declared *configstoreTables.TableModelConfig
}

// calendarAlignment is the declaration's value when the file declares the row, else the key's.
func (s virtualKeyTierState) calendarAlignment() *bool {
	if s.declared != nil {
		return &s.declared.CalendarAligned
	}
	return s.keyCalendarAligned
}

// rateLimit is the declaration's value when it states one, else the key's.
func (s virtualKeyTierState) rateLimit() (*string, bool) {
	if s.declared != nil && s.declared.RateLimitID != nil {
		return s.declared.RateLimitID, false
	}
	if s.declared != nil {
		// The row is declared but states no rate limit, so the key's applies.
		return s.keyRateLimitID, s.keyRateLimitStated
	}
	return s.keyRateLimitID, s.keyRateLimitStated
}

// writeVirtualKeyTierLimits writes one tier's declared budgets and rate limit onto its model config.
func writeVirtualKeyTierLimits(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, state virtualKeyTierState, fileRateLimitIDs map[string]bool) error {
	rateLimitID, rateLimitDeclared := state.rateLimit()
	if len(state.budgets) == 0 && rateLimitID == nil {
		// Nothing to hold: clear a tier that exists rather than minting one to hold nothing.
		if rateLimitDeclared {
			return clearFileOwnedTierRateLimitOf(ctx, tx, state.vkID, state.provider, fileRateLimitIDs)
		}
		return nil
	}
	mcID, err := virtualKeyLimitModelConfigID(ctx, store, tx, state.vkID, state.provider, state.calendarAlignment())
	if err != nil {
		return err
	}
	switch {
	case rateLimitDeclared && rateLimitID != nil:
		// The file states this tier's rate limit, so a changed value takes effect.
		if err := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).
			Where("id = ?", mcID).UpdateColumn("rate_limit_id", *rateLimitID).Error; err != nil {
			return fmt.Errorf("failed to set rate limit of model config %s: %w", mcID, err)
		}
	case rateLimitDeclared:
		// Removing it clears only a row the file owns: one the API put on the tier is not the file's
		// to drop when the file declares none.
		if err := clearFileOwnedTierRateLimit(ctx, tx, mcID, fileRateLimitIDs); err != nil {
			return err
		}
	case rateLimitID != nil:
		// Repairing an older row: a rate limit the tier already carries is the one in force.
		if err := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).
			Where("id = ? AND rate_limit_id IS NULL", mcID).
			UpdateColumn("rate_limit_id", *rateLimitID).Error; err != nil {
			return fmt.Errorf("failed to attach rate limit %s to model config %s: %w", *rateLimitID, mcID, err)
		}
	}
	if rateLimitID != nil {
		if err := clearDirectRateLimitReference(ctx, tx, state.vkID, state.provider, *rateLimitID); err != nil {
			return err
		}
	}
	for i := range state.budgets {
		budget := state.budgets[i]
		if budget.ID == "" {
			continue
		}
		budget.VirtualKeyID, budget.ProviderConfigID = nil, nil
		budget.ModelConfigID = &mcID
		existing, err := store.GetBudget(ctx, budget.ID, tx)
		if errors.Is(err, configstore.ErrNotFound) {
			if err := store.CreateBudget(ctx, &budget, tx); err != nil {
				return fmt.Errorf("failed to create budget %s: %w", budget.ID, err)
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to get budget %s: %w", budget.ID, err)
		}
		budget.CreatedAt = existing.CreatedAt
		if err := store.UpdateBudget(ctx, &budget, tx); err != nil {
			return fmt.Errorf("failed to update budget %s: %w", budget.ID, err)
		}
		// UpdateBudget keeps the stored owner, so the tier this declaration names is written here,
		// taking the budget from a team or customer with its spend.
		if err := tx.WithContext(ctx).Model(&configstoreTables.TableBudget{}).
			Where("id = ?", budget.ID).UpdateColumns(map[string]any{
			"model_config_id":    mcID,
			"virtual_key_id":     nil,
			"provider_config_id": nil,
			"team_id":            nil,
			"customer_id":        nil,
		}).Error; err != nil {
			return fmt.Errorf("failed to set the tier of budget %s: %w", budget.ID, err)
		}
	}
	return nil
}

// dropUndeclaredProviderConfigs deletes a key's provider configs the file no longer lists, with the tier
// holding their limits; a budget the file still declares anywhere is kept for its new owner. The sync runs
// it for every key before any key is written, so an id a dropped provider config held is free for another
// key that declares it.
func dropUndeclaredProviderConfigs(
	ctx context.Context,
	store configstore.ConfigStore,
	tx *gorm.DB,
	vkID string,
	newBudgets []configstoreTables.TableBudget,
	newProviderConfigs []configstoreTables.TableVirtualKeyProviderConfig,
	fileModelConfigIDs, declaredRateLimitIDs, budgetIDsInConfigJSON, fileBudgetIDs map[string]bool,
) error {
	existingProviderConfigs, err := store.GetVirtualKeyProviderConfigs(ctx, vkID, tx)
	if err != nil {
		return fmt.Errorf("failed to get existing provider configs: %w", err)
	}
	existingByProvider := make(map[string]configstoreTables.TableVirtualKeyProviderConfig, len(existingProviderConfigs))
	for _, pc := range existingProviderConfigs {
		existingByProvider[pc.Provider] = pc
	}
	declaredByProvider := make(map[string][]configstoreTables.TableBudget, len(newProviderConfigs))
	declaredProvider := make(map[string]bool, len(newProviderConfigs))
	for _, newPC := range newProviderConfigs {
		declaredByProvider[newPC.Provider] = newPC.Budgets
		declaredProvider[newPC.Provider] = true
	}
	for _, provider := range slices.Sorted(maps.Keys(existingByProvider)) {
		existing := existingByProvider[provider]
		if declaredProvider[provider] {
			continue
		}
		// DeleteModelConfig takes the tier's budgets and its rate-limit row with it, so anything
		// the file still declares is detached first.
		stillDeclared := map[string]bool{}
		for _, budget := range newBudgets {
			stillDeclared[budget.ID] = true
		}
		for _, budgets := range declaredByProvider {
			for _, budget := range budgets {
				stillDeclared[budget.ID] = true
			}
		}
		for id := range budgetIDsInConfigJSON {
			stillDeclared[id] = true
		}
		maps.Copy(stillDeclared, fileBudgetIDs)
		// A budget the file still declares anywhere is kept with its spend for the owner that lists it;
		// any other goes with the provider config, as in v2.9.2.
		pcBudgets, err := store.GetVirtualKeyProviderConfigBudgets(ctx, existing.ID, tx)
		if err != nil {
			return fmt.Errorf("failed to get budgets of provider config for %s: %w", provider, err)
		}
		tierBudgets, err := virtualKeyTierBudgets(ctx, tx, vkID, &provider)
		if err != nil {
			return err
		}
		for _, budget := range slices.Concat(pcBudgets, tierBudgets) {
			switch {
			case stillDeclared[budget.ID]:
				err = store.SetBudgetOwner(ctx, budget.ID, nil, tx)
			default:
				err = store.DeleteBudget(ctx, budget.ID, tx)
			}
			if err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return fmt.Errorf("failed to keep budget %s of dropped provider %s: %w", budget.ID, provider, err)
			}
		}
		if err := detachDeclaredTierLimits(ctx, store, tx, vkID, &provider, stillDeclared, declaredRateLimitIDs); err != nil {
			return err
		}
		if err := deleteVirtualKeyTier(ctx, store, tx, vkID, &provider, fileModelConfigIDs); err != nil {
			return err
		}
		// DeleteVirtualKeyProviderConfig deletes a rate limit the row links directly; one the file declares
		// or another owner still links stays.
		keepRateLimit := false
		if existing.RateLimitID != nil {
			keepRateLimit = declaredRateLimitIDs[*existing.RateLimitID]
			if !keepRateLimit {
				shared, err := rateLimitLinkedElsewhere(ctx, tx, *existing.RateLimitID, "", existing.ID)
				if err != nil {
					return err
				}
				keepRateLimit = shared
			}
		}
		if keepRateLimit {
			if err := store.DetachProviderConfigRateLimit(ctx, existing.ID, tx); err != nil {
				return fmt.Errorf("failed to detach rate limit %s from provider config for %s: %w", *existing.RateLimitID, provider, err)
			}
		}
		if err := store.DeleteVirtualKeyProviderConfig(ctx, existing.ID, tx); err != nil {
			return fmt.Errorf("failed to delete provider config for %s: %w", provider, err)
		}
	}

	return nil
}

// detachDeclaredTierLimits clears from a tier the budgets and rate limit the file still declares, so
// deleting that tier removes only what nothing declares any more.
func detachDeclaredTierLimits(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, vkID string, provider *string, stillDeclared, declaredRateLimits map[string]bool) error {
	held, err := virtualKeyTierBudgets(ctx, tx, vkID, provider)
	if err != nil {
		return err
	}
	for _, budget := range held {
		if !stillDeclared[budget.ID] {
			continue
		}
		if err := tx.WithContext(ctx).Model(&configstoreTables.TableBudget{}).
			Where("id = ?", budget.ID).UpdateColumn("model_config_id", nil).Error; err != nil {
			return fmt.Errorf("failed to detach budget %s from the tier being dropped: %w", budget.ID, err)
		}
	}
	q := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).
		Where("scope = ? AND scope_id = ? AND model_name = ?",
			configstoreTables.ModelConfigScopeVirtualKey, vkID, configstoreTables.ModelConfigAllModels)
	if provider == nil {
		q = q.Where("provider IS NULL")
	} else {
		q = q.Where("provider = ?", *provider)
	}
	var rows []configstoreTables.TableModelConfig
	if err := q.Find(&rows).Error; err != nil {
		return fmt.Errorf("failed to read the tier of virtual key %s: %w", vkID, err)
	}
	for _, mc := range rows {
		// DeleteModelConfig also deletes the budget in the legacy budget_id column.
		if mc.BudgetID != nil && stillDeclared[*mc.BudgetID] {
			if err := store.DetachModelConfigBudgetID(ctx, mc.ID, tx); err != nil {
				return fmt.Errorf("failed to detach budget %s from the tier being dropped: %w", *mc.BudgetID, err)
			}
		}
		if mc.RateLimitID == nil {
			continue
		}
		if !declaredRateLimits[*mc.RateLimitID] {
			// DeleteModelConfig takes the tier's rate limit with it, so a row another owner still
			// links has to come off first: deleting it fails that owner's foreign key.
			shared, err := rateLimitSharedBeyondTier(ctx, tx, *mc.RateLimitID, mc.ID)
			if err != nil {
				return err
			}
			if !shared {
				continue
			}
		}
		if err := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).
			Where("id = ?", mc.ID).UpdateColumn("rate_limit_id", nil).Error; err != nil {
			return fmt.Errorf("failed to detach rate limit %s from the tier being dropped: %w", *mc.RateLimitID, err)
		}
	}
	return nil
}

// rateLimitSharedBeyondTier reports whether anything other than this tier links the rate limit.
func rateLimitSharedBeyondTier(ctx context.Context, tx *gorm.DB, rateLimitID, mcID string) (bool, error) {
	return rateLimitLinkedElsewhere(ctx, tx, rateLimitID, mcID, 0)
}

// rateLimitLinkedElsewhere reports whether any owner links the rate limit besides the given model config
// and provider config (empty or zero for none).
func rateLimitLinkedElsewhere(ctx context.Context, tx *gorm.DB, rateLimitID, mcID string, providerConfigID uint) (bool, error) {
	owners := []struct {
		model any
		where string
		args  []any
	}{
		{&configstoreTables.TableModelConfig{}, "rate_limit_id = ? AND id <> ?", []any{rateLimitID, mcID}},
		{&configstoreTables.TableVirtualKey{}, "rate_limit_id = ?", []any{rateLimitID}},
		{&configstoreTables.TableVirtualKeyProviderConfig{}, "rate_limit_id = ? AND id <> ?", []any{rateLimitID, providerConfigID}},
		{&configstoreTables.TableTeam{}, "rate_limit_id = ?", []any{rateLimitID}},
		{&configstoreTables.TableCustomer{}, "rate_limit_id = ?", []any{rateLimitID}},
		{&configstoreTables.TableProvider{}, "rate_limit_id = ?", []any{rateLimitID}},
	}
	for _, owner := range owners {
		var count int64
		if err := tx.WithContext(ctx).Model(owner.model).Where(owner.where, owner.args...).Count(&count).Error; err != nil {
			return false, fmt.Errorf("failed to count the owners of rate limit %s: %w", rateLimitID, err)
		}
		if count > 0 {
			return true, nil
		}
	}
	return false, nil
}

// deleteVirtualKeyTier removes a tier's model config and the limits on it. Deleting a key takes its tiers.
func deleteVirtualKeyTier(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, vkID string, provider *string, declared map[string]bool) error {
	q := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).
		Where("scope = ? AND scope_id = ? AND model_name = ?",
			configstoreTables.ModelConfigScopeVirtualKey, vkID, configstoreTables.ModelConfigAllModels)
	if provider == nil {
		q = q.Where("provider IS NULL")
	} else {
		q = q.Where("provider = ?", *provider)
	}
	var ids []string
	if err := q.Pluck("id", &ids).Error; err != nil {
		return fmt.Errorf("failed to look up model config of virtual key %s: %w", vkID, err)
	}
	for _, id := range ids {
		if declared[id] {
			continue
		}
		if err := store.DeleteModelConfig(ctx, id, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
			return fmt.Errorf("failed to delete model config %s of virtual key %s: %w", id, vkID, err)
		}
	}
	return nil
}

// virtualKeyTierBudgets returns the budgets held by one of a key's all-models tiers.
func virtualKeyTierBudgets(ctx context.Context, tx *gorm.DB, vkID string, provider *string) ([]configstoreTables.TableBudget, error) {
	sub := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).
		Select("id").
		Where("scope = ? AND scope_id = ? AND model_name = ?",
			configstoreTables.ModelConfigScopeVirtualKey, vkID, configstoreTables.ModelConfigAllModels)
	if provider == nil {
		sub = sub.Where("provider IS NULL")
	} else {
		sub = sub.Where("provider = ?", *provider)
	}
	var held []configstoreTables.TableBudget
	if err := tx.WithContext(ctx).Model(&configstoreTables.TableBudget{}).
		Where("model_config_id IN (?)", sub).Find(&held).Error; err != nil {
		return nil, fmt.Errorf("failed to read budgets of the tier of virtual key %s: %w", vkID, err)
	}
	return held, nil
}

// unlinkUndeclaredTierBudgets drops a tier's budgets config.json no longer declares, unlinking them
// as linkModelConfigBudgets does: an unowned budget funds nothing, and the prune disposes of it.
func unlinkUndeclaredTierBudgets(ctx context.Context, tx *gorm.DB, held, declared []configstoreTables.TableBudget, budgetIDsInConfigJSON map[string]bool) error {
	declaredIDs := declaredBudgetIDs(declared)
	for _, budget := range held {
		if declaredIDs[budget.ID] || budgetIDsInConfigJSON[budget.ID] {
			continue
		}
		if err := tx.WithContext(ctx).Model(&configstoreTables.TableBudget{}).
			Where("id = ?", budget.ID).UpdateColumn("model_config_id", nil).Error; err != nil {
			return fmt.Errorf("failed to unlink budget %s from its tier: %w", budget.ID, err)
		}
	}
	return nil
}

// isVirtualKeyTier reports whether a model config is one of a key's all-models tiers.
func isVirtualKeyTier(ctx context.Context, tx *gorm.DB, mcID, vkID string) (bool, error) {
	var count int64
	if err := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).
		Where("id = ? AND scope = ? AND scope_id = ? AND model_name = ?",
			mcID, configstoreTables.ModelConfigScopeVirtualKey, vkID, configstoreTables.ModelConfigAllModels).
		Count(&count).Error; err != nil {
		return false, fmt.Errorf("failed to classify model config %s: %w", mcID, err)
	}
	return count > 0, nil
}

// clearFileOwnedTierRateLimit drops a tier's rate limit only when the file declares that row.
func clearFileOwnedTierRateLimit(ctx context.Context, tx *gorm.DB, mcID string, fileRateLimitIDs map[string]bool) error {
	var mc configstoreTables.TableModelConfig
	if err := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).
		Where("id = ?", mcID).First(&mc).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return fmt.Errorf("failed to read model config %s: %w", mcID, err)
	}
	if mc.RateLimitID == nil || !fileRateLimitIDs[*mc.RateLimitID] {
		return nil
	}
	if err := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).
		Where("id = ?", mcID).UpdateColumn("rate_limit_id", nil).Error; err != nil {
		return fmt.Errorf("failed to clear rate limit of model config %s: %w", mcID, err)
	}
	return nil
}

// clearFileOwnedTierRateLimitOf is clearFileOwnedTierRateLimit for a tier named by key and provider,
// without creating one that does not exist.
func clearFileOwnedTierRateLimitOf(ctx context.Context, tx *gorm.DB, vkID string, provider *string, fileRateLimitIDs map[string]bool) error {
	q := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).
		Where("scope = ? AND scope_id = ? AND model_name = ?",
			configstoreTables.ModelConfigScopeVirtualKey, vkID, configstoreTables.ModelConfigAllModels)
	if provider == nil {
		q = q.Where("provider IS NULL")
	} else {
		q = q.Where("provider = ?", *provider)
	}
	var ids []string
	if err := q.Limit(1).Pluck("id", &ids).Error; err != nil {
		return fmt.Errorf("failed to look up the tier of virtual key %s: %w", vkID, err)
	}
	if len(ids) == 0 {
		return nil
	}
	return clearFileOwnedTierRateLimit(ctx, tx, ids[0], fileRateLimitIDs)
}

// setVirtualKeyTierRateLimit points an existing tier at a rate limit, or clears it. Never creates one.
func setVirtualKeyTierRateLimit(ctx context.Context, tx *gorm.DB, vkID string, provider *string, rateLimitID *string) error {
	q := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).
		Where("scope = ? AND scope_id = ? AND model_name = ?",
			configstoreTables.ModelConfigScopeVirtualKey, vkID, configstoreTables.ModelConfigAllModels)
	if provider == nil {
		q = q.Where("provider IS NULL")
	} else {
		q = q.Where("provider = ?", *provider)
	}
	var ids []string
	if err := q.Limit(1).Pluck("id", &ids).Error; err != nil {
		return fmt.Errorf("failed to look up the tier of virtual key %s: %w", vkID, err)
	}
	if len(ids) == 0 {
		return nil
	}
	var declared any
	if rateLimitID != nil {
		declared = *rateLimitID
	}
	if err := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).
		Where("id = ?", ids[0]).UpdateColumn("rate_limit_id", declared).Error; err != nil {
		return fmt.Errorf("failed to set rate limit of the tier of virtual key %s: %w", vkID, err)
	}
	return nil
}

// clearDirectRateLimitReference drops a key's or provider config's rate_limit_id once its tier holds it.
func clearDirectRateLimitReference(ctx context.Context, tx *gorm.DB, vkID string, provider *string, rateLimitID string) error {
	if provider == nil {
		if err := tx.WithContext(ctx).Model(&configstoreTables.TableVirtualKey{}).
			Where("id = ? AND rate_limit_id = ?", vkID, rateLimitID).
			UpdateColumn("rate_limit_id", nil).Error; err != nil {
			return fmt.Errorf("failed to clear rate limit of virtual key %s: %w", vkID, err)
		}
		return nil
	}
	if err := tx.WithContext(ctx).Model(&configstoreTables.TableVirtualKeyProviderConfig{}).
		Where("virtual_key_id = ? AND provider = ? AND rate_limit_id = ?", vkID, *provider, rateLimitID).
		UpdateColumn("rate_limit_id", nil).Error; err != nil {
		return fmt.Errorf("failed to clear rate limit of provider config for %s: %w", *provider, err)
	}
	return nil
}

// providerConfigLimitOwner names the virtual key and provider a provider config belongs to.
func providerConfigLimitOwner(ctx context.Context, tx *gorm.DB, providerConfigID uint) (string, string, error) {
	var pc configstoreTables.TableVirtualKeyProviderConfig
	if err := tx.WithContext(ctx).
		Select("id", "virtual_key_id", "provider").
		First(&pc, "id = ?", providerConfigID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", "", configstore.ErrNotFound
		}
		return "", "", err
	}
	return pc.VirtualKeyID, pc.Provider, nil
}

// reconcileVirtualKeyAssociations reconciles ProviderConfigs and MCPConfigs associations
// for a virtual key when config.json changes (hash mismatch already detected at VK level).
//
// NOTE: This function is ONLY called when the virtual key's hash has changed,
// meaning something in config.json was modified for this VK. It is NOT called
// when hashes match (in that case, DB config is kept as-is).
//
// Reconciliation strategy (file is source of truth when hash changes):
//   - Configs in both file and DB → update from file
//   - Configs only in file → create new
//   - Configs only in DB → DELETE (file is source of truth, extra configs are removed), before any new
//     one is created; a budget of theirs the file still declares anywhere is kept for its new owner, and
//     any other goes with them
//
// The budgets the file declares inline on the key and on each provider config it already has are
// reconciled too (deleteUndeclaredBudgets, upsertInlineBudgets): the saves below write neither, so
// without it an edited, added or dropped inline budget never reached the store. budgetIDsInConfigJSON are the
// ids governance.budgets declares, which an owner may also hold and which are not stale.
func reconcileVirtualKeyAssociations(
	ctx context.Context,
	store configstore.ConfigStore,
	tx *gorm.DB,
	vkID string,
	newBudgets []configstoreTables.TableBudget,
	newRateLimitID *string,
	newCalendarAligned bool,
	// writeTier applies one tier's limits. The sync path defers them until the model configs
	// config.json declares of its own exist; the prune path runs after that and applies them at once.
	writeTier func(virtualKeyTierState) error,
	// fileModelConfigIDs are the ids governance.model_configs declares, which a dropped provider
	// config must not take with it: the two are declared independently.
	fileModelConfigIDs map[string]bool,
	// fileTiers are the file's own declarations of the key's tiers, which own what they state.
	fileTiers map[string]*configstoreTables.TableModelConfig,
	// declaredRateLimitIDs are the rows governance.rate_limits declares, which a dropped tier must
	// not delete.
	declaredRateLimitIDs map[string]bool,
	// fileOwnsTierBudgets is true only under source_of_truth config.json, where the file funds every
	// budget on the tier and the prune disposes of one it unlinks. Split mode keeps API-added rows.
	fileOwnsTierBudgets bool,
	newProviderConfigs []configstoreTables.TableVirtualKeyProviderConfig,
	newMCPConfigs []configstoreTables.TableVirtualKeyMCPConfig,
	budgetIDsInConfigJSON map[string]bool,
	// fileBudgetIDs are every budget config.json declares, top level or inline on any owner: one on a
	// dropped provider config is kept for the owner that now lists it.
	fileBudgetIDs map[string]bool,
) error {
	// Reconcile ProviderConfigs
	existingProviderConfigs, err := store.GetVirtualKeyProviderConfigs(ctx, vkID, tx)
	if err != nil {
		return fmt.Errorf("failed to get existing provider configs: %w", err)
	}

	// Build lookup map for existing configs by Provider (unique per VK)
	existingByProvider := make(map[string]configstoreTables.TableVirtualKeyProviderConfig)
	for _, pc := range existingProviderConfigs {
		existingByProvider[pc.Provider] = pc
	}

	// Inline budgets go in two passes: every owner's undeclared budgets are deleted before any declared
	// one is written. A budget the file moved between the key and one of its provider configs is then
	// deleted by the owner that dropped it and created fresh under the one that declares it, whichever
	// of the two is visited first.
	heldBudgets, err := store.GetVirtualKeyBudgets(ctx, vkID, tx)
	if err != nil {
		return fmt.Errorf("failed to get budgets of virtual key %s: %w", vkID, err)
	}
	if err := deleteUndeclaredBudgets(ctx, store, tx, heldBudgets, newBudgets, budgetIDsInConfigJSON); err != nil {
		return fmt.Errorf("failed to delete budgets of virtual key %s: %w", vkID, err)
	}
	// The file's budgets live on the tiers, so undeclared ones are found there.
	if fileOwnsTierBudgets {
		tierHeld, err := virtualKeyTierBudgets(ctx, tx, vkID, nil)
		if err != nil {
			return err
		}
		if err := unlinkUndeclaredTierBudgets(ctx, tx, tierHeld, newBudgets, budgetIDsInConfigJSON); err != nil {
			return err
		}
	}
	declaredByProvider := make(map[string][]configstoreTables.TableBudget, len(newProviderConfigs))
	declaredProvider := make(map[string]bool, len(newProviderConfigs))
	for _, newPC := range newProviderConfigs {
		declaredByProvider[newPC.Provider] = newPC.Budgets
		declaredProvider[newPC.Provider] = true
	}
	// A provider config the file drops is covered too: deleting it later would take the budgets it
	// holds with it, after the key had written one of them.
	for _, existing := range existingProviderConfigs {
		// A dropped provider is handled below, where its budgets are kept rather than deleted.
		if !declaredProvider[existing.Provider] {
			continue
		}
		heldBudgets, err := store.GetVirtualKeyProviderConfigBudgets(ctx, existing.ID, tx)
		if err != nil {
			return fmt.Errorf("failed to get budgets of provider config for %s: %w", existing.Provider, err)
		}
		if err := deleteUndeclaredBudgets(ctx, store, tx, heldBudgets, declaredByProvider[existing.Provider], budgetIDsInConfigJSON); err != nil {
			return fmt.Errorf("failed to delete budgets of provider config for %s: %w", existing.Provider, err)
		}
		// A dropped provider is handled below: its tier is deleted with what it holds.
		if provider := existing.Provider; fileOwnsTierBudgets && declaredProvider[provider] {
			tierHeld, err := virtualKeyTierBudgets(ctx, tx, vkID, &provider)
			if err != nil {
				return err
			}
			if err := unlinkUndeclaredTierBudgets(ctx, tx, tierHeld, declaredByProvider[provider], budgetIDsInConfigJSON); err != nil {
				return err
			}
		}
	}
	// UpdateVirtualKey keeps the key's rate_limit_id while no tier holds one, so move it here too.
	if err := writeTier(virtualKeyTierState{
		vkID: vkID, budgets: newBudgets,
		keyRateLimitID: newRateLimitID, keyRateLimitStated: true,
		keyCalendarAligned: &newCalendarAligned,
		declared:           declaredTier(fileTiers, vkID, nil),
	}); err != nil {
		return fmt.Errorf("failed to write limits of virtual key %s: %w", vkID, err)
	}

	// Provider configs the file drops, usually already deleted before any key was written.
	if err := dropUndeclaredProviderConfigs(ctx, store, tx, vkID, newBudgets, newProviderConfigs, fileModelConfigIDs, declaredRateLimitIDs, budgetIDsInConfigJSON, fileBudgetIDs); err != nil {
		return err
	}

	// Process provider configs from config.json
	newProviderSet := make(map[string]bool)
	for _, newPC := range newProviderConfigs {
		newProviderSet[newPC.Provider] = true
		newPC.VirtualKeyID = vkID
		if existing, found := existingByProvider[newPC.Provider]; found {
			// Update existing provider config from file
			existing.Weight = newPC.Weight
			existing.AllowedModels = newPC.AllowedModels
			existing.BlacklistedModels = newPC.BlacklistedModels
			existing.AllowAllKeys = newPC.AllowAllKeys
			// The provider's tier owns it: cleared here, attached to the tier below.
			existing.RateLimitID = nil
			existing.Keys = newPC.Keys
			if err := store.UpdateVirtualKeyProviderConfig(ctx, &existing, tx); err != nil {
				return fmt.Errorf("failed to update provider config for %s: %w", newPC.Provider, err)
			}
			provider := newPC.Provider
			if err := writeTier(virtualKeyTierState{
				vkID: vkID, provider: &provider, budgets: newPC.Budgets,
				keyRateLimitID: newPC.RateLimitID, keyRateLimitStated: true,
				keyCalendarAligned: &newCalendarAligned,
				declared:           declaredTier(fileTiers, vkID, &provider),
			}); err != nil {
				return fmt.Errorf("failed to write limits of provider config for %s: %w", newPC.Provider, err)
			}
		} else {
			// Create new provider config from file; its limits go to the provider's tier.
			budgets := newPC.Budgets
			rateLimitID := newPC.RateLimitID
			newPC.Budgets = nil
			newPC.RateLimitID = nil
			if err := store.CreateVirtualKeyProviderConfig(ctx, &newPC, tx); err != nil {
				return fmt.Errorf("failed to create provider config for %s: %w", newPC.Provider, err)
			}
			provider := newPC.Provider
			if err := writeTier(virtualKeyTierState{
				vkID: vkID, provider: &provider, budgets: budgets,
				keyRateLimitID: rateLimitID, keyRateLimitStated: true,
				keyCalendarAligned: &newCalendarAligned,
				declared:           declaredTier(fileTiers, vkID, &provider),
			}); err != nil {
				return fmt.Errorf("failed to write limits of provider config for %s: %w", newPC.Provider, err)
			}
		}
	}

	// Reconcile MCPConfigs
	existingMCPConfigs, err := store.GetVirtualKeyMCPConfigs(ctx, vkID, tx)
	if err != nil {
		return fmt.Errorf("failed to get existing MCP configs: %w", err)
	}

	// Build lookup map for existing MCP configs by MCPClientID
	existingByMCPClientID := make(map[uint]configstoreTables.TableVirtualKeyMCPConfig)
	for _, mc := range existingMCPConfigs {
		existingByMCPClientID[mc.MCPClientID] = mc
	}

	// Process MCP configs from config.json
	newMCPSet := make(map[uint]bool)
	for _, newMC := range newMCPConfigs {
		newMCPSet[newMC.MCPClientID] = true
		newMC.VirtualKeyID = vkID
		if existing, found := existingByMCPClientID[newMC.MCPClientID]; found {
			// Update existing MCP config from file
			existing.ToolsToExecute = newMC.ToolsToExecute
			if err := store.UpdateVirtualKeyMCPConfig(ctx, &existing, tx); err != nil {
				return fmt.Errorf("failed to update MCP config for client %d: %w", newMC.MCPClientID, err)
			}
		} else {
			// Create new MCP config from file
			if err := store.CreateVirtualKeyMCPConfig(ctx, &newMC, tx); err != nil {
				return fmt.Errorf("failed to create MCP config for client %d: %w", newMC.MCPClientID, err)
			}
		}
	}

	// Delete MCP configs that exist in DB but not in file
	for mcpClientID, existing := range existingByMCPClientID {
		if !newMCPSet[mcpClientID] {
			if err := store.DeleteVirtualKeyMCPConfig(ctx, existing.ID, tx); err != nil {
				return fmt.Errorf("failed to delete MCP config for client %d: %w", mcpClientID, err)
			}
		}
	}

	return nil
}

// deleteUndeclaredBudgets deletes each budget in held - what one owner, a virtual key or one of its
// provider configs, holds directly today (GetVirtualKeyBudgets, GetVirtualKeyProviderConfigBudgets) -
// that config.json no longer declares on it, inline or in governance.budgets (budgetIDsInConfigJSON). A row a
// model config has taken over is not in held, so it is never deleted here.
func deleteUndeclaredBudgets(
	ctx context.Context,
	store configstore.ConfigStore,
	tx *gorm.DB,
	held []configstoreTables.TableBudget,
	declared []configstoreTables.TableBudget,
	budgetIDsInConfigJSON map[string]bool,
) error {
	declaredIDs := declaredBudgetIDs(declared)
	for _, budget := range held {
		if declaredIDs[budget.ID] || budgetIDsInConfigJSON[budget.ID] {
			continue
		}
		if err := store.DeleteBudget(ctx, budget.ID, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
			return fmt.Errorf("failed to delete budget %s: %w", budget.ID, err)
		}
	}
	return nil
}

// declaredBudgetIDs is the set of non-empty ids in budgets.
func declaredBudgetIDs(budgets []configstoreTables.TableBudget) map[string]bool {
	ids := make(map[string]bool, len(budgets))
	for _, budget := range budgets {
		if budget.ID != "" {
			ids[budget.ID] = true
		}
	}
	return ids
}

// GetRawConfigString returns the raw configuration string.
func (c *Config) GetRawConfigString() string {
	data, err := os.ReadFile(c.configPath)
	if err != nil {
		return "{}"
	}
	return string(data)
}

// GetProviderConfigRaw retrieves the raw, unredacted provider configuration from memory.
// This method is for internal use only, particularly by the account implementation.
//
// Performance characteristics:
//   - Memory access: ultra-fast direct memory access
//   - No database I/O or JSON parsing overhead
//   - Thread-safe with read locks for concurrent access
//
// Returns a copy of the configuration to prevent external modifications.
// loadGlobalProxyConfig reads the global proxy from the config store. A read
// failure is logged and leaves the proxy unset rather than failing startup, the
// same as before the global proxy reached inference.
func loadGlobalProxyConfig(ctx context.Context, config *Config) {
	if config.ConfigStore == nil {
		return
	}
	proxyConfig, err := config.ConfigStore.GetProxyConfig(ctx)
	if err != nil {
		logger.Warn("failed to load global proxy config: %v", err)
		return
	}
	config.ProxyConfig = proxyConfig
}

// GetGlobalProxyConfig returns the global proxy configuration, or nil when none is set.
func (c *Config) GetGlobalProxyConfig() *configstoreTables.GlobalProxyConfig {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	return c.ProxyConfig
}

// SetGlobalProxyConfig stores the global proxy and rebuilds every provider that has
// no proxy_config of its own, so their clients pick up (or drop) the inherited proxy
// without a restart. Providers with their own proxy are untouched: theirs always wins.
func (c *Config) SetGlobalProxyConfig(proxyConfig *configstoreTables.GlobalProxyConfig) error {
	c.Mu.Lock()
	c.ProxyConfig = proxyConfig
	var inheriting []schemas.ModelProvider
	for provider, providerConfig := range c.Providers {
		if !hasOwnProxy(providerConfig.ProxyConfig) {
			inheriting = append(inheriting, provider)
		}
	}
	client := c.client
	// Release before UpdateProvider: it calls GetConfigForProvider, which takes RLock.
	c.Mu.Unlock()

	if client == nil {
		return nil
	}
	var errs []error
	for _, provider := range inheriting {
		if err := client.UpdateProvider(provider); err != nil {
			errs = append(errs, fmt.Errorf("provider %s: %w", provider, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("failed to apply global proxy to providers: %w", errors.Join(errs...))
	}
	return nil
}

func (c *Config) GetProviderConfigRaw(provider schemas.ModelProvider) (*configstore.ProviderConfig, error) {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	config, exists := c.Providers[provider]
	if !exists {
		return nil, ErrNotFound
	}
	// Return direct reference for maximum performance - this is used by Bifrost core
	// CRITICAL: Never modify the returned data as it's shared
	return &config, nil
}

// HandlerStore interface implementation

// ShouldAllowPerRequestStorageOverride returns whether per-request content storage overrides are permitted.
func (c *Config) ShouldAllowPerRequestStorageOverride() bool {
	return c.ClientConfig.AllowPerRequestContentStorageOverride
}

// ShouldAllowPerRequestRawOverride returns whether per-request raw request/response overrides are permitted.
func (c *Config) ShouldAllowPerRequestRawOverride() bool {
	return c.ClientConfig.AllowPerRequestRawOverride
}

// MCPOpenAPIMaxSpecBytes reports client.mcp_openapi_max_spec_mb in bytes, or 0 when it is unset
// (openapimcp then applies its built-in limit). It reads under Mu, like the other live readers.
func (c *Config) MCPOpenAPIMaxSpecBytes() int {
	if c == nil {
		return 0
	}
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	return mcpOpenAPIMaxSpecBytes(c.ClientConfig)
}

func mcpOpenAPIMaxSpecBytes(cc *configstore.ClientConfig) int {
	if cc == nil || cc.MCPOpenAPIMaxSpecMB <= 0 {
		return 0
	}
	return cc.MCPOpenAPIMaxSpecMB << 20
}

// ShouldEnforceVKObjectOwnership reports client.enforce_vk_object_ownership. It reads under Mu, the
// lock config saves and reloads hold while they copy the client config in; unset means on.
func (c *Config) ShouldEnforceVKObjectOwnership() bool {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	return c.ClientConfig == nil || c.ClientConfig.EnforceVKObjectOwnership
}

// ShouldIntersectEntityAccessProfiles reports client.entity_access_profile_mode == "intersect".
// It reads under Mu, the lock config saves and reloads hold while they copy the client config in;
// unset, or any other value, means union.
func (c *Config) ShouldIntersectEntityAccessProfiles() bool {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	return c.ClientConfig != nil && c.ClientConfig.EntityAccessProfileMode == configstoreTables.EntityAccessProfileModeIntersect
}

func (c *Config) SafeguardModels(provider schemas.ModelProvider) (local, global *schemas.SafeguardsClassifier, emulate bool) {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	local = c.Providers[provider].SafeguardsClassifier
	if c.ClientConfig != nil {
		global = c.ClientConfig.SafeguardsClassifier
		emulate = c.ClientConfig.Compat.ConvertDecisionToResponses
	}
	return
}

// HasSafeguardModels reports whether any provider or the client config names a classifier pair.
func (c *Config) HasSafeguardModels() bool {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	if c.ClientConfig != nil && c.ClientConfig.SafeguardsClassifier != nil {
		return true
	}
	for _, p := range c.Providers {
		if p.SafeguardsClassifier != nil {
			return true
		}
	}
	return false
}

// ShouldSendExtraFieldsInHeaders reports client.extra_fields_placement == "headers". It reads under
// Mu, the lock config saves and reloads hold while they copy the client config in; unset means body.
func (c *Config) ShouldSendExtraFieldsInHeaders() bool {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	return c.ClientConfig != nil && c.ClientConfig.ExtraFieldsPlacement == configstoreTables.ExtraFieldsPlacementHeaders
}

// ShouldCaptureClientIP returns whether request logs record client_ip; LogsStoreConfig is only set at startup.
func (c *Config) ShouldCaptureClientIP() bool {
	return c.LogsStoreConfig != nil && c.LogsStoreConfig.CaptureClientIP
}

// ShouldAllowDirectKeys returns whether callers may bypass the registered key pool via x-bf-direct-key header.
func (c *Config) ShouldAllowDirectKeys() bool {
	return c.ClientConfig.AllowDirectKeys
}

// IsProviderConfigured reports whether provider has a configuration on this gateway.
func (c *Config) IsProviderConfigured(provider schemas.ModelProvider) bool {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	_, exists := c.Providers[provider]
	return exists
}

// GetCustomProviderPassthrough returns a custom provider's base provider type and whether it
// set a passthrough policy, which is how a custom provider opts in to HTTP passthrough.
func (c *Config) GetCustomProviderPassthrough(provider schemas.ModelProvider) (schemas.ModelProvider, bool, bool) {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	config, exists := c.Providers[provider]
	if !exists || config.CustomProviderConfig == nil {
		return "", false, false
	}
	return config.CustomProviderConfig.BaseProviderType, config.Passthrough != nil, true
}

// GetMCPExternalClientURL returns the configured external base URL Bifrost uses as the
// redirect_uri when acting as an OAuth client to upstream MCP servers, or empty string
// if not configured. Resolves env var references automatically.
func (c *Config) GetMCPExternalClientURL() string {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	if c.ClientConfig == nil {
		return ""
	}
	value := c.ClientConfig.MCPExternalClientURL.GetValue()
	if configstore.ValidatePublicBaseURL(value) != nil {
		return ""
	}
	return value
}

// GetMCPOAuthReturnURLAllowlist returns the origins an MCP OAuth callback may return the browser to.
func (c *Config) GetMCPOAuthReturnURLAllowlist() []string {
	if c == nil {
		return nil
	}
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	if c.ClientConfig == nil {
		return nil
	}
	return slices.Clone(c.ClientConfig.MCPOAuthReturnURLAllowlist)
}

// GetMCPClientMetadataURL returns where the admin hosts Bifrost's Client ID Metadata Document, or empty
// string when it is served under the MCP external client URL. Resolves env var references automatically.
func (c *Config) GetMCPClientMetadataURL() string {
	if c == nil {
		return ""
	}
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	if c.ClientConfig == nil {
		return ""
	}
	value := c.ClientConfig.MCPClientMetadataURL.GetValue()
	if ValidateClientMetadataURL(value) != nil {
		return ""
	}
	return normalizeClientMetadataURL(value)
}

// maxMCPOAuthClientNameLen bounds mcp_oauth_client_name to its column.
const maxMCPOAuthClientNameLen = 255

// GetMCPOAuthClientIdentity returns the client_name, client_uri and logo_uri overrides Bifrost presents
// to upstream MCP authorization servers. Unset or invalid fields are empty.
func (c *Config) GetMCPOAuthClientIdentity() oauth2.ClientIdentity {
	if c == nil {
		return oauth2.ClientIdentity{}
	}
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	if c.ClientConfig == nil {
		return oauth2.ClientIdentity{}
	}
	var identity oauth2.ClientIdentity
	if name := strings.TrimSpace(c.ClientConfig.MCPOAuthClientName); ValidateMCPOAuthClientName(name) == nil {
		identity.Name = name
	}
	if uri := strings.TrimSpace(c.ClientConfig.MCPOAuthClientURI); ValidateMCPOAuthClientLink(uri) == nil {
		identity.URI = uri
	}
	if uri := strings.TrimSpace(c.ClientConfig.MCPOAuthLogoURI); ValidateMCPOAuthClientLink(uri) == nil {
		identity.LogoURI = uri
	}
	return identity
}

// ValidateMCPOAuthClientName checks the client_name Bifrost presents: at most 255 bytes and no control
// characters. "" is valid and means the default.
func ValidateMCPOAuthClientName(value string) error {
	if len(value) > maxMCPOAuthClientNameLen {
		return fmt.Errorf("must be at most %d bytes", maxMCPOAuthClientNameLen)
	}
	if !utf8.ValidString(value) || strings.ContainsFunc(value, unicode.IsControl) {
		return fmt.Errorf("must not contain control characters")
	}
	return nil
}

// ValidateMCPOAuthClientLink checks a client_uri or logo_uri Bifrost presents: an absolute https URL of at
// most 512 bytes with no userinfo or fragment. "" is valid and means unset.
func ValidateMCPOAuthClientLink(value string) error {
	if value == "" {
		return nil
	}
	parsed, err := url.Parse(value)
	if err != nil || len(value) > 512 || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" || strings.Contains(value, "#") {
		return fmt.Errorf("must be an HTTPS URL of at most 512 bytes, with no userinfo or fragment")
	}
	return nil
}

// ValidateClientMetadataURL checks a hosted Client ID Metadata Document URL: https, a path other than "/",
// no userinfo, query, fragment, or dot segments, and a host authorization servers may fetch (not loopback
// or a private or special-use IP). "" is valid and means none is hosted.
func ValidateClientMetadataURL(value string) error {
	if value == "" {
		return nil
	}
	if !oauth2.IsClientMetadataURL(value) || strings.Contains(value, "?") {
		return fmt.Errorf("must be an HTTPS URL with a path, and no userinfo, query, fragment, or dot segments")
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return fmt.Errorf("must be an HTTPS URL with a path, and no userinfo, query, fragment, or dot segments")
	}
	host := strings.ToLower(parsed.Hostname())
	if network.IsLocalhost(host) || strings.HasSuffix(host, ".localhost") {
		return fmt.Errorf("must be on a host authorization servers can reach, not a loopback address")
	}
	if ip := net.ParseIP(host); ip != nil && !network.IsPublicIP(ip) {
		return fmt.Errorf("must be on a host authorization servers can reach, not a private or special-use address")
	}
	return nil
}

// normalizeClientMetadataURL lowercases the scheme and host and drops the default port (CIMD §3), so the
// client_id Bifrost presents and serves is the form authorization servers compare against.
func normalizeClientMetadataURL(value string) string {
	scheme, rest, ok := strings.Cut(value, "://")
	if !ok {
		return value
	}
	authority, path := rest, ""
	if i := strings.Index(rest, "/"); i >= 0 {
		authority, path = rest[:i], rest[i:]
	}
	return strings.ToLower(scheme) + "://" + strings.TrimSuffix(strings.ToLower(authority), ":443") + path
}

// GetBifrostURL returns the configured public base URL of the gateway, without a
// trailing slash, or empty string if it is not configured or not a valid public URL.
// Resolves env var references automatically.
func (c *Config) GetBifrostURL() string {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	if c.ClientConfig == nil || c.ClientConfig.BifrostURL == nil {
		return ""
	}
	value := strings.TrimRight(strings.TrimSpace(c.ClientConfig.BifrostURL.GetValue()), "/")
	if configstore.ValidatePublicBaseURL(value) != nil {
		return ""
	}
	return value
}

// GetBifrostMCPAllowWrites reports whether the Bifrost MCP serves non-GET /api tools
// (true unless turned off).
func (c *Config) GetBifrostMCPAllowWrites() bool {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	return c.ClientConfig == nil || c.ClientConfig.BifrostMCPAllowWrites == nil || *c.ClientConfig.BifrostMCPAllowWrites
}

// GetOpenAPIURL returns the OpenAPI spec the Bifrost MCP builds its tools from: the
// framework config's openapi_url when one is set, else defaultURL, the build's spec
// (handlers.DefaultOpenAPIURL unless the build passes another).
func (c *Config) GetOpenAPIURL(defaultURL string) string {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	if c.FrameworkConfig != nil && c.FrameworkConfig.Pricing != nil && c.FrameworkConfig.Pricing.OpenAPIURL != nil {
		if value := resolveOpenAPIURL(*c.FrameworkConfig.Pricing.OpenAPIURL); value != "" {
			return value
		}
	}
	return defaultURL
}

// resolveOpenAPIURL is a stored openapi_url as the Bifrost MCP reads it: trimmed, and
// an env reference resolved and checked the way ResolveFrameworkPricingConfig checks
// config.json's. A reference that is unset, resolves empty, or resolves to a value
// ValidateOpenAPIURL refuses is "" (the build's default), never the reference itself,
// which would otherwise be read as a file of that name.
func resolveOpenAPIURL(raw string) string {
	value := strings.TrimSpace(raw)
	if !strings.HasPrefix(value, "env.") {
		return value
	}
	resolved, err := envutils.ProcessEnvValue(value)
	if err != nil {
		logger.Warn("openapi_url: env variable not found (%v); using the build's default spec", err)
		return ""
	}
	resolved = strings.TrimSpace(resolved)
	if err := configstore.ValidateOpenAPIURL(resolved); err != nil {
		logger.Warn("openapi_url %v; using the build's default spec", err)
		return ""
	}
	return resolved
}

// GetA2AExternalClientURL returns the configured external base URL used for Agent Gateway
// push-notification callback URLs and served agent card URLs, or empty string if not
// configured. Resolves env var references automatically.
func (c *Config) GetA2AExternalClientURL() string {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	if c.ClientConfig == nil || c.ClientConfig.A2AExternalClientURL == nil {
		return ""
	}
	value := c.ClientConfig.A2AExternalClientURL.GetValue()
	if configstore.ValidatePublicBaseURL(value) != nil {
		return ""
	}
	return value
}

// GetHeaderMatcher returns the precompiled header matcher for header filtering.
// Lock-free via atomic pointer; safe for concurrent reads from hot paths.
func (c *Config) GetHeaderMatcher() *HeaderMatcher {
	return c.headerMatcher.Load()
}

func (c *Config) GetModelCatalog() *modelcatalog.ModelCatalog {
	if c == nil {
		return nil
	}
	return c.ModelCatalog
}

// SetHeaderMatcher atomically stores a new precompiled header matcher.
// Called when header filter config changes.
func (c *Config) SetHeaderMatcher(m *HeaderMatcher) {
	c.headerMatcher.Store(m)
}

// GetMCPHeaderCombinedAllowlist returns the combined allowlist for MCP headers across all MCP clients:
// every entry a client lists, and "*" once, last, when any client allows every header.
// This method acquires a muMCP read lock and is safe for concurrent access from hot paths.
func (c *Config) GetMCPHeaderCombinedAllowlist() schemas.WhiteList {
	c.muMCP.RLock()
	defer c.muMCP.RUnlock()

	if c.MCPConfig == nil || len(c.MCPConfig.ClientConfigs) == 0 {
		return schemas.WhiteList{}
	}

	allowlist := schemas.WhiteList{}
	unrestricted := false
	for _, mcpClient := range c.MCPConfig.ClientConfigs {
		if mcpClient == nil {
			continue
		}
		if mcpClient.AllowedExtraHeaders.IsUnrestricted() {
			unrestricted = true
			continue
		}
		allowlist = append(allowlist, mcpClient.AllowedExtraHeaders...)
	}
	if unrestricted {
		allowlist = append(allowlist, "*")
	}
	return allowlist
}

// GetMCPClientsAllowedByDefault returns a map of clientID -> clientName for all MCP clients
// that have AllowByDefault enabled. The returned map is a copy, safe for concurrent use.
func (c *Config) GetMCPClientsAllowedByDefault() map[string]string {
	c.muMCP.RLock()
	defer c.muMCP.RUnlock()

	if c.MCPConfig == nil {
		return nil
	}
	result := make(map[string]string)
	for _, client := range c.MCPConfig.ClientConfigs {
		if client != nil && client.AllowByDefault {
			result[client.ID] = client.Name
		}
	}
	return result
}

// GetMCPClientNames returns every configured MCP client's name, keyed by client ID.
//
// Tool patterns are matched by client name while grants are held by client ID, so anything building a
// grant from stored client IDs needs the mapping between them. Read-only snapshot; do not mutate.
func (c *Config) GetMCPClientNames() map[string]string {
	c.muMCP.RLock()
	defer c.muMCP.RUnlock()

	if c.MCPConfig == nil {
		return nil
	}
	result := make(map[string]string, len(c.MCPConfig.ClientConfigs))
	for _, client := range c.MCPConfig.ClientConfigs {
		if client != nil && client.ID != "" && client.Name != "" {
			result[client.ID] = client.Name
		}
	}
	return result
}

// MCPPerUserDiscoveryClient is an enabled MCP client with per_user_discovery on, as the MCP gateway
// registers it.
type MCPPerUserDiscoveryClient struct {
	Name     string
	CodeMode bool // reached through the code-mode tools on /mcp or its own /mcp/<slug>
}

// GetMCPPerUserDiscoveryClients returns every enabled MCP client with
// per_user_discovery on, keyed by client ID. Read-only snapshot.
func (c *Config) GetMCPPerUserDiscoveryClients() map[string]MCPPerUserDiscoveryClient {
	c.muMCP.RLock()
	defer c.muMCP.RUnlock()

	if c.MCPConfig == nil {
		return nil
	}
	var result map[string]MCPPerUserDiscoveryClient
	for _, client := range c.MCPConfig.ClientConfigs {
		if client == nil || client.Disabled || client.PerUserDiscovery == nil || !*client.PerUserDiscovery {
			continue
		}
		if result == nil {
			result = make(map[string]MCPPerUserDiscoveryClient)
		}
		result[client.ID] = MCPPerUserDiscoveryClient{Name: client.Name, CodeMode: client.UsesCodeModeGlobalOrSlug()}
	}
	return result
}

// MCPClientCodeModes is the code mode of an MCP client whose server_type_on_slug overrides is_code_mode_client.
type MCPClientCodeModes struct {
	Global bool // on /mcp, Virtual MCPs and LLM requests
	OnSlug bool // on its own /mcp/<slug>
}

// GetMCPServerTypesOnSlug returns every enabled MCP client with a server_type_on_slug override, keyed by
// client name; nil when none has one. Read-only snapshot.
func (c *Config) GetMCPServerTypesOnSlug() map[string]MCPClientCodeModes {
	c.muMCP.RLock()
	defer c.muMCP.RUnlock()

	if c.MCPConfig == nil {
		return nil
	}
	var result map[string]MCPClientCodeModes
	for _, client := range c.MCPConfig.ClientConfigs {
		if client == nil || client.Disabled {
			continue
		}
		onSlug, overrides := client.ServerTypeOnSlug.CodeModeOverride()
		if !overrides {
			continue
		}
		if result == nil {
			result = make(map[string]MCPClientCodeModes)
		}
		result[client.Name] = MCPClientCodeModes{Global: client.IsCodeModeClient, OnSlug: onSlug}
	}
	return result
}

// GetMCPClientBySlug resolves an MCP client by its endpoint slug, returning its ID and name so a single
// client can be served at /mcp/<slug>. Read-only snapshot.
func (c *Config) GetMCPClientBySlug(slug string) (clientID, clientName string, ok bool) {
	c.muMCP.RLock()
	defer c.muMCP.RUnlock()

	if c.MCPConfig == nil || slug == "" {
		return "", "", false
	}
	for _, client := range c.MCPConfig.ClientConfigs {
		// Skip disabled clients so a disabled client's /mcp/<slug> endpoint is not served (admit 403).
		if client != nil && client.EndpointSlug == slug && !client.Disabled {
			return client.ID, client.Name, true
		}
	}
	return "", "", false
}

// ReplaceEnabledAgents atomically replaces enabled registration policy state.
func (c *Config) ReplaceEnabledAgents(agents map[string]bool) {
	c.muEnabledAgents.Lock()
	defer c.muEnabledAgents.Unlock()
	c.enabledAgents = make(map[string]bool, len(agents))
	maps.Copy(c.enabledAgents, agents)
}

// SetEnabledAgent publishes or removes one registration after a successful write.
func (c *Config) SetEnabledAgent(name string, enabled, allowOnAll bool) {
	c.muEnabledAgents.Lock()
	defer c.muEnabledAgents.Unlock()
	if !enabled {
		delete(c.enabledAgents, name)
		return
	}
	if c.enabledAgents == nil {
		c.enabledAgents = make(map[string]bool)
	}
	c.enabledAgents[name] = allowOnAll
}

// DeleteEnabledAgent removes a successfully deleted registration.
func (c *Config) DeleteEnabledAgent(name string) {
	c.muEnabledAgents.Lock()
	defer c.muEnabledAgents.Unlock()
	delete(c.enabledAgents, name)
}

// GetEnabledAgents returns a copy for governance hot-path decisions.
func (c *Config) GetEnabledAgents() map[string]bool {
	c.muEnabledAgents.RLock()
	defer c.muEnabledAgents.RUnlock()
	result := make(map[string]bool, len(c.enabledAgents))
	maps.Copy(result, c.enabledAgents)
	return result
}

// GetPluginOrder returns the names of all base plugins in their sorted placement order.
// This method is lock-free and safe for concurrent access from hot paths.
// Do not modify the returned slice; it is a shared snapshot and must be treated read-only.
func (c *Config) GetPluginOrder() []string {
	plugins := c.BasePlugins.Load()
	if plugins == nil {
		return nil
	}
	names := make([]string, len(*plugins))
	for i, p := range *plugins {
		names[i] = p.GetName()
	}
	return names
}

func (c *Config) GetLoadedLLMPlugins() []schemas.LLMPlugin {
	if plugins := c.LLMPlugins.Load(); plugins != nil {
		return slices.Clone(*plugins)
	}
	return nil
}

// GetLoadedPluginNames returns the sanitized names of every currently loaded plugin,
// matching the names embedded in their trace span names.
func (c *Config) GetLoadedPluginNames() []string {
	plugins := c.BasePlugins.Load()
	if plugins == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(*plugins))
	names := make([]string, 0, len(*plugins))
	for _, p := range *plugins {
		name := schemas.SanitizePluginSpanName(p.GetName())
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// pluginChunkInterceptor implements StreamChunkInterceptor by calling plugin hooks
type pluginChunkInterceptor struct {
	plugins []schemas.HTTPTransportPlugin
}

// InterceptChunk processes a chunk through all plugin HTTPTransportStreamChunkHook methods.
// Plugins are called in reverse order (same as PostHook) so modifications chain correctly.
func (i *pluginChunkInterceptor) InterceptChunk(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, stream *schemas.BifrostStreamChunk) (*schemas.BifrostStreamChunk, error) {
	for j := len(i.plugins) - 1; j >= 0; j-- {
		plugin := i.plugins[j]
		pluginName := plugin.GetName()
		var (
			modified *schemas.BifrostStreamChunk
			err      error
		)
		func() {
			pluginCtx := ctx.WithPluginScope(&pluginName)
			defer pluginCtx.ReleasePluginScope()
			modified, err = plugin.HTTPTransportStreamChunkHook(pluginCtx, req, stream)
		}()
		if err != nil {
			return modified, fmt.Errorf("failed to intercept chunk with plugin %s: %w", pluginName, err)
		}
		if modified == nil {
			return nil, nil // Plugin wants to skip this chunk
		}
		stream = modified
	}
	return stream, nil
}

// GetStreamChunkInterceptor returns the chunk interceptor for streaming responses.
// Returns nil if no plugins are loaded.
func (c *Config) GetStreamChunkInterceptor() StreamChunkInterceptor {
	plugins := c.GetLoadedHTTPTransportPlugins()
	if len(plugins) == 0 {
		return nil
	}
	return &pluginChunkInterceptor{plugins: plugins}
}

// GetAsyncJobExecutor returns the async job executor.
// Returns nil if LogsStore or governance plugin is not configured.
func (c *Config) GetAsyncJobExecutor() *logstore.AsyncJobExecutor {
	return c.AsyncJobExecutor
}

// GetAsyncJobResultTTL returns the default TTL for async job results in seconds.
func (c *Config) GetAsyncJobResultTTL() int {
	if c.ClientConfig.AsyncJobResultTTL > 0 {
		return c.ClientConfig.AsyncJobResultTTL
	}
	return logstore.DefaultAsyncJobResultTTL
}

// GetKVStore returns the shared in-memory kvstore instance.
func (c *Config) GetKVStore() *kvstore.Store {
	return c.KVStore
}

// Close gracefully shuts down all background components associated with the Config.
// This includes ModelCatalog sync worker, OAuthTokenRefreshWorker, KVStore cleanup loop,
// ConfigStore, LogsStore, and VectorStore. It should be called when the Config is
// no longer needed to prevent goroutine leaks.
func (c *Config) Close(ctx context.Context) {
	if c.ModelCatalog != nil {
		c.ModelCatalog.Cleanup()
	}
	if c.OAuthTokenRefreshWorker != nil {
		c.OAuthTokenRefreshWorker.Stop()
	}
	if c.OAuthSweepWorker != nil {
		c.OAuthSweepWorker.Stop()
	}
	if c.MCPHeadersSweepWorker != nil {
		c.MCPHeadersSweepWorker.Stop()
	}
	if c.KVStore != nil {
		c.KVStore.Close()
	}
	if c.ConfigStore != nil {
		c.ConfigStore.Close(ctx)
	}
	if c.LogsStore != nil {
		c.LogsStore.Close(ctx)
	}
	if c.ObjectStore != nil {
		if err := c.ObjectStore.Close(); err != nil {
			logger.Warn("failed to close object store: %v", err)
		}
	}
	if c.VectorStore != nil {
		c.VectorStore.Close(ctx, "")
	}
}

func initSkillsObjectStore(ctx context.Context, config *Config, logStoreConfig *logstore.Config) error {
	if config == nil || config.ObjectStore != nil || logStoreConfig == nil || logStoreConfig.ObjectStorage == nil {
		return nil
	}
	objStore, err := objectstore.NewObjectStore(ctx, logStoreConfig.ObjectStorage, logger)
	if err != nil {
		return fmt.Errorf("failed to create skills object store: %w", err)
	}
	pingCtx, pingCancel := context.WithTimeout(ctx, 10*time.Second)
	defer pingCancel()
	if err := objStore.Ping(pingCtx); err != nil {
		_ = objStore.Close()
		return fmt.Errorf("failed to ping skills object store: %w", err)
	}
	config.ObjectStore = objStore
	logger.Info("skills object store initialized")
	return nil
}

// initFeatureFlags constructs the feature flag store and applies overrides
// in precedence order: DB first (Hydrate), then config.json file (ApplyFile,
// which marks the entry as locked so it cannot be toggled via the UI).
// Errors from configstore are logged and ignored so a transient DB hiccup
// at boot does not block startup; the store falls back to defaults +
// file overrides.
func initFeatureFlags(ctx context.Context, config *Config, configData *ConfigData) error {
	// Type-assert to bool so a stored `false` (or non-bool / missing key)
	// resolves to OSS mode rather than the misleading "any non-nil = true"
	// behavior of the previous `!= nil` check. The schemas comment for this
	// context key declares it as bool, so the assertion is the documented
	// shape; the comma-ok zero-value handles the unset path cleanly.
	isEnterprise, _ := ctx.Value(schemas.BifrostContextKeyIsEnterprise).(bool)
	store, err := featureflags.New(featureflags.Config{IsEnterprise: isEnterprise})
	if err != nil {
		return fmt.Errorf("failed to initialize feature flags: %w", err)
	}
	config.FeatureFlags = store

	if config.ConfigStore != nil {
		rows, err := config.ConfigStore.ListFeatureFlags(ctx)
		if err != nil {
			logger.Warn("[featureflags] hydrate from configstore failed: %v", err)
		} else {
			hydration := make([]featureflags.HydrationRow, 0, len(rows))
			for _, row := range rows {
				hydration = append(hydration, featureflags.HydrationRow{
					ID:        row.ID,
					Enabled:   row.Enabled,
					UpdatedAt: row.UpdatedAt,
				})
			}
			store.Hydrate(hydration)
		}
	}

	if configData != nil && configData.FeatureFlags != nil {
		for id, val := range configData.FeatureFlags.Flags {
			store.ApplyFile(id, val.Enabled)
		}
	}
	return nil
}

// initKVStore initializes the kvstore for the config
func initKVStore(config *Config) error {
	var err error
	config.KVStore, err = kvstore.New(kvstore.Config{
		DefaultTTL:      30 * time.Minute,
		CleanupInterval: 1 * time.Minute,
	})
	if err != nil {
		return fmt.Errorf("failed to initialize kvstore: %w", err)
	}
	return nil
}

// GetLoadedMCPPlugins returns the current snapshot of loaded MCP plugins.
// This method is lock-free and safe for concurrent access from hot paths.
// It returns the plugin slice from the atomic pointer, which is safe to iterate
// even if plugins are being updated concurrently.
// Do not modify the returned slice; it is a shared snapshot and must be treated read-only.
func (c *Config) GetLoadedMCPPlugins() []schemas.MCPPlugin {
	if plugins := c.MCPPlugins.Load(); plugins != nil {
		return slices.Clone(*plugins)
	}
	return nil
}

// GetLoadedA2APlugins returns the current snapshot of loaded A2A (Agent Gateway)
// plugins, with the same lock-free, read-only contract as GetLoadedMCPPlugins.
func (c *Config) GetLoadedA2APlugins() []schemas.A2APlugin {
	if plugins := c.A2APlugins.Load(); plugins != nil {
		return slices.Clone(*plugins)
	}
	return nil
}

// GetLoadedRelayPlugins returns the current snapshot of loaded plugins that see
// relay calls, with the same lock-free, read-only contract as GetLoadedA2APlugins.
func (c *Config) GetLoadedRelayPlugins() []schemas.RelayPlugin {
	if plugins := c.RelayPlugins.Load(); plugins != nil {
		return slices.Clone(*plugins)
	}
	return nil
}

// GetLoadedHTTPTransportPlugins returns all loaded plugins that implement HTTPTransportPlugin interface.
// This method returns a cached list that is updated on plugin add/reload/remove operations.
// It is lock-free and safe for concurrent access from hot paths.
// Do not modify the returned slice; it is a shared snapshot and must be treated read-only.
func (c *Config) GetLoadedHTTPTransportPlugins() []schemas.HTTPTransportPlugin {
	if plugins := c.HTTPTransportPlugins.Load(); plugins != nil {
		return slices.Clone(*plugins)
	}
	return nil
}

// rebuildInterfaceCaches rebuilds all plugin interface caches from BasePlugins
// This is called automatically after any RegisterPlugin/UnregisterPlugin operation
// PERFORMANCE: Single-pass implementation - iterates BasePlugins once and checks all interfaces
// This is 3x faster than the old approach of separate rebuilds (O(N) instead of O(3N))
func (c *Config) rebuildInterfaceCaches() {
	basePlugins := c.BasePlugins.Load()
	if basePlugins == nil {
		// Clear all caches atomically, except ConfigMarshallers which are preserved.
		emptyLLM := []schemas.LLMPlugin{}
		emptyMCP := []schemas.MCPPlugin{}
		emptyA2A := []schemas.A2APlugin{}
		emptyEndpoints := []schemas.RelayPlugin{}
		emptyHTTP := []schemas.HTTPTransportPlugin{}
		c.LLMPlugins.Store(&emptyLLM)
		c.MCPPlugins.Store(&emptyMCP)
		c.A2APlugins.Store(&emptyA2A)
		c.RelayPlugins.Store(&emptyEndpoints)
		c.HTTPTransportPlugins.Store(&emptyHTTP)
		return
	}

	// Single pass through all plugins - check all interfaces in one iteration
	var llm []schemas.LLMPlugin
	var mcp []schemas.MCPPlugin
	var a2aPlugins []schemas.A2APlugin
	var endpointPlugins []schemas.RelayPlugin
	var httpTransport []schemas.HTTPTransportPlugin

	for _, p := range *basePlugins {
		if llmPlugin, ok := p.(schemas.LLMPlugin); ok {
			llm = append(llm, llmPlugin)
		}
		if mcpPlugin, ok := p.(schemas.MCPPlugin); ok {
			mcp = append(mcp, mcpPlugin)
		}
		if a2aPlugin, ok := p.(schemas.A2APlugin); ok {
			a2aPlugins = append(a2aPlugins, a2aPlugin)
		}
		if endpointPlugin, ok := p.(schemas.RelayPlugin); ok {
			endpointPlugins = append(endpointPlugins, endpointPlugin)
		}
		if httpPlugin, ok := p.(schemas.HTTPTransportPlugin); ok {
			httpTransport = append(httpTransport, httpPlugin)
		}
		if cm, ok := p.(schemas.ConfigMarshallerPlugin); ok {
			// RegisterConfigMarshaller adds/updates atomically without clearing other entries
			c.RegisterConfigMarshaller(p.GetName(), cm)
		}
	}

	c.LLMPlugins.Store(&llm)
	c.MCPPlugins.Store(&mcp)
	c.A2APlugins.Store(&a2aPlugins)
	c.RelayPlugins.Store(&endpointPlugins)
	c.HTTPTransportPlugins.Store(&httpTransport)
}

// RegisterConfigMarshaller registers a config marshaller for a plugin by name without
// adding the plugin to BasePlugins. Use this to register marshallers for disabled plugins
// at startup so their stored configs can still be redacted/expanded via the API.
func (c *Config) RegisterConfigMarshaller(name string, cm schemas.ConfigMarshallerPlugin) {
	for {
		old := c.ConfigMarshallers.Load()
		newMap := make(map[string]schemas.ConfigMarshallerPlugin)
		if old != nil {
			maps.Copy(newMap, *old)
		}
		newMap[name] = cm
		if c.ConfigMarshallers.CompareAndSwap(old, &newMap) {
			return
		}
	}
}

// RemoveConfigMarshaller explicitly removes a plugin's config marshaller.
// Call this only when a plugin is permanently deleted, not when it is disabled.
func (c *Config) RemoveConfigMarshaller(name string) {
	for {
		old := c.ConfigMarshallers.Load()
		if old == nil {
			return
		}
		newMap := make(map[string]schemas.ConfigMarshallerPlugin, len(*old))
		maps.Copy(newMap, *old)
		delete(newMap, name)
		if c.ConfigMarshallers.CompareAndSwap(old, &newMap) {
			return
		}
	}
}

// IsPluginLoaded checks if a plugin with the given name is currently loaded.
// This method is lock-free and safe for concurrent access from hot paths.
func (c *Config) IsPluginLoaded(name string) bool {
	basePlugins := c.BasePlugins.Load()
	if basePlugins == nil {
		return false
	}

	for _, p := range *basePlugins {
		if p.GetName() == name {
			return true
		}
	}

	return false
}

// UpdatePluginOverallStatus updates the overall status of a plugin
func (c *Config) UpdatePluginOverallStatus(name string, displayName string, status string, logs []string, types []schemas.PluginType) {
	c.pluginStatusMu.Lock()
	defer c.pluginStatusMu.Unlock()

	if c.pluginStatus == nil {
		c.pluginStatus = make(map[string]schemas.PluginStatus)
	}

	logsCopy := make([]string, len(logs))
	copy(logsCopy, logs)

	typesCopy := make([]schemas.PluginType, len(types))
	copy(typesCopy, types)

	c.pluginStatus[name] = schemas.PluginStatus{
		Name:   displayName,
		Status: status,
		Logs:   logsCopy,
		Types:  typesCopy,
	}
}

// UpdatePluginDisplayName updates the display name of a plugin
func (c *Config) UpdatePluginDisplayName(name string, displayName string) error {
	c.pluginStatusMu.Lock()
	defer c.pluginStatusMu.Unlock()

	// Make sure that the display name is not already in use
	seen := false
	for _, status := range c.pluginStatus {
		if status.Name == displayName {
			seen = true
			break
		}
	}
	if seen {
		return fmt.Errorf("display name %s already in use", displayName)
	}

	if _, ok := c.pluginStatus[name]; ok {
		c.pluginStatus[name] = schemas.PluginStatus{
			Name:   displayName,
			Status: c.pluginStatus[name].Status,
			Logs:   c.pluginStatus[name].Logs,
			Types:  c.pluginStatus[name].Types,
		}
		return nil
	}
	return fmt.Errorf("plugin %s not found", name)
}

// UpdatePluginStatus updates the status of a plugin
func (c *Config) UpdatePluginStatus(name string, status string) error {
	c.pluginStatusMu.Lock()
	defer c.pluginStatusMu.Unlock()

	oldEntry, ok := c.pluginStatus[name]
	if !ok {
		return fmt.Errorf("plugin %s not found", name)
	}

	newEntry := oldEntry
	newEntry.Status = status

	c.pluginStatus[name] = newEntry
	return nil
}

// AppendPluginStateLogs appends logs to a plugin status entry
func (c *Config) AppendPluginStateLogs(name string, logs []string) error {
	c.pluginStatusMu.Lock()
	defer c.pluginStatusMu.Unlock()
	oldEntry, ok := c.pluginStatus[name]
	if !ok {
		return fmt.Errorf("plugin %s not found", name)
	}
	newEntry := oldEntry
	newEntry.Logs = append(oldEntry.Logs, logs...)
	c.pluginStatus[name] = newEntry
	return nil
}

// GetPluginNameByDisplayName returns the name of a plugin by its display name
func (c *Config) GetPluginNameByDisplayName(displayName string) (string, bool) {
	c.pluginStatusMu.RLock()
	defer c.pluginStatusMu.RUnlock()
	for name, status := range c.pluginStatus {
		if status.Name == displayName {
			return name, true
		}
	}
	return "", false
}

// DeletePluginOverallStatus completely removes a plugin status entry
func (c *Config) DeletePluginOverallStatus(name string) {
	c.pluginStatusMu.Lock()
	defer c.pluginStatusMu.Unlock()

	delete(c.pluginStatus, name)
}

// GetPluginStatus returns the status of all plugins
func (c *Config) GetPluginStatus() map[string]schemas.PluginStatus {
	c.pluginStatusMu.RLock()
	defer c.pluginStatusMu.RUnlock()

	result := make(map[string]schemas.PluginStatus, len(c.pluginStatus))
	maps.Copy(result, c.pluginStatus)

	return result
}

// GetPluginStatusByName returns the status of a specific plugin
func (c *Config) GetPluginStatusByName(name string) (schemas.PluginStatus, bool) {
	c.pluginStatusMu.RLock()
	defer c.pluginStatusMu.RUnlock()

	status, ok := c.pluginStatus[name]
	return status, ok
}

// ReloadPlugin adds or updates a plugin in the registry
// This is the single entry point for all plugin additions/updates
// If a plugin with the same name exists, it will be replaced (atomic find-and-replace)
// If no plugin exists with that name, it will be added
func (c *Config) ReloadPlugin(plugin schemas.BasePlugin) error {
	c.pluginsMu.Lock()
	defer c.pluginsMu.Unlock()

	name := plugin.GetName()

	for {
		oldPlugins := c.BasePlugins.Load()
		var newPlugins []schemas.BasePlugin

		if oldPlugins == nil {
			newPlugins = []schemas.BasePlugin{plugin}
		} else {
			newPlugins = make([]schemas.BasePlugin, 0, len(*oldPlugins)+1)

			replaced := false
			for _, p := range *oldPlugins {
				if p.GetName() == name {
					newPlugins = append(newPlugins, plugin) // Replace with new
					replaced = true
				} else {
					newPlugins = append(newPlugins, p) // Keep existing
				}
			}

			if !replaced {
				newPlugins = append(newPlugins, plugin) // Add as new
			}
		}

		if c.BasePlugins.CompareAndSwap(oldPlugins, &newPlugins) {
			c.rebuildInterfaceCaches()
			return nil
		}
		// CAS failed, retry with new snapshot
	}
}

// UnregisterPlugin removes a plugin from the registry
func (c *Config) UnregisterPlugin(name string) error {
	c.pluginsMu.Lock()
	defer c.pluginsMu.Unlock()

	for {
		oldPlugins := c.BasePlugins.Load()
		if oldPlugins == nil {
			return plugins.ErrPluginNotFound
		}

		newPlugins := make([]schemas.BasePlugin, 0, len(*oldPlugins))
		found := false
		for _, p := range *oldPlugins {
			if p.GetName() == name {
				found = true
				continue
			}
			newPlugins = append(newPlugins, p)
		}

		if !found {
			return plugins.ErrPluginNotFound
		}

		if c.BasePlugins.CompareAndSwap(oldPlugins, &newPlugins) {
			delete(c.pluginOrderMap, name)
			c.rebuildInterfaceCaches()
			return nil
		}
		// CAS failed, retry with new snapshot
	}
}

// SetPluginOrderInfo stores ordering metadata for a plugin.
// If placement is nil, defaults to "post_builtin". If order is nil, defaults to 0.
func (c *Config) SetPluginOrderInfo(name string, placement *schemas.PluginPlacement, order *int) {
	c.pluginsMu.Lock()
	defer c.pluginsMu.Unlock()

	if c.pluginOrderMap == nil {
		c.pluginOrderMap = make(map[string]pluginOrderInfo)
	}

	p := schemas.PluginPlacementPostBuiltin
	if placement != nil {
		p = *placement
	}
	o := 0
	if order != nil {
		o = *order
	}

	c.pluginOrderMap[name] = pluginOrderInfo{Placement: p, Order: o}
}

// SortAndRebuildPlugins sorts BasePlugins by placement group then order, and rebuilds caches.
// Placement groups execute in order: pre_builtin → builtin → post_builtin.
// Within each group, plugins are sorted by order (lower = earlier). Ties preserve registration order (stable sort).
func (c *Config) SortAndRebuildPlugins() {
	c.pluginsMu.Lock()
	defer c.pluginsMu.Unlock()

	oldPlugins := c.BasePlugins.Load()
	if oldPlugins == nil || len(*oldPlugins) == 0 {
		return
	}

	sorted := make([]schemas.BasePlugin, len(*oldPlugins))
	copy(sorted, *oldPlugins)

	groupRank := map[schemas.PluginPlacement]int{
		schemas.PluginPlacementPreBuiltin:  0,
		schemas.PluginPlacementBuiltin:     1,
		schemas.PluginPlacementPostBuiltin: 2,
	}
	defaultRank := 2 // Unknown placements default to post_builtin (least privileged)

	sort.SliceStable(sorted, func(i, j int) bool {
		iInfo := c.pluginOrderMap[sorted[i].GetName()]
		jInfo := c.pluginOrderMap[sorted[j].GetName()]
		iRank, iOk := groupRank[iInfo.Placement]
		if !iOk {
			iRank = defaultRank
		}
		jRank, jOk := groupRank[jInfo.Placement]
		if !jOk {
			jRank = defaultRank
		}
		if iRank != jRank {
			return iRank < jRank
		}
		return iInfo.Order < jInfo.Order
	})

	c.BasePlugins.Store(&sorted)
	c.rebuildInterfaceCaches()
}

// FindPluginAs finds a plugin by name in the given config and returns it as type T
// Returns error if plugin not found or doesn't implement T
// This is a type-safe finder that eliminates manual type assertions
// Usage: plugin, err := lib.FindPluginAs[*mypackage.MyPluginType](config, "plugin-name")
func FindPluginAs[T any](c *Config, name string) (T, error) {
	var zero T

	basePlugins := c.BasePlugins.Load()
	if basePlugins == nil {
		return zero, fmt.Errorf("plugin %s not found", name)
	}

	for _, p := range *basePlugins {
		if p.GetName() == name {
			if typed, ok := p.(T); ok {
				return typed, nil
			}
			return zero, fmt.Errorf("plugin %s does not implement required interface", name)
		}
	}

	return zero, fmt.Errorf("plugin %s not found", name)
}

// FindLLMPlugin is a convenience wrapper for finding LLM plugins
func (c *Config) FindLLMPlugin(name string) (schemas.LLMPlugin, error) {
	return FindPluginAs[schemas.LLMPlugin](c, name)
}

// FindMCPPlugin is a convenience wrapper for finding MCP plugins
func (c *Config) FindMCPPlugin(name string) (schemas.MCPPlugin, error) {
	return FindPluginAs[schemas.MCPPlugin](c, name)
}

// FindPluginByName returns a plugin as BasePlugin
// For most cases, use FindPluginAs[T] for type-safe access
func (c *Config) FindPluginByName(name string) (schemas.BasePlugin, error) {
	return FindPluginAs[schemas.BasePlugin](c, name)
}

// GetProviderConfigRedacted retrieves a provider configuration with sensitive values redacted.
// This method is intended for external API responses and logging.
//
// The returned configuration has sensitive values redacted:
// - API keys are redacted using RedactKey()
// - Values from environment variables show the original env var name (env.VAR_NAME)
//
// Returns a new copy with redacted values that is safe to expose externally.
func (c *Config) GetProviderConfigRedacted(provider schemas.ModelProvider) (*configstore.ProviderConfig, error) {
	c.Mu.RLock()
	defer c.Mu.RUnlock()

	config, exists := c.Providers[provider]
	if !exists {
		return nil, ErrNotFound
	}

	return config.Redacted(), nil
}

// GetProviderKeysRaw retrieves the raw keys configured for a provider.
func (c *Config) GetProviderKeysRaw(provider schemas.ModelProvider) ([]schemas.Key, error) {
	c.Mu.RLock()
	defer c.Mu.RUnlock()

	config, exists := c.Providers[provider]
	if !exists {
		return nil, ErrNotFound
	}

	keys := append([]schemas.Key(nil), config.Keys...)
	return keys, nil
}

// GetProviderKeysRedacted retrieves redacted keys configured for a provider.
func (c *Config) GetProviderKeysRedacted(provider schemas.ModelProvider) ([]schemas.Key, error) {
	c.Mu.RLock()
	defer c.Mu.RUnlock()

	config, exists := c.Providers[provider]
	if !exists {
		return nil, ErrNotFound
	}

	return append([]schemas.Key(nil), config.Redacted().Keys...), nil
}

// GetProviderKeyRaw retrieves a single raw key configured for a provider.
func (c *Config) GetProviderKeyRaw(provider schemas.ModelProvider, keyID string) (*schemas.Key, error) {
	c.Mu.RLock()
	defer c.Mu.RUnlock()

	config, exists := c.Providers[provider]
	if !exists {
		return nil, ErrNotFound
	}

	index := slices.IndexFunc(config.Keys, func(key schemas.Key) bool {
		return key.ID == keyID
	})
	if index == -1 {
		return nil, ErrNotFound
	}

	key := config.Keys[index]
	return &key, nil
}

// GetProviderKeyRedacted retrieves a single redacted key configured for a provider.
func (c *Config) GetProviderKeyRedacted(provider schemas.ModelProvider, keyID string) (*schemas.Key, error) {
	c.Mu.RLock()
	defer c.Mu.RUnlock()

	config, exists := c.Providers[provider]
	if !exists {
		return nil, ErrNotFound
	}

	redacted := config.Redacted()
	index := slices.IndexFunc(redacted.Keys, func(key schemas.Key) bool {
		return key.ID == keyID
	})
	if index == -1 {
		return nil, ErrNotFound
	}

	key := redacted.Keys[index]
	return &key, nil
}

// GetAllProviders returns all configured provider names.
func (c *Config) GetAllProviders() ([]schemas.ModelProvider, error) {
	c.Mu.RLock()
	defer c.Mu.RUnlock()

	providers := make([]schemas.ModelProvider, 0, len(c.Providers))
	for provider := range c.Providers {
		providers = append(providers, provider)
	}

	return providers, nil
}

// AddProvider adds a new provider configuration to memory with full environment variable
// processing. This method is called when new providers are added via the HTTP API.
//
// The method:
//   - Validates that the provider doesn't already exist
//   - Processes environment variables in API keys, and key-level configs
//   - Stores the processed configuration in memory
//   - Updates metadata and timestamps
func (c *Config) AddProvider(ctx context.Context, provider schemas.ModelProvider, config configstore.ProviderConfig) error {
	c.Mu.Lock()
	defer c.Mu.Unlock()
	// Check if provider already exists
	if _, exists := c.Providers[provider]; exists {
		return fmt.Errorf("provider %s: %w", provider, ErrAlreadyExists)
	}
	// Validate CustomProviderConfig if present
	if err := ValidateCustomProvider(config, provider); err != nil {
		return err
	}
	for i, key := range config.Keys {
		if key.ID == "" {
			config.Keys[i].ID = uuid.NewString()
		}
	}
	// First add the provider to the store
	skipDBUpdate := false
	if ctx.Value(schemas.BifrostContextKeySkipDBUpdate) != nil {
		if skip, ok := ctx.Value(schemas.BifrostContextKeySkipDBUpdate).(bool); ok {
			skipDBUpdate = skip
		}
	}
	if c.ConfigStore != nil && !skipDBUpdate {
		if err := c.ConfigStore.AddProvider(ctx, provider, config); err != nil {
			if errors.Is(err, configstore.ErrNotFound) {
				return ErrNotFound
			}
			// If the provider already exists in the DB (e.g., from a previous failed attempt)
			// but not in the in-memory map, sync it to memory and return ErrAlreadyExists
			// so the caller can proceed with an update instead of failing.
			if errors.Is(err, configstore.ErrAlreadyExists) {
				// Provider already exists in DB but not in memory - sync and return
				c.Providers[provider] = config
				logger.Info("provider %s already exists in DB, synced to memory", provider)
				return fmt.Errorf("provider/provider key name %s: %w", provider, ErrAlreadyExists)
			}
			return fmt.Errorf("failed to update provider config in store: %w", err)
		}
	}
	c.Providers[provider] = config
	logger.Info("added provider: %s", provider)
	return nil
}

// UpdateProviderConfig updates a provider configuration in memory with full environment
// variable processing. This method is called when provider configurations are modified
// via the HTTP API and ensures all data processing is done upfront.
//
// The method:
//   - Processes environment variables in API keys, and key-level configs
//   - Stores the processed configuration in memory
//   - Updates metadata and timestamps
//   - Thread-safe operation with write locks
//
// Note: Environment variable cleanup for deleted/updated keys is now handled automatically
// by the mergeKeys function before this method is called.
//
// Parameters:
//   - provider: The provider to update
//   - config: The new configuration
func (c *Config) UpdateProviderConfig(ctx context.Context, provider schemas.ModelProvider, config configstore.ProviderConfig) error {
	c.Mu.Lock()
	defer c.Mu.Unlock()
	// Get existing configuration for validation
	existingConfig, exists := c.Providers[provider]
	if !exists {
		return ErrNotFound
	}
	// Validate CustomProviderConfig if present, ensuring immutable fields are not changed
	if err := ValidateCustomProviderUpdate(config, existingConfig, provider); err != nil {
		return err
	}
	// Preserve the existing ConfigHash - this is the original hash from config.json
	// and must be retained so that on server restart, the hash comparison works correctly
	// and user's key value changes are preserved (not overwritten by config.json)
	config.ConfigHash = existingConfig.ConfigHash
	// Update in-memory configuration first (so client can read updated config)
	c.Providers[provider] = config
	for i, key := range config.Keys {
		if key.ID == "" {
			config.Keys[i].ID = uuid.NewString()
		}
	}
	skipDBUpdate := false
	if ctx.Value(schemas.BifrostContextKeySkipDBUpdate) != nil {
		if skip, ok := ctx.Value(schemas.BifrostContextKeySkipDBUpdate).(bool); ok {
			skipDBUpdate = skip
		}
	}
	if c.ConfigStore != nil && !skipDBUpdate {
		// Process environment variables in keys (including key-level configs)
		// Update provider in database within a transaction
		dbErr := c.ConfigStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
			if err := c.ConfigStore.UpdateProvider(ctx, provider, config, tx); err != nil {
				if errors.Is(err, configstore.ErrNotFound) {
					return ErrNotFound
				}
				return fmt.Errorf("failed to update provider config in store: %w", err)
			}
			return nil
		})
		if dbErr != nil {
			// Rollback in-memory changes if database transaction failed
			c.Providers[provider] = existingConfig
			return dbErr
		}
	}
	// Release lock before calling client.UpdateProvider to avoid deadlock
	// client.UpdateProvider will call GetConfigForProvider which needs RLock
	c.Mu.Unlock()

	// Update client provider - this may acquire its own locks
	clientErr := c.client.UpdateProvider(provider)

	// Re-acquire lock for cleanup (defer will unlock at function return)
	c.Mu.Lock()

	if clientErr != nil {
		// Rollback in-memory changes if client update failed and the current config is still the one this call applied to
		if reflect.DeepEqual(c.Providers[provider], config) {
			c.Providers[provider] = existingConfig
		}
		// If database was updated, we can't rollback the transaction here
		// but the in-memory state will be consistent
		return fmt.Errorf("failed to update provider: %w", clientErr)
	}

	logger.Info("Updated configuration for provider: %s", provider)
	return nil
}

// AddProviderKey adds a new key to an existing provider configuration.
func (c *Config) AddProviderKey(ctx context.Context, provider schemas.ModelProvider, key schemas.Key) error {
	c.Mu.Lock()
	defer c.Mu.Unlock()

	existingConfig, exists := c.Providers[provider]
	if !exists {
		return ErrNotFound
	}

	if key.ID == "" {
		key.ID = uuid.NewString()
	}

	updatedConfig := existingConfig
	updatedConfig.Keys = append(append([]schemas.Key(nil), existingConfig.Keys...), key)

	skipDBUpdate := false
	if ctx.Value(schemas.BifrostContextKeySkipDBUpdate) != nil {
		if skip, ok := ctx.Value(schemas.BifrostContextKeySkipDBUpdate).(bool); ok {
			skipDBUpdate = skip
		}
	}
	if c.ConfigStore != nil && !skipDBUpdate {
		if err := c.ConfigStore.CreateProviderKey(ctx, provider, key); err != nil {
			if errors.Is(err, configstore.ErrNotFound) {
				return ErrNotFound
			}
			if errors.Is(err, configstore.ErrAlreadyExists) {
				// Wrap rather than discard: parseGormError's message names the
				// constraint that actually fired (key name vs. key ID), which a bare
				// ErrAlreadyExists would otherwise erase from the warn log below.
				return fmt.Errorf("%w: %w", ErrAlreadyExists, err)
			}
			return fmt.Errorf("failed to create provider key in store: %w", err)
		}
		// The vault store callback rewrites the secret into a vault reference
		// during the DB write, but only on the store-side row copy. Re-read so the
		// in-memory key (and API responses) carry FromVault/VaultRef instead of the
		// original plaintext.
		storedKey, err := c.ConfigStore.GetProviderKey(ctx, provider, key.ID)
		if err != nil {
			// The DB write succeeded but we could not re-read the vault-rewritten
			// key. Failing here avoids committing the original plaintext into
			// c.Providers (and serving it via the keys API) on vault deployments.
			logger.Error("failed to re-read stored key %s for provider %s after create: %v", key.ID, provider, err)
			return fmt.Errorf("failed to re-read provider key after create: %w", err)
		}
		if idx := slices.IndexFunc(updatedConfig.Keys, func(k schemas.Key) bool { return k.ID == key.ID }); idx != -1 {
			updatedConfig.Keys[idx] = *storedKey
		}
	}

	c.Providers[provider] = updatedConfig

	c.Mu.Unlock()
	clientErr := c.client.UpdateProvider(provider)
	c.Mu.Lock()

	if clientErr != nil {
		if reflect.DeepEqual(c.Providers[provider], updatedConfig) {
			c.Providers[provider] = existingConfig
		}
		return fmt.Errorf("failed to update provider: %w", clientErr)
	}

	logger.Info("Added key %s to provider: %s", key.ID, provider)
	return nil
}

// UpdateProviderKey updates a single key on an existing provider configuration.
func (c *Config) UpdateProviderKey(ctx context.Context, provider schemas.ModelProvider, keyID string, key schemas.Key) error {
	c.Mu.Lock()
	defer c.Mu.Unlock()

	existingConfig, exists := c.Providers[provider]
	if !exists {
		return ErrNotFound
	}

	index := slices.IndexFunc(existingConfig.Keys, func(existingKey schemas.Key) bool {
		return existingKey.ID == keyID
	})
	if index == -1 {
		return ErrNotFound
	}

	updatedConfig := existingConfig
	updatedConfig.Keys = append([]schemas.Key(nil), existingConfig.Keys...)
	key.ID = keyID
	updatedConfig.Keys[index] = key

	skipDBUpdate := false
	if ctx.Value(schemas.BifrostContextKeySkipDBUpdate) != nil {
		if skip, ok := ctx.Value(schemas.BifrostContextKeySkipDBUpdate).(bool); ok {
			skipDBUpdate = skip
		}
	}
	if c.ConfigStore != nil && !skipDBUpdate {
		if err := c.ConfigStore.UpdateProviderKey(ctx, provider, keyID, key); err != nil {
			if errors.Is(err, configstore.ErrNotFound) {
				return ErrNotFound
			}
			if errors.Is(err, configstore.ErrAlreadyExists) {
				// Wrap rather than discard: parseGormError's message names the
				// constraint that actually fired (key name vs. key ID), which a bare
				// ErrAlreadyExists would otherwise erase from the warn log below.
				return fmt.Errorf("%w: %w", ErrAlreadyExists, err)
			}
			return fmt.Errorf("failed to update provider key in store: %w", err)
		}
		// The vault store callback rewrites the secret into a vault reference
		// during the DB write, but only on the store-side row copy. Re-read so the
		// in-memory key (and API responses) carry FromVault/VaultRef instead of the
		// original plaintext.
		storedKey, err := c.ConfigStore.GetProviderKey(ctx, provider, keyID)
		if err != nil {
			// The DB write succeeded but we could not re-read the vault-rewritten
			// key. Failing here avoids committing the original plaintext into
			// c.Providers (and serving it via the keys API) on vault deployments.
			logger.Error("failed to re-read stored key %s for provider %s after update: %v", keyID, provider, err)
			return fmt.Errorf("failed to re-read provider key after update: %w", err)
		}
		updatedConfig.Keys[index] = *storedKey
	}

	c.Providers[provider] = updatedConfig

	c.Mu.Unlock()
	clientErr := c.client.UpdateProvider(provider)
	c.Mu.Lock()

	if clientErr != nil {
		if reflect.DeepEqual(c.Providers[provider], updatedConfig) {
			c.Providers[provider] = existingConfig
		}
		return fmt.Errorf("failed to update provider: %w", clientErr)
	}

	logger.Info("Updated key %s for provider: %s", keyID, provider)
	return nil
}

// RemoveProviderKey removes a single key from an existing provider configuration.
func (c *Config) RemoveProviderKey(ctx context.Context, provider schemas.ModelProvider, keyID string) error {
	c.Mu.Lock()
	defer c.Mu.Unlock()

	existingConfig, exists := c.Providers[provider]
	if !exists {
		return ErrNotFound
	}

	index := slices.IndexFunc(existingConfig.Keys, func(existingKey schemas.Key) bool {
		return existingKey.ID == keyID
	})
	if index == -1 {
		return ErrNotFound
	}

	updatedConfig := existingConfig
	updatedConfig.Keys = append([]schemas.Key(nil), existingConfig.Keys[:index]...)
	updatedConfig.Keys = append(updatedConfig.Keys, existingConfig.Keys[index+1:]...)

	skipDBUpdate := false
	if ctx.Value(schemas.BifrostContextKeySkipDBUpdate) != nil {
		if skip, ok := ctx.Value(schemas.BifrostContextKeySkipDBUpdate).(bool); ok {
			skipDBUpdate = skip
		}
	}
	if c.ConfigStore != nil && !skipDBUpdate {
		if err := c.ConfigStore.DeleteProviderKey(ctx, provider, keyID); err != nil {
			if errors.Is(err, configstore.ErrNotFound) {
				return ErrNotFound
			}
			return fmt.Errorf("failed to delete provider key from store: %w", err)
		}
	}

	c.Providers[provider] = updatedConfig

	c.Mu.Unlock()
	clientErr := c.client.UpdateProvider(provider)
	c.Mu.Lock()

	if clientErr != nil {
		if reflect.DeepEqual(c.Providers[provider], updatedConfig) {
			c.Providers[provider] = existingConfig
		}
		return fmt.Errorf("failed to update provider: %w", clientErr)
	}

	logger.Info("Removed key %s from provider: %s", keyID, provider)
	return nil
}

// RemoveProvider removes a provider configuration from memory.
func (c *Config) RemoveProvider(ctx context.Context, provider schemas.ModelProvider) error {
	c.Mu.Lock()
	defer c.Mu.Unlock()
	// Delete from DB first to avoid memory/DB inconsistency if DB delete fails
	skipDBUpdate := false
	if ctx.Value(schemas.BifrostContextKeySkipDBUpdate) != nil {
		if skip, ok := ctx.Value(schemas.BifrostContextKeySkipDBUpdate).(bool); ok {
			skipDBUpdate = skip
		}
	}
	if c.ConfigStore != nil && !skipDBUpdate {
		if err := c.ConfigStore.DeleteProvider(ctx, provider); err != nil {
			return fmt.Errorf("failed to delete provider config from store: %w", err)
		}
	}
	if _, exists := c.Providers[provider]; !exists {
		return nil
	}
	delete(c.Providers, provider)
	logger.Info("Removed provider: %s", provider)
	return nil
}

// GetAllKeys returns the redacted keys
func (c *Config) GetAllKeys() ([]configstoreTables.TableKey, error) {
	c.Mu.RLock()
	defer c.Mu.RUnlock()

	keys := make([]configstoreTables.TableKey, 0)
	for providerKey, provider := range c.Providers {
		for _, key := range provider.Keys {
			models := key.Models
			if models == nil {
				models = []string{}
			}
			blacklisted := key.BlacklistedModels
			if blacklisted == nil {
				blacklisted = []string{}
			}
			configStoreKey := configstoreTables.TableKey{
				KeyID:             key.ID,
				Name:              key.Name,
				Value:             *key.Value.Redacted(),
				Models:            models,
				BlacklistedModels: blacklisted,
				Weight:            bifrost.Ptr(key.Weight),
				Provider:          string(providerKey),
				ConfigHash:        key.ConfigHash,
				Enabled:           key.Enabled,
			}
			if key.AzureKeyConfig != nil {
				cfg := *key.AzureKeyConfig // safe copy
				// The endpoint is a hostname, not a credential — surface it in plaintext.
				cfg.Endpoint = *cfg.Endpoint.RedactedIfSecret()
				cfg.ClientID = cfg.ClientID.Redacted()
				cfg.ClientSecret = cfg.ClientSecret.Redacted()
				cfg.TenantID = cfg.TenantID.Redacted()
				configStoreKey.AzureKeyConfig = &cfg
			}
			if key.BedrockKeyConfig != nil {
				cfg := *key.BedrockKeyConfig // safe copy
				cfg.ARN = key.BedrockKeyConfig.ARN.Redacted()
				cfg.AccessKey = *cfg.AccessKey.Redacted()
				cfg.ExternalID = cfg.ExternalID.Redacted()
				// The region is a public identifier, not a credential — surface it in plaintext.
				cfg.Region = cfg.Region.RedactedIfSecret()
				cfg.RoleARN = cfg.RoleARN.Redacted()
				cfg.RoleSessionName = cfg.RoleSessionName.Redacted()
				cfg.SecretKey = *cfg.SecretKey.Redacted()
				cfg.SessionToken = cfg.SessionToken.Redacted()
				configStoreKey.BedrockKeyConfig = &cfg
			}
			if key.BedrockMantleKeyConfig != nil {
				cfg := *key.BedrockMantleKeyConfig // safe copy
				cfg.AccessKey = *cfg.AccessKey.Redacted()
				cfg.SecretKey = *cfg.SecretKey.Redacted()
				cfg.SessionToken = cfg.SessionToken.Redacted()
				// The region is a public identifier, not a credential — surface it in plaintext.
				cfg.Region = cfg.Region.RedactedIfSecret()
				cfg.RoleARN = cfg.RoleARN.Redacted()
				cfg.ExternalID = cfg.ExternalID.Redacted()
				cfg.RoleSessionName = cfg.RoleSessionName.Redacted()
				configStoreKey.BedrockMantleKeyConfig = &cfg
			}
			if key.SageMakerKeyConfig != nil {
				cfg := *key.SageMakerKeyConfig // safe copy
				cfg.AccessKey = *cfg.AccessKey.Redacted()
				cfg.SecretKey = *cfg.SecretKey.Redacted()
				cfg.SessionToken = cfg.SessionToken.Redacted()
				// The region is a public identifier, not a credential — surface it in plaintext.
				cfg.Region = cfg.Region.RedactedIfSecret()
				cfg.RoleARN = cfg.RoleARN.Redacted()
				cfg.ExternalID = cfg.ExternalID.Redacted()
				cfg.RoleSessionName = cfg.RoleSessionName.Redacted()
				cfg.Endpoints = cfg.Endpoints.Redacted()
				configStoreKey.SageMakerKeyConfig = &cfg
			}
			if key.VertexKeyConfig != nil {
				cfg := *key.VertexKeyConfig // safe copy
				cfg.ProjectID = *cfg.ProjectID.Redacted()
				cfg.ProjectNumber = *cfg.ProjectNumber.Redacted()
				// The region is a public identifier, not a credential — surface it in plaintext.
				cfg.Region = *cfg.Region.RedactedIfSecret()
				cfg.AuthCredentials = *cfg.AuthCredentials.Redacted()
				cfg.AWSWorkloadIdentity = cfg.AWSWorkloadIdentity.Redacted()
				configStoreKey.VertexKeyConfig = &cfg
			}
			if key.ReplicateKeyConfig != nil {
				configStoreKey.ReplicateKeyConfig = key.ReplicateKeyConfig
			}
			if key.VLLMKeyConfig != nil {
				cfg := *key.VLLMKeyConfig // safe copy
				// The URL is a service address, not a credential — surface it in plaintext.
				cfg.URL = *cfg.URL.RedactedIfSecret()
				configStoreKey.VLLMKeyConfig = &cfg
			}
			if key.OllamaKeyConfig != nil {
				cfg := *key.OllamaKeyConfig // safe copy
				// The URL is a service address, not a credential — surface it in plaintext.
				cfg.URL = *cfg.URL.RedactedIfSecret()
				configStoreKey.OllamaKeyConfig = &cfg
			}
			if key.SGLKeyConfig != nil {
				cfg := *key.SGLKeyConfig // safe copy
				// The URL is a service address, not a credential — surface it in plaintext.
				cfg.URL = *cfg.URL.RedactedIfSecret()
				configStoreKey.SGLKeyConfig = &cfg
			}

			if key.DatabricksKeyConfig != nil {
				cfg := *key.DatabricksKeyConfig // safe copy
				// The workspace URL is a hostname, not a credential — surface it in plaintext.
				cfg.WorkspaceURL = *cfg.WorkspaceURL.RedactedIfSecret()
				cfg.ClientID = cfg.ClientID.Redacted()
				cfg.ClientSecret = cfg.ClientSecret.Redacted()
				configStoreKey.DatabricksKeyConfig = &cfg
			}
			if key.CloudflareKeyConfig != nil {
				cfg := *key.CloudflareKeyConfig // safe copy
				// The account ID is an identifier, not a credential — surface it in plaintext.
				cfg.AccountID = *cfg.AccountID.RedactedIfSecret()
				configStoreKey.CloudflareKeyConfig = &cfg
			}
			if key.AnthropicKeyConfig != nil {
				// Identifiers readable unless secret-backed; the identity token always masked.
				configStoreKey.AnthropicKeyConfig = key.AnthropicKeyConfig.Redacted()
			}
			if key.OAuthKeyConfig != nil {
				// Token URL readable, credentials and every extra_params value masked.
				configStoreKey.OAuthKeyConfig = key.OAuthKeyConfig.Redacted()
			}
			keys = append(keys, configStoreKey)
		}
	}

	return keys, nil
}

// SetBifrostClient sets the Bifrost client in the store.
// This is used to allow the store to access the Bifrost client.
// This is useful for the MCP handler to access the Bifrost client.
func (c *Config) SetBifrostClient(client *bifrost.Bifrost) {
	c.muMCP.Lock()
	defer c.muMCP.Unlock()

	c.client = client
}

// GetMCPClient gets an MCP client configuration from the configuration.
// This method is called when an MCP client is reconnected via the HTTP API.
//
// Parameters:
//   - id: ID of the client to get
//
// Returns:
//   - *schemas.MCPClientConfig: The MCP client configuration (not redacted)
//   - error: Any retrieval error
func (c *Config) GetMCPClient(id string) (*schemas.MCPClientConfig, error) {
	c.muMCP.RLock()
	defer c.muMCP.RUnlock()

	if c.client == nil {
		return nil, fmt.Errorf("bifrost client not set")
	}

	if c.MCPConfig == nil {
		return nil, fmt.Errorf("no MCP config found")
	}

	for _, clientConfig := range c.MCPConfig.ClientConfigs {
		if clientConfig.ID == id {
			return clientConfig, nil
		}
	}

	return nil, fmt.Errorf("MCP client '%s' not found", id)
}

// AddMCPClient adds a new MCP client to the configuration.
// This method is called when a new MCP client is added via the HTTP API.
//
// The method:
//   - Validates that the MCP client doesn't already exist
//   - Processes environment variables in the MCP client configuration
//   - Stores the processed configuration in memory
func (c *Config) AddMCPClient(ctx context.Context, clientConfig *schemas.MCPClientConfig) error {
	if c.client == nil {
		return fmt.Errorf("bifrost client not set")
	}
	c.muMCP.Lock()
	defer c.muMCP.Unlock()
	if c.MCPConfig == nil {
		c.MCPConfig = &schemas.MCPConfig{}
	}
	// Track new environment variables
	c.MCPConfig.ClientConfigs = append(c.MCPConfig.ClientConfigs, clientConfig)
	// Config with processed env vars
	if err := c.client.AddMCPClient(ctx, clientConfig); err != nil {
		c.MCPConfig.ClientConfigs = c.MCPConfig.ClientConfigs[:len(c.MCPConfig.ClientConfigs)-1]
		// Returned as is: the caller reports it as a failed connect.
		return err
	}
	// Update MCP catalog pricing data for the new client
	if c.MCPCatalog != nil && c.ConfigStore != nil {
		// Get the created client config from store to get tool_pricing
		dbClientConfig, err := c.ConfigStore.GetMCPClientByName(ctx, clientConfig.Name)
		if err != nil {
			logger.Warn("failed to get MCP client config for catalog update: %v", err)
		} else if dbClientConfig != nil {
			for toolName, costPerExecution := range dbClientConfig.ToolPricing {
				c.MCPCatalog.UpdatePricingData(dbClientConfig.Name, toolName, costPerExecution)
			}
			logger.Debug("updated MCP catalog pricing for client: %s (%d tools)", dbClientConfig.Name, len(dbClientConfig.ToolPricing))
		}
	}
	return nil
}

// UpdateMCPClient edits an MCP client configuration.
// This allows for dynamic MCP client management at runtime with proper env var handling.
//
// Parameters:
//   - id: ID of the client to edit
//   - updatedConfig: Updated MCP client configuration
func (c *Config) UpdateMCPClient(ctx context.Context, id string, updatedConfig *schemas.MCPClientConfig) error {
	if c.client == nil {
		return fmt.Errorf("bifrost client not set")
	}
	c.muMCP.Lock()
	defer c.muMCP.Unlock()

	if c.MCPConfig == nil {
		return fmt.Errorf("no MCP config found")
	}
	// Find the existing client config
	var oldConfig *schemas.MCPClientConfig
	var found bool
	var configIndex int
	for i, clientConfig := range c.MCPConfig.ClientConfigs {
		if clientConfig.ID == id {
			oldConfig = clientConfig
			configIndex = i
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("MCP client '%s' not found", id)
	}
	oldDisabled := oldConfig.Disabled
	var sharedConnectErr error
	// Check if client is registered in Bifrost (can be not registered if client initialization failed)
	clientRegistered := false
	if clients, err := c.client.GetMCPClients(); err == nil && len(clients) > 0 {
		for _, client := range clients {
			if client.Config.ID == id {
				clientRegistered = true
				if err := c.client.UpdateMCPClient(id, updatedConfig); err != nil {
					// The runtime saved the update but could not reconnect with it;
					// the caller has stored it too, so this copy takes it as well and
					// the error is returned once it has.
					if !errors.Is(err, mcp.ErrMCPSharedConnectFailedAfterUpdate) {
						return fmt.Errorf("failed to edit MCP client: %w", err)
					}
					// Not "failed to edit": the edit stands, only the dial failed.
					sharedConnectErr = err
				}
				break
			}
		}
	}
	// Update MCP catalog pricing data for the edited client
	if c.MCPCatalog != nil {
		// If the client name has changed, delete all old pricing entries under the old name
		if updatedConfig.Name != oldConfig.Name {
			for toolName := range oldConfig.ToolPricing {
				c.MCPCatalog.DeletePricingData(oldConfig.Name, toolName)
			}
			logger.Debug("deleted old MCP catalog pricing for renamed client: %s -> %s (%d tools)", oldConfig.Name, updatedConfig.Name, len(oldConfig.ToolPricing))
		} else {
			// If name hasn't changed, remove pricing entries that were deleted
			for toolName := range oldConfig.ToolPricing {
				if _, exists := updatedConfig.ToolPricing[toolName]; !exists {
					c.MCPCatalog.DeletePricingData(updatedConfig.Name, toolName)
				}
			}
		}
		// Then, add or update pricing entries from the new config (with new name if changed)
		for toolName, costPerExecution := range updatedConfig.ToolPricing {
			c.MCPCatalog.UpdatePricingData(updatedConfig.Name, toolName, costPerExecution)
		}
		logger.Debug("updated MCP catalog pricing for client: %s (%d tools)", updatedConfig.Name, len(updatedConfig.ToolPricing))
	}
	// Update the in-memory configuration with only the fields that were changed
	// Preserve connection info (connection_type, connection_string, stdio_config) from oldConfig
	// as these are read-only and not sent in the update request
	c.MCPConfig.ClientConfigs[configIndex].Name = updatedConfig.Name
	c.MCPConfig.ClientConfigs[configIndex].Description = updatedConfig.Description
	c.MCPConfig.ClientConfigs[configIndex].IsCodeModeClient = updatedConfig.IsCodeModeClient
	c.MCPConfig.ClientConfigs[configIndex].ServerTypeOnSlug = updatedConfig.ServerTypeOnSlug
	c.MCPConfig.ClientConfigs[configIndex].Headers = updatedConfig.Headers
	c.MCPConfig.ClientConfigs[configIndex].ToolsToExecute = updatedConfig.ToolsToExecute
	c.MCPConfig.ClientConfigs[configIndex].ToolsToAutoExecute = updatedConfig.ToolsToAutoExecute
	c.MCPConfig.ClientConfigs[configIndex].PromptsToExpose = updatedConfig.PromptsToExpose
	c.MCPConfig.ClientConfigs[configIndex].ResourcesToExpose = updatedConfig.ResourcesToExpose
	c.MCPConfig.ClientConfigs[configIndex].AllowedExtraHeaders = updatedConfig.AllowedExtraHeaders
	c.MCPConfig.ClientConfigs[configIndex].ToolPricing = updatedConfig.ToolPricing
	c.MCPConfig.ClientConfigs[configIndex].IsPingAvailable = updatedConfig.IsPingAvailable
	c.MCPConfig.ClientConfigs[configIndex].NeedsSessionStickiness = updatedConfig.NeedsSessionStickiness
	// An update that leaves per_user_discovery unset keeps the stored value,
	// the same rule the store and the runtime apply.
	if updatedConfig.PerUserDiscovery != nil {
		c.MCPConfig.ClientConfigs[configIndex].PerUserDiscovery = updatedConfig.PerUserDiscovery
	}
	c.MCPConfig.ClientConfigs[configIndex].ToolSyncInterval = updatedConfig.ToolSyncInterval
	c.MCPConfig.ClientConfigs[configIndex].MaxProtocolVersion = updatedConfig.MaxProtocolVersion
	c.MCPConfig.ClientConfigs[configIndex].ToolExecutionTimeout = updatedConfig.ToolExecutionTimeout
	c.MCPConfig.ClientConfigs[configIndex].MaxInstructionsLength = updatedConfig.MaxInstructionsLength
	c.MCPConfig.ClientConfigs[configIndex].TLSConfig = updatedConfig.TLSConfig
	c.MCPConfig.ClientConfigs[configIndex].AllowByDefault = updatedConfig.AllowByDefault
	c.MCPConfig.ClientConfigs[configIndex].Disabled = updatedConfig.Disabled
	c.MCPConfig.ClientConfigs[configIndex].PerUserHeaderKeys = updatedConfig.PerUserHeaderKeys
	c.MCPConfig.ClientConfigs[configIndex].TokenExchange = updatedConfig.TokenExchange
	// The public-target restriction can be turned on by an update, never off.
	c.MCPConfig.ClientConfigs[configIndex].RequirePublicTarget = c.MCPConfig.ClientConfigs[configIndex].RequirePublicTarget || updatedConfig.RequirePublicTarget
	// openapi_config is PATCH-style: nil keeps the stored block.
	if updatedConfig.OpenAPIConfig != nil {
		c.MCPConfig.ClientConfigs[configIndex].OpenAPIConfig = updatedConfig.OpenAPIConfig
	}

	// Handle disable/enable lifecycle when the Disabled flag toggles and the client
	// is registered at runtime. We call the core bifrost methods directly (not the
	// Config wrappers) to avoid a redundant DB write — the caller is responsible for
	// persisting the disabled flag to the DB before calling UpdateMCPClient.
	if oldDisabled != updatedConfig.Disabled && clientRegistered {
		if updatedConfig.Disabled {
			if err := c.client.DisableMCPClient(id); err != nil {
				// Rollback the in-memory Disabled flag so the runtime view stays
				// consistent with what the caller can observe.
				c.MCPConfig.ClientConfigs[configIndex].Disabled = oldDisabled
				return fmt.Errorf("failed to disable MCP client: %w", err)
			}
		} else {
			if err := c.client.EnableMCPClient(id); err != nil {
				// A dial failure is not a failed enable: the runtime has the
				// client un-disabled with a checker retrying, so reverting
				// this copy would make it disagree with both the runtime and
				// the caller's persisted row (see ErrMCPEnableConnectFailed).
				// Any other error means the enable itself did not happen, so
				// the revert still applies there.
				if !errors.Is(err, mcp.ErrMCPEnableConnectFailed) {
					c.MCPConfig.ClientConfigs[configIndex].Disabled = oldDisabled
					return fmt.Errorf("failed to enable MCP client: %w", err)
				}
				// Not "failed to enable": the enable stands, only the dial failed.
				return err
			}
		}
	}
	return sharedConnectErr
}

// UpdateMCPClientCredentials updates the auth credentials (headers) for an existing MCP client.
// It delegates the actual reconnection (with the new credentials) to the Bifrost client.
func (c *Config) UpdateMCPClientCredentials(ctx context.Context, id string, newConfig *schemas.MCPClientConfig) error {
	if c.client == nil {
		return fmt.Errorf("bifrost client not set")
	}

	c.muMCP.RLock()
	if c.MCPConfig == nil {
		c.muMCP.RUnlock()
		return fmt.Errorf("in-memory MCPConfig absent; cannot update MCP client connection")
	}
	found := false
	for _, cc := range c.MCPConfig.ClientConfigs {
		if cc == nil {
			continue
		}
		if cc.ID == id {
			found = true
			break
		}
	}
	c.muMCP.RUnlock()
	if !found {
		return fmt.Errorf("MCP client %s not found in in-memory MCP config", id)
	}

	// Attempt the credential swap on the runtime side first.
	// If this fails, nothing in our in-memory config has changed.
	if err := c.client.UpdateMCPClientCredentials(id, newConfig); err != nil {
		return fmt.Errorf("failed to update MCP client credentials: %w", err)
	}

	// Reconnect succeeded — mirror the new credentials into the in-memory config
	// so that subsequent reads of MCPConfig reflect the live state.
	c.muMCP.Lock()
	defer c.muMCP.Unlock()
	if c.MCPConfig != nil {
		found := false
		for _, cc := range c.MCPConfig.ClientConfigs {
			if cc == nil {
				continue
			}
			if cc.ID == id {
				found = true
				if newConfig.Headers != nil {
					cc.Headers = maps.Clone(newConfig.Headers)
				}
				if newConfig.OauthConfigID != nil {
					cc.OauthConfigID = newConfig.OauthConfigID
				}
				break
			}
		}
		if !found {
			return fmt.Errorf("MCP client %s not found in in-memory config after successful reconnect", id)
		}
	}
	return nil
}

// RemoveMCPClient removes an MCP client from the configuration.
// This method is called when an MCP client is removed via the HTTP API.
//
// The method:
//   - Validates that the MCP client exists
//   - Removes the MCP client from the configuration
//   - Removes the MCP client from the Bifrost client
func (c *Config) RemoveMCPClient(ctx context.Context, id string) error {
	if c.client == nil {
		return fmt.Errorf("bifrost client not set")
	}
	c.muMCP.Lock()
	defer c.muMCP.Unlock()
	if c.MCPConfig == nil {
		return fmt.Errorf("no MCP config found")
	}
	// Check if client is registered in Bifrost (can be not registered if client initialization failed)
	if clients, err := c.client.GetMCPClients(); err == nil && len(clients) > 0 {
		for _, client := range clients {
			if client.Config.ID == id {
				if err := c.client.RemoveMCPClient(id); err != nil {
					return fmt.Errorf("failed to remove MCP client: %w", err)
				}
				break
			}
		}
	}
	// Find and remove client from in-memory config, and its prices from the
	// catalog: the catalog is keyed by client name, so prices left there would
	// apply to the next client registered under the same name.
	for i, clientConfig := range c.MCPConfig.ClientConfigs {
		if clientConfig.ID == id {
			if c.MCPCatalog != nil {
				for toolName := range clientConfig.ToolPricing {
					c.MCPCatalog.DeletePricingData(clientConfig.Name, toolName)
				}
			}
			c.MCPConfig.ClientConfigs = append(c.MCPConfig.ClientConfigs[:i], c.MCPConfig.ClientConfigs[i+1:]...)
			break
		}
	}
	return nil
}

// DisableMCPClient persists disabled=true to the DB and shuts down the client's
// connection, health monitor, and tool syncer at runtime.
func (c *Config) DisableMCPClient(ctx context.Context, id string) error {
	if c.client == nil {
		return fmt.Errorf("bifrost client not set")
	}

	if c.ConfigStore == nil {
		return fmt.Errorf("config store not set")
	}

	dbClient, err := c.ConfigStore.GetMCPClientByID(ctx, id)
	if err != nil {
		return fmt.Errorf("MCP client '%s' not found: %w", id, err)
	}
	if err := c.client.DisableMCPClient(id); err != nil {
		return fmt.Errorf("failed to disable MCP client: %w", err)
	}

	dbClient.Disabled = true
	if err := c.ConfigStore.UpdateMCPClientConfig(ctx, id, dbClient); err != nil {
		_ = c.client.EnableMCPClient(id) // rollback
		return fmt.Errorf("failed to persist disabled state: %w", err)
	}

	c.muMCP.Lock()
	defer c.muMCP.Unlock()
	if c.MCPConfig != nil {
		for _, cc := range c.MCPConfig.ClientConfigs {
			if cc.ID == id {
				cc.Disabled = true
				break
			}
		}
	}
	return nil
}

// EnableMCPClient persists disabled=false to the DB and reconnects the client
// at runtime, restarting its health monitor and tool syncer.
func (c *Config) EnableMCPClient(ctx context.Context, id string) error {
	if c.client == nil {
		return fmt.Errorf("bifrost client not set")
	}
	if c.ConfigStore == nil {
		return fmt.Errorf("config store not set")
	}

	dbClient, err := c.ConfigStore.GetMCPClientByID(ctx, id)
	if err != nil {
		return fmt.Errorf("MCP client '%s' not found: %w", id, err)
	}
	dbClient.Disabled = false
	if err := c.ConfigStore.UpdateMCPClientConfig(ctx, id, dbClient); err != nil {
		return fmt.Errorf("failed to persist enabled state: %w", err)
	}

	c.muMCP.Lock()
	if c.MCPConfig != nil {
		for _, cc := range c.MCPConfig.ClientConfigs {
			if cc.ID == id {
				cc.Disabled = false
				break
			}
		}
	}
	c.muMCP.Unlock()

	return c.client.EnableMCPClient(id)
}

// RedactMCPClientConfig creates a redacted copy of a MCPClientConfig configuration.
// Credentials — headers, OAuth client secrets and the TLS CA cert — are redacted
// for safe external exposure.
func (c *Config) RedactMCPClientConfig(config *schemas.MCPClientConfig) *schemas.MCPClientConfig {
	// Create an actual copy of the struct (not just a pointer copy)
	// This prevents modifying the original config when redacting
	configCopy := *config

	// The connection string is a server address, not a credential — surface it
	// in plaintext so operators can see which host a client points at. Anything
	// secret about the connection lives in Headers or the OAuth block below,
	// which stay redacted.
	if config.ConnectionString != nil {
		configCopy.ConnectionString = config.ConnectionString.RedactedIfSecret()
	}

	// Redact Header values if present
	if config.Headers != nil {
		configCopy.Headers = make(map[string]schemas.SecretVar, len(config.Headers))
		for header, value := range config.Headers {
			configCopy.Headers[header] = *value.Redacted()
		}
	}

	// Redact OAuth client credentials
	if config.OauthClientID != nil {
		configCopy.OauthClientID = config.OauthClientID.Redacted()
	}
	if config.OauthClientSecret != nil {
		configCopy.OauthClientSecret = config.OauthClientSecret.Redacted()
	}

	// Redact the token-exchange application credentials. Copy the struct
	// first — configCopy shares the pointer with the live config, and
	// Redacted() returns a fresh SecretVar so the live block is never
	// mutated.
	if config.TokenExchange != nil {
		exchangeCopy := *config.TokenExchange
		exchangeCopy.ClientID = exchangeCopy.ClientID.Redacted()
		exchangeCopy.ClientSecret = exchangeCopy.ClientSecret.Redacted()
		exchangeCopy.ResourceClientID = exchangeCopy.ResourceClientID.Redacted()
		exchangeCopy.ResourceClientSecret = exchangeCopy.ResourceClientSecret.Redacted()
		exchangeCopy.ResourcePrivateKey = exchangeCopy.ResourcePrivateKey.Redacted()
		configCopy.TokenExchange = &exchangeCopy
	}
	configCopy.ClientCredentials = config.ClientCredentials.Redacted()
	configCopy.AWSSigV4 = config.AWSSigV4.Redacted()

	// Redact credentials inside the inline `oauth_config` bootstrap block.
	// Copy the struct first — configCopy shares the pointer with the live
	// config, and Redacted() returns a fresh SecretVar so the live stash is
	// never mutated.
	if config.PendingOAuthConfig != nil {
		pendingCopy := *config.PendingOAuthConfig
		pendingCopy.ClientID = pendingCopy.ClientID.Redacted()
		pendingCopy.ClientSecret = pendingCopy.ClientSecret.Redacted()
		configCopy.PendingOAuthConfig = &pendingCopy
	}

	// Redact TLS CA cert PEM if present
	if config.TLSConfig != nil {
		tlsCopy := *config.TLSConfig
		if config.TLSConfig.CACertPEM != nil {
			tlsCopy.CACertPEM = config.TLSConfig.CACertPEM.Redacted()
		}
		configCopy.TLSConfig = &tlsCopy
	}

	// openapi_config: the upstream credentials are masked and the spec
	// document is dropped from reads (it is large, and GET
	// /api/mcp/client/{id}/openapi-spec serves it on demand); the
	// server-computed metadata describing the spec is kept.
	if config.OpenAPIConfig != nil {
		openAPICopy := *config.OpenAPIConfig
		openAPICopy.Spec = ""
		if config.OpenAPIConfig.SpecURL != nil {
			masked := RedactURLCredentials(*config.OpenAPIConfig.SpecURL)
			openAPICopy.SpecURL = &masked
		}
		if config.OpenAPIConfig.BaseURL != nil {
			masked := RedactURLCredentials(*config.OpenAPIConfig.BaseURL)
			openAPICopy.BaseURL = &masked
		}
		if len(config.OpenAPIConfig.SecurityCredentials) > 0 {
			openAPICopy.SecurityCredentials = make(map[string]schemas.MCPOpenAPICredential, len(config.OpenAPIConfig.SecurityCredentials))
			for name, cred := range config.OpenAPIConfig.SecurityCredentials {
				openAPICopy.SecurityCredentials[name] = schemas.MCPOpenAPICredential{
					Value:    cred.Value.Redacted(),
					Username: cred.Username.Redacted(),
					Password: cred.Password.Redacted(),
				}
			}
		}
		configCopy.OpenAPIConfig = &openAPICopy
	}

	return &configCopy
}

// GetOAuth2SigningKey returns the OAuth2 signing key, loading it from the
// config store on first use and caching it for the process lifetime. The key is
// immutable once created (see the oauth2SigningKey field), so a process-lifetime
// cache is safe and lets the JWKS, token-issuance, and JWT-verify paths share a
// single load — skipping a DB read + private-key decrypt per request. Returns an
// error when no config store is wired.
func (c *Config) GetOAuth2SigningKey(ctx context.Context) (*configstoreTables.OAuth2SigningKey, error) {
	if k := c.oauth2SigningKey.Load(); k != nil {
		return k, nil
	}
	if c.ConfigStore == nil {
		return nil, fmt.Errorf("config store unavailable")
	}
	k, err := c.ConfigStore.GetOAuth2SigningKey(ctx)
	if err != nil {
		return nil, err
	}
	c.oauth2SigningKey.Store(k)
	return k, nil
}

// Webhook endpoint config is served from memory on the submit path and by the
// delivery worker, so neither performs a database read. Handlers keep it in
// lockstep with every database write.

// WebhookEndpointByID returns the endpoint for id, or false when it does not
// exist. Callers must treat the returned endpoint as read-only.
func (c *Config) WebhookEndpointByID(id string) (*configstoreTables.TableWebhookEndpoint, bool) {
	c.muWebhooks.RLock()
	defer c.muWebhooks.RUnlock()
	endpoint, ok := c.webhookEndpoints[id]
	return endpoint, ok
}

// WebhookEndpointByName returns the endpoint with the given unique name, or
// false when it does not exist. Callers must treat the returned endpoint as
// read-only.
func (c *Config) WebhookEndpointByName(name string) (*configstoreTables.TableWebhookEndpoint, bool) {
	c.muWebhooks.RLock()
	defer c.muWebhooks.RUnlock()
	id, ok := c.webhookEndpointsByName[name]
	if !ok {
		return nil, false
	}
	endpoint, ok := c.webhookEndpoints[id]
	return endpoint, ok
}

// SetWebhookEndpoint upserts an endpoint in the in-memory store, replacing
// any previous entry with the same ID (including a stale name-index entry
// after a rename). Called by handlers right after a successful database
// write, and by the config load.
func (c *Config) SetWebhookEndpoint(endpoint *configstoreTables.TableWebhookEndpoint) {
	if endpoint == nil || endpoint.ID == "" {
		return
	}
	copied := *endpoint
	c.muWebhooks.Lock()
	defer c.muWebhooks.Unlock()
	if c.webhookEndpoints == nil {
		c.webhookEndpoints = make(map[string]*configstoreTables.TableWebhookEndpoint)
		c.webhookEndpointsByName = make(map[string]string)
	}
	if previous, ok := c.webhookEndpoints[copied.ID]; ok && previous.Name != copied.Name {
		delete(c.webhookEndpointsByName, previous.Name)
	}
	c.webhookEndpoints[copied.ID] = &copied
	c.webhookEndpointsByName[copied.Name] = copied.ID
}

// RemoveWebhookEndpoint deletes an endpoint from the in-memory store. Called
// by handlers right after a successful database delete.
func (c *Config) RemoveWebhookEndpoint(id string) {
	c.muWebhooks.Lock()
	defer c.muWebhooks.Unlock()
	endpoint, ok := c.webhookEndpoints[id]
	if !ok {
		return
	}
	delete(c.webhookEndpointsByName, endpoint.Name)
	delete(c.webhookEndpoints, id)
}

// replaceWebhookEndpoints swaps the whole in-memory store for the given rows.
func (c *Config) replaceWebhookEndpoints(endpoints []configstoreTables.TableWebhookEndpoint) {
	byID := make(map[string]*configstoreTables.TableWebhookEndpoint, len(endpoints))
	byName := make(map[string]string, len(endpoints))
	for i := range endpoints {
		endpoint := endpoints[i]
		byID[endpoint.ID] = &endpoint
		byName[endpoint.Name] = endpoint.ID
	}
	c.muWebhooks.Lock()
	defer c.muWebhooks.Unlock()
	c.webhookEndpoints = byID
	c.webhookEndpointsByName = byName
}

// autoDetectProviders automatically detects common environment variables and sets up providers
// when no configuration file exists. This enables zero-config startup when users have set
// standard environment variables like OPENAI_API_KEY, ANTHROPIC_API_KEY, etc.
//
// Supported environment variables:
//   - OpenAI: OPENAI_API_KEY, OPENAI_KEY
//   - Anthropic: ANTHROPIC_API_KEY, ANTHROPIC_KEY
//   - Mistral: MISTRAL_API_KEY, MISTRAL_KEY
//
// For each detected provider, it creates a default configuration with:
//   - The detected API key with weight 1.0
//   - Empty models list (provider will use default models)
//   - Default concurrency and buffer size settings
func (c *Config) autoDetectProviders(ctx context.Context) {
	// Define common environment variable patterns for each provider
	providerEnvVars := map[schemas.ModelProvider][]string{
		schemas.OpenAI:    {"OPENAI_API_KEY", "OPENAI_KEY"},
		schemas.Anthropic: {"ANTHROPIC_API_KEY", "ANTHROPIC_KEY"},
		schemas.Mistral:   {"MISTRAL_API_KEY", "MISTRAL_KEY"},
	}

	detectedCount := 0

	for provider, envVars := range providerEnvVars {
		for _, envVar := range envVars {
			if os.Getenv(envVar) != "" {
				// Generate a unique ID for the auto-detected key
				keyID := uuid.NewString()
				// Create default provider configuration
				providerConfig := configstore.ProviderConfig{
					Keys: []schemas.Key{
						{
							ID:     keyID,
							Name:   fmt.Sprintf("%s_auto_detected", envVar),
							Value:  *schemas.NewSecretVar("env." + envVar),
							Models: schemas.WhiteList{"*"},
							Weight: 1.0,
						},
					},
					ConcurrencyAndBufferSize: &schemas.DefaultConcurrencyAndBufferSize,
				}
				// Add to providers map
				c.Providers[provider] = providerConfig
				logger.Info("auto-detected %s provider from environment variable %s", provider, envVar)
				detectedCount++
				break // Only use the first found env var for each provider
			}
		}
	}
	if detectedCount > 0 {
		logger.Info("auto-configured %d provider(s) from environment variables", detectedCount)
		if c.ConfigStore != nil {
			if err := c.ConfigStore.UpdateProvidersConfig(ctx, c.Providers); err != nil {
				logger.Error("failed to update providers in store: %v", err)
			}
		}
	}
}

// GetVectorStoreConfigRedacted retrieves the vector store configuration with password redacted for safe external exposure
func (c *Config) GetVectorStoreConfigRedacted(ctx context.Context) (*vectorstore.Config, error) {
	var err error
	var vectorStoreConfig *vectorstore.Config
	if c.ConfigStore != nil {
		vectorStoreConfig, err = c.ConfigStore.GetVectorStoreConfig(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get vector store config: %w", err)
		}
	}
	if vectorStoreConfig == nil {
		return nil, nil
	}
	if vectorStoreConfig.Type == vectorstore.VectorStoreTypeWeaviate {
		weaviateConfig, ok := vectorStoreConfig.Config.(*vectorstore.WeaviateConfig)
		if !ok {
			return nil, fmt.Errorf("failed to cast vector store config to weaviate config")
		}
		// Create a copy to avoid modifying the original
		redactedWeaviateConfig := *weaviateConfig
		// Redact password if it exists
		if redactedWeaviateConfig.APIKey != nil {
			redactedWeaviateConfig.APIKey = redactedWeaviateConfig.APIKey.Redacted()
		}
		redactedVectorStoreConfig := *vectorStoreConfig
		redactedVectorStoreConfig.Config = &redactedWeaviateConfig
		return &redactedVectorStoreConfig, nil
	}
	return nil, nil
}

// ValidateCustomProvider validates the custom provider configuration
func ValidateCustomProvider(config configstore.ProviderConfig, provider schemas.ModelProvider) error {
	if config.CustomProviderConfig == nil {
		return nil
	}

	if bifrost.IsStandardProvider(provider) {
		return fmt.Errorf("custom provider validation failed: cannot be created on standard providers: %s", provider)
	}

	cpc := config.CustomProviderConfig

	// Validate base provider type
	if cpc.BaseProviderType == "" {
		return fmt.Errorf("custom provider validation failed: base_provider_type is required")
	}

	// Check if base provider is a supported base provider
	if !bifrost.IsSupportedBaseProvider(cpc.BaseProviderType) {
		return fmt.Errorf("custom provider validation failed: unsupported base_provider_type: %s", cpc.BaseProviderType)
	}

	// Reject Bedrock providers with IsKeyLess=true
	if cpc.BaseProviderType == schemas.Bedrock && cpc.IsKeyLess {
		return fmt.Errorf("custom provider validation failed: Bedrock providers cannot be keyless (is_key_less=true)")
	}

	return nil
}

// PromptCacheTTLExtended is the only explicit prompt-cache TTL the gateway accepts.
// It mirrors the enum on prompt_cache.ttl in config.schema.json.
const PromptCacheTTLExtended = "1h"

// promptCacheInjectionRoles mirrors the role enum on cache_control_injection_point in
// config.schema.json. TestValidatePromptCachePointEnumsMatchConfigSchema keeps the two
// in step.
var promptCacheInjectionRoles = []string{"system", "developer", "user", "assistant"}

// ValidatePromptCache validates the prompt-cache configuration arriving over the
// management API.
//
// The config-file path is checked against config.schema.json, which declares
// prompt_cache.ttl as an enum. The API path had no equivalent check, so the same field
// carried two different contracts depending on which door it came through: a TTL the
// file would reject was stored and then forwarded verbatim as cache_control.ttl,
// surfacing as a provider 400 at request time rather than a rejected config write.
// TestValidatePromptCacheMatchesConfigSchemaEnum keeps the two doors in sync.
//
// Omitting ttl (nil) is how a caller asks for the provider default. An explicit empty
// string is not the same request and is rejected rather than silently treated as one.
func ValidatePromptCache(cfg *schemas.PromptCacheConfig) error {
	if cfg == nil {
		return nil
	}
	if cfg.TTL != nil && *cfg.TTL != PromptCacheTTLExtended {
		return fmt.Errorf("prompt cache validation failed: unsupported ttl %q (supported: %q, or omit ttl for the provider default)", *cfg.TTL, PromptCacheTTLExtended)
	}
	for i, point := range cfg.InjectionPoints {
		// Location is optional in the schema, so only a value that is present and
		// outside the enum is a violation.
		if point.Location != "" && point.Location != schemas.CacheControlInjectionLocationMessage {
			return fmt.Errorf("prompt cache validation failed: injection point %d has unsupported location %q (supported: %q)",
				i, point.Location, schemas.CacheControlInjectionLocationMessage)
		}
		if point.Role != nil && !slices.Contains(promptCacheInjectionRoles, *point.Role) {
			return fmt.Errorf("prompt cache validation failed: injection point %d has unsupported role %q (supported: %s)",
				i, *point.Role, strings.Join(promptCacheInjectionRoles, ", "))
		}
	}
	// Deliberately unchecked: the count of injection points, since config.schema.json
	// declares no maxItems and the injector clamps emitted markers at four on its own;
	// and a point carrying neither role nor index, which matchMessageIndices documents
	// as matching nothing on purpose rather than as a misconfiguration to reject.
	return nil
}

// injectedToolNamePattern is the tool name every supported provider accepts for a
// function: OpenAI, Anthropic and Gemini all allow letters, digits, _ and -, up to 64.
var injectedToolNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// injectedToolFields are the keys one injected_tools entry may carry.
var injectedToolFields = map[string]struct{}{"name": {}, "mcp_client_name": {}, "tool_name": {}}

// ValidateInjectedTools validates the injected_tools list arriving over the management
// API. mcpClientNames is the configured MCP clients keyed by ID (GetMCPClientNames).
//
// Names must be unique: the name is what the model calls, and also what decides which
// client tool an entry replaces, so two entries with one name would be ambiguous. The
// same MCP tool twice would offer the model one tool under two names.
//
// The referenced client must exist now. At request time a missing client fails open,
// so a typo here would otherwise leave the provider serving requests without the tool
// the operator configured and with no error anywhere. The tool itself is not checked:
// a client's tool list is only known once it connects, and that is a runtime concern.
func ValidateInjectedTools(tools []schemas.InjectedTool, mcpClientNames map[string]string) error {
	names := make(map[string]struct{}, len(tools))
	refs := make(map[schemas.InjectedTool]struct{}, len(tools))
	for i, tool := range tools {
		if !injectedToolNamePattern.MatchString(tool.Name) {
			return fmt.Errorf("injected tools validation failed: injected_tools[%d].name %q must be 1-64 letters, digits, _ or -", i, tool.Name)
		}
		if strings.TrimSpace(tool.MCPClientName) == "" {
			return fmt.Errorf("injected tools validation failed: injected_tools[%d] (%s): mcp_client_name is required", i, tool.Name)
		}
		if strings.TrimSpace(tool.ToolName) == "" {
			return fmt.Errorf("injected tools validation failed: injected_tools[%d] (%s): tool_name is required", i, tool.Name)
		}
		if _, dup := names[tool.Name]; dup {
			return fmt.Errorf("injected tools validation failed: injected_tools[%d]: name %q is used more than once", i, tool.Name)
		}
		names[tool.Name] = struct{}{}
		ref := schemas.InjectedTool{MCPClientName: tool.MCPClientName, ToolName: tool.ToolName}
		if _, dup := refs[ref]; dup {
			return fmt.Errorf("injected tools validation failed: injected_tools[%d] (%s): MCP tool %s/%s is injected more than once", i, tool.Name, tool.MCPClientName, tool.ToolName)
		}
		refs[ref] = struct{}{}
	}
	known := make(map[string]struct{}, len(mcpClientNames))
	for _, name := range mcpClientNames {
		known[name] = struct{}{}
	}
	for i, tool := range tools {
		if _, ok := known[tool.MCPClientName]; !ok {
			return fmt.Errorf("injected tools validation failed: injected_tools[%d] (%s) references unknown MCP client %q", i, tool.Name, tool.MCPClientName)
		}
	}
	return nil
}

// ValidateInjectedToolsBody checks the raw injected_tools list of a provider write body
// against config.schema.json. It runs on the raw bytes because typed decoding keeps only
// the known fields: a misspelled field, a null entry or the old object shape would be
// dropped or zeroed silently, and the write would succeed with a config the schema
// rejects. A null or absent list is fine.
//
// It decodes with sonic, like the handler, so a repeated key resolves the same way here
// as in the stored config: the last one wins. A first-match reader such as gjson would
// check a valid first list and let the handler store a later invalid one. Bodies that
// fail to decode are left to the handler, which rejects them itself.
func ValidateInjectedToolsBody(body []byte) error {
	var payload struct {
		InjectedTools json.RawMessage `json:"injected_tools"`
	}
	if sonic.Unmarshal(body, &payload) != nil || len(payload.InjectedTools) == 0 || string(payload.InjectedTools) == "null" {
		return nil
	}
	var entries []json.RawMessage
	if sonic.Unmarshal(payload.InjectedTools, &entries) != nil {
		return fmt.Errorf("injected tools validation failed: injected_tools must be an array")
	}
	for i, entry := range entries {
		var fields map[string]json.RawMessage
		if string(entry) == "null" || sonic.Unmarshal(entry, &fields) != nil {
			return fmt.Errorf("injected tools validation failed: injected_tools[%d] must be an object", i)
		}
		for _, field := range slices.Sorted(maps.Keys(fields)) {
			if _, ok := injectedToolFields[field]; !ok {
				return fmt.Errorf("injected tools validation failed: injected_tools[%d] has unknown field %q", i, field)
			}
		}
	}
	return nil
}

// ValidatePassthroughBody checks the raw passthrough block of a provider write body. Typed
// decoding drops unknown fields, and a dropped allowed_routes (a typo, a rule placed one
// level up) decodes to an empty list, which forwards no routes at all. The block must
// therefore name allowed_routes explicitly; [] is how a write turns passthrough off.
// A null or absent block is fine. Bodies that fail to decode are left to the handler.
func ValidatePassthroughBody(body []byte) error {
	var payload struct {
		Passthrough json.RawMessage `json:"passthrough"`
	}
	if sonic.Unmarshal(body, &payload) != nil || len(payload.Passthrough) == 0 || string(payload.Passthrough) == "null" {
		return nil
	}
	var fields map[string]json.RawMessage
	if sonic.Unmarshal(payload.Passthrough, &fields) != nil {
		return fmt.Errorf("passthrough must be an object")
	}
	for _, field := range slices.Sorted(maps.Keys(fields)) {
		if field != "allowed_routes" {
			return fmt.Errorf("passthrough has unknown field %q", field)
		}
	}
	routes, ok := fields["allowed_routes"]
	if !ok || string(routes) == "null" {
		return fmt.Errorf("passthrough.allowed_routes is required; use [] to forward no routes")
	}
	var rules []json.RawMessage
	if sonic.Unmarshal(routes, &rules) != nil {
		return fmt.Errorf("passthrough.allowed_routes must be an array")
	}
	for i, rule := range rules {
		var ruleFields map[string]json.RawMessage
		if string(rule) == "null" || sonic.Unmarshal(rule, &ruleFields) != nil {
			return fmt.Errorf("passthrough.allowed_routes[%d] must be an object", i)
		}
		for _, field := range slices.Sorted(maps.Keys(ruleFields)) {
			switch field {
			case "methods", "path":
			default:
				return fmt.Errorf("passthrough.allowed_routes[%d] has unknown field %q", i, field)
			}
		}
	}
	return nil
}

// unresolvedInjectedTools lists providers whose injected_tools fail validation, most
// often by naming an MCP client that is not configured. config.json is checked only
// against the schema, which cannot know the client list or enforce unique names, so
// LoadConfig reports these as boot warnings. They are warnings, not errors: a client
// can be added later through the API, an unresolved tool fails open at request time,
// and a repeated name keeps its first entry.
func unresolvedInjectedTools(providers map[schemas.ModelProvider]configstore.ProviderConfig, mcpClientNames map[string]string) []string {
	var problems []string
	for provider, config := range providers {
		if err := ValidateInjectedTools(config.InjectedTools, mcpClientNames); err != nil {
			problems = append(problems, fmt.Sprintf("provider %s: %v", provider, err))
		}
	}
	sort.Strings(problems)
	return problems
}

// ValidateCustomProviderUpdate validates that immutable fields in CustomProviderConfig are not changed during updates
func ValidateCustomProviderUpdate(newConfig, existingConfig configstore.ProviderConfig, provider schemas.ModelProvider) error {
	// If neither config has CustomProviderConfig, no validation needed
	if newConfig.CustomProviderConfig == nil && existingConfig.CustomProviderConfig == nil {
		return nil
	}

	// If new config doesn't have CustomProviderConfig but existing does, return an error,
	// unless the name has since become a standard provider: dropping the custom config then
	// converts it into that provider in place, keeping its keys and governance records.
	if newConfig.CustomProviderConfig == nil {
		if bifrost.IsStandardProvider(provider) {
			return nil
		}
		return fmt.Errorf("custom_provider_config cannot be removed after creation for provider %s", provider)
	}

	// If existing config doesn't have CustomProviderConfig but new one does, that's fine (adding it)
	if existingConfig.CustomProviderConfig == nil {
		return ValidateCustomProvider(newConfig, provider)
	}

	// Both configs have CustomProviderConfig, validate immutable fields
	newCPC := newConfig.CustomProviderConfig
	existingCPC := existingConfig.CustomProviderConfig

	// CustomProviderKey is internally set and immutable, no validation needed

	// Check if BaseProviderType is being changed
	if newCPC.BaseProviderType != existingCPC.BaseProviderType {
		return fmt.Errorf("provider %s: base_provider_type cannot be changed from %s to %s after creation",
			provider, existingCPC.BaseProviderType, newCPC.BaseProviderType)
	}

	// Validate the new config (this will catch Bedrock+IsKeyLess configurations)
	if err := ValidateCustomProvider(newConfig, provider); err != nil {
		return err
	}

	return nil
}

func (c *Config) ValidateSemanticCacheConfig(config *schemas.PluginConfig) error {
	if config.Name != semanticcache.PluginName {
		return nil
	}

	// Check if config.Config exists
	if config.Config == nil {
		return fmt.Errorf("semantic_cache plugin config is nil")
	}

	// Type assert config.Config to map[string]interface{}
	configMap, ok := config.Config.(map[string]interface{})
	if !ok {
		return fmt.Errorf("semantic_cache plugin config must be a map, got %T", config.Config)
	}

	// Decode through the plugin's own config type first, so a value the plugin would refuse when
	// it loads (a TTL that does not parse, a field of the wrong type) is refused here instead.
	raw, err := json.Marshal(configMap)
	if err != nil {
		return fmt.Errorf("semantic_cache plugin config is not valid JSON: %w", err)
	}
	var parsed semanticcache.Config
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return fmt.Errorf("semantic_cache plugin config is invalid: %w", err)
	}

	dimension, hasDimension, err := semanticCacheConfigDimension(configMap)
	if err != nil {
		return err
	}

	// Check if provider key exists and is a string. A null field is the same as an absent one: a
	// plugin update merges its config over the stored one, so null is how a field is cleared.
	providerVal, exists := configMap["provider"]
	if !exists || providerVal == nil {
		if hasDimension && dimension == 1 {
			delete(configMap, "keys")
			delete(configMap, "embedding_model")
			return nil
		}
		return fmt.Errorf("semantic_cache plugin requires 'provider' for semantic mode (dimension > 1). For direct-only mode, set dimension: 1 and omit provider")
	}

	provider, ok := providerVal.(string)
	if !ok {
		return fmt.Errorf("semantic_cache plugin 'provider' field must be a string, got %T", providerVal)
	}
	provider = strings.TrimSpace(provider)
	configMap["provider"] = provider

	if provider == "" {
		if hasDimension && dimension == 1 {
			delete(configMap, "provider")
			delete(configMap, "keys")
			delete(configMap, "embedding_model")
			return nil
		}
		return fmt.Errorf("semantic_cache plugin requires a non-empty 'provider' for semantic mode (dimension > 1). For direct-only mode, set dimension: 1 and omit provider")
	}
	if !hasDimension {
		return fmt.Errorf("semantic_cache plugin requires 'dimension' for provider-backed semantic mode. For direct-only mode, set dimension: 1 and omit provider")
	}
	if dimension <= 1 {
		return fmt.Errorf("semantic_cache plugin requires 'dimension' > 1 when 'provider' is set. Use dimension: 1 only for direct-only mode without a provider")
	}

	embeddingModelVal, exists := configMap["embedding_model"]
	if !exists || embeddingModelVal == nil {
		return fmt.Errorf("semantic_cache plugin requires 'embedding_model' when 'provider' is set")
	}
	embeddingModel, ok := embeddingModelVal.(string)
	if !ok {
		return fmt.Errorf("semantic_cache plugin 'embedding_model' field must be a string, got %T", embeddingModelVal)
	}
	embeddingModel = strings.TrimSpace(embeddingModel)
	if embeddingModel == "" {
		return fmt.Errorf("semantic_cache plugin requires a non-empty 'embedding_model' when 'provider' is set")
	}
	configMap["embedding_model"] = embeddingModel

	// Validate that the provider is configured in the global client (keys are inherited automatically).
	if _, err := c.GetProviderConfigRaw(schemas.ModelProvider(provider)); err != nil {
		return fmt.Errorf("failed to get provider config for %s: %w", provider, err)
	}

	return nil
}

func semanticCacheConfigDimension(configMap map[string]interface{}) (int, bool, error) {
	dimensionVal, exists := configMap["dimension"]
	if !exists || dimensionVal == nil {
		return 0, false, nil
	}

	switch v := dimensionVal.(type) {
	case int:
		if v < 1 {
			return 0, false, fmt.Errorf("semantic_cache plugin 'dimension' must be >= 1, got %d", v)
		}
		return v, true, nil
	case int32:
		if v < 1 {
			return 0, false, fmt.Errorf("semantic_cache plugin 'dimension' must be >= 1, got %d", v)
		}
		return int(v), true, nil
	case int64:
		if v < 1 {
			return 0, false, fmt.Errorf("semantic_cache plugin 'dimension' must be >= 1, got %d", v)
		}
		return int(v), true, nil
	case float64:
		if v != math.Trunc(v) {
			return 0, false, fmt.Errorf("semantic_cache plugin 'dimension' field must be an integer, got %v", v)
		}
		if v < 1 {
			return 0, false, fmt.Errorf("semantic_cache plugin 'dimension' must be >= 1, got %v", v)
		}
		return int(v), true, nil
	case json.Number:
		parsed, err := v.Int64()
		if err != nil {
			return 0, false, fmt.Errorf("semantic_cache plugin 'dimension' field must be an integer, got %q", v)
		}
		if parsed < 1 {
			return 0, false, fmt.Errorf("semantic_cache plugin 'dimension' must be >= 1, got %d", parsed)
		}
		return int(parsed), true, nil
	default:
		return 0, false, fmt.Errorf("semantic_cache plugin 'dimension' field must be numeric, got %T", dimensionVal)
	}
}

func DeepCopy[T any](in T) (T, error) {
	var out T
	b, err := sonic.Marshal(in)
	if err != nil {
		return out, err
	}
	err = sonic.Unmarshal(b, &out)
	return out, err
}

// governedConfigEntities is what a reconcile may not write over: the teams and customers an access
// profile governs, and the rate-limit rows they link.
//
// An entity governed by a profile answers to the profile's money, and config.json declaring limits for
// it is a stale file rather than the desired state - the boot-time report asks the operator to clear
// one or the other. Until they do, none of the file's limits are applied to it: not the budgets, not
// the rate limit, and not the links to either.
type governedConfigEntities struct {
	customers           map[string]bool
	teams               map[string]bool
	rateLimitOfCustomer map[string]*string
	rateLimitOfTeam     map[string]*string
	// rateLimits are the rows those entities link. A rate limit is declared once in config.json and
	// referenced by id, so this is what tells a row belonging to a governed entity from any other.
	rateLimits map[string]bool
	// limitsUnknown are the entities, as "customer:<id>" or "team:<id>", handled as governed only
	// because the lookup failed. They are saved without a config hash, so the next boot retries their
	// limits rather than matching a hash whose limits were never applied.
	limitsUnknown map[string]bool
	// answers is each entity's one lookup, keyed like limitsUnknown: the governing profile's name, ""
	// for none, governorUnknown for a failed lookup. Every decision about an entity's limits reads it,
	// so its own save and its budgets cannot be decided by two lookups that disagree.
	answers            map[string]string
	keys               map[string]string  // governed virtual key -> governing profile, or governorUnknown
	keyOwner           map[string]string  // governed virtual key -> its owner, as "team <id>", for the logs
	rateLimitOfKey     map[string]*string // governed virtual key -> the rate limit it links in the store
	providerConfigKey  map[uint]string    // provider config a budget being written names -> its key
	modelConfigBudgets map[string]bool    // budgets of model configs scoped to governed keys
	warnedKeys         map[string]bool    // governed keys already logged
	// isConfigJSONSourceOfTruth is source_of_truth "config.json", under which nothing is governed.
	isConfigJSONSourceOfTruth bool
}

// governedEntitiesInConfig asks which of the teams and customers this reconcile touches are governed by
// an access profile, and reads the rate limit each one links today.
//
// Settled before anything is written, because the writes come in an order that would otherwise decide
// it too late: the rate-limit rows are saved first, and by the time a governed customer is reached its
// row would already carry the file's numbers.
//
// Two kinds of entity are asked about. The ones the file changed, whose own save must keep the links
// it has; and the ones that link a rate limit this reconcile is about to write, which a file can edit
// without touching the entity at all - the row is declared once and referenced by id.
//
// The rate-limit reads run inside the caller's transaction, so they see what it has already written.
// Whether a profile governs an entity is asked of the registered guard, which reads through its own
// connection; that is safe because this transaction never writes the table it reads.
//
// Virtual keys are governed through their owner: a team, business unit or customer holding a profile
// governs every key under it, and what config.json declares as such a key's own - budgets, rate limits,
// provider and MCP access, model configs - is left unwritten. The profile replaces it, and adopt strips
// it again, so writing it only leaves rows for the next boot to re-insert by an id every node of a
// cluster races to insert. A key is asked about when it is saved, or when a rate limit, budget or
// model config of its own is written; its owner is config.json's when it is saved, the store's
// otherwise - a move made through the API stands - and config.json's again when it has no row.
//
// isConfigJSONSourceOfTruth (source_of_truth "config.json") answers that nothing is governed: the file's limits are
// the desired state then, so they are applied, and the enterprise reconcile that runs next removes the
// access profile from every entity the file funds.
func governedEntitiesInConfig(
	ctx context.Context,
	config *Config,
	tx *gorm.DB,
	isConfigJSONSourceOfTruth bool,
	rateLimitsToAdd, rateLimitsToUpdate []configstoreTables.TableRateLimit,
	customersToAdd, customersToUpdate []configstoreTables.TableCustomer,
	teamsToAdd, teamsToUpdate []configstoreTables.TableTeam,
	governanceInConfigJSON *configstore.GovernanceConfig,
	virtualKeysToAdd, virtualKeysToUpdate []configstoreTables.TableVirtualKey,
	budgetsToAdd, budgetsToUpdate []configstoreTables.TableBudget,
	modelConfigsToAdd, modelConfigsToUpdate []configstoreTables.TableModelConfig,
) (governedConfigEntities, error) {
	governed := governedConfigEntities{
		customers:                 map[string]bool{},
		teams:                     map[string]bool{},
		rateLimitOfCustomer:       map[string]*string{},
		rateLimitOfTeam:           map[string]*string{},
		rateLimits:                map[string]bool{},
		limitsUnknown:             map[string]bool{},
		answers:                   map[string]string{},
		keys:                      map[string]string{},
		keyOwner:                  map[string]string{},
		rateLimitOfKey:            map[string]*string{},
		providerConfigKey:         map[uint]string{},
		modelConfigBudgets:        map[string]bool{},
		warnedKeys:                map[string]bool{},
		isConfigJSONSourceOfTruth: isConfigJSONSourceOfTruth,
	}
	if isConfigJSONSourceOfTruth {
		return governed, nil
	}

	writing := map[string]bool{}
	for i := range rateLimitsToAdd {
		writing[rateLimitsToAdd[i].ID] = true
	}
	for i := range rateLimitsToUpdate {
		writing[rateLimitsToUpdate[i].ID] = true
	}

	// declaresLimits says whether the warning applies: an entity reached only because a row it links is
	// being written has limits in the file all the same, but one saved with none does not.
	customerCandidates := map[string]bool{}
	for _, customers := range [][]configstoreTables.TableCustomer{customersToAdd, customersToUpdate} {
		for i := range customers {
			customerCandidates[customers[i].ID] = len(customers[i].Budgets) > 0 || customers[i].RateLimit != nil || customers[i].BudgetID != nil
		}
	}
	teamCandidates := map[string]bool{}
	for _, teams := range [][]configstoreTables.TableTeam{teamsToAdd, teamsToUpdate} {
		for i := range teams {
			teamCandidates[teams[i].ID] = len(teams[i].Budgets) > 0 || teams[i].RateLimit != nil
		}
	}
	if config.GovernanceConfig != nil {
		for i := range config.GovernanceConfig.Customers {
			customer := &config.GovernanceConfig.Customers[i]
			if customer.RateLimitID != nil && writing[*customer.RateLimitID] {
				customerCandidates[customer.ID] = true
			}
		}
		for i := range config.GovernanceConfig.Teams {
			team := &config.GovernanceConfig.Teams[i]
			if team.RateLimitID != nil && writing[*team.RateLimitID] {
				teamCandidates[team.ID] = true
			}
		}
	}

	for id, declaresLimits := range customerCandidates {
		governedBy, rateLimitID, err := governingAccessProfile(ctx, config.ConfigStore, tx, governance.LegacyLimitHolderCustomer, id, declaresLimits)
		if err != nil {
			return governedConfigEntities{}, err
		}
		governed.answers["customer:"+id] = governedBy
		if governedBy == "" {
			continue
		}
		governed.customers[id] = true
		governed.limitsUnknown["customer:"+id] = governedBy == governorUnknown
		governed.rateLimitOfCustomer[id] = rateLimitID
		if rateLimitID != nil {
			governed.rateLimits[*rateLimitID] = true
		}
	}
	for id, declaresLimits := range teamCandidates {
		governedBy, rateLimitID, err := governingAccessProfile(ctx, config.ConfigStore, tx, governance.LegacyLimitHolderTeam, id, declaresLimits)
		if err != nil {
			return governedConfigEntities{}, err
		}
		governed.answers["team:"+id] = governedBy
		if governedBy == "" {
			continue
		}
		governed.teams[id] = true
		governed.limitsUnknown["team:"+id] = governedBy == governorUnknown
		governed.rateLimitOfTeam[id] = rateLimitID
		if rateLimitID != nil {
			governed.rateLimits[*rateLimitID] = true
		}
	}

	var keysInConfigJSON []configstoreTables.TableVirtualKey
	var modelConfigsInConfigJSON []configstoreTables.TableModelConfig
	if governanceInConfigJSON != nil {
		keysInConfigJSON, modelConfigsInConfigJSON = governanceInConfigJSON.VirtualKeys, governanceInConfigJSON.ModelConfigs
	}
	savedKeys := slices.Concat(virtualKeysToAdd, virtualKeysToUpdate)
	budgets := slices.Concat(budgetsToAdd, budgetsToUpdate)
	// held are the rate limits governed keys hold; holdBackKeyRateLimits settles which stay unwritten.
	held := map[string]bool{}
	hold := func(rateLimitID *string) {
		if rateLimitID != nil && *rateLimitID != "" {
			held[*rateLimitID] = true
		}
	}

	// The keys touched: saved, or linked to a rate limit, budget or model config being written - on the
	// key, on one of its provider configs, or on a model config scoped to it.
	candidates := map[string]bool{}
	for i := range savedKeys {
		candidates[savedKeys[i].ID] = true
	}
	providerConfigOfFile := map[uint]string{}
	for i := range keysInConfigJSON {
		vk := &keysInConfigJSON[i]
		linked := vk.RateLimitID != nil && writing[*vk.RateLimitID]
		for j := range vk.ProviderConfigs {
			linked = linked || (vk.ProviderConfigs[j].RateLimitID != nil && writing[*vk.ProviderConfigs[j].RateLimitID])
			if vk.ProviderConfigs[j].ID != 0 {
				providerConfigOfFile[vk.ProviderConfigs[j].ID] = vk.ID
			}
		}
		candidates[vk.ID] = candidates[vk.ID] || linked
	}
	writingBudget, writingModelConfigBudget := map[string]bool{}, map[string]bool{}
	var unresolvedProviderConfigs []uint
	for i := range budgets {
		writingBudget[budgets[i].ID] = true
		if budgets[i].VirtualKeyID != nil {
			candidates[*budgets[i].VirtualKeyID] = true
		}
		if budgets[i].ModelConfigID != nil {
			writingModelConfigBudget[*budgets[i].ModelConfigID] = true
		}
		if id := budgets[i].ProviderConfigID; id != nil {
			if vkID, ok := providerConfigOfFile[*id]; ok {
				governed.providerConfigKey[*id] = vkID
			} else {
				unresolvedProviderConfigs = append(unresolvedProviderConfigs, *id)
			}
		}
	}
	// A provider config id config.json does not give was assigned by the store: its row names the key.
	if len(unresolvedProviderConfigs) > 0 {
		var providerConfigs []configstoreTables.TableVirtualKeyProviderConfig
		if err := tx.Select("id", "virtual_key_id").Where("id IN ?", unresolvedProviderConfigs).Find(&providerConfigs).Error; err != nil {
			return governedConfigEntities{}, fmt.Errorf("failed to read the virtual keys of provider configs: %w", err)
		}
		for i := range providerConfigs {
			governed.providerConfigKey[providerConfigs[i].ID] = providerConfigs[i].VirtualKeyID
		}
	}
	for _, vkID := range governed.providerConfigKey {
		candidates[vkID] = true
	}
	writingModelConfig := map[string]bool{}
	for _, modelConfig := range slices.Concat(modelConfigsToAdd, modelConfigsToUpdate) {
		writingModelConfig[modelConfig.ID] = true
	}
	for i := range modelConfigsInConfigJSON {
		modelConfig := &modelConfigsInConfigJSON[i]
		if modelConfig.Scope != configstoreTables.ModelConfigScopeVirtualKey || modelConfig.ScopeID == nil {
			continue
		}
		linked := writingModelConfig[modelConfig.ID] || writingModelConfigBudget[modelConfig.ID] ||
			(modelConfig.RateLimitID != nil && writing[*modelConfig.RateLimitID])
		for _, id := range modelConfig.BudgetIDs {
			linked = linked || writingBudget[id]
		}
		candidates[*modelConfig.ScopeID] = candidates[*modelConfig.ScopeID] || linked
	}

	// Each touched key's owner, and the rate limit it links in the store: config.GovernanceConfig already
	// carries the file's entry for a key being updated, whose rate limit adopt may have deleted.
	touched := make([]string, 0, len(candidates))
	for id, isTouched := range candidates {
		if isTouched {
			touched = append(touched, id)
		}
	}
	slices.Sort(touched)
	stored := map[string]*configstoreTables.TableVirtualKey{}
	if len(touched) > 0 {
		var rows []configstoreTables.TableVirtualKey
		if err := tx.Select("id", "team_id", "business_unit_id", "customer_id", "rate_limit_id").Where("id IN ?", touched).Find(&rows).Error; err != nil {
			return governedConfigEntities{}, fmt.Errorf("failed to read the owners of virtual keys: %w", err)
		}
		for i := range rows {
			stored[rows[i].ID] = &rows[i]
		}
	}
	saved, inFile := map[string]*configstoreTables.TableVirtualKey{}, map[string]*configstoreTables.TableVirtualKey{}
	for i := range savedKeys {
		saved[savedKeys[i].ID] = &savedKeys[i]
	}
	for i := range keysInConfigJSON {
		inFile[keysInConfigJSON[i].ID] = &keysInConfigJSON[i]
	}
	for _, id := range touched {
		owner := cmp.Or(saved[id], stored[id], inFile[id])
		if owner == nil {
			continue
		}
		holderKind, holderID := virtualKeyLegacyLimitHolder(owner)
		if holderKind == "" {
			continue
		}
		governedBy := governed.lookup(ctx, holderKind, holderID)
		if governedBy == "" {
			continue
		}
		governed.keys[id] = governedBy
		governed.keyOwner[id] = strings.ReplaceAll(holderKind, "_", " ") + " " + holderID
		if row := stored[id]; row != nil {
			governed.rateLimitOfKey[id] = row.RateLimitID
			hold(row.RateLimitID)
		}
		if vk := inFile[id]; vk != nil {
			hold(vk.RateLimitID)
			for j := range vk.ProviderConfigs {
				hold(vk.ProviderConfigs[j].RateLimitID)
			}
		}
	}

	// A model config scoped to a governed key is skipped, and so are the budgets it links through
	// budget_ids and those naming it by model_config_id, which would be orphaned or fail the foreign key.
	modelConfigKey := map[string]string{}
	for i := range modelConfigsInConfigJSON {
		modelConfig := &modelConfigsInConfigJSON[i]
		if modelConfig.Scope != configstoreTables.ModelConfigScopeVirtualKey || modelConfig.ScopeID == nil || !governed.isKey(*modelConfig.ScopeID) {
			continue
		}
		modelConfigKey[modelConfig.ID] = *modelConfig.ScopeID
		hold(modelConfig.RateLimitID)
		for _, id := range modelConfig.BudgetIDs {
			governed.modelConfigBudgets[id] = true
		}
	}
	for i := range budgets {
		if id := budgets[i].ModelConfigID; id != nil && modelConfigKey[*id] != "" && governed.skipKeyLimits(modelConfigKey[*id]) {
			governed.modelConfigBudgets[budgets[i].ID] = true
		}
	}
	governed.holdBackKeyRateLimits(governanceInConfigJSON, held)
	return governed, nil
}

// holdBackKeyRateLimits leaves unwritten each rate limit a governed key holds that nothing else in
// config.json links. A rate limit is shared by id, so one another owner links stays written: held
// back, that owner's save would point at a row that was never written.
func (g *governedConfigEntities) holdBackKeyRateLimits(governanceInConfigJSON *configstore.GovernanceConfig, held map[string]bool) {
	linkedElsewhere := map[string]bool{}
	link := func(rateLimitID *string) {
		if rateLimitID != nil {
			linkedElsewhere[*rateLimitID] = true
		}
	}
	if governanceInConfigJSON != nil {
		for i := range governanceInConfigJSON.VirtualKeys {
			vk := &governanceInConfigJSON.VirtualKeys[i]
			if g.isKey(vk.ID) {
				continue
			}
			link(vk.RateLimitID)
			for j := range vk.ProviderConfigs {
				link(vk.ProviderConfigs[j].RateLimitID)
			}
		}
		for i := range governanceInConfigJSON.Teams {
			link(governanceInConfigJSON.Teams[i].RateLimitID)
		}
		for i := range governanceInConfigJSON.Customers {
			link(governanceInConfigJSON.Customers[i].RateLimitID)
		}
		for i := range governanceInConfigJSON.ModelConfigs {
			modelConfig := &governanceInConfigJSON.ModelConfigs[i]
			if modelConfig.Scope != configstoreTables.ModelConfigScopeVirtualKey || modelConfig.ScopeID == nil || !g.isKey(*modelConfig.ScopeID) {
				link(modelConfig.RateLimitID)
			}
		}
		for i := range governanceInConfigJSON.Providers {
			link(governanceInConfigJSON.Providers[i].RateLimitID)
		}
	}
	for id := range held {
		if !linkedElsewhere[id] {
			g.rateLimits[id] = true
		}
	}
}

// virtualKeyLegacyLimitHolder names the team, business unit or customer that owns the key, in the
// guard's terms, or "" when none does.
func virtualKeyLegacyLimitHolder(vk *configstoreTables.TableVirtualKey) (holderKind, holderID string) {
	switch {
	case vk.TeamID != nil && *vk.TeamID != "":
		return governance.LegacyLimitHolderTeam, *vk.TeamID
	case vk.BusinessUnitID != nil && *vk.BusinessUnitID != "":
		return governance.LegacyLimitHolderBusinessUnit, *vk.BusinessUnitID
	case vk.CustomerID != nil && *vk.CustomerID != "":
		return governance.LegacyLimitHolderCustomer, *vk.CustomerID
	}
	return "", ""
}

// lookup names the profile governing an entity, "" for none, governorUnknown when the guard failed,
// asking the guard once per entity and recording the answer for the reason answers gives.
func (g *governedConfigEntities) lookup(ctx context.Context, holderKind, holderID string) string {
	key := holderKind + ":" + holderID
	if governedBy, asked := g.answers[key]; asked {
		return governedBy
	}
	governedBy, err := governance.LegacyLimitsGovernedBy(ctx, holderKind, holderID)
	if err != nil {
		logger.Error("could not check whether %s %s is governed by an access profile, so its limits from config.json are skipped this boot: %v", holderKind, holderID, err)
		governedBy = governorUnknown
	}
	g.answers[key] = governedBy
	return governedBy
}

// isKey reports whether a profile governs the virtual key through its owner.
func (g *governedConfigEntities) isKey(vkID string) bool {
	_, ok := g.keys[vkID]
	return ok
}

// skipKeyLimits reports whether what config.json declares as this key's own must be left unwritten,
// logging once per key.
func (g *governedConfigEntities) skipKeyLimits(vkID string) bool {
	governedBy, ok := g.keys[vkID]
	if !ok || g.warnedKeys[vkID] {
		return ok
	}
	g.warnedKeys[vkID] = true
	if governedBy == governorUnknown {
		logger.Error("the budgets, rate limit, provider access and model configs virtual key %q carries in config.json are skipped this boot: whether an access profile governs %s is unknown", vkID, g.keyOwner[vkID])
	} else {
		logger.Warn("virtual key %q in config.json carries budgets, a rate limit, provider access or model configs of its own, but %s holds access profile %q, which governs its keys: they are not applied. Take them out of the key's entry in config.json.", vkID, g.keyOwner[vkID], governedBy)
	}
	return true
}

// skipKeyUpdate reports whether a changed key's entry must not be applied at all, because whether a
// profile governs it could not be checked: saving any of it would guess at the key's access. Its
// stored hash still differs from the file's, so the next boot retries the whole entry.
func (g *governedConfigEntities) skipKeyUpdate(vkID string) bool {
	if g.keys[vkID] != governorUnknown {
		return false
	}
	g.warnedKeys[vkID] = true
	logger.Error("virtual key %q in config.json is not applied this boot: whether an access profile governs %s could not be checked, so the key is left as stored and the next restart retries it", vkID, g.keyOwner[vkID])
	return true
}

// skipModelConfig reports whether a model config scoped to a governed key must be left unwritten.
func (g *governedConfigEntities) skipModelConfig(modelConfig *configstoreTables.TableModelConfig) bool {
	return modelConfig.Scope == configstoreTables.ModelConfigScopeVirtualKey && modelConfig.ScopeID != nil && g.skipKeyLimits(*modelConfig.ScopeID)
}

// skipProviderConfigBudget reports whether a budget declared with provider_config_id belongs to a
// governed key's provider config.
func (g *governedConfigEntities) skipProviderConfigBudget(providerConfigID uint) bool {
	vkID, ok := g.providerConfigKey[providerConfigID]
	return ok && g.skipKeyLimits(vkID)
}

// governorUnknown stands in for the governing profile's name when the lookup failed, so the entity is
// handled as governed without a name to report.
const governorUnknown = "(unknown: the lookup failed)"

// governingAccessProfile names the access profile that governs a team or customer, and gives back the
// rate limit that entity links today so the caller can save the row with what it has.
//
// Governed means an access profile is attached to the entity: the profile's budgets and rate limits
// then cover every key under it, and the entity is not allowed limits of its own as well. governedBy
// is empty when no profile is attached, and the caller then applies config.json as usual.
//
// The saves write every column, so applying the file's values would give the entity a second cap, and
// blanking them would delete what it already has; answering with the stored link leaves the row as it
// stands. warn says whether config.json actually declares limits for this entity, which is what the
// operator has to clear.
//
// A lookup that fails is treated as governed for this boot: the entity's limits are skipped and an
// error is logged. Writing them could put a second cap beside a profile, and stopping startup over a
// rare database error would cost more than one boot without a budget edit, which the next restart
// applies.
func governingAccessProfile(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, holderKind, id string, warn bool) (governedBy string, rateLimitID *string, err error) {
	governedBy, err = governance.LegacyLimitsGovernedBy(ctx, holderKind, id)
	if err != nil {
		logger.Error("could not check whether %s %s is governed by an access profile, so its limits from config.json are skipped this boot: %v", holderKind, id, err)
		governedBy = governorUnknown
		warn = false
	}
	if governedBy == "" {
		return "", nil, nil
	}
	switch holderKind {
	case governance.LegacyLimitHolderTeam:
		team, err := store.GetTeam(ctx, id, tx)
		if errors.Is(err, configstore.ErrNotFound) {
			// The file is creating the entity in this same transaction, so it links nothing yet.
			return governedBy, nil, nil
		}
		if err != nil {
			return "", nil, fmt.Errorf("failed to read team %s before applying its limits: %w", id, err)
		}
		rateLimitID = team.RateLimitID
	case governance.LegacyLimitHolderCustomer:
		customer, err := store.GetCustomer(ctx, id, tx)
		if errors.Is(err, configstore.ErrNotFound) {
			return governedBy, nil, nil
		}
		if err != nil {
			return "", nil, fmt.Errorf("failed to read customer %s before applying its limits: %w", id, err)
		}
		rateLimitID = customer.RateLimitID
	default:
		return "", nil, fmt.Errorf("cannot read the limits of %q %s: not a legacy limit holder", holderKind, id)
	}
	if warn {
		logger.Warn("config.json declares limits for %s %s, which is governed by access profile %q: they are not applied, since an entity cannot have both. Edit the profile, or remove the limits from config.json.", holderKind, id, governedBy)
	}
	return governedBy, rateLimitID, nil
}

// skipBudget reports whether a budget declared in config.json must be left unwritten because an access
// profile already governs the team or customer that owns it: the two would be caps on the same keys.
//
// It is skipped with a warning rather than refused, because a config file left declaring a budget for
// an entity since moved onto a profile is stale, not broken, and the rest of the file should still
// apply. A lookup that fails skips the budget too, with an error logged, for the reason
// governingAccessProfile gives.
//
// The owner is looked up at most once per reconcile: the answer governedEntitiesInConfig recorded for
// it is reused, and an owner it did not ask about - one whose budget changed while the entity itself
// did not - is asked here and recorded. Two lookups could disagree, and either way round that breaks
// something: a failed second one skips a budget its owner was just saved as having, and a successful
// second one writes a budget its owner was just held back from.
//
// Under isConfigJSONSourceOfTruth (source_of_truth "config.json") nothing is skipped, for the reason
// governedEntitiesInConfig gives.
func (g *governedConfigEntities) skipBudget(ctx context.Context, holderKind string, holderID *string, budgetID string) bool {
	if g.isConfigJSONSourceOfTruth || holderID == nil || *holderID == "" {
		return false
	}
	switch governedBy := g.lookup(ctx, holderKind, *holderID); governedBy {
	case "":
		return false
	case governorUnknown:
		logger.Error("budget %s from config.json is skipped this boot: whether an access profile governs %s %s is unknown", budgetID, holderKind, *holderID)
	default:
		logger.Warn("config.json declares a budget for %s %s, which is governed by access profile %q: the budget is skipped, since an entity cannot have both. Edit the profile, or remove the budget from config.json.", holderKind, *holderID, governedBy)
	}
	return true
}

// GetA2AStoreRawRequestResponse reads the live Agent Gateway raw capture setting.
func (c *Config) GetA2AStoreRawRequestResponse() bool {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	return c.ClientConfig != nil && c.ClientConfig.A2AStoreRawRequestResponse
}

// RedactURLCredentials masks the parts of a URL (spec_url, base_url) that can carry a
// credential, every query value and the userinfo (username and password),
// keeping the rest of the address. The masked form is stable, so an update
// that sends it back can be recognised as "keep the stored URL".
func RedactURLCredentials(specURL string) string {
	u, err := url.Parse(specURL)
	if err != nil {
		return specURL
	}
	changed := false
	if u.User != nil {
		// Either part of a userinfo can be the secret (a token is often sent as
		// the username), so both are masked.
		if _, hasPassword := u.User.Password(); hasPassword {
			u.User = url.UserPassword("redacted", "redacted")
			changed = true
		} else if u.User.Username() != "" {
			u.User = url.User("redacted")
			changed = true
		}
	}
	if u.RawQuery != "" {
		query := u.Query()
		for key, values := range query {
			for i := range values {
				values[i] = "redacted"
			}
			query[key] = values
		}
		u.RawQuery = query.Encode()
		changed = true
	}
	if !changed {
		return specURL
	}
	return u.String()
}

// GetMCPClientOpenAPISpec returns a copy of an OpenAPI client's stored
// document, read under the MCP config lock. found reports whether the client
// exists, and isOpenAPI whether it is an OpenAPI client.
func (c *Config) GetMCPClientOpenAPISpec(id string) (spec string, isOpenAPI bool, found bool) {
	c.muMCP.RLock()
	defer c.muMCP.RUnlock()
	if c.MCPConfig == nil {
		return "", false, false
	}
	for _, client := range c.MCPConfig.ClientConfigs {
		if client != nil && client.ID == id {
			if client.ConnectionType != schemas.MCPConnectionTypeOpenAPI {
				return "", false, true
			}
			if client.OpenAPIConfig != nil {
				spec = client.OpenAPIConfig.Spec
			}
			return spec, true, true
		}
	}
	return "", false, false
}

// GetSkillsExternalClientURL returns the configured public marketplace URL without request-header fallbacks.
func (c *Config) GetSkillsExternalClientURL() string {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	if c.ClientConfig == nil {
		return ""
	}
	value := c.ClientConfig.SkillsExternalClientURL.GetValue()
	if err := configstore.ValidatePublicBaseURL(value); err != nil {
		return ""
	}
	return strings.TrimRight(value, "/")
}

// GetA2APrivateAllowlist returns a copy of the permitted private Agent Gateway destinations.
func (c *Config) GetA2APrivateAllowlist() []string {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	if c.ClientConfig == nil {
		return nil
	}
	return slices.Clone(c.ClientConfig.A2APrivateAllowlist)
}

// grantableRelayGrants returns the grants a key's relay_configs in config.json can make: each relay
// once, only relays that are stored, and only route IDs that are routes of their relay. A repeated
// relay is dropped silently; a relay no stored relay carries (a typo, or a declaration
// loadRelaysConfig skipped as invalid), or a route ID it does not have, is dropped with a warning, as
// other unresolvable references on a key are, so one bad grant never fails the whole governance
// sync. A grant whose every route was dropped is skipped. The store rejects all of these, and the
// sync treats a store error as fatal.
func grantableRelayGrants(grants []configstoreTables.TableVirtualKeyRelayGrant, stored map[string][]string, vkID, vkName string) []configstoreTables.TableVirtualKeyRelayGrant {
	out := make([]configstoreTables.TableVirtualKeyRelayGrant, 0, len(grants))
	seen := make(map[string]bool, len(grants))
	for _, g := range grants {
		if seen[g.RelayName] {
			continue
		}
		seen[g.RelayName] = true
		routeIDs, ok := stored[g.RelayName]
		if !ok {
			logger.Warn("virtual key %s (%s): relay_configs names relay %q, which is not configured; skipping that grant", vkID, vkName, g.RelayName)
			continue
		}
		// A missing or empty list allows no route, as allowed_models does, so the grant is skipped.
		routes := g.Routes
		if len(routes) == 0 {
			continue
		}
		if err := configstoreTables.ValidateRelayGrantRoutes(routes); err != nil {
			logger.Warn("virtual key %s (%s): relay_configs for relay %q: %v; skipping that grant", vkID, vkName, g.RelayName, err)
			continue
		}
		if !routes.IsUnrestricted() {
			kept := make(schemas.WhiteList, 0, len(routes))
			for _, id := range routes {
				if slices.Contains(routeIDs, id) {
					kept = append(kept, id)
					continue
				}
				logger.Warn("virtual key %s (%s): relay_configs names route %q, which relay %q does not have; skipping that route", vkID, vkName, id, g.RelayName)
			}
			if len(kept) == 0 {
				continue
			}
			routes = kept
		}
		out = append(out, configstoreTables.TableVirtualKeyRelayGrant{RelayName: g.RelayName, Routes: routes})
	}
	return out
}

// grantableAgentNames returns the agent names a new key's agent_grants in config.json can grant:
// each name once, and only agents already stored. Agents are reconciled after governance, so an agent
// declared in the same file is not stored yet on its first load; that grant belongs on the agent, as
// agents[].virtual_key_ids, which the agent sync applies. A name with no stored agent is dropped with
// a warning instead of failing the whole governance sync on the grant table's foreign key.
func grantableAgentNames(ctx context.Context, store configstore.ConfigStore, grants []configstoreTables.TableVirtualKeyAgentGrant, vkID, vkName string) ([]string, error) {
	registrations, err := store.ListAgentRegistrations(ctx)
	if err != nil {
		return nil, err
	}
	stored := make(map[string]bool, len(registrations))
	for _, r := range registrations {
		stored[r.Name] = true
	}
	out := make([]string, 0, len(grants))
	seen := make(map[string]bool, len(grants))
	for _, g := range grants {
		if seen[g.AgentName] {
			continue
		}
		seen[g.AgentName] = true
		if !stored[g.AgentName] {
			logger.Warn("virtual key %s (%s): agent_grants names agent %q, which is not stored yet; skipping that grant (declare it as agents[].virtual_key_ids instead)", vkID, vkName, g.AgentName)
			continue
		}
		out = append(out, g.AgentName)
	}
	return out, nil
}

// SupportsDecisions reports whether the listed model serves decisions natively,
// by the rule the provider's Decision call gates on, so the listing neither
// offers a model the request would reject nor hides one it would serve. A
// custom provider is gated by its allowed requests alone: every model when it
// allows decisions on a base that serves them (Typesafe, serving Laya, Nimble,
// or Clef, OpenAI, exposing /v1/decisions, or vLLM and SGLang, serving
// /v1/systemone for every loaded model), since its server rejects a
// model it does not serve. A custom provider on the Gemini base lists only
// Gemini Decision models, as its Decision gates them, since the same server
// serves chat models too. Typesafe lists every model, and any other provider
// a model the datasheet marks supports_decisions, or without a row the
// provider's name-based fallback (the gpt-6-luna family on OpenAI, a TypeSafe
// System One model on OpenRouter, a Clef model on Cloudflare, a decider model on
// Perplexity, a System One model on Ollama, a decision-models/ slug on Baseten,
// a Gemini Decision model on Gemini, Rune on Fireworks, a Microsoft decision model or the
// gpt-6-luna family on Azure, which serves it on /openai/v1/decisions). vLLM
// and SGLang serve decisions for every model they load, so every listed model qualifies.
// Any other provider hosting gpt-6-luna serves it as a chat model (OpenRouter
// serves its decisions under its own id, openai/gpt-6-luna-decisions, marked by
// its datasheet row). A key alias is checked as the model it points at, as the
// request path checks it; on Azure the alias is the model name and its target a
// deployment name of the user's choosing, so the alias name is checked too.
func (c *Config) SupportsDecisions(provider schemas.ModelProvider, model string) bool {
	if custom := c.customDecisionProviderConfig(provider); custom != nil {
		return custom.IsOperationAllowed(schemas.DecisionRequest) &&
			(custom.BaseProviderType == schemas.Typesafe || custom.BaseProviderType == schemas.OpenAI ||
				custom.BaseProviderType == schemas.VLLM || custom.BaseProviderType == schemas.SGL ||
				(custom.BaseProviderType == schemas.Gemini && schemas.IsGeminiDecisionModel(c.decisionAliasTarget(provider, model))))
	}
	if provider == schemas.Typesafe || provider == schemas.VLLM || provider == schemas.SGL {
		return true
	}
	return nativeDecisionModel(provider, model, c.decisionAliasTarget(provider, model))
}

// UsesDecisionClassifier checks the model capability. A custom provider or a
// vLLM server can expose a Decisions route while also hosting ordinary chat models.
func (c *Config) UsesDecisionClassifier(provider schemas.ModelProvider, listed string) bool {
	model := c.decisionAliasTarget(provider, listed)
	base := provider
	if custom := c.customDecisionProviderConfig(provider); custom != nil {
		base = custom.BaseProviderType
		if !custom.IsOperationAllowed(schemas.DecisionRequest) {
			return false
		}
	}
	if row := schemas.ResolveModelCaps(provider, model).Record(); row != nil && row.SupportsDecisions != nil {
		return *row.SupportsDecisions
	}
	return base == schemas.Typesafe || nativeDecisionModel(base, listed, model)
}

// SupportsClassifierScore accepts a native Decisions model or a text model for stage 1.
func (c *Config) SupportsClassifierScore(provider schemas.ModelProvider, listed string) bool {
	return c.UsesDecisionClassifier(provider, listed) || c.SupportsClassifierText(provider, listed)
}

func nativeDecisionModel(provider schemas.ModelProvider, listed, model string) bool {
	var fallback bool
	switch {
	case provider == schemas.OpenAI:
		fallback = schemas.DefaultSupportsDecisions(model)
	case provider == schemas.Azure:
		fallback = schemas.IsMicrosoftDecisionModel(listed) || schemas.IsMicrosoftDecisionModel(model) ||
			schemas.DefaultSupportsDecisions(listed) || schemas.DefaultSupportsDecisions(model)
	case provider == schemas.OpenRouter:
		fallback = schemas.IsTypesafeModel(model)
	case provider == schemas.Cloudflare:
		fallback = schemas.IsClefModel(model)
	case provider == schemas.Perplexity:
		fallback = schemas.IsPerplexityDeciderModel(model)
	case provider == schemas.Ollama:
		fallback = schemas.IsOllamaDecisionModel(model)
	case provider == schemas.Databricks:
		fallback = schemas.IsDatabricksDecisionModel(model)
	case provider == schemas.Baseten:
		fallback = schemas.IsBasetenDecisionModel(model)
	case provider == schemas.Gemini:
		fallback = schemas.IsGeminiDecisionModel(model)
	case provider == schemas.Fireworks:
		fallback = schemas.IsFireworksDecisionModel(model)
	}
	return schemas.ResolveModelCaps(provider, model).SupportsDecisions(fallback)
}

// customDecisionProviderConfig returns the provider's custom configuration, or nil for
// a built-in provider or one that is not configured.
func (c *Config) customDecisionProviderConfig(provider schemas.ModelProvider) *schemas.CustomProviderConfig {
	config, err := c.GetProviderConfigRaw(provider)
	if err != nil {
		return nil
	}
	return config.CustomProviderConfig
}

// decisionAliasTarget returns the model a key alias points at, in the order the
// request path resolves it (schemas.ResolveCanonicalModel): the alias's
// ModelName, then its ModelID. A name that is not an alias is returned as is.
// The listing names key aliases as models, and a capability lookup on the
// alias itself finds nothing, so it is resolved through the catalog's alias
// index first, as GetModelCapabilityEntryForModel does for the details listing.
func (c *Config) decisionAliasTarget(provider schemas.ModelProvider, model string) string {
	catalog := c.ModelCatalog
	if catalog == nil {
		return model
	}
	owner, ok := catalog.ResolveAlias(provider, model)
	if !ok {
		return model
	}
	if name := owner.Config.ModelName; name != nil && *name != "" {
		return *name
	}
	if owner.Config.ModelID != "" {
		return owner.Config.ModelID
	}
	return model
}

// SupportsClassifierText permits uncatalogued deployments and known conversational models.
func (c *Config) SupportsClassifierText(provider schemas.ModelProvider, model string) bool {
	// Classifier prompts are chat requests.
	if custom := c.customDecisionProviderConfig(provider); custom != nil && !custom.IsOperationAllowed(schemas.ChatCompletionRequest) {
		return false
	}
	if c.UsesDecisionClassifier(provider, model) {
		return false
	}
	if c.ModelCatalog == nil {
		return true
	}
	entry := c.ModelCatalog.GetModelCapabilityEntryForModel(model, provider)
	if entry == nil {
		return true
	}
	switch entry.Mode {
	case "", "chat", "responses":
		return true
	default:
		return false
	}
}
