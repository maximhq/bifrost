// Package lib provides core functionality for the Bifrost HTTP service,
// including context propagation, header management, and integration with monitoring systems.
package lib

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/maximhq/bifrost/framework/configstore/entitycutover"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/maximhq/bifrost/framework/envutils"
	"github.com/maximhq/bifrost/framework/featureflags"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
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
	"github.com/maximhq/bifrost/plugins/modelcatalogresolver"
	"github.com/maximhq/bifrost/plugins/otel"
	"github.com/maximhq/bifrost/plugins/prompts"
	"github.com/maximhq/bifrost/plugins/routing"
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
	// GetSharedTables returns the tables that keep state between requests.
	GetSharedTables() *SharedTables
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
	// IsChatGPTPassthroughExcludedFromLimits reports whether the openai provider leaves ChatGPT sign-in
	// passthrough calls out of budgets and rate limits (openai_config.exclude_chatgpt_passthrough_from_limits)
	IsChatGPTPassthroughExcludedFromLimits() bool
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

// fixedBuiltinPluginNames are the built-in plugins Bifrost configures itself, from the client
// config, the model catalog or their own APIs rather than a plugin config: the plugins API refuses
// to create, change or delete them.
var fixedBuiltinPluginNames = []string{
	governance.PluginName,
	routing.PluginName,
	logging.PluginName,
	prompts.PluginName,
	compat.PluginName,
	modelcatalogresolver.PluginName,
}

// IsFixedBuiltinPlugin reports whether name is a built-in plugin the plugins API may not create,
// change or delete.
func IsFixedBuiltinPlugin(name string) bool {
	return slices.Contains(fixedBuiltinPluginNames, name)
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

// MCPFileConfig is config.json's mcp block: the global MCP settings core takes, and the MCP
// clients, which boot writes to the config store and core reads through Account.
type MCPFileConfig struct {
	schemas.MCPConfig
	ClientConfigs []*schemas.MCPClientConfig `json:"client_configs,omitempty"`
}

// UnmarshalJSON decodes the client list, then the settings with schemas.MCPConfig's own
// decoding, which would otherwise run for the whole block and drop the clients.
func (c *MCPFileConfig) UnmarshalJSON(data []byte) error {
	var clients struct {
		ClientConfigs []*schemas.MCPClientConfig `json:"client_configs"`
	}
	if err := json.Unmarshal(data, &clients); err != nil {
		return err
	}
	if err := c.MCPConfig.UnmarshalJSON(data); err != nil {
		return err
	}
	c.ClientConfigs = clients.ClientConfigs
	return nil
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
	ProviderKeys       map[string][]schemas.Key              `json:"-"` // each provider's "keys", split off its providers entry by UnmarshalJSON
	FrameworkConfig    *framework.FrameworkConfig            `json:"framework,omitempty"`
	MCP                *MCPFileConfig                        `json:"mcp,omitempty"`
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
	governanceInputs          *fileGovernanceInputs // what a retried governance sync parses the section from again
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

// validate checks a file declaration with the one registration validator an API write and the
// agent runtime's build run too (agent.ValidateRegistration), before it touches the store.
func (a *AgentRegistrationFileConfig) validate() error {
	return agent.ValidateRegistration(a.toRegistration())
}

// toRegistration converts a file declaration into the domain model the
// configstore CRUD accepts. Slices are sorted to match the API create path so
// hashing and grant writes stay deterministic; credential origins are put in
// canonical form when they are valid and kept as declared otherwise, for
// validate to refuse.
func (a *AgentRegistrationFileConfig) toRegistration() *schemas.AgentRegistration {
	enabled := true
	if a.Enabled != nil {
		enabled = *a.Enabled
	}
	ids := slices.Clone(a.VirtualKeyIDs)
	sort.Strings(ids)
	origins := a.CredentialOrigins
	if canonical, err := agent.ValidateCredentialOrigins(a.CredentialOrigins); err == nil {
		origins = canonical
	}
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
	case "pricing_overrides":
		return cd.Governance.PricingOverrides != nil
	default:
		return false
	}
}

// providerFileEntry is one entry of config.json's "providers": the provider's configuration with
// its keys nested inside, the file's shape. It exists only to decode that shape: UnmarshalJSON
// splits each entry into ConfigData.Providers and ConfigData.ProviderKeys as it reads it, so no
// value past the parser holds a provider and its keys together.
type providerFileEntry struct {
	Keys []schemas.Key `json:"keys"`
	configstore.ProviderConfig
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
		Version            int                            `json:"version,omitempty"`
		EnvLabel           string                         `json:"env_label,omitempty"`
		DisableOnboarding  *bool                          `json:"disable_onboarding,omitempty"`
		SourceOfTruth      string                         `json:"source_of_truth,omitempty"`
		FrameworkConfig    json.RawMessage                `json:"framework,omitempty"`
		Server             *ServerConfig                  `json:"server,omitempty"`
		Client             *configstore.ClientConfig      `json:"client"`
		EncryptionKey      *schemas.SecretVar             `json:"encryption_key"`
		AuthConfig         *configstore.AuthConfig        `json:"auth_config,omitempty"`
		SetupToken         *schemas.SecretVar             `json:"setup_token,omitempty"`
		Providers          map[string]providerFileEntry   `json:"providers"`
		MCP                *MCPFileConfig                 `json:"mcp,omitempty"`
		Webhooks           []*WebhookEndpointConfig       `json:"webhooks,omitempty"`
		Agents             []*AgentRegistrationFileConfig `json:"agents,omitempty"`
		Relays             []*schemas.RelayConfig         `json:"relays,omitempty"`
		DatasheetOverrides []DatasheetOverrideFileConfig  `json:"datasheet_overrides,omitempty"`
		ModelRouters       []configstore.ModelRouter      `json:"model_routers,omitempty"`
		Governance         *configstore.GovernanceConfig  `json:"governance,omitempty"`
		VectorStoreConfig  json.RawMessage                `json:"vector_store,omitempty"`
		ConfigStoreConfig  json.RawMessage                `json:"config_store,omitempty"`
		LogsStoreConfig    json.RawMessage                `json:"logs_store,omitempty"`
		Plugins            []*schemas.PluginConfig        `json:"plugins,omitempty"`
		WebSocket          *schemas.WebSocketConfig       `json:"websocket,omitempty"`
		FeatureFlags       *FeatureFlagsFileConfig        `json:"feature_flags,omitempty"`
		ProxyConfig        *GlobalProxyFileConfig         `json:"proxy_config,omitempty"`
		Warp               *WarpFileConfig                `json:"warp,omitempty"`
		SkillsRegistry     *SkillsRegistryConfig          `json:"skills_registry,omitempty"`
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
	cd.Providers, cd.ProviderKeys = nil, nil
	if temp.Providers != nil {
		cd.Providers = make(map[string]configstore.ProviderConfig, len(temp.Providers))
		cd.ProviderKeys = make(map[string][]schemas.Key, len(temp.Providers))
		for name, entry := range temp.Providers {
			cd.Providers[name] = entry.ProviderConfig
			cd.ProviderKeys[name] = entry.Keys
		}
	}
	cd.MCP = temp.MCP
	cd.Webhooks = temp.Webhooks
	cd.Agents = temp.Agents
	cd.Relays = temp.Relays
	cd.DatasheetOverrides = temp.DatasheetOverrides
	cd.ModelRouters = temp.ModelRouters
	defaultConditionalRoutersOn(raw["model_routers"], cd.ModelRouters)
	cd.Governance = temp.Governance
	cd.Plugins = temp.Plugins
	cd.WebSocket = temp.WebSocket
	cd.FeatureFlags = temp.FeatureFlags
	cd.ProxyConfig = temp.ProxyConfig
	cd.Warp = temp.Warp
	cd.governanceInputs = nil
	if cd.Governance != nil {
		cd.governanceInputs = newFileGovernanceInputs(data, cd)
	}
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
	// Initialize providers maps if nil
	if cd.Providers == nil {
		cd.Providers = make(map[string]configstore.ProviderConfig)
	}
	if cd.ProviderKeys == nil {
		cd.ProviderKeys = make(map[string][]schemas.Key)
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
	Teams     []configstore.TeamConfig
	Customers []configstore.CustomerConfig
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
	Mu     sync.RWMutex // Exported for direct access from handlers (governance plugin)
	client *bifrost.Bifrost

	// fileVirtualMCPs are the mcp.virtual_mcps declarations from the last config.json load, kept so a
	// client registered later can be linked into the declarations that name it. Guarded by
	// muFileVirtualMCPs, which also serializes those late reconciles.
	fileVirtualMCPs   []schemas.VirtualMCPConfig
	muFileVirtualMCPs sync.Mutex

	configPath string

	// GovernanceFileSync is what the last LoadConfig wrote from config.json's teams and customers.
	GovernanceFileSync GovernanceFileSync

	// Stores
	ConfigStore configstore.ConfigStore
	// LiveStore is the in-memory store of configuration and runtime state, with a typed collection
	// per config store table in LiveStore.Collections. LoadConfig fills it from ConfigStore, or
	// from config.json when the config store is disabled.
	LiveStore   *livestore.Store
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
	// decrypt per request, through one invalidation point. It is a live-store
	// cache with one entry, created by AttachLiveStore. See GetOAuth2SigningKey.
	oauth2SigningKey *livestore.Cache[string, *configstoreTables.OAuth2SigningKey]

	// boot holds the configuration LoadConfig assembles, until loadLiveStore has loaded the live
	// store and drops it.
	boot *bootConfig
	// mcpHeaderAllowlist is the MCP header allowlist view: every MCP client's allowed extra headers
	// combined, rebuilt when a client changes (see AttachLiveStore). Read-only.
	mcpHeaderAllowlist atomic.Pointer[schemas.WhiteList]

	// In-memory storage. The client, framework, proxy and auth settings are live-store records, read
	// through ClientSettings, FrameworkSettings, GlobalProxyConfig and AuthSettings.
	ServerConfig *ServerConfig
	MCPConfig    *schemas.MCPConfig
	// warpFileConfig is config.json's warp section, applied by ApplyWarpFileConfig once the Warp
	// service exists; warpFileIsSourceOfTruth applies it on every boot rather than when it changes.
	warpFileConfig          *WarpFileConfig
	warpFileIsSourceOfTruth bool
	// SourceOfTruth is the config.json source_of_truth mode this process loaded: "split" or "config.json".
	SourceOfTruth string
	// HTTPClientFactory hands out outbound clients that honour the global proxy settings per
	// purpose and follow their changes live (see network.HTTPClientFactory).
	HTTPClientFactory *network.HTTPClientFactory

	// SetupToken is the resolved operator-provisioned bootstrap secret (see
	// ConfigData.SetupToken / resolveSetupToken). Empty when the operator hasn't
	// configured one. Never persisted — read fresh from config/env on every boot.
	SetupToken string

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

	// PluginLimits is config.json's semaphore_size and inject_timeout of each plugin that sets them,
	// which no plugin row stores; set at boot and read whenever the tracer's plugins are set.
	PluginLimits []PluginLimit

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
	// SharedTables holds the live-store tables that keep state between requests: session state,
	// routing's warm coordination, poll leases and transport-level protocol state.
	// AttachLiveStore creates them on the live store.
	SharedTables *SharedTables

	// Process-wide feature flag store. Flags are code-declared via
	// featureflags.Register; this struct answers the effective state from
	// the saved overrides in the live store and the values config.json pins.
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

	// StreamingDecompressThreshold, when set, returns the request size above which a
	// compressed request body is decompressed as a stream rather than into memory. It is
	// called on every compressed request, so a size that changes while the server runs
	// applies to the next request. Nil, or an answer of zero or less, uses
	// schemas.DefaultLargePayloadRequestThresholdBytes. Set it before the server starts.
	StreamingDecompressThreshold func() int64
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
	MCPToolExecutionTimeout:         180,
	MCPCodeModeBindingLevel:         string(schemas.CodeModeBindingLevelServer),
	MCPEnableTempTokenAuth:          false,
	MCPLastUserCredential:           false,
	HideDeletedVirtualKeysInFilters: false,
	DeleteExpiredVirtualKeys:        false,
	EnforceVKObjectOwnership:        true,
	RoutingChainMaxDepth:            rules.DefaultChainMaxDepth,
	Compat:                          configstore.CompatConfig{ForceReasoningOnlyModelsToResponses: true},
}

// applyV1CompatProviders normalizes config.json's provider keys to restore v1.4.x allow-list semantics.
// In v1.4.x, empty arrays in allow-list fields meant "allow all". In v1.5.0+ they mean
// "deny all". When config.json sets version: 1, this function and applyV1CompatGovernance convert
// empty arrays to the explicit wildcard ["*"] (or set AllowAllKeys=true) before any further
// processing, so the rest of the stack sees v1.5.0-compatible data throughout.
//
// Affected fields:
//   - Provider key Models: nil/[] → ["*"]
func applyV1CompatProviders(configData *ConfigData) {
	for _, keys := range configData.ProviderKeys {
		for i := range keys {
			if len(keys[i].Models) == 0 {
				keys[i].Models = schemas.WhiteList{"*"}
			}
		}
	}
}

// applyV1CompatGovernance is applyV1CompatProviders for config.json's virtual keys. It reads only the
// names of the file's providers and MCP clients, so a retried sync can run it again from the names kept
// at parse time.
//
// Affected fields:
//   - VK ProviderConfigs empty list → backfill all configured providers with AllowedModels: ["*"], AllowAllKeys: true
//   - VK ProviderConfig AllowedModels: [] → ["*"]
//   - VK ProviderConfig key_ids empty (AllowAllKeys=false, no Keys) → AllowAllKeys=true
//   - VK MCPConfigs empty list → backfill all configured MCP clients with ToolsToExecute: ["*"]
//
// Note: tools_to_execute within a VK MCP config entry is NOT normalized: an empty
// tools_to_execute already meant "skip this client" in v1.4.x, so the behavior is unchanged.
func applyV1CompatGovernance(configData *ConfigData) {
	if configData.Governance == nil {
		return
	}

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

// fileGovernanceInputs is what preparing config.json's governance section reads: the whole file as
// parsed, and its version and provider and MCP client names. They are kept because later load steps
// rewrite those sections, and a retried sync must prepare the section as the first parse did.
type fileGovernanceInputs struct {
	config         []byte
	version        int
	providerNames  []string
	mcpClientNames []string
}

// newFileGovernanceInputs keeps a copy of config and the version and names cd decoded from it.
func newFileGovernanceInputs(config []byte, cd *ConfigData) *fileGovernanceInputs {
	in := &fileGovernanceInputs{config: slices.Clone(config), version: cd.Version, providerNames: slices.Sorted(maps.Keys(cd.Providers))}
	if cd.MCP != nil {
		for _, client := range cd.MCP.ClientConfigs {
			if client != nil {
				in.mcpClientNames = append(in.mcpClientNames, client.Name)
			}
		}
	}
	return in
}

// prepareGovernance applies the load-time rewrites to cd.Governance: legacy calendar flags are promoted
// to their owners, business_unit_id on governance.budgets is dropped, never budgets' overrides are locked
// and version 1 allow-lists are widened. It reads cd's version, provider names and MCP client names.
func prepareGovernance(cd *ConfigData, warn func(string, ...any)) {
	if cd.Governance == nil {
		return
	}
	// Promoted before the version 1 backfill, which copies no calendar flags. Independent of the config
	// version: the flags were deprecated before the v1/v2 allow-list split.
	promoteDeprecatedCalendarAligned(cd)
	ignoreBudgetBusinessUnitIDs(cd, warn)
	lockNeverBudgetOverrides(cd, warn)
	if cd.Version == 1 {
		applyV1CompatGovernance(cd)
	}
}

// reparseFileGovernance parses and prepares config.json's governance section again for a retried sync,
// whose failed attempt edited the first parse in place. authConfig is the section's auth config as
// loading left it: its admin password is already hashed, so it is carried over rather than read back
// from the file.
func reparseFileGovernance(in *fileGovernanceInputs, authConfig *configstore.AuthConfig) (*configstore.GovernanceConfig, error) {
	// Same field type and tag as ConfigData's own decode, so the result is identical.
	var section struct {
		Governance *configstore.GovernanceConfig `json:"governance,omitempty"`
	}
	if err := json.Unmarshal(in.config, &section); err != nil {
		return nil, fmt.Errorf("failed to parse governance config: %w", err)
	}
	if section.Governance == nil {
		return nil, errors.New("config file has no governance section")
	}
	file := &ConfigData{Version: in.version, Governance: section.Governance, MCP: &MCPFileConfig{},
		Providers: make(map[string]configstore.ProviderConfig, len(in.providerNames))}
	for _, name := range in.providerNames {
		file.Providers[name] = configstore.ProviderConfig{}
	}
	for _, name := range in.mcpClientNames {
		file.MCP.ClientConfigs = append(file.MCP.ClientConfigs, &schemas.MCPClientConfig{Name: name})
	}
	// The first parse already warned.
	prepareGovernance(file, func(string, ...any) {})
	file.Governance.AuthConfig = authConfig
	return file.Governance, nil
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
		if budget.ConfigBusinessUnitID == nil {
			continue
		}
		warn("config.json sets business_unit_id on budget %q in governance.budgets, which is not read: declare a business unit's budgets on the business unit (business_units[].budgets)", budget.ID)
		budget.ConfigBusinessUnitID = nil
	}
}

// lockNeverBudgetOverrides makes, with a warning, every cycles override on a config.json budget
// that never resets last until removed.
func lockNeverBudgetOverrides(configData *ConfigData, warn func(string, ...any)) {
	if configData == nil || configData.Governance == nil {
		return
	}
	drop := func(budget *configstoreTables.TableBudget) {
		if budget.LockNeverOverride() {
			warn("config.json sets a cycles override on budget %q, which never resets, so the override lasts until removed instead", budget.ID)
		}
	}
	dropAll := func(budgets []configstoreTables.TableBudget) {
		for i := range budgets {
			drop(&budgets[i])
		}
	}
	governance := configData.Governance
	dropAll(governance.Budgets)
	for i := range governance.VirtualKeys {
		vk := &governance.VirtualKeys[i]
		dropAll(vk.Budgets)
		for j := range vk.ProviderConfigs {
			dropAll(vk.ProviderConfigs[j].Budgets)
			for k := range vk.ProviderConfigs[j].ModelBudgets {
				dropAll(vk.ProviderConfigs[j].ModelBudgets[k].Budgets)
			}
		}
	}
	for i := range governance.Teams {
		dropAll(governance.Teams[i].Budgets)
	}
	for i := range governance.Customers {
		dropAll(governance.Customers[i].Budgets)
	}
	for i := range governance.ModelConfigs {
		dropAll(governance.ModelConfigs[i].Budgets)
		if governance.ModelConfigs[i].Budget != nil {
			drop(governance.ModelConfigs[i].Budget)
		}
	}
	for i := range governance.Providers {
		if governance.Providers[i].Budget != nil {
			drop(governance.Providers[i].Budget)
		}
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

// validateRoutingConfig checks for settings removed in v3 before any store
// is opened. The decoded file also retains fields absent from ConfigData,
// including Enterprise roles and the removed router tier boundaries.
func validateRoutingConfig(file map[string]any, configData *ConfigData, configPath string) error {
	if configData == nil {
		return nil
	}
	var removed []string
	routingKeys := false
	if configData.Governance != nil {
		if len(configData.Governance.RoutingRules) > 0 {
			removed = append(removed, "governance.routing_rules")
		}
		if configData.Governance.ComplexityAnalyzerConfig != nil {
			removed = append(removed, "governance.complexity_analyzer_config")
		}
		routingKeys = len(removed) > 0
		configData.Governance.RoutingRules = nil
		configData.Governance.ComplexityAnalyzerConfig = nil
	}
	// A file sync would otherwise discard a role's legacy access scope.
	governance, _ := file["governance"].(map[string]any)
	roles, _ := governance["roles"].([]any)
	for i, value := range roles {
		role, _ := value.(map[string]any)
		scopes, _ := role["entity_dac"].(map[string]any)
		_, legacy := scopes["RoutingRules"]
		permissions, _ := role["permissions"].([]any)
		for _, entry := range permissions {
			permission, _ := entry.(map[string]any)
			if permission["resource"] == "RoutingRules" {
				legacy = true
				break
			}
		}
		if legacy {
			removed = append(removed, fmt.Sprintf("RoutingRules in governance.roles[%d]", i))
		}
	}
	routers, _ := file["model_routers"].([]any)
	var tierRouters []string
	for i, value := range routers {
		router, _ := value.(map[string]any)
		if router["tier_boundaries"] == nil {
			continue
		}
		if id, _ := router["id"].(string); id != "" {
			tierRouters = append(tierRouters, strconv.Quote(id))
		} else {
			tierRouters = append(tierRouters, fmt.Sprintf("model_routers[%d]", i))
		}
	}
	switch len(tierRouters) {
	case 0:
	case 1:
		removed = append(removed, "tier_boundaries on model router "+tierRouters[0])
	default:
		removed = append(removed, "tier_boundaries on model routers "+strings.Join(tierRouters, ", "))
	}
	if len(removed) == 0 {
		return nil
	}
	declared := removed[0]
	if n := len(removed); n > 1 {
		declared = strings.Join(removed[:n-1], ", ") + " and " + removed[n-1]
	}
	moved := ""
	if routingKeys {
		moved = ": routing rules are now model routers"
		if configData.ConfigStoreConfig != nil && !configData.ConfigStoreConfig.Enabled {
			moved += " (model routers also need config_store enabled)"
		}
	}
	return fmt.Errorf("config.json declares %s, which v3.0.0 removed%s. To update config.json, run: npx @maximhq/bifrost-migration-cli routers --config %s",
		declared, moved, shellArg(configPath))
}

// shellArg is s as one POSIX shell argument: as it is when the shell would read it unchanged, and
// single-quoted otherwise, so a printed command still runs when it is copied.
func shellArg(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./:@%+=,-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// LoadConfig reads config.json from configDirPath, syncs what it declares into the config store and loads
// the live store from it, once, last. Without a config file it starts from the store or the defaults.
func LoadConfig(ctx context.Context, configDirPath string) (*Config, error) {
	configFilePath := filepath.Join(configDirPath, "config.json")
	configDBPath := filepath.Join(configDirPath, "config.db")
	logsDBPath := filepath.Join(configDirPath, "logs.db")
	// Initialize config
	config := &Config{
		configPath: configFilePath,
		LLMPlugins: atomic.Pointer[[]schemas.LLMPlugin]{},
		boot:       &bootConfig{},
	}
	// Register feature flags before any file/DB-driven init so the
	// registry is populated even when config.json is absent. initFeatureFlags
	// (called below) pins the values the file sets, which depends on the
	// registry being populated to surface flags correctly.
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
		var rawConfig map[string]any
		if err := json.Unmarshal(data, &rawConfig); err != nil {
			return nil, fmt.Errorf("failed to unmarshal schema: %w", err)
		}
		if schemaURL, ok := rawConfig["$schema"].(string); !ok || strings.TrimSpace(schemaURL) == "" {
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
		lockNeverBudgetOverrides(&configData, logger.Warn)
		// Keys and budgets naming their owner with the old per-kind fields name it by owner pair.
		translateConfigOwners(configData.Governance)
		// If version is 1, apply v1.4.x compatibility: empty allow-list arrays mean "allow all"
		if configData.Version == 1 {
			logger.Info("config version 1 detected, applying v1.4.x compatibility semantics (empty arrays = allow all)")
			applyV1CompatProviders(&configData)
		}
		prepareGovernance(&configData, logger.Warn)
		if err := validateRoutingConfig(rawConfig, &configData, absConfigFilePath); err != nil {
			return nil, err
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
	// 4. Client config (store → file → defaults)
	if err := loadClientConfig(ctx, config, &configData); err != nil {
		return nil, err
	}
	// Reject an out-of-range client config (e.g. auth_code_ttl above the cap)
	// loudly at startup instead of silently correcting it, so in-memory, core,
	// and DB state cannot diverge.
	if err := validateClientConfig(config.boot.client); err != nil {
		return nil, err
	}
	if err := ApplyMCPOAuthPrivateAllowlist(config.boot.client.MCPOAuthPrivateAllowlist); err != nil {
		return nil, fmt.Errorf("mcp_oauth_private_allowlist: %w", err)
	}
	if err := logstore.ApplyObjectStorageTags(config.boot.client.ObjectStorageTags, logger); err != nil {
		return nil, fmt.Errorf("object_storage_tags: %w", err)
	}
	if oc := config.boot.client.OAuth2ServerConfig; oc != nil && slices.Contains(oc.AllowedRedirectURIs, configstoreTables.AllowAnyRedirectURI) {
		logger.Warn(`oauth2_server_config.allowed_redirect_uris contains "*": any MCP OAuth client may register any https callback, so only the consent page stands between a user and a phishing client`)
	}
	config.SetHeaderMatcher(NewHeaderMatcher(config.boot.client.HeaderFilterConfig))
	// 4a. Global proxy (store only). Loaded before providers so the first
	// GetConfigForProvider already sees it for providers that inherit it.
	loadGlobalProxyConfig(ctx, config)
	// Outbound clients for non-inference traffic (webhooks, skills, plugin downloads,
	// MCP, OAuth, catalog sync, telemetry), built now so everything constructed below
	// can take it. Registered as the process default for call sites without a handle.
	config.HTTPClientFactory = network.NewHTTPClientFactory(config.boot.proxy.ToNetwork(), logger)
	network.SetDefaultHTTPClientFactory(config.HTTPClientFactory)
	// 5. Providers (store → file → auto-detect)
	if err := loadProviders(ctx, config, &configData); err != nil {
		return nil, err
	}
	// 6. MCP config
	loadMCPConfig(ctx, config, &configData)
	for _, problem := range unresolvedInjectedTools(config.boot.providers, config.boot.mcpClientExists) {
		logger.Warn("%s; requests to this provider are sent without it until the client exists", problem)
	}
	for _, line := range bedrockKeysRefusingCallerBuckets(config.boot.providers, config.boot.providerKeys) {
		logger.Warn("%s", line)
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
	config.SourceOfTruth = normalizeSourceOfTruth(configData.SourceOfTruth)
	// 10. Plugins
	loadPlugins(ctx, config, &configData)
	// 11. Skills registry (after plugins, before framework)
	loadSkillsRegistry(ctx, config, &configData)
	// 12. Framework config and pricing manager. The live store is created first, empty, since the
	// per-user MCP providers keep their caches in it; it is filled in step 17.
	// PUT /api/config refuses an openapi_url outside the app directory; config.json
	// gets the same rule. An env reference is checked once resolved, in
	// ResolveFrameworkPricingConfig.
	if fc := configData.FrameworkConfig; fc != nil && fc.Pricing != nil && fc.Pricing.OpenAPIURL != nil && !strings.HasPrefix(strings.TrimSpace(*fc.Pricing.OpenAPIURL), "env.") {
		if err := configstore.ValidateOpenAPIURL(*fc.Pricing.OpenAPIURL); err != nil {
			return nil, fmt.Errorf("openapi_url %w", err)
		}
	}
	if err := attachLiveStore(config); err != nil {
		return nil, err
	}
	// 12a. Feature flags, kept in the live store (nothing reads them before the server starts)
	if err := initFeatureFlags(ctx, config, &configData); err != nil {
		return nil, err
	}
	if err := initFrameworkConfig(ctx, config, &configData); err != nil {
		return nil, err
	}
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
	// 17. Live store, last, so it reads everything the steps above wrote to the config store.
	if err := loadLiveStore(ctx, config); err != nil {
		return nil, err
	}
	// Shared clients' tools, written to their rows in the background: a state table of the live
	// store, filled from the rows, since the clients' records carry no tools.
	sharedDiscoveries, err := mcpdiscovery.NewSharedStore(config.ConfigStore, config.LiveStore, logger)
	if err != nil {
		return nil, err
	}
	if err := sharedDiscoveries.Load(ctx); err != nil {
		return nil, err
	}
	config.MCPSharedDiscoveryStore = sharedDiscoveries
	// Every section the file has was synced over the store above, whatever its hash.
	if config.ConfigStore != nil && configData.isConfigJSONSourceOfTruth() {
		markConfigFileApplied()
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
	if config.ConfigStore != nil {
		if err := runEntityCutover(ctx, config.ConfigStore, logger); err != nil {
			return err
		}
	}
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

// applyClientConfigDefaults fills the defaults in for the fields cc leaves unset and reports
// whether it changed any.
func applyClientConfigDefaults(cc *configstore.ClientConfig) bool {
	changed := false
	if cc.InitialPoolSize == 0 {
		cc.InitialPoolSize = DefaultClientConfig.InitialPoolSize
		changed = true
	}
	if cc.MaxRequestBodySizeMB == 0 {
		cc.MaxRequestBodySizeMB = DefaultClientConfig.MaxRequestBodySizeMB
		changed = true
	}
	if cc.MCPAgentDepth == 0 {
		cc.MCPAgentDepth = DefaultClientConfig.MCPAgentDepth
		changed = true
	}
	if cc.RoutingChainMaxDepth == 0 {
		cc.RoutingChainMaxDepth = DefaultClientConfig.RoutingChainMaxDepth
		changed = true
	}
	if cc.MCPToolExecutionTimeout == 0 {
		cc.MCPToolExecutionTimeout = DefaultClientConfig.MCPToolExecutionTimeout
		changed = true
	}
	if cc.MCPCodeModeBindingLevel == "" {
		cc.MCPCodeModeBindingLevel = DefaultClientConfig.MCPCodeModeBindingLevel
		changed = true
	}
	if cc.AllowedOrigins == nil {
		cc.AllowedOrigins = DefaultClientConfig.AllowedOrigins
		changed = true
	}
	if cc.AllowedHeaders == nil {
		cc.AllowedHeaders = DefaultClientConfig.AllowedHeaders
		changed = true
	}
	if cc.EnableLogging == nil {
		cc.EnableLogging = new(true)
		changed = true
	}
	return changed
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
	if err := configstore.ValidateSafeguardThresholds(cc); err != nil {
		return err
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
	return strings.HasPrefix(returnURL, "/") && !strings.HasPrefix(returnURL, "//") && !strings.HasPrefix(returnURL, "/\\")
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
			config.boot.client = configData.Client
			applyClientConfigDefaults(config.boot.client)
			applyToolManagerToClientConfig(config.boot.client, toolManagerFromFile)
			config.boot.client.ConfigHash = fileHash
		} else {
			config.boot.client = new(DefaultClientConfig)
			applyToolManagerToClientConfig(config.boot.client, toolManagerFromFile)
			defaultHash, hashErr := toolManagerOnlyHash(toolManagerFromFile)
			if hashErr != nil {
				logger.Warn("failed to generate default client config hash: %v", hashErr)
			} else {
				config.boot.client.ConfigHash = defaultHash
			}
		}
		if err = persistReconciledClientConfig(ctx, config); err != nil {
			return err
		}
		if config.ConfigStore != nil && (configData.Client != nil || toolManagerFromFile != nil) {
			markConfigFileApplied()
		}
		return nil
	}
	// Case 2: Config exists in DB
	config.boot.client = clientConfig
	defaulted := applyClientConfigDefaults(config.boot.client)
	// Case 2a: No client section in the file. The DB config is kept, except that a
	// tool_manager_config the file changed since it was stored is applied, the same
	// file-wins rule Case 2b uses; an unchanged one keeps dashboard edits.
	if configData.Client == nil {
		if toolManagerFromFile == nil {
			logger.Debug("no client config in file, using DB config")
			return persistNormalizedClientConfig(ctx, config, defaulted)
		}
		tmHash, hashErr := toolManagerOnlyHash(toolManagerFromFile)
		if hashErr != nil {
			return fmt.Errorf("failed to hash mcp.tool_manager_config: %w", hashErr)
		}
		forceToolManagerSync := configData.isConfigJSONSourceOfTruth() && configData.sectionPresent("mcp")
		if !forceToolManagerSync && clientConfig.ConfigHash == tmHash {
			logger.Debug("mcp.tool_manager_config unchanged, keeping DB config")
			return persistNormalizedClientConfig(ctx, config, defaulted)
		}
		// A row stored by a release before #10771 carries legacyToolManagerOnlyHash of the
		// same file. The file did not change, so keep the DB config (and any dashboard
		// edits) and only move the stored hash forward.
		if !forceToolManagerSync && legacyToolManagerOnlyHashMatches(clientConfig.ConfigHash, toolManagerFromFile) {
			logger.Debug("mcp.tool_manager_config unchanged since it was stored under the previous hash, keeping DB config")
			config.boot.client.ConfigHash = tmHash
			return persistReconciledClientConfig(ctx, config)
		}
		logger.Info("mcp.tool_manager_config was updated in config.json, syncing. Note that: file config takes precedence.")
		applyToolManagerToClientConfig(config.boot.client, toolManagerFromFile)
		config.boot.client.ConfigHash = tmHash
		if err = persistReconciledClientConfig(ctx, config); err != nil {
			return err
		}
		markConfigFileApplied()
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
		if err = persistNormalizedClientConfig(ctx, config, defaulted); err != nil {
			return err
		}
	} else if !firstAdmin && !forceClientSync &&
		clientConfig.ConfigHash == baseHash && toolManagerFromFile != nil {
		// Legacy hash match (pre-upgrade): the stored hash covers only the client section and
		// matches the file, meaning the client section is unchanged. Only apply the tool manager
		// settings from the file so that client-section UI changes survive the upgrade.
		logger.Info("upgrading config hash to include mcp.tool_manager_config; applying tool manager settings from file, client config preserved from DB")
		applyToolManagerToClientConfig(config.boot.client, toolManagerFromFile)
		config.boot.client.ConfigHash = fileHash
		if err = persistReconciledClientConfig(ctx, config); err != nil {
			return err
		}
		markConfigFileApplied()
	} else {
		// Full hash mismatch - file changed, sync from file (file takes precedence)
		logger.Info("client config was updated in config.json, syncing. Note that: file config takes precedence.")
		noteConfigFileApplied("client_config", "client")
		sanitizeMCPExternalOAuthURLs(configData.Client)
		config.boot.client = configData.Client
		config.boot.client.ConfigHash = fileHash
		// Declared under mcp, not client: the client section replacing the row must not lift it.
		if config.boot.client.MCPMaxProtocolVersion == "" {
			config.boot.client.MCPMaxProtocolVersion = clientConfig.MCPMaxProtocolVersion
		}
		if config.boot.client.MCPServerMaxProtocolVersion == "" {
			config.boot.client.MCPServerMaxProtocolVersion = clientConfig.MCPServerMaxProtocolVersion
		}
		// An omitted auth mode would drop /mcp back to headers and break OAuth clients, so it
		// keeps the stored one unless the file owns the section.
		if !forceClientSync {
			if config.boot.client.MCPServerAuthMode == "" {
				config.boot.client.MCPServerAuthMode = clientConfig.MCPServerAuthMode
			}
			if config.boot.client.OAuth2ServerConfig == nil {
				config.boot.client.OAuth2ServerConfig = clientConfig.OAuth2ServerConfig
			}
		}
		applyClientConfigDefaults(config.boot.client)
		applyToolManagerToClientConfig(config.boot.client, toolManagerFromFile)
		if err = persistReconciledClientConfig(ctx, config); err != nil {
			return err
		}
		markConfigFileApplied()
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
// collector is left. PUT /api/config still refuses them. Reports whether it changed cc.
func dropDuplicateTelemetryDestinations(cc *configstore.ClientConfig) bool {
	if cc == nil {
		return false
	}
	gw := cc.OAuth2ServerConfig.ClaudeCodeGateway()
	if gw == nil || gw.Telemetry == nil {
		return false
	}
	dropped := gw.Telemetry.DropDuplicateDestinations()
	for _, i := range dropped {
		logger.Warn("skipping oauth2_server_config.gateways.claude_code.telemetry.destinations[%d]: its endpoint is listed more than once, so every entry for it is skipped; list each collector once", i)
	}
	paused := false
	if gw.Telemetry.Enabled && len(gw.Telemetry.Destinations) == 0 {
		gw.Telemetry.Enabled = false
		paused = true
		logger.Warn("pausing oauth2_server_config.gateways.claude_code.telemetry: no collector is left after skipping repeated ones")
	}
	return len(dropped) > 0 || paused
}

// persistNormalizedClientConfig writes the client config loadClientConfig kept from the database
// when boot changed it: defaults filled in for unset fields (defaulted) or repeated telemetry
// collectors dropped. The client settings record is read from that row, so it then holds what
// boot settled on; a row boot left as it was is not written.
func persistNormalizedClientConfig(ctx context.Context, config *Config, defaulted bool) error {
	if !dropDuplicateTelemetryDestinations(config.boot.client) && !defaulted {
		return nil
	}
	return persistReconciledClientConfig(ctx, config)
}

// persistReconciledClientConfig validates the client config loadClientConfig
// settled on, then writes it to the store. LoadConfig validates it again once
// loading finishes; checking first as well keeps a value startup would reject
// out of the store, so correcting config.json is enough to recover.
func persistReconciledClientConfig(ctx context.Context, config *Config) error {
	dropDuplicateTelemetryDestinations(config.boot.client)
	if err := validateClientConfig(config.boot.client); err != nil {
		return err
	}
	if config.ConfigStore == nil {
		return nil
	}
	if err := config.ConfigStore.UpdateClientConfig(ctx, config.boot.client); err != nil {
		return fmt.Errorf("failed to update client config: %w", err)
	}
	return nil
}

// toolManagerOnlyHash is the config hash of a file with an mcp.tool_manager_config
// and no client section. Case 1 of loadClientConfig stores it and Case 2a compares
// against it. It hashes only what the file sets, so changing a DefaultClientConfig
// default does not change it and cannot read as a file edit that overwrites
// dashboard settings: a zero ClientConfig plus tm, which keeps the presence rules
// GenerateClientConfigHashWithToolManager applies, and tm's own JSON, so every field
// tm carries (the instruction caps included, and any field added later) is covered.
// The result is tagged so it never equals the hash of a client section: a section
// added later whose hashed values are all zero (an invalid negative limit, say) is
// a file edit Case 2b must apply and validate, not a match that keeps the stored row.
func toolManagerOnlyHash(tm *schemas.MCPToolManagerConfig) (string, error) {
	base, err := new(configstore.ClientConfig).GenerateClientConfigHashWithToolManager(tm)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte("toolManagerOnly:" + base))
	if tm != nil {
		file := *tm
		// The allowlist's order carries no meaning, as in the base hash.
		file.OAuthPrivateAllowlist = slices.Clone(tm.OAuthPrivateAllowlist)
		slices.Sort(file.OAuthPrivateAllowlist)
		data, err := json.Marshal(file)
		if err != nil {
			return "", err
		}
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// legacyDefaultMCPToolExecutionTimeout is the global MCP tool timeout default (seconds)
// releases before #10771 used, and so the one legacyToolManagerOnlyHash applies.
const legacyDefaultMCPToolExecutionTimeout = 30

// legacyToolManagerOnlyHashMatches reports whether stored is toolManagerOnlyHash(tm) as
// releases before #10771 computed it: the default client config, with the 30s tool
// timeout default, and tm applied. Rows those releases stored carry it until their first
// start under the current hash moves it forward.
func legacyToolManagerOnlyHashMatches(stored string, tm *schemas.MCPToolManagerConfig) bool {
	cc := new(DefaultClientConfig)
	applyToolManagerToClientConfig(cc, tm)
	if tm.ToolExecutionTimeout.D() <= 0 {
		cc.MCPToolExecutionTimeout = legacyDefaultMCPToolExecutionTimeout
	}
	legacy, err := cc.GenerateClientConfigHashWithToolManager(tm)
	return err == nil && legacy == stored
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

// loadProviders loads and merges providers from file with store using hash reconciliation. A
// provider's configuration and its keys are kept in two maps keyed by provider, read from the
// store's provider and key rows and from config.json, where ConfigData has already split them.
func loadProviders(ctx context.Context, config *Config, configData *ConfigData) error {
	var providersInConfigStore map[schemas.ModelProvider]configstore.ProviderConfig
	keysInConfigStore := make(map[schemas.ModelProvider][]schemas.Key)
	if config.ConfigStore != nil {
		logger.Debug("getting providers config from store")
		var err error
		providersInConfigStore, keysInConfigStore, err = readStoredProviders(ctx, config.ConfigStore)
		if err != nil {
			logger.Warn("failed to get providers config from store: %v", err)
		}
	}
	if providersInConfigStore == nil {
		logger.Debug("no providers config found in store, processing from config file")
		providersInConfigStore = make(map[schemas.ModelProvider]configstore.ProviderConfig)
	}
	fileApplied := false
	existingProvidersForPrune, existingKeysForPrune := providersInConfigStore, keysInConfigStore
	providersSectionPresent := configData.sectionPresent("providers")
	if configData.isConfigJSONSourceOfTruth() && providersSectionPresent {
		logger.Debug("source_of_truth=config.json: syncing providers exactly from config file")
		authoritativeProviders := make(map[schemas.ModelProvider]configstore.ProviderConfig, len(configData.Providers))
		authoritativeKeys := make(map[schemas.ModelProvider][]schemas.Key, len(configData.Providers))
		for providerName, providerCfgInFile := range configData.Providers {
			provider := schemas.ModelProvider(strings.ToLower(providerName))
			existingCfg, exists := providersInConfigStore[provider]
			processAuthoritativeProvider(providerName, providerCfgInFile, configData.ProviderKeys[providerName], existingCfg, keysInConfigStore[provider], exists, authoritativeProviders, authoritativeKeys)
		}
		providersInConfigStore, keysInConfigStore = authoritativeProviders, authoritativeKeys
	} else {
		// Process provider configurations from file
		if len(configData.Providers) > 0 {
			for providerName, providerCfgInFile := range configData.Providers {
				applied, err := processProvider(config, providerName, providerCfgInFile, configData.ProviderKeys[providerName], providersInConfigStore, keysInConfigStore)
				if err != nil {
					logger.Warn("failed to process provider %s: %v", providerName, err)
				}
				fileApplied = fileApplied || applied
			}
		} else if len(providersInConfigStore) == 0 && (!configData.isConfigJSONSourceOfTruth() || providersSectionPresent) {
			// No providers in file and none in DB — auto-detect from environment
			autoDetectProviders(providersInConfigStore, keysInConfigStore)
		}
	}
	// Update store and config
	if config.ConfigStore != nil {
		logger.Debug("updating providers config in store")
		var err error
		if configData.isConfigJSONSourceOfTruth() && providersSectionPresent {
			err = syncAuthoritativeProvidersInStore(ctx, config.ConfigStore, existingProvidersForPrune, existingKeysForPrune, providersInConfigStore, keysInConfigStore)
		} else {
			err = config.ConfigStore.UpdateProvidersConfig(ctx, providersInConfigStore, keysInConfigStore)
		}
		if err != nil {
			logger.Fatal("failed to update providers config: %v", err)
		}
		if err == nil && fileApplied {
			markConfigFileApplied()
		}
	}
	config.boot.providers = providersInConfigStore
	config.boot.providerKeys = keysInConfigStore
	return nil
}

// readStoredProviders reads every stored provider's configuration and, in one more query, the keys
// of all of them in creation order, grouped by provider: the two reads the provider read with its
// keys preloaded made. When either read fails it answers nil providers, an empty key map and the
// error, so the caller handles it as a store with no providers.
func readStoredProviders(ctx context.Context, store configstore.ConfigStore) (map[schemas.ModelProvider]configstore.ProviderConfig, map[schemas.ModelProvider][]schemas.Key, error) {
	providers, err := store.GetProvidersConfig(ctx)
	if err != nil {
		return nil, make(map[schemas.ModelProvider][]schemas.Key), err
	}
	keys, err := StoredProviderKeys(ctx, store, providers)
	if err != nil {
		return nil, make(map[schemas.ModelProvider][]schemas.Key), err
	}
	return providers, keys, nil
}

// StoredProviderKeys reads the keys of every provider in providers from the config store in one
// query, each provider's keys in creation order. A provider without keys has no entry.
func StoredProviderKeys(ctx context.Context, store configstore.ConfigStore, providers map[schemas.ModelProvider]configstore.ProviderConfig) (map[schemas.ModelProvider][]schemas.Key, error) {
	keys := make(map[schemas.ModelProvider][]schemas.Key, len(providers))
	if len(providers) == 0 {
		return keys, nil
	}
	names := make([]string, 0, len(providers))
	for provider := range providers {
		names = append(names, string(provider))
	}
	rows, err := registry.ProviderKeysByProviders(ctx, store.DB(), names)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		keys[row.Provider] = append(keys[row.Provider], row.Key)
	}
	return keys, nil
}

// syncAuthoritativeProvidersInStore persists providers and their keys and deletes DB-only
// providers and keys.
func syncAuthoritativeProvidersInStore(
	ctx context.Context,
	store configstore.ConfigStore,
	existingProviders map[schemas.ModelProvider]configstore.ProviderConfig,
	existingKeys map[schemas.ModelProvider][]schemas.Key,
	authoritativeProviders map[schemas.ModelProvider]configstore.ProviderConfig,
	authoritativeKeys map[schemas.ModelProvider][]schemas.Key,
) error {
	return store.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		for provider := range existingProviders {
			if _, keepProvider := authoritativeProviders[provider]; !keepProvider {
				if err := store.DeleteProvider(ctx, provider, tx); err != nil {
					return err
				}
				continue
			}
			keepKeys := make(map[string]bool, len(authoritativeKeys[provider]))
			for _, key := range authoritativeKeys[provider] {
				if key.ID != "" {
					keepKeys[key.ID] = true
				}
			}
			for _, key := range existingKeys[provider] {
				if key.ID != "" && !keepKeys[key.ID] {
					if err := store.DeleteProviderKey(ctx, provider, key.ID, tx); err != nil {
						return err
					}
				}
			}
		}
		return store.UpdateProvidersConfig(ctx, authoritativeProviders, authoritativeKeys, tx)
	})
}

// processProvider processes a single provider configuration from config file, with keysInFile
// the keys config.json declares for it, and returns whether it or any of its keys was taken from
// the file.
func processProvider(
	_ *Config,
	providerName string,
	providerCfgInFile configstore.ProviderConfig,
	keysInFile []schemas.Key,
	providersInConfigStore map[schemas.ModelProvider]configstore.ProviderConfig,
	keysInConfigStore map[schemas.ModelProvider][]schemas.Key,
) (bool, error) {
	provider := schemas.ModelProvider(strings.ToLower(providerName))

	if err := ValidateCustomProvider(providerCfgInFile, provider); err != nil {
		return false, err
	}
	if err := providerCfgInFile.Passthrough.Validate(); err != nil {
		return false, fmt.Errorf("invalid passthrough for provider %s: %w", provider, err)
	}
	if err := providerCfgInFile.OnClientDisconnect.Validate(); err != nil {
		return false, fmt.Errorf("invalid on_client_disconnect for provider %s: %w", provider, err)
	}
	if !providerCfgInFile.RawRequestResponseMode.IsValid() {
		return false, fmt.Errorf("invalid raw_request_response_mode %q for provider %s: must be \"all\" or \"errors_only\"", providerCfgInFile.RawRequestResponseMode, provider)
	}

	baseProvider := provider
	if providerCfgInFile.CustomProviderConfig != nil && providerCfgInFile.CustomProviderConfig.BaseProviderType != "" {
		baseProvider = providerCfgInFile.CustomProviderConfig.BaseProviderType
	}

	// Process environment variables in keys (including key-level configs)
	for i, providerKeyInFile := range keysInFile {
		if providerKeyInFile.ID == "" {
			keysInFile[i].ID = uuid.NewString()
		}
		if err := providerKeyInFile.Aliases.Validate(baseProvider); err != nil {
			return false, fmt.Errorf("invalid aliases for key %q in provider %s: %w", providerKeyInFile.Name, provider, err)
		}
		if err := schemas.ValidateKeyServiceTier(baseProvider, providerKeyInFile.ServiceTier); err != nil {
			return false, fmt.Errorf("invalid key %q in provider %s: %w", providerKeyInFile.Name, provider, err)
		}
	}
	// Generate hash from config.json provider config
	fileProviderConfigHash, err := providerCfgInFile.GenerateConfigHash(string(provider))
	if err != nil {
		logger.Warn("failed to generate config hash for %s: %v", provider, err)
	}
	providerCfgInFile.ConfigHash = fileProviderConfigHash
	// Merge with existing config using hash-based reconciliation
	return mergeProviderWithHash(provider, providerCfgInFile, keysInFile, providersInConfigStore, keysInConfigStore), nil
}

// processAuthoritativeProvider adds one config.json provider, with keysInFile its keys, to the
// authoritative provider and key sets. existingCfg and existingKeys are the stored provider's,
// when exists.
func processAuthoritativeProvider(
	providerName string,
	providerCfgInFile configstore.ProviderConfig,
	keysInFile []schemas.Key,
	existingCfg configstore.ProviderConfig,
	existingKeys []schemas.Key,
	exists bool,
	providers map[schemas.ModelProvider]configstore.ProviderConfig,
	keys map[schemas.ModelProvider][]schemas.Key,
) {
	provider := schemas.ModelProvider(strings.ToLower(providerName))
	if err := ValidateCustomProvider(providerCfgInFile, provider); err != nil {
		logger.Warn("invalid custom provider config for %s (writing through): %v", provider, err)
	}
	if err := providerCfgInFile.Passthrough.Validate(); err != nil {
		logger.Warn("invalid passthrough for provider %s (writing through): %v", provider, err)
	}
	if err := providerCfgInFile.OnClientDisconnect.Validate(); err != nil {
		logger.Warn("invalid on_client_disconnect for provider %s (writing through): %v", provider, err)
	}
	if !providerCfgInFile.RawRequestResponseMode.IsValid() {
		logger.Warn("invalid raw_request_response_mode %q for provider %s (writing through): must be \"all\" or \"errors_only\"", providerCfgInFile.RawRequestResponseMode, provider)
	}
	baseProvider := provider
	if providerCfgInFile.CustomProviderConfig != nil && providerCfgInFile.CustomProviderConfig.BaseProviderType != "" {
		baseProvider = providerCfgInFile.CustomProviderConfig.BaseProviderType
	}
	for i, providerKeyInFile := range keysInFile {
		if providerKeyInFile.ID == "" {
			keysInFile[i].ID = uuid.NewString()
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
		keysInFile = mergeProviderKeys(provider, keysInFile, existingKeys)
		providerCfgInFile.Status = existingCfg.Status
		providerCfgInFile.Description = existingCfg.Description
	}
	providers[provider] = providerCfgInFile
	keys[provider] = keysInFile
}

// mergeProviderWithHash merges provider config, with keysInFile its config.json keys, into the
// stored providers and their keys using hash-based reconciliation, and returns whether the
// provider or any of its keys was taken from the file.
func mergeProviderWithHash(
	provider schemas.ModelProvider,
	providerCfgInFile configstore.ProviderConfig,
	keysInFile []schemas.Key,
	providersInConfigStore map[schemas.ModelProvider]configstore.ProviderConfig,
	keysInConfigStore map[schemas.ModelProvider][]schemas.Key,
) bool {
	existingCfg, exists := providersInConfigStore[provider]
	if !exists {
		// New provider - add from config.json
		providersInConfigStore[provider] = providerCfgInFile
		keysInConfigStore[provider] = keysInFile
		noteConfigFileApplied("provider", string(provider))
		return true
	}
	existingKeys := keysInConfigStore[provider]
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
		keysInConfigStore[provider], _ = reconcileProviderKeys(provider, keysInFile, existingKeys)
		providersInConfigStore[provider] = providerCfgInFile
		return true
	} else if !hashMatches {
		// Hash mismatch - config.json was changed, sync from file
		logger.Debug("config hash mismatch for provider %s, syncing from config file", provider)
		noteConfigFileApplied("provider", string(provider))
		keysInConfigStore[provider] = mergeProviderKeys(provider, keysInFile, existingKeys)
		providersInConfigStore[provider] = providerCfgInFile
		return true
	}
	// Provider hash matches - but still check individual keys
	logger.Debug("config hash matches for provider %s, checking individual keys", provider)
	mergedKeys, applied := reconcileProviderKeys(provider, keysInFile, existingKeys)
	keysInConfigStore[provider] = mergedKeys
	providersInConfigStore[provider] = existingCfg
	return applied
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
					Name:                    dbKey.Name,
					Value:                   dbKey.Value,
					Models:                  dbKey.Models,
					BlacklistedModels:       dbKey.BlacklistedModels,
					Weight:                  dbKey.Weight,
					AzureKeyConfig:          dbKey.AzureKeyConfig,
					VertexKeyConfig:         dbKey.VertexKeyConfig,
					BedrockKeyConfig:        dbKey.BedrockKeyConfig,
					BedrockMantleKeyConfig:  dbKey.BedrockMantleKeyConfig,
					SageMakerKeyConfig:      dbKey.SageMakerKeyConfig,
					ReplicateKeyConfig:      dbKey.ReplicateKeyConfig,
					Aliases:                 dbKey.Aliases,
					VLLMKeyConfig:           dbKey.VLLMKeyConfig,
					OllamaKeyConfig:         dbKey.OllamaKeyConfig,
					SGLKeyConfig:            dbKey.SGLKeyConfig,
					DatabricksKeyConfig:     dbKey.DatabricksKeyConfig,
					CloudflareKeyConfig:     dbKey.CloudflareKeyConfig,
					CoreWeaveForgeKeyConfig: dbKey.CoreWeaveForgeKeyConfig,
					AnthropicKeyConfig:      dbKey.AnthropicKeyConfig,
					OAuthKeyConfig:          dbKey.OAuthKeyConfig,
					Enabled:                 dbKey.Enabled,
					UseForBatchAPI:          dbKey.UseForBatchAPI,
					UseAnthropicEndpoints:   dbKey.UseAnthropicEndpoints,
					DisableContentLogging:   dbKey.DisableContentLogging,
					ServiceTier:             dbKey.ServiceTier,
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

// reconcileProviderKeys reconciles keys when provider hash matches. It returns the merged keys and whether any of
// them was taken from the file.
func reconcileProviderKeys(provider schemas.ModelProvider, keysInConfigJSON, dbKeys []schemas.Key) ([]schemas.Key, bool) {
	applied := false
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
					applied = true
					fileKey.ID = dbKey.ID
					fileKey.ConfigHash = fileKeyHash
					fileKey.Status = dbKey.Status
					fileKey.Description = dbKey.Description
					mergedKeys = append(mergedKeys, fileKey)
				}
			} else {
				// No stored hash (legacy) - fall back to generating fresh hash for comparison
				dbKeyHash, err := configstore.GenerateKeyHash(schemas.Key{
					Name:                    dbKey.Name,
					Value:                   dbKey.Value,
					Models:                  dbKey.Models,
					BlacklistedModels:       dbKey.BlacklistedModels,
					Weight:                  dbKey.Weight,
					AzureKeyConfig:          dbKey.AzureKeyConfig,
					VertexKeyConfig:         dbKey.VertexKeyConfig,
					BedrockKeyConfig:        dbKey.BedrockKeyConfig,
					BedrockMantleKeyConfig:  dbKey.BedrockMantleKeyConfig,
					SageMakerKeyConfig:      dbKey.SageMakerKeyConfig,
					ReplicateKeyConfig:      dbKey.ReplicateKeyConfig,
					Aliases:                 dbKey.Aliases,
					VLLMKeyConfig:           dbKey.VLLMKeyConfig,
					OllamaKeyConfig:         dbKey.OllamaKeyConfig,
					SGLKeyConfig:            dbKey.SGLKeyConfig,
					DatabricksKeyConfig:     dbKey.DatabricksKeyConfig,
					CloudflareKeyConfig:     dbKey.CloudflareKeyConfig,
					CoreWeaveForgeKeyConfig: dbKey.CoreWeaveForgeKeyConfig,
					AnthropicKeyConfig:      dbKey.AnthropicKeyConfig,
					OAuthKeyConfig:          dbKey.OAuthKeyConfig,
					Enabled:                 dbKey.Enabled,
					UseForBatchAPI:          dbKey.UseForBatchAPI,
					UseAnthropicEndpoints:   dbKey.UseAnthropicEndpoints,
					DisableContentLogging:   dbKey.DisableContentLogging,
					ServiceTier:             dbKey.ServiceTier,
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
					applied = true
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
		applied = true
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
	return mergedKeys, applied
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
	if config.boot != nil && configData.MCP != nil {
		config.boot.virtualMCPs = configData.MCP.VirtualMCPs
	}
	if config.ConfigStore == nil {
		if configData.MCP != nil && len(configData.MCP.ClientConfigs) > 0 {
			logger.Warn("config store is disabled - MCP manager will not be initialized. MCP clients require config store for persistence.")
		}
		return
	}
	// Validate MCP client names from config file before processing
	if configData.MCP != nil && len(configData.MCP.ClientConfigs) > 0 {
		// Matched the way the sync will match: by name, then, where config.json is
		// the source of truth, by declared client_id (syncMCPConfigFromFile).
		storedByName := map[string]*schemas.MCPClientConfig{}
		storedByID := map[string]*schemas.MCPClientConfig{}
		if rows, err := config.ConfigStore.GetMCPClients(ctx); err == nil {
			for i := range rows {
				stored := configstore.MCPClientConfigFromTable(&rows[i])
				storedByName[stored.Name] = &stored
				if stored.ID != "" {
					storedByID[stored.ID] = &stored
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
			flagErr := c.ServerTypeOnSlug.Validate()
			if flagErr == nil {
				flagErr = c.LastUserCredential.Validate()
			}
			if flagErr == nil {
				flagErr = mcp.ValidatePerUserDiscovery(c)
			}
			if flagErr == nil {
				flagErr = mcp.ValidateLastUserCredential(c)
			}
			if flagErr != nil {
				logger.Error("skipping MCP client config %q from config file: %v; an existing client keeps its stored configuration", c.Name, flagErr)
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
				if err := prepareOpenAPIClientFromFile(c, config.ConfigDir(), mcpOpenAPIMaxSpecBytes(config.ClientSettings())); err != nil {
					logger.Error("skipping MCP client config %q from config file: %v; an existing client keeps its stored configuration", c.Name, err)
					configData.rejectMCPClient(c)
					continue
				}
			}
			valid = append(valid, c)
		}
		configData.MCP.ClientConfigs = valid
	}

	var stored []*schemas.MCPClientConfig
	if config.ConfigStore != nil {
		logger.Debug("getting MCP config from store")
		tableMCPConfig, err := config.ConfigStore.GetMCPConfig(ctx)
		if err != nil {
			logger.Warn("failed to get MCP config from store: %v", err)
		} else if tableMCPConfig != nil {
			config.MCPConfig = tableMCPConfig
			if rows, err := config.ConfigStore.GetMCPClients(ctx); err != nil {
				logger.Warn("failed to get MCP clients from store: %v", err)
			} else {
				stored = make([]*schemas.MCPClientConfig, 0, len(rows))
				for i := range rows {
					client := configstore.MCPClientConfigFromTable(&rows[i])
					stored = append(stored, &client)
				}
			}
		}
	}

	if config.MCPConfig != nil {
		config.boot.mcpClients = stored
		// Merge with config file if present
		if configData.MCP != nil {
			if configData.isConfigJSONSourceOfTruth() && configData.sectionPresent("mcp") {
				syncMCPConfigFromFile(ctx, config, configData, stored)
			} else {
				mergeMCPConfig(ctx, config, configData, stored)
			}
		}
	} else if configData.MCP != nil {
		// MCP config not in store, use config file
		logger.Debug("no MCP config found in store, processing from config file")
		config.MCPConfig = &configData.MCP.MCPConfig
		config.boot.mcpClients = configData.MCP.ClientConfigs
		if config.ConfigStore != nil {
			logger.Debug("updating MCP config in store")
			for _, clientConfig := range configData.MCP.ClientConfigs {
				if clientConfig != nil {
					if clientConfig.ID == "" {
						clientConfig.ID = uuid.NewString()
					}
					createFileMCPClient(ctx, config.ConfigStore, clientConfig)
				}
			}
		}
	}
	var fileMCPSettings *schemas.MCPConfig
	if configData.MCP != nil {
		fileMCPSettings = &configData.MCP.MCPConfig
	}
	applyMCPGlobalSettingsToClientConfig(ctx, config, fileMCPSettings, configData.isConfigJSONSourceOfTruth() && configData.sectionPresent("mcp"))

	// Reconcile Virtual MCPs declared under mcp.virtual_mcps. This runs after client configs are
	// synced so tool specs can resolve their source MCP clients by name. forceFileSync makes
	// config.json authoritative for the virtual_mcps subsection.
	if configData.MCP != nil {
		forceFileSync := configData.isConfigJSONSourceOfTruth() && configData.mcpSectionPresent("virtual_mcps")
		config.rememberFileVirtualMCPs(configData.MCP.VirtualMCPs)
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

// pinnedPerUserDiscoveryError checks fileClient's per_user_discovery and
// last_user_credential against the auth and connection types its existing
// client keeps, which pinMCPClientImmutableFields will pin it to. Loading
// checked them against the types the file declares; a block that declares
// others would otherwise store a setting on a client it cannot apply to, which
// then fails to load at every boot. An unset setting stays valid: it keeps or
// clears the stored value.
func pinnedPerUserDiscoveryError(fileClient, existing *schemas.MCPClientConfig) error {
	pinned := &schemas.MCPClientConfig{
		Name:               fileClient.Name,
		AuthType:           existing.AuthType,
		ConnectionType:     existing.ConnectionType,
		PerUserDiscovery:   fileClient.PerUserDiscovery,
		LastUserCredential: fileClient.LastUserCredential,
	}
	if err := mcp.ValidatePerUserDiscovery(pinned); err != nil {
		return err
	}
	return mcp.ValidateLastUserCredential(pinned)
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
//   - PendingOAuthConfig stays whatever the store holds: the stash declared
//     at creation while verification is pending, nil once the OAuth callback
//     has cleared it.
//
// What the client discovered needs no carrying: the row update leaves the
// discovery columns alone when the row it is given carries none.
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
	row.PendingOAuthConfig = clientConfig.PendingOAuthConfig
	row.NeedsSessionStickiness = clientConfig.NeedsSessionStickiness
	row.RequirePublicTarget = clientConfig.RequirePublicTarget
	row.MaxProtocolVersion = clientConfig.MaxProtocolVersion
	row.PromptsToExpose = clientConfig.PromptsToExpose
	row.ResourcesToExpose = clientConfig.ResourcesToExpose
	row.PerUserDiscovery = clientConfig.PerUserDiscovery
	row.LastUserCredential = clientConfig.LastUserCredential
}

// mcpClientPerUserDiscoveryOn reports whether c has per_user_discovery on.
func mcpClientPerUserDiscoveryOn(c *schemas.MCPClientConfig) bool {
	return c != nil && c.PerUserDiscovery != nil && *c.PerUserDiscovery
}

// readBackPerUserDiscoveryChange copies onto client what turning
// per_user_discovery on or off reset in its stored row (see the store's
// UpdateMCPClientConfig): the record of its admin step. The runtime drops the
// discovery the row no longer has when it takes the change.
func readBackPerUserDiscoveryChange(ctx context.Context, store configstore.ConfigStore, client *schemas.MCPClientConfig) {
	stored, err := store.GetMCPClientByID(ctx, client.ID)
	if err != nil {
		logger.Warn("failed to read back MCP client %q after per_user_discovery changed: %v", client.Name, err)
		return
	}
	client.PendingVerification = stored.AwaitsAdminVerification()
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

// mergeMCPConfig merges the MCP clients in config.json with the stored ones, stored, and leaves
// the merged list in config.boot.mcpClients.
func mergeMCPConfig(ctx context.Context, config *Config, configData *ConfigData, stored []*schemas.MCPClientConfig) {
	logger.Debug("merging MCP config from config file with store")

	if configData.MCP == nil {
		return
	}
	tempMCPConfig := configData.MCP
	config.MCPConfig = &tempMCPConfig.MCPConfig
	// Merge client configs by name with hash-based reconciliation.
	clientConfigsToAdd := make([]*schemas.MCPClientConfig, 0)
	clientConfigsToUpdate := make([]configstoreTables.TableMCPClient, 0)
	perUserDiscoveryChanged := make(map[string]*schemas.MCPClientConfig)
	clientHashUpgrades := make(map[string][2]string) // client ID -> stored older-form hash and its current form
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
		for i, existingClientConfig := range stored {
			if existingClientConfig == nil {
				continue
			}
			if newClientConfig.Name != "" && existingClientConfig.Name == newClientConfig.Name {
				found = true
				if existingClientConfig.ConfigHash != fileHash {
					if legacy, err := configstore.MCPClientHashMatchesLegacy(fileClientRow, existingClientConfig.ConfigHash, existingClientConfig.IsCodeModeClient); err == nil && legacy {
						// Same file client, hashed by an older build: keep the stored edits and move the stored
						// hash to the current form so this runs once. That build never stored the file's prices,
						// so when the file prices a tool the stored row does not, the stored row with those
						// prices added (a stored price wins) and the new hash is one update, like a file edit.
						logger.Debug("MCP client %q carries a hash from an older build, keeping DB config", newClientConfig.Name)
						if row, filled := mcpClientRowWithFilePrices(existingClientConfig, newClientConfig.ToolPricing, fileHash); filled {
							clientConfigsToUpdate = append(clientConfigsToUpdate, row)
						} else {
							clientHashUpgrades[existingClientConfig.ID] = [2]string{existingClientConfig.ConfigHash, fileHash}
						}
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
					// server-side verification state (authorized OAuth link)
					// the file cannot express, so a config edit does not reset
					// a verified client.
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
					stored[i] = newClientConfig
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
	// Add new client configs to existing ones. The file block keeps the merged list too, as later
	// boot steps read it from there.
	tempMCPConfig.ClientConfigs = append(stored, clientConfigsToAdd...)
	config.boot.mcpClients = tempMCPConfig.ClientConfigs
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
				continue
			}
			markConfigFileApplied()
			if client := perUserDiscoveryChanged[update.ClientID]; client != nil {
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

// mcpClientRowWithFilePrices returns the row to write when filePrices prices a tool stored does not: stored's
// own fields with those prices added, a stored price winning, under hash. It reports false, changing nothing,
// when there is no price to add or stored does not convert to a row. On true, stored carries the merged
// prices too, so the client the boot keeps matches the row written.
func mcpClientRowWithFilePrices(stored *schemas.MCPClientConfig, filePrices map[string]float64, hash string) (configstoreTables.TableMCPClient, bool) {
	if len(filePrices) == 0 {
		return configstoreTables.TableMCPClient{}, false
	}
	merged := maps.Clone(filePrices)
	maps.Copy(merged, stored.ToolPricing)
	if len(merged) == len(stored.ToolPricing) {
		return configstoreTables.TableMCPClient{}, false
	}
	priced := *stored
	priced.ToolPricing = merged
	row, err := mcpClientConfigToTable(&priced)
	if err != nil {
		logger.Warn("cannot add config.json tool prices to MCP client %q: %v", stored.Name, err)
		return configstoreTables.TableMCPClient{}, false
	}
	// UpdateMCPClientConfig writes these columns too, and the conversion leaves them out, so they would be
	// cleared without the stored values.
	row.TLSConfig = priced.TLSConfig
	row.MaxInstructionsLength = priced.MaxInstructionsLength
	row.ConfigHash = hash
	stored.ToolPricing = merged
	return row, true
}

// createFileMCPClient stores a config.json MCP client. When a node booting at the same time stored it
// first, the client takes that row's ID and slug, so every node serves it under the same identity.
func createFileMCPClient(ctx context.Context, store configstore.ConfigStore, client *schemas.MCPClientConfig) {
	err := store.CreateMCPClientConfig(ctx, client, nil) // a config.json client carries no discovery
	if err == nil {
		markConfigFileApplied()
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
	if config == nil || config.boot == nil || config.boot.client == nil || mcpCfg == nil {
		return
	}

	// Backfill MCPConfig.ToolManagerConfig from ClientConfig so bifrost.Init always receives
	// the authoritative values (which may be DB values preserved by hash reconciliation in
	// loadClientConfig, or file values applied there on hash mismatch).
	// Allocate if absent so bifrost.Init never falls back to hardcoded defaults.
	if mcpCfg.ToolManagerConfig == nil {
		mcpCfg.ToolManagerConfig = &schemas.MCPToolManagerConfig{}
	}
	mcpCfg.ToolManagerConfig.MaxAgentDepth = config.boot.client.MCPAgentDepth
	mcpCfg.ToolManagerConfig.ToolExecutionTimeout = schemas.Duration(
		time.Duration(config.boot.client.MCPToolExecutionTimeout) * time.Second,
	)
	mcpCfg.ToolManagerConfig.CodeModeBindingLevel = schemas.CodeModeBindingLevel(
		config.boot.client.MCPCodeModeBindingLevel,
	)
	mcpCfg.ToolManagerConfig.DisableAutoToolInject = config.boot.client.MCPDisableAutoToolInject
	mcpCfg.ToolManagerConfig.MaxInstructionsPerClient = config.boot.client.MCPMaxInstructionsPerClient
	mcpCfg.ToolManagerConfig.MaxInstructionsTotal = config.boot.client.MCPMaxInstructionsTotal
	mcpCfg.ToolManagerConfig.CodeModeLimits = config.boot.client.MCPCodeModeLimits
	mcpCfg.ToolManagerConfig.OAuthPrivateAllowlist = config.boot.client.MCPOAuthPrivateAllowlist

	persist := func() {
		if config.ConfigStore != nil {
			if err := config.ConfigStore.UpdateClientConfig(ctx, config.boot.client); err != nil {
				logger.Warn("failed to update client config with MCP global settings: %v", err)
				return
			}
			markConfigFileApplied()
		}
	}
	protocolVersionChanged := applyMCPMaxProtocolVersion(config.boot.client, mcpCfg)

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
		if config.boot.client.MCPToolSyncInterval > 0 {
			mcpCfg.ToolSyncInterval = time.Duration(config.boot.client.MCPToolSyncInterval) * time.Minute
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
			if config.boot.client.MCPToolSyncInterval != 0 {
				config.boot.client.MCPToolSyncInterval = 0
				changed = true
			}
		} else if config.boot.client.MCPToolSyncInterval > 0 {
			// The store is authoritative: carry its value into the MCPConfig
			// bifrost.Init receives and leave the stored setting alone. An
			// absent file value is not an instruction to clear a UI edit.
			mcpCfg.ToolSyncInterval = time.Duration(config.boot.client.MCPToolSyncInterval) * time.Minute
		}
	case mcpCfg.ToolSyncInterval > 0:
		syncMinutes := int(mcpCfg.ToolSyncInterval / time.Minute)
		if config.boot.client.MCPToolSyncInterval != syncMinutes {
			config.boot.client.MCPToolSyncInterval = syncMinutes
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

// mcpClientConfigToTable converts a config.json MCP client into the row the store writes, refusing
// settings the store cannot hold. The row carries no discovery, so an update written with it keeps
// the discovery the stored row holds.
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
		LastUserCredential:     clientConfig.LastUserCredential,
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
		PerUserHeaderKeys:      mcputils.CanonicalizeHeaderKeys(clientConfig.PerUserHeaderKeys),
		TokenExchange:          clientConfig.TokenExchange,
		ClientCredentials:      clientConfig.ClientCredentials,
		AWSSigV4:               clientConfig.AWSSigV4,
		PendingOAuthConfig:     clientConfig.PendingOAuthConfig,
		OpenAPIConfig:          clientConfig.OpenAPIConfig,
		ConfigHash:             clientConfig.ConfigHash,
	}, nil
}

// syncMCPConfigFromFile replaces the stored MCP clients, stored, with the clients declared in
// config.json, and leaves the clients the runtime is handed in config.boot.mcpClients.
//
// Unlike the provider/plugin/governance syncs, this reconciliation is intentionally
// best-effort rather than transactional: the MCP store methods (Create/Update/Delete
// MCPClientConfig) do not accept an enclosing tx, and each client is reconciled
// independently so a single malformed client only logs a warning instead of aborting
// startup. An all-or-nothing transaction is incompatible with that warn-and-continue
// behavior, and blocking boot on one bad MCP entry is the worse failure mode here.
func syncMCPConfigFromFile(ctx context.Context, config *Config, configData *ConfigData, stored []*schemas.MCPClientConfig) {
	logger.Debug("source_of_truth=config.json: syncing MCP config exactly from config file")
	if configData.MCP == nil {
		return
	}
	fileMCPConfig := configData.MCP
	existingByName := make(map[string]*schemas.MCPClientConfig, len(stored))
	existingByID := make(map[string]*schemas.MCPClientConfig, len(stored))
	for _, existing := range stored {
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
			// server-side verification state (authorized OAuth link) the
			// file cannot express, so the every-boot overwrite does not
			// reset a verified client. The advisory log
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
		for _, existing := range stored {
			if existing == nil || existing.ID == "" || keepIDs[existing.ID] {
				continue
			}
			if err := config.ConfigStore.DeleteMCPClientConfig(ctx, existing.ID); err != nil {
				// Memory loads from the config store, so a client whose row survives stays loaded
				// and connected until a later boot deletes it.
				logger.Error("failed to delete MCP client %q (%s), which config.json no longer declares: it stays loaded and connected until a later boot deletes it: %v", existing.Name, existing.ID, err)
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
	config.MCPConfig = &fileMCPConfig.MCPConfig
	config.boot.mcpClients = runtimeClients
}

// loadWebhooksConfig loads webhook endpoints into memory and reconciles
// config.json declarations against the database, mirroring the MCP config
// flow: declarations are validated with a warn-and-skip policy, matched
// against database rows by name using the config hash for change detection,
// and pruned only when config.json is the source of truth and the section is
// physically present.
func loadWebhooksConfig(ctx context.Context, config *Config, configData *ConfigData) {
	if config.boot != nil {
		config.boot.webhooks = configData.Webhooks
	}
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
	// The live store loads the final database state, whichever path produced it, once LoadConfig
	// has written everything.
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
// written here: the agent runtime does not exist yet at LoadConfig time and is
// built later (bifrost.Init, BifrostConfig.AgentConfig) from the reconciled rows. Writes go
// through the configstore CRUD so GORM hooks encrypt secrets and grant rows
// are kept transactional with their registration.
func loadAgentsConfig(ctx context.Context, config *Config, configData *ConfigData) {
	if config.boot != nil {
		config.boot.agents = configData.Agents
	}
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

// loadGovernanceConfig loads and merges governance config from file. The sync is retried from a fresh
// parse of the file's governance section and a fresh store read when Postgres aborts it as a deadlock or
// serialization failure, which a usage dump on another node can cause, or when a virtual key it read was
// deleted before it could delete it; the last failure is fatal.
func loadGovernanceConfig(ctx context.Context, config *Config, configData *ConfigData) {
	if configData.Governance == nil {
		if config.ConfigStore == nil {
			logger.Debug("no governance config in config file and no config store")
			return
		}
		logger.Debug("getting governance config from store")
		stored, err := config.ConfigStore.GetGovernanceConfig(ctx)
		if err != nil {
			logger.Warn("failed to get governance config from store: %v", err)
		}
		if stored != nil {
			config.boot.governance = stored
		}
		return
	}
	for attempt := 1; ; attempt++ {
		if attempt > 1 {
			// The failed attempt edited the file's entries in place, so this one starts from a fresh parse.
			governance, err := reparseFileGovernance(configData.governanceInputs, configData.Governance.AuthConfig)
			if err != nil {
				logger.Fatal("failed to sync governance config: %v", err)
				return
			}
			configData.Governance = governance
		}
		// The key lookup reads the store too, so a conflict there is retried like one in the merge.
		err := resolveGovernanceKeyReferences(ctx, config, configData.Governance)
		if err != nil && !configstore.IsRetryableTransactionError(err) {
			logger.Fatal("failed to resolve governance key references: %v", err)
			return
		}
		if err == nil {
			err = mergeGovernanceConfig(ctx, config, configData)
		}
		if err == nil {
			return
		}
		// Without the file's bytes (a config built in code) there is nothing to restart from.
		if attempt >= governanceSyncAttempts || configData.governanceInputs == nil || !isRetryableGovernanceSyncError(err) {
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
	// Without a config store the organization is built from the merged teams and customers, and
	// reaches the live store with the rest of the governance content.
	if config.ConfigStore == nil && config.boot.governance != nil {
		orgSnapshotFromConfigs(config.boot.governance)
	}
}

// governanceSyncAttempts bounds the startup governance sync's retries.
const governanceSyncAttempts = 5

// errGovernanceStoreChanged marks an attempt that found a row gone that its store read had, such as a
// virtual key another node deleted first. A fresh attempt reads the store again.
var errGovernanceStoreChanged = errors.New("governance store changed during the sync")

// isRetryableGovernanceSyncError reports whether a fresh sync attempt may succeed where this one failed.
func isRetryableGovernanceSyncError(err error) bool {
	return configstore.IsRetryableTransactionError(err) || errors.Is(err, errGovernanceStoreChanged)
}

// governanceSyncRetryDelay is 100ms doubling per attempt with 50% jitter either way, so nodes that
// conflicted once do not retry in lockstep.
func governanceSyncRetryDelay(attempt int) time.Duration {
	base := 100 * time.Millisecond << (attempt - 1)
	return base/2 + time.Duration(rand.Int64N(int64(base)))
}

// resolveGovernanceKeyReferences sets the provider key ID of each pricing override that names its key by
// provider_key_name, reading the keys in one read-only transaction. A name no stored key has is an error,
// and so is a name reference without a config store to look it up in.
func resolveGovernanceKeyReferences(ctx context.Context, config *Config, governanceConfig *configstore.GovernanceConfig) error {
	if governanceConfig == nil {
		return nil
	}

	usesNameRefs := false
	for i := range governanceConfig.PricingOverrides {
		override := &governanceConfig.PricingOverrides[i]
		if override.ProviderKeyName != nil && strings.TrimSpace(*override.ProviderKeyName) != "" {
			usesNameRefs = true
			break
		}
	}
	if !usesNameRefs {
		return nil
	}
	if config.ConfigStore == nil {
		return fmt.Errorf("provider_key_name references require config store for key lookup")
	}

	return config.ConfigStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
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

// entityIDSet builds a lookup set of IDs from an already-synced slice plus a
// slice of entries still pending insertion, so newly-added-in-this-file entities
// are valid scope_id targets even before they're persisted.
func entityIDSet[T any](existing []T, id func(T) string, toAdd []T) map[string]bool {
	set := make(map[string]bool, len(existing)+len(toAdd))
	for _, e := range existing {
		set[id(e)] = true
	}
	for _, e := range toAdd {
		set[id(e)] = true
	}
	return set
}

// reconcileFileResetEpochs keeps runtime reset evidence by limit ID. A limit
// with no stored row starts with no evidence, including inline associations.
func reconcileFileResetEpochs(file, stored *configstore.GovernanceConfig) {
	budgetEpochs := make(map[string]int64, len(stored.Budgets))
	for _, budget := range stored.Budgets {
		budgetEpochs[budget.ID] = budget.UsageResetEpoch
	}
	type rateLimitEpochs struct {
		token, request int64
	}
	rateEpochs := make(map[string]rateLimitEpochs, len(stored.RateLimits))
	for _, rate := range stored.RateLimits {
		rateEpochs[rate.ID] = rateLimitEpochs{rate.TokenUsageResetEpoch, rate.RequestUsageResetEpoch}
	}
	reconcileBudget := func(budget *configstoreTables.TableBudget) {
		if budget != nil {
			budget.UsageResetEpoch = budgetEpochs[budget.ID]
		}
	}
	reconcileBudgets := func(budgets []configstoreTables.TableBudget) {
		for i := range budgets {
			reconcileBudget(&budgets[i])
		}
	}
	reconcileRate := func(rate *configstoreTables.TableRateLimit) {
		if rate != nil {
			epochs := rateEpochs[rate.ID]
			rate.TokenUsageResetEpoch = epochs.token
			rate.RequestUsageResetEpoch = epochs.request
		}
	}
	// Teams and customers carry the budgets and rate limit they hold.
	reconcileTeam := func(team *configstore.TeamConfig) {
		reconcileBudgets(team.Budgets)
		reconcileRate(team.RateLimit)
	}
	reconcileCustomer := func(customer *configstore.CustomerConfig) {
		reconcileBudgets(customer.Budgets)
		reconcileRate(customer.RateLimit)
	}
	reconcileKey := func(key *configstoreTables.TableVirtualKey) {
		reconcileBudgets(key.Budgets)
		reconcileRate(key.RateLimit)
		for _, provider := range key.ProviderConfigs {
			reconcileBudgets(provider.Budgets)
			reconcileRate(provider.RateLimit)
		}
	}
	reconcileBudgets(file.Budgets)
	for i := range file.RateLimits {
		reconcileRate(&file.RateLimits[i])
	}
	for _, provider := range file.Providers {
		reconcileBudget(provider.Budget)
		reconcileRate(provider.RateLimit)
	}
	for i := range file.Teams {
		reconcileTeam(&file.Teams[i])
	}
	for i := range file.Customers {
		reconcileCustomer(&file.Customers[i])
	}
	for _, model := range file.ModelConfigs {
		reconcileBudget(model.Budget)
		reconcileBudgets(model.Budgets)
		reconcileRate(model.RateLimit)
	}
	for i := range file.VirtualKeys {
		reconcileKey(&file.VirtualKeys[i])
	}
}

// mergeGovernanceConfig merges governance config from file with store. With a config store the snapshot
// is read, and every write, delete and calendar adoption made, in one transaction, so a failure leaves
// the store as it was and its error is returned for the caller to retry the whole sync. Memory is loaded
// from the store later in boot. Without a config store the boot copy is the file's own.
func mergeGovernanceConfig(ctx context.Context, config *Config, configData *ConfigData) error {
	if config.ConfigStore == nil {
		config.boot.governance = &configstore.GovernanceConfig{AuthConfig: configData.Governance.AuthConfig}
		afterCommit, err := syncGovernanceConfig(ctx, config, configData, config.boot.governance, nil, nil, nil)
		if err != nil {
			return err
		}
		afterCommit()
		return nil
	}
	var afterCommit func()
	err := config.ConfigStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		snapshot, err := config.ConfigStore.GetGovernanceConfig(ctx, tx)
		if err != nil {
			return fmt.Errorf("failed to read governance config from store: %w", err)
		}
		locks := newGovernanceLimitLocks()
		guard := &virtualKeyGuardAnswer{}
		if snapshot != nil && configData.isConfigJSONSourceOfTruth() {
			// The guard is asked once per sync, over the keys the file dropped. A key an entry without an id
			// adopts by name is kept, not dropped, so it is never sent: a guard answer for it would keep the
			// limits the file removes from it.
			candidates := droppedVirtualKeys(snapshot.VirtualKeys, configData)
			guard.resolve(ctx, config.ConfigStore, tx, candidates)
			// Dropped keys whose name or value a file entry takes go before any write, so the replacement's
			// insert does not hit the unique index; the rest wait for the prune, after the writes have moved
			// what they own. The transaction keeps the delete and the writes all-or-nothing.
			deleted, err := deleteDroppedVirtualKeys(ctx, config.ConfigStore, tx, locks, snapshot, configData, candidates, guard.protected)
			if err != nil {
				return err
			}
			if deleted {
				if snapshot, err = config.ConfigStore.GetGovernanceConfig(ctx, tx); err != nil {
					return fmt.Errorf("failed to read governance config from store: %w", err)
				}
			}
		}
		if snapshot == nil {
			// Nothing stored yet: merge against an empty snapshot so the first import follows the same
			// id normalization and persistence path.
			snapshot = &configstore.GovernanceConfig{AuthConfig: configData.Governance.AuthConfig}
		}
		config.boot.governance = snapshot
		afterCommit, err = syncGovernanceConfig(ctx, config, configData, snapshot, tx, locks, guard)
		return err
	})
	if err != nil {
		return err
	}
	afterCommit()
	return nil
}

// syncGovernanceConfig diffs the file against the stored snapshot and, inside tx, writes the changes,
// prunes under source of truth and applies the calendar alignment the writes switched on. Without a
// config store tx is nil and only the boot copy is merged. locks records the limits tx has locked and
// guard holds the prune guard's answers so far. The returned func publishes what must wait for the
// commit.
func syncGovernanceConfig(ctx context.Context, config *Config, configData *ConfigData, governanceConfig *configstore.GovernanceConfig, tx *gorm.DB, locks *governanceLimitLocks, guard *virtualKeyGuardAnswer) (func(), error) {
	logger.Debug("merging governance config from config file with store")
	reconcileFileResetEpochs(configData.Governance, governanceConfig)
	// When config.json is the source of truth, file-present entities must be
	// re-synced even when the stored ConfigHash still matches the file. The stored
	// hash is not updated on UI/API edits, so a hash match cannot prove the DB row
	// is unchanged; forcing the sync reverts UI drift back to the file values.
	forceFileSync := configData.isConfigJSONSourceOfTruth()
	// before keeps each changed owner's stored row, taken before the diff overwrites its snapshot entry:
	// the limits it held are among those the sync may relink or delete.
	before := &configstore.GovernanceConfig{}
	// Merge Budgets by ID with hash comparison
	budgetsToAdd := make([]configstoreTables.TableBudget, 0)
	budgetsToUpdate := make([]configstoreTables.TableBudget, 0)
	for i, newBudget := range configData.Governance.Budgets {
		fileBudgetHash, err := configstore.GenerateBudgetHash(newBudget)
		if err != nil {
			logger.Warn("failed to generate budget hash for %s: %v", newBudget.ID, err)
			continue
		}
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
					// rather than the copies reaches both consumers: the row handed
					// to UpdateBudget and the merged snapshot below.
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
		fileRLHash, err := configstore.GenerateRateLimitHash(newRateLimit)
		if err != nil {
			logger.Warn("failed to generate rate limit hash for %s: %v", newRateLimit.ID, err)
			continue
		}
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
	// Merge Customers by ID with hash comparison
	customersToAdd := make([]configstore.CustomerConfig, 0)
	customersToUpdate := make([]configstore.CustomerConfig, 0)
	for i, newCustomer := range configData.Governance.Customers {
		fileCustomerHash, err := configstore.GenerateCustomerHash(newCustomer)
		if err != nil {
			logger.Warn("failed to generate customer hash for %s: %v", newCustomer.ID, err)
			continue
		}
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
					customersToUpdate = append(customersToUpdate, configData.Governance.Customers[i])
					before.Customers = append(before.Customers, existingCustomer)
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
	teamsToAdd := make([]configstore.TeamConfig, 0)
	teamsToUpdate := make([]configstore.TeamConfig, 0)
	for i, newTeam := range configData.Governance.Teams {
		fileTeamHash, err := configstore.GenerateTeamHash(newTeam)
		if err != nil {
			logger.Warn("failed to generate team hash for %s: %v", newTeam.ID, err)
			continue
		}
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
					teamsToUpdate = append(teamsToUpdate, configData.Governance.Teams[i])
					before.Teams = append(before.Teams, existingTeam)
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
		fileVKHash, err := configstore.GenerateVirtualKeyHash(newVirtualKey)
		if err != nil {
			logger.Warn("failed to generate virtual key hash for %s: %v", newVirtualKey.ID, err)
			continue
		}
		configData.Governance.VirtualKeys[i].ConfigHash = fileVKHash
		// Hashed as written; from here on the key's relay access is one list.
		configData.Governance.VirtualKeys[i].PromoteDeprecatedRelayGrants()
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
						cooldown := config.ClientSettings().VKRotationCooldown.D()
						logger.Warn("virtual key %s (%s): value in config.json differs from the active value; rotating - active value moves to previous (grace %s), config.json value is now active", existingVirtualKey.ID, existingVirtualKey.Name, cooldown)
						now := time.Now().UTC()
						configData.Governance.VirtualKeys[i].RotatedAt = &now
						switch {
						case cooldown <= 0:
						case currentVal == "":
							// The active value is an env/vault ref that no longer resolves, so there
							// is no value to keep for the grace period.
							logger.Warn("virtual key %s (%s): active value %q could not be resolved; rotating with no grace period, so the previous value stops working now", existingVirtualKey.ID, existingVirtualKey.Name, existingVirtualKey.Value.GetRawRef())
						default:
							// Keep the resolved value, not its ref: a ref can stop resolving
							// later, and every save of a row whose previous value does not
							// resolve is refused.
							configData.Governance.VirtualKeys[i].PreviousValue = *schemas.NewSecretVar(currentVal)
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
					virtualKeysToUpdate = append(virtualKeysToUpdate, configData.Governance.VirtualKeys[i])
					// The queued write resolves an omitted state under the row lock.
					// Use the current snapshot for the in-memory config.
					if newVirtualKey.IsActive == nil {
						configData.Governance.VirtualKeys[i].IsActive = schemas.Ptr(existingVirtualKey.IsActiveValue())
					}
					before.VirtualKeys = append(before.VirtualKeys, existingVirtualKey)
					governanceConfig.VirtualKeys[j] = configData.Governance.VirtualKeys[i]
				} else {
					logger.Debug("config hash matches for virtual key %s, keeping DB config", newVirtualKey.ID)
				}
				break
			}
		}
		if !found {
			configData.Governance.VirtualKeys[i].ConfigHash = fileVKHash
			if newVirtualKey.IsActive == nil {
				configData.Governance.VirtualKeys[i].IsActive = schemas.Ptr(true)
			}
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
		fileModelConfigHash, err := configstore.GenerateModelConfigHash(newModelConfig)
		if err != nil {
			logger.Warn("failed to generate model config hash for %s: %v", newModelConfig.ID, err)
			continue
		}
		configData.Governance.ModelConfigs[i].ConfigHash = fileModelConfigHash

		found := false
		for j, existingModelConfig := range governanceConfig.ModelConfigs {
			if existingModelConfig.ID == newModelConfig.ID {
				found = true
				if forceFileSync || existingModelConfig.ConfigHash != fileModelConfigHash {
					logger.Debug("config hash mismatch for model config %s, syncing from config file", newModelConfig.ID)
					modelConfigsToUpdate = append(modelConfigsToUpdate, configData.Governance.ModelConfigs[i])
					before.ModelConfigs = append(before.ModelConfigs, existingModelConfig)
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
					modelConfigsToUpdate = append(modelConfigsToUpdate, configData.Governance.ModelConfigs[i])
					before.ModelConfigs = append(before.ModelConfigs, governanceConfig.ModelConfigs[j])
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
					before.Providers = append(before.Providers, existingProvider)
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
	// The boot copy is the snapshot plus the adds, which the writes and the prune below read; with a
	// store, memory is loaded from the database after the commit.
	config.boot.governance.Budgets = append(governanceConfig.Budgets, budgetsToAdd...)
	config.boot.governance.RateLimits = append(governanceConfig.RateLimits, rateLimitsToAdd...)
	config.boot.governance.Customers = append(governanceConfig.Customers, customersToAdd...)
	config.boot.governance.Teams = append(governanceConfig.Teams, teamsToAdd...)
	config.boot.governance.VirtualKeys = append(governanceConfig.VirtualKeys, virtualKeysToAdd...)
	config.boot.governance.PricingOverrides = append(governanceConfig.PricingOverrides, pricingOverridesToAdd...)
	config.boot.governance.ModelConfigs = append(governanceConfig.ModelConfigs, modelConfigsToAdd...)
	config.boot.governance.Providers = append(governanceConfig.Providers, providersToAdd...)
	// Update store with merged config items
	hasChanges := len(budgetsToAdd) > 0 || len(budgetsToUpdate) > 0 ||
		len(rateLimitsToAdd) > 0 || len(rateLimitsToUpdate) > 0 ||
		len(customersToAdd) > 0 || len(customersToUpdate) > 0 ||
		len(teamsToAdd) > 0 || len(teamsToUpdate) > 0 ||
		len(virtualKeysToAdd) > 0 || len(virtualKeysToUpdate) > 0 ||
		len(pricingOverridesToAdd) > 0 || len(pricingOverridesToUpdate) > 0 ||
		len(modelConfigsToAdd) > 0 || len(modelConfigsToUpdate) > 0 ||
		len(providersToAdd) > 0 || len(providersToUpdate) > 0
	// Taken before the writes, which strip inline budgets from the change sets in place.
	changed := &configstore.GovernanceConfig{
		Budgets:      slices.Concat(budgetsToAdd, budgetsToUpdate),
		RateLimits:   slices.Concat(rateLimitsToAdd, rateLimitsToUpdate),
		Customers:    slices.Concat(customersToAdd, customersToUpdate),
		Teams:        slices.Concat(teamsToAdd, teamsToUpdate),
		VirtualKeys:  slices.Concat(virtualKeysToAdd, virtualKeysToUpdate),
		ModelConfigs: slices.Concat(modelConfigsToAdd, modelConfigsToUpdate),
		Providers:    slices.Concat(providersToAdd, providersToUpdate),
	}
	// Calendar alignment the writes switch on is applied after them, prune included; nil when nothing is
	// written, since nothing can then switch on.
	var alignmentBefore *limitAlignment
	afterCommit := func() {}
	if config.ConfigStore != nil && hasChanges {
		// Taken before the write, which strips the customers' inline budgets in place.
		fileSync := GovernanceFileSync{
			Teams:     append(append([]configstore.TeamConfig{}, teamsToAdd...), teamsToUpdate...),
			Customers: append(append([]configstore.CustomerConfig{}, customersToAdd...), customersToUpdate...),
		}
		fileSync := GovernanceFileSync{Teams: changed.Teams, Customers: changed.Customers}
		afterCommit = func() {
			config.GovernanceFileSync = fileSync
			markConfigFileApplied()
		}
		err = updateGovernanceConfigInStore(ctx, config, tx, locks, changed, before,
			budgetsToAdd, budgetsToUpdate,
			rateLimitsToAdd, rateLimitsToUpdate,
			customersToAdd, customersToUpdate,
			teamsToAdd, teamsToUpdate,
			virtualKeysToAdd, virtualKeysToUpdate,
			pricingOverridesToAdd, pricingOverridesToUpdate,
			modelConfigsToAdd, modelConfigsToUpdate,
			providersToAdd, providersToUpdate,
			forceFileSync,
			declaredBudgetIDs(configData.Governance.Budgets),
			configData.Governance,
			alignmentBefore)
		if err != nil {
			return nil, err
		}
	}
	if configData.isConfigJSONSourceOfTruth() {
		if err := pruneGovernanceConfigToFile(ctx, config, configData, tx, locks, guard); err != nil {
			return nil, fmt.Errorf("failed to prune governance config: %w", err)
		}
	}
	if alignmentBefore != nil {
		if err := adoptCalendarAlignmentSwitchedOn(ctx, tx, alignmentBefore, time.Now()); err != nil {
			return nil, err
		}
	}
	return afterCommit, nil
}

// VirtualKeyPruneGuard reports which of the candidate virtual keys must survive
// config.json reconciliation even though the file no longer lists them, such as keys
// issued through an access profile: they are not authored in config.json, and deleting
// them revokes live access. It takes the store because it runs inside LoadConfig, before
// any wrapper around the store exists, and the sync's transaction tx, which it must read
// through. It is called once per sync, at the start of the transaction before any write,
// and its answer serves both the early delete and the prune. None is registered by
// default (nothing to guard).
type VirtualKeyPruneGuard func(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, virtualKeyIDs []string) (map[string]bool, error)

var (
	virtualKeyPruneGuardMu sync.RWMutex
	virtualKeyPruneGuard   VirtualKeyPruneGuard
)

// RegisterVirtualKeyPruneGuard installs the guard consulted before the governance sync
// deletes the virtual keys config.json dropped. Must be called before LoadConfig.
func RegisterVirtualKeyPruneGuard(fn VirtualKeyPruneGuard) {
	virtualKeyPruneGuardMu.Lock()
	virtualKeyPruneGuard = fn
	virtualKeyPruneGuardMu.Unlock()
}

// GovernanceLimitPruneGuard reports which of the candidate budgets and rate limits must survive the
// source_of_truth config.json prune although governance.budgets and governance.rate_limits do not
// declare them: rows another owner holds, such as an access profile, which their own section of
// config.json governs. It must read through tx, the sync's transaction. Any error keeps every candidate
// for this boot.
type GovernanceLimitPruneGuard func(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, budgetIDs, rateLimitIDs []string) (budgets, rateLimits map[string]bool, err error)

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

// droppedVirtualKeys lists the stored virtual keys config.json drops: prune candidates other than those
// an entry without an id takes over by name later in the sync.
func droppedVirtualKeys(stored []configstoreTables.TableVirtualKey, configData *ConfigData) []string {
	adopted := virtualKeysAdoptedByName(stored, configData.Governance.VirtualKeys)
	return slices.DeleteFunc(virtualKeyPruneCandidates(stored, configData), func(id string) bool { return adopted[id] })
}

// deleteDroppedVirtualKeys deletes, under source of truth and before the sync writes any key, the dropped
// keys (droppedVirtualKeys) not in protected, the guard's answer, whose name or value a file entry with
// another id takes, and reports whether it deleted any. Other dropped keys are left to the prune, since
// deleting them now would cascade to model configs and limits the writes may still move. It locks the
// governance limits first, in the order every writer uses, as the sync locks them all under source of truth.
func deleteDroppedVirtualKeys(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, locks *governanceLimitLocks, stored *configstore.GovernanceConfig, configData *ConfigData, dropped []string, protected map[string]bool) (bool, error) {
	colliding := virtualKeysTakenByFile(stored.VirtualKeys, configData.Governance.VirtualKeys)
	candidates := slices.DeleteFunc(slices.Clone(dropped), func(id string) bool { return protected[id] || !colliding[id] })
	if len(candidates) == 0 {
		return false, nil
	}
	budgetIDs, rateLimitIDs := governanceLimitIDs(stored, configData.Governance)
	if err := lockGovernanceLimits(ctx, tx, locks, budgetIDs, rateLimitIDs); err != nil {
		return false, err
	}
	deleted, err := deleteUnprotectedVirtualKeys(ctx, store, tx, candidates, protected)
	return len(deleted) > 0, err
}

// virtualKeysTakenByFile returns the stored keys whose name, or value hash, a file entry with a different id
// also has, so inserting that entry would hit the unique name or value index. The file value is resolved and
// hashed as the insert does; one without the key prefix is replaced by a generated value and cannot collide,
// and one whose secret reference does not resolve is not written at all.
func virtualKeysTakenByFile(stored, file []configstoreTables.TableVirtualKey) map[string]bool {
	taken := map[string]bool{}
	for _, f := range file {
		// The key writer skips an entry whose secret reference does not resolve, so it takes nothing.
		if f.Value.IsFromSecret() && f.Value.GetValue() == "" {
			continue
		}
		valueHash := ""
		if v := f.Value.GetValue(); v != "" && strings.HasPrefix(v, governance.VirtualKeyPrefix) {
			valueHash = encrypt.HashSHA256(v)
		}
		for _, s := range stored {
			if s.ID == f.ID {
				continue
			}
			if f.Name != "" && s.Name == f.Name {
				taken[s.ID] = true
				continue
			}
			if valueHash == "" {
				continue
			}
			storedHash := s.ValueHash
			if storedHash == "" {
				if v := s.Value.GetValue(); v != "" {
					storedHash = encrypt.HashSHA256(v)
				}
			}
			if storedHash == valueHash {
				taken[s.ID] = true
			}
		}
	}
	return taken
}

// deleteUnprotectedVirtualKeys deletes the given virtual keys inside tx, skipping those in protected, and
// returns the ids it deleted. Both the early delete and the prune use it, so they agree on what goes.
func deleteUnprotectedVirtualKeys(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, vkIDs []string, protected map[string]bool) ([]string, error) {
	var deleted []string
	for _, vkID := range vkIDs {
		if protected[vkID] {
			logger.Debug("keeping virtual key %s absent from config.json: protected by prune guard", vkID)
			continue
		}
		if err := store.DeleteVirtualKey(ctx, vkID, tx); err != nil {
			if errors.Is(err, configstore.ErrNotFound) {
				return deleted, fmt.Errorf("virtual key %s was deleted after the sync read the store: %w", vkID, errGovernanceStoreChanged)
			}
			return deleted, fmt.Errorf("failed to delete virtual key %s: %w", vkID, err)
		}
		deleted = append(deleted, vkID)
	}
	return deleted, nil
}

// virtualKeysAdoptedByName returns the stored keys that file entries without an id take over, by the merge's
// rule: such an entry adopts the first stored key with its name.
func virtualKeysAdoptedByName(stored, file []configstoreTables.TableVirtualKey) map[string]bool {
	adopted := map[string]bool{}
	for _, vk := range file {
		if vk.ID != "" {
			continue
		}
		for _, s := range stored {
			if s.Name == vk.Name {
				adopted[s.ID] = true
				break
			}
		}
	}
	return adopted
}

// virtualKeyGuardAnswer is the prune guard's answer within one sync: the ids it was asked about and those
// it protects.
type virtualKeyGuardAnswer struct {
	asked     map[string]bool
	protected map[string]bool
}

// resolve asks the guard about the candidates it has not been asked about yet, inside tx, and adds its
// answer. The sync asks once up front; the prune asks again only for a key that was not a candidate then.
func (a *virtualKeyGuardAnswer) resolve(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, candidates []string) {
	var fresh []string
	for _, id := range candidates {
		if !a.asked[id] {
			fresh = append(fresh, id)
		}
	}
	if len(fresh) == 0 {
		return
	}
	if a.asked == nil {
		a.asked = make(map[string]bool, len(fresh))
	}
	for _, id := range fresh {
		a.asked[id] = true
	}
	for id, keep := range resolveProtectedVirtualKeys(ctx, store, tx, fresh) {
		if !keep {
			continue
		}
		if a.protected == nil {
			a.protected = map[string]bool{}
		}
		a.protected[id] = true
	}
}

// resolveProtectedVirtualKeys asks the registered guard which of the virtual keys
// missing from config.json must be kept. The guard reads through the sync's
// transaction tx, in a savepoint so a failed query does not abort it. A guard error
// protects every candidate: deleting keys we cannot classify is unrecoverable,
// while keeping a stale key is fixed by the next reload.
func resolveProtectedVirtualKeys(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, candidates []string) map[string]bool {
	virtualKeyPruneGuardMu.RLock()
	guard := virtualKeyPruneGuard
	virtualKeyPruneGuardMu.RUnlock()
	if guard == nil || len(candidates) == 0 {
		return nil
	}
	var protected map[string]bool
	err := configstore.RunInSavepoint(ctx, tx, "bifrost_vk_prune_guard", func() error {
		var err error
		protected, err = guard(ctx, store, tx, candidates)
		return err
	})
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

// declarationsInFile collects the model config and rate limit IDs the file's governance section declares,
// and the declared model configs keyed by the virtual key tier they configure, for the prune to keep.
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
	if store == nil || tx == nil {
		return tiers, false, nil
	}
	var rows []struct {
		ID           uint
		VirtualKeyID string
		Provider     string
	}
	// A failed read inside the transaction aborts it on Postgres, so it is returned for the sync to retry.
	if err := tx.WithContext(ctx).
		Model(&configstoreTables.TableVirtualKeyProviderConfig{}).
		Select("id", "virtual_key_id", "provider").Find(&rows).Error; err != nil {
		return nil, false, fmt.Errorf("failed to read provider configs: %w", err)
	}
	for _, row := range rows {
		tiers[row.ID] = row.VirtualKeyID + "\x00" + row.Provider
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
// The guard reads through the sync's transaction tx, in a savepoint so a failed query does not abort
// it. A guard error keeps every candidate this boot: the rows are left for the next boot to prune
// rather than deleted while something may still use them.
func governanceLimitsToKeep(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, existing *configstore.GovernanceConfig, configData *ConfigData, protected map[string]bool, tierOfProviderConfig map[uint]string, tiersKnown bool) (budgets, rateLimits map[string]bool) {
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
	var guardedBudgets, guardedRateLimits map[string]bool
	err := configstore.RunInSavepoint(ctx, tx, "bifrost_limit_prune_guard", func() error {
		var err error
		guardedBudgets, guardedRateLimits, err = guard(ctx, store, tx, budgetCandidates, rateLimitCandidates)
		return err
	})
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

// pruneGovernanceConfigToFile removes DB-only governance rows for file-present collections, as the last
// step of the sync's transaction tx. guard holds the prune guard's answers, resolved at the start of the
// sync in tx. Its error is returned so the caller can retry the sync.
func pruneGovernanceConfigToFile(ctx context.Context, config *Config, configData *ConfigData, tx *gorm.DB, locks *governanceLimitLocks, guard *virtualKeyGuardAnswer) error {
	if config.ConfigStore == nil || config.boot.governance == nil || configData.Governance == nil {
		return nil
	}
	logger.Debug("source_of_truth=config.json: pruning governance rows not present in config file")
	// Usually already answered. A name-matched entry that ended up without an id leaves its key a
	// candidate the start of the sync did not ask about, so only such keys are asked here.
	pruneCandidates := virtualKeyPruneCandidates(config.boot.governance.VirtualKeys, configData)
	guard.resolve(ctx, config.ConfigStore, tx, pruneCandidates)
	protected := guard.protected
	// From the store: the merged entries came from the file, which carries no provider-config ids.
	tierOfProviderConfig, tiersKnown, err := providerConfigTiers(ctx, config.ConfigStore, tx)
	if err != nil {
		return err
	}
	keepBudgets, keepRateLimits := governanceLimitsToKeep(ctx, config.ConfigStore, tx, config.boot.governance, configData, protected, tierOfProviderConfig, tiersKnown)
	budgetIDsInConfigJSON := declaredBudgetIDs(configData.Governance.Budgets)
	pruneDeclarations := declarationsInFile(configData.Governance)
	prunedFileModelConfigIDs := pruneDeclarations.modelConfigIDs
	prunedFileRateLimitIDs := pruneDeclarations.rateLimitIDs
	prunedFileTiers := pruneDeclarations.tiers
	budgetIDs, rateLimitIDs := governanceLimitIDs(config.boot.governance, configData.Governance)
	if err := lockGovernanceLimits(ctx, tx, locks, budgetIDs, rateLimitIDs); err != nil {
		return err
	}
	if configData.governanceSectionPresent("virtual_keys") {
		for i := range configData.Governance.VirtualKeys {
			vk := &configData.Governance.VirtualKeys[i]
			// Unchanged VKs never went through resolveMCPConfigClientIDs in
			// syncGovernanceConfig, so their MCPConfigs may still carry
			// mcp_client_name with MCPClientID==0. Resolve before reconciling
			// to avoid creating/deleting client-id 0 associations.
			vk.MCPConfigs = resolveMCPConfigClientIDs(ctx, config.ConfigStore, vk.MCPConfigs, vk.ID)
			if err := reconcileVirtualKeyAssociations(ctx, config.ConfigStore, tx, vk.ID, vk.Budgets, vk.RateLimitID, vk.CalendarAligned, func(pending virtualKeyTierState) error {
				return writeVirtualKeyTierLimits(ctx, config.ConfigStore, tx, pending, prunedFileRateLimitIDs)
			}, prunedFileModelConfigIDs, prunedFileTiers, prunedFileRateLimitIDs, true, vk.ProviderConfigs, vk.MCPConfigs, budgetIDsInConfigJSON); err != nil {
				return fmt.Errorf("failed to reconcile associations for virtual key %s: %w", vk.ID, err)
			}
		}
		// The dropped keys no file entry collides with, plus a name-adopted key whose entry kept no id.
		if _, err := deleteUnprotectedVirtualKeys(ctx, config.ConfigStore, tx, pruneCandidates, protected); err != nil {
			return err
		}
	}
	if configData.governanceSectionPresent("pricing_overrides") {
		keep := make(map[string]bool, len(configData.Governance.PricingOverrides))
		for _, row := range configData.Governance.PricingOverrides {
			keep[row.ID] = true
		}
		for _, existing := range config.boot.governance.PricingOverrides {
			if existing.ID != "" && !keep[existing.ID] {
				if err := config.ConfigStore.DeletePricingOverride(ctx, existing.ID, tx); err != nil {
					return fmt.Errorf("failed to delete pricing override %s: %w", existing.ID, err)
				}
			}
		}
	}
	if configData.governanceSectionPresent("model_configs") {
		keep := make(map[string]bool, len(configData.Governance.ModelConfigs))
		for _, row := range configData.Governance.ModelConfigs {
			keep[row.ID] = true
		}
		keyLimits := virtualKeyLimitModelConfigs(config.boot.governance, configData, protected, tierOfProviderConfig, tiersKnown)
		for _, existing := range config.boot.governance.ModelConfigs {
			if existing.ID == "" || keep[existing.ID] || !fileManagedModelConfigScope(existing.Scope) || keyLimits[existing.ID] {
				continue
			}
			if err := config.ConfigStore.DeleteModelConfig(ctx, existing.ID, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return fmt.Errorf("failed to delete model config %s: %w", existing.ID, err)
			}
		}
		if configData.governanceSectionPresent("teams") {
			keep := make(map[string]bool, len(configData.Governance.Teams))
			for _, row := range configData.Governance.Teams {
				keep[row.ID] = true
			}
			for _, existing := range config.boot.governance.Teams {
				if existing.ID != "" && !keep[existing.ID] {
					if err := config.ConfigStore.DeleteEntity(ctx, schemas.EntityTypeTeam, existing.ID, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
						return fmt.Errorf("failed to delete team %s: %w", existing.ID, err)
					}
				}
			}
		}
		if configData.governanceSectionPresent("customers") {
			keep := make(map[string]bool, len(configData.Governance.Customers))
			for _, row := range configData.Governance.Customers {
				keep[row.ID] = true
			}
			for _, existing := range config.boot.governance.Customers {
				if existing.ID != "" && !keep[existing.ID] {
					if err := config.ConfigStore.DeleteEntity(ctx, schemas.EntityTypeCustomer, existing.ID, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
						return fmt.Errorf("failed to delete customer %s: %w", existing.ID, err)
					}
				}
			}
		}
	}
	if configData.governanceSectionPresent("providers") {
		keep := make(map[string]configstoreTables.TableProvider, len(configData.Governance.Providers))
		for _, row := range configData.Governance.Providers {
			keep[row.Name] = row
		}
		for _, existing := range config.boot.governance.Providers {
			if existing.Name == "" || keep[existing.Name].Name != "" {
				continue
			}
			if err := tx.Model(&configstoreTables.TableProvider{}).
				Where("name = ?", existing.Name).
				Select("budget_id", "rate_limit_id").
				Updates(map[string]interface{}{"budget_id": nil, "rate_limit_id": nil}).Error; err != nil {
				return fmt.Errorf("failed to clear provider governance mapping for %s: %w", existing.Name, err)
			}
		}
	}
	if configData.governanceSectionPresent("budgets") {
		keep := make(map[string]bool, len(configData.Governance.Budgets))
		for _, row := range configData.Governance.Budgets {
			keep[row.ID] = true
		}
		for _, existing := range config.boot.governance.Budgets {
			if existing.ID == "" || keep[existing.ID] || keepBudgets[existing.ID] {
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
		for _, existing := range config.boot.governance.RateLimits {
			if existing.ID == "" || keep[existing.ID] || keepRateLimits[existing.ID] {
				continue
			}
			if err := tx.Model(&configstoreTables.TableModelConfig{}).
				Where("rate_limit_id = ?", existing.ID).UpdateColumn("rate_limit_id", nil).Error; err != nil {
				return fmt.Errorf("failed to unlink rate limit %s from model configs: %w", existing.ID, err)
			}
			if err := config.ConfigStore.DeleteRateLimit(ctx, existing.ID, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return fmt.Errorf("failed to delete rate limit %s: %w", existing.ID, err)
			}
		}
	}
	return nil
}

// updateGovernanceConfigInStore updates governance config items in the store, inside the sync's
// transaction tx. It locks every limit row the sync may write, in id order, before the first write.
// governanceInConfigJSON is everything config.json declares, changed or not, which decides what a
// governed key owns and which limits the file states for each virtual key tier. changed holds the change
// sets as the file declares them and before the stored rows they replace, for the lock set.
// alignmentBefore gains the rate limits governed owners keep and the window settings of its limits.
func updateGovernanceConfigInStore(
	ctx context.Context,
	config *Config,
	tx *gorm.DB,
	locks *governanceLimitLocks,
	changed, before *configstore.GovernanceConfig,
	budgetsToAdd []configstoreTables.TableBudget,
	budgetsToUpdate []configstoreTables.TableBudget,
	rateLimitsToAdd []configstoreTables.TableRateLimit,
	rateLimitsToUpdate []configstoreTables.TableRateLimit,
	customersToAdd []configstore.CustomerConfig,
	customersToUpdate []configstore.CustomerConfig,
	teamsToAdd []configstore.TeamConfig,
	teamsToUpdate []configstore.TeamConfig,
	virtualKeysToAdd []configstoreTables.TableVirtualKey,
	virtualKeysToUpdate []configstoreTables.TableVirtualKey,
	pricingOverridesToAdd []configstoreTables.TablePricingOverride,
	pricingOverridesToUpdate []configstoreTables.TablePricingOverride,
	modelConfigsToAdd []configstoreTables.TableModelConfig,
	modelConfigsToUpdate []configstoreTables.TableModelConfig,
	providersToAdd []configstoreTables.TableProvider,
	providersToUpdate []configstoreTables.TableProvider,
	isConfigJSONSourceOfTruth bool,
	budgetIDsInConfigJSON map[string]bool,
	governanceInConfigJSON *configstore.GovernanceConfig,
	alignmentBefore *limitAlignment,
) error {
	logger.Debug("updating governance config in store with merged items")
	err := config.ConfigStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		// Owner-scoped budgets require owner rows to exist first:
		// - team_id -> governance_teams
		// - virtual_key_id -> governance_virtual_keys
		// - provider_config_id -> governance_virtual_key_provider_configs
		// - customer_id -> governance_customers
		pendingTeamBudgetsToAdd := make([]configstoreTables.TableBudget, 0)
		pendingVirtualKeyBudgetsToAdd := make([]configstoreTables.TableBudget, 0)
		pendingProviderConfigBudgetsToAdd := make([]configstoreTables.TableBudget, 0)
		pendingCustomerBudgetsToAdd := make([]configstoreTables.TableBudget, 0)
		var pendingTeamInlineBudgets []configstoreTables.TableBudget
		pendingTeamBudgetsToUpdate := make([]configstoreTables.TableBudget, 0)
		pendingVirtualKeyBudgetsToUpdate := make([]configstoreTables.TableBudget, 0)
		pendingProviderConfigBudgetsToUpdate := make([]configstoreTables.TableBudget, 0)
		pendingCustomerBudgetsToUpdate := make([]configstoreTables.TableBudget, 0)
		pendingVKLimits := make([]virtualKeyTierState, 0)
		// Read from the file rather than the change sets, which hold only what changed.
		declarations := declarationsInFile(governanceInConfigJSON)
		fileModelConfigIDs := declarations.modelConfigIDs
		fileRateLimitIDs := declarations.rateLimitIDs
		fileTiers := declarations.tiers

		// Which teams, customers and virtual keys an access profile governs, settled before the first
		// limit is written: the rate-limit rows below are shared by id, so a governed entity's row has
		// to be known before the file's version of it is applied.
		governed, err := governedEntitiesInConfig(ctx, config, tx, isConfigJSONSourceOfTruth,
			rateLimitsToAdd, rateLimitsToUpdate, customersToAdd, customersToUpdate, teamsToAdd, teamsToUpdate,
			governanceInConfigJSON, virtualKeysToAdd, virtualKeysToUpdate, budgetsToAdd, budgetsToUpdate, modelConfigsToAdd, modelConfigsToUpdate)
		if err != nil {
			return err
		}

		// Create budgets
		for _, budget := range budgetsToAdd {
			if governed.modelConfigBudgets[budget.ID] {
				continue
			}
			if budgetOwnedBy(&budget, schemas.EntityTypeTeam) != nil {
				pendingTeamBudgetsToAdd = append(pendingTeamBudgetsToAdd, budget)
				continue
			}
			if budget.VirtualKeyID != nil {
				pendingVirtualKeyBudgetsToAdd = append(pendingVirtualKeyBudgetsToAdd, budget)
				continue
			}
			if budget.ProviderConfigID != nil {
				pendingProviderConfigBudgetsToAdd = append(pendingProviderConfigBudgetsToAdd, budget)
				continue
			}
			if budgetOwnedBy(&budget, schemas.EntityTypeCustomer) != nil {
				pendingCustomerBudgetsToAdd = append(pendingCustomerBudgetsToAdd, budget)
				continue
			}
			if err := config.ConfigStore.CreateBudget(ctx, &budget, tx); err != nil {
				return fmt.Errorf("failed to create budget %s: %w", budget.ID, err)
			}
		}
	}
	for _, budget := range budgetsToUpdate {
		if governed.modelConfigBudgets[budget.ID] {
			continue
		}
		switch {
		case budget.TeamID == nil && budget.VirtualKeyID != nil:
			pendingVirtualKeyBudgetsToUpdate = append(pendingVirtualKeyBudgetsToUpdate, budget)
		case budget.TeamID == nil && budget.ProviderConfigID != nil:
			pendingProviderConfigBudgetsToUpdate = append(pendingProviderConfigBudgetsToUpdate, budget)
		default:
			budgetWrites = append(budgetWrites, budgetWrite{budget: budget})
		}
	}

		// Update budgets (config.json changed)
		for _, budget := range budgetsToUpdate {
			if governed.modelConfigBudgets[budget.ID] {
				continue
			}
			if budgetOwnedBy(&budget, schemas.EntityTypeTeam) != nil {
				pendingTeamBudgetsToUpdate = append(pendingTeamBudgetsToUpdate, budget)
				continue
			}
			if budget.VirtualKeyID != nil {
				pendingVirtualKeyBudgetsToUpdate = append(pendingVirtualKeyBudgetsToUpdate, budget)
				continue
			}
			if budget.ProviderConfigID != nil {
				pendingProviderConfigBudgetsToUpdate = append(pendingProviderConfigBudgetsToUpdate, budget)
				continue
			}
			if budgetOwnedBy(&budget, schemas.EntityTypeCustomer) != nil {
				pendingCustomerBudgetsToUpdate = append(pendingCustomerBudgetsToUpdate, budget)
				continue
			}
			if err := config.ConfigStore.UpdateBudget(ctx, &budget, tx); err != nil {
				return fmt.Errorf("failed to update budget %s: %w", budget.ID, err)
			}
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

	writeBudget := func(write budgetWrite) error {
		if write.create {
			if err := config.ConfigStore.CreateBudget(ctx, &write.budget, tx); err != nil {
				return fmt.Errorf("failed to create budget %s: %w", write.budget.ID, err)
			}
			return nil
		}
		if err := config.ConfigStore.UpdateBudget(ctx, &write.budget, tx); err != nil {
			return fmt.Errorf("failed to update budget %s: %w", write.budget.ID, err)
		}
		return nil
	}
	slices.SortStableFunc(budgetWrites, func(a, b budgetWrite) int { return strings.Compare(a.budget.ID, b.budget.ID) })
	// Budgets listed without an owner go before the teams: a team whose entry states one too takes the row over in its
	// save. Written after it, the row would collide with the one the team made, or lose the team as its owner.
	owned := budgetWrites[:0]
	for _, write := range budgetWrites {
		if b := &write.budget; b.TeamID != nil || b.CustomerID != nil || b.ModelConfigID != nil || b.BusinessUnitID != nil {
			owned = append(owned, write)
			continue
		}
		if err := writeBudget(write); err != nil {
			return err
		}
	}
	budgetWrites = owned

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
				ownBudget(&customer.Budgets[j], schemas.EntityTypeCustomer, customer.ID)
				pendingCustomerBudgetsToAdd = append(pendingCustomerBudgetsToAdd, customer.Budgets[j])
			}
			// Nothing the file says about this customer's budgets is applied: not the ones declared
			// inline, and not the link named by budget_id, which the loops below leave alone.
			customer.Budgets = nil
			if err := saveCustomerConfig(ctx, config.ConfigStore, tx, *customer); err != nil {
				return fmt.Errorf("failed to create customer %s: %w", customer.ID, err)
			}
		}
		for j := range customer.Budgets {
			cid := customer.ID
			customer.Budgets[j].CustomerID = &cid
			budgetWrites = append(budgetWrites, budgetWrite{budget: customer.Budgets[j], create: true})
		}
		customer.Budgets = nil
		if err := config.ConfigStore.CreateCustomer(ctx, customer, tx); err != nil {
			return fmt.Errorf("failed to create customer %s: %w", customer.ID, err)
		}
	}

		// Update customers (config.json changed)
		for i := range customersToUpdate {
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
					Where("owner_type = ? AND owner_id = ?", schemas.EntityTypeCustomer, customer.ID).
					Pluck("id", &existingIDs).Error; err != nil {
					return fmt.Errorf("failed to query existing budgets for customer %s: %w", customer.ID, err)
				}
				existingSet := make(map[string]bool, len(existingIDs))
				for _, id := range existingIDs {
					existingSet[id] = true
				}
				desiredSet := make(map[string]bool, len(customer.Budgets))
				for j := range customer.Budgets {
					ownBudget(&customer.Budgets[j], schemas.EntityTypeCustomer, customer.ID)
					desiredSet[customer.Budgets[j].ID] = true
					if existingSet[customer.Budgets[j].ID] {
						pendingCustomerBudgetsToUpdate = append(pendingCustomerBudgetsToUpdate, customer.Budgets[j])
					} else {
						pendingCustomerBudgetsToAdd = append(pendingCustomerBudgetsToAdd, customer.Budgets[j])
					}
				}
				// Delete stale budgets one by one — mirrors the team/VK reconcile pattern.
				for _, existingID := range existingIDs {
					if !desiredSet[existingID] {
						if err := config.ConfigStore.DeleteBudget(ctx, existingID, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
							return fmt.Errorf("failed to delete stale budget %s for customer %s: %w", existingID, customer.ID, err)
						}
					}
				}
			}
			// Emptied before the reconcile below reads it, so a governed customer's stored budgets are
			// neither rewritten nor deleted as stale: the file's list is not the desired state while a
			// profile governs the customer, so nothing may be compared against it.
			customer.Budgets = nil
			if err := saveCustomerConfig(ctx, config.ConfigStore, tx, *customer); err != nil {
				return fmt.Errorf("failed to update customer %s: %w", customer.ID, err)
			}
		}
		if customer.Budgets != nil {
			// Fetch existing budget IDs for this customer so we can route
			// to add vs update, which avoids INSERT conflicts on second sync.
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
		}
		for _, customer := range customersToUpdate {
			// A governed customer keeps the links it has. Falling through would take the branch below on
			// the file's silence and unlink the budgets the profile's arrival left in place.
			if governed.customers[customer.ID] {
				continue
			}
			if customer.BudgetID == nil {
				// budget_id removed — unlink any budget previously owned via this path.
				if err := tx.Model(&configstoreTables.TableBudget{}).
					Where("owner_type = ? AND owner_id = ?", schemas.EntityTypeCustomer, customer.ID).
					UpdateColumns(map[string]any{"owner_type": nil, "owner_id": nil}).Error; err != nil {
					return fmt.Errorf("failed to unlink stale budgets from customer %s: %w", customer.ID, err)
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
				// A governed team gets no budgets of its own beside the profile's.
				team.Budgets = nil
			}
			pendingTeamInlineBudgets = append(pendingTeamInlineBudgets, teamInlineBudgets(team)...)
			if err := saveTeamConfig(ctx, config.ConfigStore, tx, team); err != nil {
				return fmt.Errorf("failed to create team %s: %w", team.ID, err)
			}
			// The save writes the inline budgets as associations, which would hand a governed team
			// budgets of its own beside the profile's.
			team.Budgets = nil
		}
		if err := config.ConfigStore.CreateTeam(ctx, &team, tx); err != nil {
			return fmt.Errorf("failed to create team %s: %w", team.ID, err)
		}
	}

		// Update teams (config.json changed)
		for _, team := range teamsToUpdate {
			if governed.teams[team.ID] {
				team.RateLimitID = governed.rateLimitOfTeam[team.ID]
				team.RateLimit = nil
				if governed.limitsUnknown["team:"+team.ID] {
					team.ConfigHash = ""
				}
				// Same as the create above.
				team.Budgets = nil
			}
			pendingTeamInlineBudgets = append(pendingTeamInlineBudgets, teamInlineBudgets(team)...)
			if err := saveTeamConfig(ctx, config.ConfigStore, tx, team); err != nil {
				return fmt.Errorf("failed to update team %s: %w", team.ID, err)
			}
			// Same as the create above: Save upserts the inline budgets as the team's own.
			team.Budgets = nil
		}
		if err := config.ConfigStore.UpdateTeam(ctx, &team, tx); err != nil {
			return fmt.Errorf("failed to update team %s: %w", team.ID, err)
		}
	}

		// Inline team budgets, owned by the team now that it exists: updated when the row is there,
		// created otherwise.
		for _, budget := range pendingTeamInlineBudgets {
			if governed.skipBudget(ctx, governance.LegacyLimitHolderTeam, budgetOwnedBy(&budget, schemas.EntityTypeTeam), budget.ID) {
				continue
			}
			existing, err := config.ConfigStore.GetBudget(ctx, budget.ID, tx)
			switch {
			case err == nil:
				budget.CreatedAt = existing.CreatedAt
				if err := config.ConfigStore.UpdateBudget(ctx, &budget, tx); err != nil {
					return fmt.Errorf("failed to update budget %s: %w", budget.ID, err)
				}
			case errors.Is(err, configstore.ErrNotFound):
				if budget.LastReset.IsZero() {
					budget.LastReset = time.Now()
				}
				if err := config.ConfigStore.CreateBudget(ctx, &budget, tx); err != nil {
					return fmt.Errorf("failed to create budget %s: %w", budget.ID, err)
				}
			default:
				return fmt.Errorf("failed to read budget %s: %w", budget.ID, err)
			}
		}

		// Create team-owned budgets after teams exist.
		for _, budget := range pendingTeamBudgetsToAdd {
			if governed.skipBudget(ctx, governance.LegacyLimitHolderTeam, budgetOwnedBy(&budget, schemas.EntityTypeTeam), budget.ID) {
				continue
			}
			if err := config.ConfigStore.CreateBudget(ctx, &budget, tx); err != nil {
				return fmt.Errorf("failed to create budget %s: %w", budget.ID, err)
			}
		}

		// Update team-owned budgets after teams exist.
		for _, budget := range pendingTeamBudgetsToUpdate {
			if governed.skipBudget(ctx, governance.LegacyLimitHolderTeam, budgetOwnedBy(&budget, schemas.EntityTypeTeam), budget.ID) {
				continue
			}
			if err := config.ConfigStore.UpdateBudget(ctx, &budget, tx); err != nil {
				return fmt.Errorf("failed to update budget %s: %w", budget.ID, err)
			}
		}

		// Create customer-owned budgets after customers exist (inline budgets + top-level with customer_id).
		for _, budget := range pendingCustomerBudgetsToAdd {
			if governed.skipBudget(ctx, governance.LegacyLimitHolderCustomer, budgetOwnedBy(&budget, schemas.EntityTypeCustomer), budget.ID) {
				continue
			}
			customerBudgets[*budget.CustomerID] = append(customerBudgets[*budget.CustomerID], budget.ID)
		}
		if err := writeBudget(write); err != nil {
			return err
		}
	}

		// Update customer-owned budgets declared in top-level governance.budgets.
		for _, budget := range pendingCustomerBudgetsToUpdate {
			if governed.skipBudget(ctx, governance.LegacyLimitHolderCustomer, budgetOwnedBy(&budget, schemas.EntityTypeCustomer), budget.ID) {
				continue
			}
			if err := unlink.UpdateColumn("customer_id", nil).Error; err != nil {
				return fmt.Errorf("failed to unlink stale budgets from customer %s: %w", customer.ID, err)
			}
			continue
		}
		if err := linkCustomerBudgetID(tx, customer.ID, *customer.BudgetID, true, customerBudgets[customer.ID]); err != nil {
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

	// Create virtual keys with explicit association handling
	for i := range virtualKeysToAdd {
		virtualKey := &virtualKeysToAdd[i]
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

	// Update virtual keys (config.json changed)
	for _, virtualKey := range virtualKeysToUpdate {
		if governed.skipKeyUpdate(virtualKey.ID) {
			continue
		}
		if governed.skipKeyLimits(virtualKey.ID) {
			// The associations are left as they stand - the profile's adopt has already cleared them,
			// or will - and the save keeps the links the row has, like a governed team's.
			virtualKey.RateLimitID = governed.rateLimitOfKey[virtualKey.ID]
			virtualKey.AllowAllProviders = false
		} else if err := reconcileVirtualKeyAssociations(ctx, config.ConfigStore, tx, virtualKey.ID, virtualKey.Budgets, virtualKey.RateLimitID, virtualKey.CalendarAligned, func(pending virtualKeyTierState) error {
			pendingVKLimits = append(pendingVKLimits, pending)
			return nil
		}, fileModelConfigIDs, fileTiers, fileRateLimitIDs, isConfigJSONSourceOfTruth, virtualKey.ProviderConfigs, virtualKey.MCPConfigs, budgetIDsInConfigJSON); err != nil {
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

	// virtual_key_id names the key a budget funds; the key's tier owns the row.
	for _, budget := range pendingVirtualKeyBudgetsToAdd {
		if governed.skipKeyLimits(*budget.VirtualKeyID) {
			continue
		}
		pendingVKLimits = append(pendingVKLimits, virtualKeyTierState{
			vkID: *budget.VirtualKeyID, budgets: []configstoreTables.TableBudget{budget},
			declared: declaredTier(fileTiers, *budget.VirtualKeyID, nil),
		})
	}

	// Existing rows take the same path, which moves a directly owned one onto the tier.
	for _, budget := range pendingVirtualKeyBudgetsToUpdate {
		if governed.skipKeyLimits(*budget.VirtualKeyID) {
			continue
		}
		pendingVKLimits = append(pendingVKLimits, virtualKeyTierState{
			vkID: *budget.VirtualKeyID, budgets: []configstoreTables.TableBudget{budget},
			declared: declaredTier(fileTiers, *budget.VirtualKeyID, nil),
		})
	}

	// As above, keyed by provider_config_id.
	for _, budget := range pendingProviderConfigBudgetsToAdd {
		if governed.skipProviderConfigBudget(*budget.ProviderConfigID) {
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
		if governed.skipProviderConfigBudget(*budget.ProviderConfigID) {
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
	// Create model configs (new from config.json)
	for _, modelConfig := range modelConfigsToAdd {
		if governed.skipModelConfig(&modelConfig) {
			continue
		}
		if err := validateModelConfigGovernanceOwnership(tx, modelConfig); err != nil {
			return err
		}
		if err := config.ConfigStore.CreateModelConfig(ctx, &modelConfig, tx); err != nil {
			return fmt.Errorf("failed to create model config %s: %w", modelConfig.ID, err)
		}
		if len(modelConfig.BudgetIDs) > 0 {
			if err := linkModelConfigBudgets(tx, modelConfig.ID, modelConfig.BudgetIDs); err != nil {
				return err
			}
		}
	}

	// Update model configs (config.json changed)
	for _, modelConfig := range modelConfigsToUpdate {
		if governed.skipModelConfig(&modelConfig) {
			continue
		}
		if err := validateModelConfigGovernanceOwnership(tx, modelConfig); err != nil {
			return err
		}
		if err := config.ConfigStore.UpdateModelConfig(ctx, &modelConfig, tx); err != nil {
			return fmt.Errorf("failed to update model config %s: %w", modelConfig.ID, err)
		}
		if len(modelConfig.BudgetIDs) > 0 {
			if err := linkModelConfigBudgets(tx, modelConfig.ID, modelConfig.BudgetIDs); err != nil {
				return err
			}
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
		if err := validateProviderGovernanceOwnership(tx, provider); err != nil {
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
		if err := validateProviderGovernanceOwnership(tx, provider); err != nil {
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

	return nil
}

// governanceLimitLocks records the budgets and rate limits one sync transaction has locked, so a later
// pass in the same transaction does not lock them again. One per transaction: a retry starts empty.
type governanceLimitLocks struct {
	budgets, rateLimits map[string]bool
}

// newGovernanceLimitLocks returns the record of a transaction that has locked nothing yet.
func newGovernanceLimitLocks() *governanceLimitLocks {
	return &governanceLimitLocks{budgets: map[string]bool{}, rateLimits: map[string]bool{}}
}

// markLocked returns the ids not yet in locked and adds them to it.
func markLocked(locked map[string]bool, ids []string) []string {
	var pending []string
	for _, id := range ids {
		if !locked[id] {
			locked[id] = true
			pending = append(pending, id)
		}
	}
	return pending
}

// lockDeclaredCalendarAligned locks the owner rows config.json declares calendar-aligned, in id order,
// before the alignment read, so an API write cannot turn one off between that read and the sync's write.
func lockDeclaredCalendarAligned(ctx context.Context, tx *gorm.DB, gov *configstore.GovernanceConfig) error {
	if gov == nil {
		return nil
	}
	var teams, customers, keys, modelConfigs []string
	for i := range gov.Teams {
		if gov.Teams[i].CalendarAligned && gov.Teams[i].ID != "" {
			teams = append(teams, gov.Teams[i].ID)
		}
	}
	for i := range gov.Customers {
		if gov.Customers[i].CalendarAligned && gov.Customers[i].ID != "" {
			customers = append(customers, gov.Customers[i].ID)
		}
	}
	for i := range gov.VirtualKeys {
		if gov.VirtualKeys[i].CalendarAligned && gov.VirtualKeys[i].ID != "" {
			keys = append(keys, gov.VirtualKeys[i].ID)
		}
	}
	for i := range gov.ModelConfigs {
		if gov.ModelConfigs[i].CalendarAligned && gov.ModelConfigs[i].ID != "" {
			modelConfigs = append(modelConfigs, gov.ModelConfigs[i].ID)
		}
	}
	for _, owner := range []struct {
		table string
		ids   []string
	}{
		{configstoreTables.TableCustomer{}.TableName(), customers},
		{configstoreTables.TableTeam{}.TableName(), teams},
		{configstoreTables.TableVirtualKey{}.TableName(), keys},
		{configstoreTables.TableModelConfig{}.TableName(), modelConfigs},
	} {
		if _, err := configstore.LockRowsInIDOrder(ctx, tx, owner.table, owner.ids, configstore.LockForUpdate, nil); err != nil {
			return fmt.Errorf("failed to lock calendar-aligned %s: %w", owner.table, err)
		}
	}
	return nil
}

// limitAlignment is whether each examined budget and rate limit follows an aligned owner.
type limitAlignment struct {
	budgetIDs, rateLimitIDs []string
	budgets, rateLimits     map[string]bool
	// The window settings of those that follow none, as they were before the writes, which can change them.
	budgetWindows    map[string]configstoreTables.TableBudget
	rateLimitWindows map[string]configstoreTables.TableRateLimit
}

// rollingIDs lists, sorted, the ids of aligned that follow no aligned owner.
func rollingIDs(aligned map[string]bool) []string {
	var ids []string
	for id, on := range aligned {
		if !on {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// readLimitAlignmentBefore locks the owners the file declares aligned, then reads the alignment of the
// given budgets and rate limits, the set later compared after the writes, which addRateLimits can add to when
// it is empty. Nil without a transaction.
func readLimitAlignmentBefore(ctx context.Context, tx *gorm.DB, gov *configstore.GovernanceConfig, budgetIDs, rateLimitIDs []string) (*limitAlignment, error) {
	if tx == nil {
		return nil, nil
	}
	if err := lockDeclaredCalendarAligned(ctx, tx, gov); err != nil {
		return nil, err
	}
	budgets, rateLimits, err := configstore.GetLimitCalendarAlignment(ctx, tx, budgetIDs, rateLimitIDs)
	if err != nil {
		return nil, err
	}
	return &limitAlignment{budgetIDs: budgetIDs, rateLimitIDs: rateLimitIDs, budgets: budgets, rateLimits: rateLimits}, nil
}

// addRateLimits reads, before the writes, the alignment of the given rate limits the set does not hold yet
// and adds them to it. A nil set (nothing to compare) is left nil.
func (a *limitAlignment) addRateLimits(ctx context.Context, tx *gorm.DB, ids []string) error {
	if a == nil || tx == nil {
		return nil
	}
	var missing []string
	for _, id := range ids {
		if _, held := a.rateLimits[id]; !held && !slices.Contains(missing, id) && !slices.Contains(a.rateLimitIDs, id) {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	_, rateLimits, err := configstore.GetLimitCalendarAlignment(ctx, tx, nil, missing)
	if err != nil {
		return err
	}
	a.rateLimitIDs = append(slices.Clone(a.rateLimitIDs), missing...)
	if a.rateLimits == nil {
		a.rateLimits = map[string]bool{}
	}
	maps.Copy(a.rateLimits, rateLimits)
	return nil
}

// readWindows reads the window settings of the limits that follow no aligned owner. It runs with the limit rows
// locked and before the writes, so the settings are the ones the writes replace. A nil set is left nil.
func (a *limitAlignment) readWindows(ctx context.Context, tx *gorm.DB) (err error) {
	if a == nil || tx == nil {
		return nil
	}
	a.budgetWindows, a.rateLimitWindows, err = configstore.GetLimitWindowSettings(ctx, tx, rollingIDs(a.budgets), rollingIDs(a.rateLimits))
	return err
}

// switchedOnIDs lists, sorted, the ids that existed before and went from rolling to aligned.
func switchedOnIDs(before, after map[string]bool) []string {
	var ids []string
	for id, aligned := range after {
		if was, existed := before[id]; aligned && existed && !was {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// adoptCalendarAlignmentSwitchedOn re-anchors the open windows that became calendar-aligned in this sync,
// as the API does when alignment is switched on; otherwise the next reset sweep would read them as overdue
// and clear their spend. That covers budgets and rate limits whose owner's flag went from off to on and
// those the writes moved onto an aligned owner. A window whose duration this sync changed is moved on the
// duration it had before first. One that has already ended on that duration is left to that sweep, and rows
// created in this sync start fresh and are left alone.
func adoptCalendarAlignmentSwitchedOn(ctx context.Context, tx *gorm.DB, before *limitAlignment, now time.Time) error {
	budgets, rateLimits, err := configstore.GetLimitCalendarAlignment(ctx, tx, before.budgetIDs, before.rateLimitIDs)
	if err != nil {
		return err
	}
	if _, err := configstore.AdoptBudgetCalendarAlignment(ctx, tx, switchedOnIDs(before.budgets, budgets), before.budgetWindows, now); err != nil {
		return fmt.Errorf("failed to re-anchor budgets on their calendar boundaries: %w", err)
	}
	if _, err := configstore.AdoptRateLimitCalendarAlignment(ctx, tx, switchedOnIDs(before.rateLimits, rateLimits), before.rateLimitWindows, now); err != nil {
		return fmt.Errorf("failed to re-anchor rate limits on their calendar boundaries: %w", err)
	}
	return nil
}

// lockGovernanceLimits locks the given budgets and rate limits in id order, before the sync writes any of
// them, skipping those locks says tx already holds. Later passes reach these rows in another order (tier
// budgets, cascades of a delete), and the usage dump locks them in id order. FOR UPDATE, since the sync
// may delete them.
func lockGovernanceLimits(ctx context.Context, tx *gorm.DB, locks *governanceLimitLocks, budgetIDs, rateLimitIDs []string) error {
	budgetIDs = markLocked(locks.budgets, budgetIDs)
	rateLimitIDs = markLocked(locks.rateLimits, rateLimitIDs)
	if _, err := configstore.LockRowsInIDOrder(ctx, tx, configstoreTables.TableBudget{}.TableName(), budgetIDs, configstore.LockForUpdate, nil); err != nil {
		return fmt.Errorf("failed to lock budgets: %w", err)
	}
	if _, err := configstore.LockRowsInIDOrder(ctx, tx, configstoreTables.TableRateLimit{}.TableName(), rateLimitIDs, configstore.LockForUpdate, nil); err != nil {
		return fmt.Errorf("failed to lock rate limits: %w", err)
	}
	return nil
}

// lockGovernedOwnerCandidates locks the given owner rows in id order, FOR NO KEY UPDATE (what their UPDATE
// takes), so the rate-limit link read next holds until the sync commits. A no-op off Postgres.
func lockGovernedOwnerCandidates(ctx context.Context, tx *gorm.DB, table string, ids []string) error {
	if _, err := configstore.LockRowsInIDOrder(ctx, tx, table, ids, configstore.LockForNoKeyUpdate, nil); err != nil {
		return fmt.Errorf("failed to lock %s: %w", table, err)
	}
	return nil
}

// governanceSyncLockSet lists the budgets and rate limits the sync locks before writing. Under source of truth
// every file row is rewritten and the rest pruned, so it is everything stored and declared. Otherwise it is
// what this sync writes: the changed rows, the limits their owners held before the diff (before), and the
// rate limits access-profile-governed owners keep (preserved). Running nodes' usage dumps then do not wait
// on rows the deploy never touches.
func governanceSyncLockSet(sourceOfTruth bool, stored, file, changed, before *configstore.GovernanceConfig, preserved []string) (budgetIDs, rateLimitIDs []string) {
	ids := newLimitIDSet()
	if sourceOfTruth {
		ids.addGovernance(stored)
		ids.addGovernance(file)
		return ids.sorted()
	}
	ids.addGovernance(changed)
	addStoredLimitsOfOwners(ids, stored, changed, before)
	for i := range preserved {
		ids.addRateLimitLink(&preserved[i])
	}
	return ids.sorted()
}

// addStoredLimitsOfOwners adds the stored limits of the owners changed names, which the sync may relink or
// delete while it writes the owner: their own links, their budgets, and for a key its provider configs' and
// tiers'. A key a changed budget names counts as changed, since the budget write rewrites its tier. before
// holds a changed owner's stored row, as the diff has replaced its entry in stored with the file's.
func addStoredLimitsOfOwners(ids limitIDSet, stored, changed, before *configstore.GovernanceConfig) {
	if stored == nil || changed == nil {
		return
	}
	ids.addGovernance(before)
	storedKeys := map[string]*configstoreTables.TableVirtualKey{}
	keyOfProviderConfig := map[uint]string{}
	// before last, so a changed key resolves to its stored row.
	for _, gov := range []*configstore.GovernanceConfig{stored, before} {
		if gov == nil {
			continue
		}
		for i := range gov.VirtualKeys {
			vk := &gov.VirtualKeys[i]
			storedKeys[vk.ID] = vk
			for _, pc := range vk.ProviderConfigs {
				if pc.ID != 0 {
					keyOfProviderConfig[pc.ID] = vk.ID
				}
			}
		}
	}
	teams, customers, keys, modelConfigs := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, t := range changed.Teams {
		teams[t.ID] = true
	}
	for _, c := range changed.Customers {
		customers[c.ID] = true
	}
	for _, vk := range changed.VirtualKeys {
		keys[vk.ID] = true
	}
	for _, mc := range changed.ModelConfigs {
		modelConfigs[mc.ID] = true
	}
	for _, b := range changed.Budgets {
		if b.VirtualKeyID != nil {
			keys[*b.VirtualKeyID] = true
		}
		if b.ProviderConfigID != nil {
			if vkID, ok := keyOfProviderConfig[*b.ProviderConfigID]; ok {
				keys[vkID] = true
			}
		}
	}
	providerConfigs := map[uint]bool{}
	for id := range keys {
		vk := storedKeys[id]
		if vk == nil {
			continue
		}
		ids.addRateLimitLink(vk.RateLimitID)
		for _, pc := range vk.ProviderConfigs {
			ids.addRateLimitLink(pc.RateLimitID)
			if pc.ID != 0 {
				providerConfigs[pc.ID] = true
			}
		}
	}
	for _, gov := range []*configstore.GovernanceConfig{stored, before} {
		if gov == nil {
			continue
		}
		for _, mc := range gov.ModelConfigs {
			if mc.Scope == configstoreTables.ModelConfigScopeVirtualKey && mc.ScopeID != nil && keys[*mc.ScopeID] {
				modelConfigs[mc.ID] = true
				ids.addBudgetLink(mc.BudgetID)
				ids.addRateLimitLink(mc.RateLimitID)
			}
		}
	}
	for _, b := range stored.Budgets {
		owned := (b.TeamID != nil && teams[*b.TeamID]) || (b.CustomerID != nil && customers[*b.CustomerID]) ||
			(b.VirtualKeyID != nil && keys[*b.VirtualKeyID]) || (b.ModelConfigID != nil && modelConfigs[*b.ModelConfigID]) ||
			(b.ProviderConfigID != nil && providerConfigs[*b.ProviderConfigID])
		if owned {
			ids.addBudgetRow(b.ID)
		}
	}
}

// limitIDSet collects budget and rate limit ids. A link is added both as written and trimmed: the link
// validators trim it, but some writers (linkCustomerBudgetID) use the raw id, so either row may be
// touched. A row's own id is kept as is, since it is stored as written.
type limitIDSet struct {
	budgets, rateLimits map[string]bool
}

// newLimitIDSet returns an empty set.
func newLimitIDSet() limitIDSet {
	return limitIDSet{budgets: map[string]bool{}, rateLimits: map[string]bool{}}
}

// addBudgetRow adds a budget row by its own id, kept as written.
func (s limitIDSet) addBudgetRow(id string) {
	if id != "" {
		s.budgets[id] = true
	}
}

// addRateLimitRow adds a rate limit row by its own id, kept as written.
func (s limitIDSet) addRateLimitRow(id string) {
	if id != "" {
		s.rateLimits[id] = true
	}
}

// addBudgetLink adds the budget an owner links, as written and trimmed.
func (s limitIDSet) addBudgetLink(id *string) {
	if id != nil {
		s.addBudgetRow(*id)
		s.addBudgetRow(strings.TrimSpace(*id))
	}
}

// addRateLimitLink adds the rate limit an owner links, as written and trimmed.
func (s limitIDSet) addRateLimitLink(id *string) {
	if id != nil {
		s.addRateLimitRow(*id)
		s.addRateLimitRow(strings.TrimSpace(*id))
	}
}

// addBudgetRows adds the budgets an owner declares inline.
func (s limitIDSet) addBudgetRows(rows []configstoreTables.TableBudget) {
	for i := range rows {
		s.addBudgetRow(rows[i].ID)
	}
}

// addOwnRateLimit adds an owner's rate limit, linked by id or declared inline.
func (s limitIDSet) addOwnRateLimit(id *string, row *configstoreTables.TableRateLimit) {
	s.addRateLimitLink(id)
	if row != nil {
		s.addRateLimitRow(row.ID)
	}
}

// addGovernance adds the budget and rate limit ids gov declares or links, inline or by id.
func (s limitIDSet) addGovernance(gov *configstore.GovernanceConfig) {
	if gov == nil {
		return
	}
	s.addBudgetRows(gov.Budgets)
	for i := range gov.RateLimits {
		s.addRateLimitRow(gov.RateLimits[i].ID)
	}
	for i := range gov.Teams {
		s.addBudgetRows(gov.Teams[i].Budgets)
		s.addOwnRateLimit(gov.Teams[i].RateLimitID, gov.Teams[i].RateLimit)
	}
	for i := range gov.Customers {
		s.addBudgetRows(gov.Customers[i].Budgets)
		s.addBudgetLink(gov.Customers[i].BudgetID)
		s.addOwnRateLimit(gov.Customers[i].RateLimitID, gov.Customers[i].RateLimit)
	}
	for i := range gov.VirtualKeys {
		vk := &gov.VirtualKeys[i]
		s.addBudgetRows(vk.Budgets)
		s.addOwnRateLimit(vk.RateLimitID, vk.RateLimit)
		for j := range vk.ProviderConfigs {
			s.addBudgetRows(vk.ProviderConfigs[j].Budgets)
			s.addOwnRateLimit(vk.ProviderConfigs[j].RateLimitID, vk.ProviderConfigs[j].RateLimit)
		}
	}
	for i := range gov.ModelConfigs {
		s.addBudgetLink(gov.ModelConfigs[i].BudgetID)
		for j := range gov.ModelConfigs[i].BudgetIDs {
			s.addBudgetLink(&gov.ModelConfigs[i].BudgetIDs[j])
		}
		s.addRateLimitLink(gov.ModelConfigs[i].RateLimitID)
	}
	for i := range gov.Providers {
		s.addBudgetLink(gov.Providers[i].BudgetID)
		s.addRateLimitLink(gov.Providers[i].RateLimitID)
	}
}

// sorted returns the ids in the order LockRowsInIDOrder takes them, which makes the lists stable.
func (s limitIDSet) sorted() (budgets, rateLimits []string) {
	return slices.Sorted(maps.Keys(s.budgets)), slices.Sorted(maps.Keys(s.rateLimits))
}

// governanceLimitIDs lists the budget and rate limit ids the configs declare or link, inline or by id.
func governanceLimitIDs(govs ...*configstore.GovernanceConfig) (budgets, rateLimits []string) {
	ids := newLimitIDSet()
	for _, gov := range govs {
		ids.addGovernance(gov)
	}
	return ids.sorted()
}

// validateModelConfigGovernanceOwnership checks that every budget and rate limit a model config links exists
// and belongs to no other governance entity.
func validateModelConfigGovernanceOwnership(tx *gorm.DB, modelConfig configstoreTables.TableModelConfig) error {
	if err := validateBudgetLinkOwnership(tx, modelConfig.BudgetID, "model config", modelConfig.ID); err != nil {
		return err
	}
	if err := validateRateLimitLinkOwnership(tx, modelConfig.RateLimitID, "model config", modelConfig.ID); err != nil {
		return err
	}
	for _, budgetID := range modelConfig.BudgetIDs {
		id := budgetID
		if err := validateBudgetLinkOwnership(tx, &id, "model config", modelConfig.ID); err != nil {
			return err
		}
	}
	return nil
}

// linkCustomerBudgetID sets customer_id on the referenced budget row, verifying that the budget
// is either unowned or already owned by this customer. When clearStale is true it also
// unlinks any other budget previously owned by the customer (handles budget_id changes),
// except keep: the budgets the sync just wrote for the customer.
func linkCustomerBudgetID(tx *gorm.DB, customerID, budgetID string, clearStale bool, keep []string) error {
	if tx == nil {
		return nil
	}
	var existing configstoreTables.TableBudget
	if err := tx.Select("id", "owner_type", "owner_id", "virtual_key_id", "provider_config_id", "model_config_id").
		First(&existing, "id = ?", budgetID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("budget %s not found", budgetID)
		}
		return fmt.Errorf("failed to check budget ownership: %w", err)
	}
	if (existing.OwnerType != nil && isRecordOwnerType(*existing.OwnerType) && !(*existing.OwnerType == schemas.EntityTypeCustomer && existing.OwnerID != nil && *existing.OwnerID == customerID)) ||
		existing.VirtualKeyID != nil || existing.ProviderConfigID != nil || existing.ModelConfigID != nil {
		return fmt.Errorf("budget %s is already owned by another entity", budgetID)
	}
	if clearStale {
		if err := tx.Model(&configstoreTables.TableBudget{}).
			Where("owner_type = ? AND owner_id = ? AND id != ?", schemas.EntityTypeCustomer, customerID, budgetID).
			UpdateColumns(map[string]any{"owner_type": nil, "owner_id": nil}).Error; err != nil {
			return fmt.Errorf("failed to unlink stale budget from customer %s: %w", customerID, err)
		}
	}
	result := tx.Model(&configstoreTables.TableBudget{}).
		Where("id = ?", budgetID).
		UpdateColumns(map[string]any{"owner_type": schemas.EntityTypeCustomer, "owner_id": customerID})
	if result.Error != nil {
		return fmt.Errorf("failed to link budget %s to customer %s: %w", budgetID, customerID, result.Error)
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("failed to link budget %s to customer %s: no row updated", budgetID, customerID)
	}
	return nil
}

// linkModelConfigBudgets sets model_config_id on each budget in budgetIDs, and clears it from
// any budgets previously owned by mcID that are no longer in the list.
func linkModelConfigBudgets(tx *gorm.DB, mcID string, budgetIDs []string) error {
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
	if len(normalized) > 0 {
		unlinkQ = unlinkQ.Where("id NOT IN ?", normalized)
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

// validateProviderGovernanceOwnership checks that the budget and rate limit a provider links exist and belong
// to no other governance entity.
func validateProviderGovernanceOwnership(tx *gorm.DB, provider configstoreTables.TableProvider) error {
	if err := validateBudgetLinkOwnership(tx, provider.BudgetID, "provider", provider.Name); err != nil {
		return err
	}
	if err := validateRateLimitLinkOwnership(tx, provider.RateLimitID, "provider", provider.Name); err != nil {
		return err
	}
	return nil
}

// validateBudgetLinkOwnership checks that budgetID, when set, names an existing budget that no team, virtual
// key, provider config, other model config or other provider owns. ownerType and ownerID name the entity
// linking it, for the error and to leave its own link out.
func validateBudgetLinkOwnership(tx *gorm.DB, budgetID *string, ownerType, ownerID string) error {
	if budgetID == nil {
		return nil
	}
	id := strings.TrimSpace(*budgetID)
	if id == "" {
		return nil
	}

	var budget configstoreTables.TableBudget
	if err := tx.Select("id", "owner_type", "owner_id", "virtual_key_id", "provider_config_id").Where("id = ?", id).First(&budget).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("budget_id %q referenced by %s %q does not exist", id, ownerType, ownerID)
		}
		return fmt.Errorf("failed to validate budget ownership for %s %q: %w", ownerType, ownerID, err)
	}

	if (budget.OwnerType != nil && *budget.OwnerType == schemas.EntityTypeTeam) || budget.VirtualKeyID != nil || budget.ProviderConfigID != nil {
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

// validateRateLimitLinkOwnership checks that rateLimitID, when set, names an existing rate limit that no team,
// virtual key provider config, other model config or other provider links. ownerType and ownerID name the
// entity linking it, for the error and to leave its own link out.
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

	var teamOwner configstoreTables.TableRateLimit
	if err := tx.Model(&configstoreTables.TableRateLimit{}).
		Where("id = ? AND owner_type = ?", id, schemas.EntityTypeTeam).
		Select("id", "owner_id").
		First(&teamOwner).Error; err == nil {
		return fmt.Errorf("rate_limit_id %q is already linked to team %q; cannot link to %s %q", id, *teamOwner.OwnerID, ownerType, ownerID)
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
	if !hasFileConfig && (config.boot.governance == nil || config.boot.governance.AuthConfig == nil) {
		return nil
	}
	// Ensure GovernanceConfig is initialized
	if config.boot.governance == nil {
		config.boot.governance = &configstore.GovernanceConfig{}
	}
	if config.ConfigStore == nil {
		logger.Warn("config store is required to load auth config from file")
		if hasFileConfig {
			config.boot.governance.AuthConfig = configData.AuthConfig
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
			config.boot.governance.AuthConfig = dbAuthConfig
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
			config.boot.governance.AuthConfig = &configstore.AuthConfig{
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
	config.boot.governance.AuthConfig = &configstore.AuthConfig{
		AdminUserName: authConfig.AdminUserName,
		AdminPassword: preserveSecretVar(authConfig.AdminPassword, hashedPassword),
		IsEnabled:     authConfig.IsEnabled,
	}
	// Persist to config store
	if err := config.ConfigStore.UpdateAuthConfig(ctx, config.boot.governance.AuthConfig); err != nil {
		return fmt.Errorf("failed to update auth config: %w", err)
	}
	return nil
}

// PluginLimit is the concurrency budget and inject timeout config.json gives one plugin.
type PluginLimit struct {
	Name          string
	SemaphoreSize *int
	InjectTimeout *string
}

// pluginLimitsOf returns the limits each of config.json's plugins sets, in file order, leaving out
// the plugins that set neither.
func pluginLimitsOf(plugins []*schemas.PluginConfig) []PluginLimit {
	var limits []PluginLimit
	for _, p := range plugins {
		if p == nil || (p.SemaphoreSize == nil && p.InjectTimeout == nil) {
			continue
		}
		limits = append(limits, PluginLimit{Name: p.Name, SemaphoreSize: p.SemaphoreSize, InjectTimeout: p.InjectTimeout})
	}
	return limits
}

// loadPlugins merges the stored plugins with config.json's into config.boot.plugins, which the live
// store loads, and syncs the result into the config store. config.json's semaphore_size and
// inject_timeout, which no row stores, go to config.PluginLimits.
func loadPlugins(ctx context.Context, config *Config, configData *ConfigData) {
	config.PluginLimits = pluginLimitsOf(configData.Plugins)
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
			config.boot.plugins = make([]*schemas.PluginConfig, len(plugins))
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
				config.boot.plugins[i] = pluginConfig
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
	if len(config.boot.plugins) == 0 {
		logger.Debug("no plugins found in store, using plugins from config file")
		config.boot.plugins = make([]*schemas.PluginConfig, 0, len(configData.Plugins))
		for _, plugin := range configData.Plugins {
			if plugin == nil {
				continue
			}
			config.boot.plugins = append(config.boot.plugins, plugin)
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
			existingIdx := slices.IndexFunc(config.boot.plugins, func(p *schemas.PluginConfig) bool {
				return p.Name == plugin.Name
			})
			if existingIdx == -1 {
				logger.Debug("adding new plugin %s from the config file", plugin.Name)
				config.boot.plugins = append(config.boot.plugins, plugin)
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
				syncedHashes[plugin.Name] = fileHash
				continue
			}
			logger.Debug("config hash mismatch for plugin %s, syncing from config file", plugin.Name)
			carryPluginOrderingFields(plugin, config.boot.plugins[existingIdx])
			config.boot.plugins[existingIdx] = plugin
			if err == nil {
				syncedHashes[plugin.Name] = fileHash
			}
		}
	}

	// Update store
	if config.ConfigStore != nil {
		logger.Debug("updating plugins in store")
		for _, plugin := range config.boot.plugins {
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
		config.boot.plugins = configData.Plugins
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
		// Leave config.boot.plugins untouched so in-memory state stays consistent
		// with the DB, which rolled back on failure.
		logger.Warn("failed to sync plugins from config file: %v", err)
		return
	}
	// Only adopt the file-declared plugins in memory after the durable commit.
	config.boot.plugins = configData.Plugins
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
// Each of pricing_url, model_parameters_url and mcp_library_url also carries a
// stored public-only mark (TableFrameworkConfig.*PublicOnly). The management API
// sets it when it saves a changed URL, because the API accepts only a public
// http(s) address and the sync must fetch the URL under that same rule. Here the
// mark follows the value: a URL taken from the DB keeps the DB's mark, so a
// restart does not loosen an API-saved URL; a URL taken from config.json or the
// built-in default is unmarked, so private-network mirrors and file:// keep
// working.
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
	// Set only where a URL is taken from the DB below; see the function comment.
	pricingURLPublicOnly, modelParametersURLPublicOnly, mcpLibraryURLPublicOnly := false, false, false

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
				pricingURLPublicOnly = dbConfig.PricingURLPublicOnly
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
				modelParametersURLPublicOnly = dbConfig.ModelParametersURLPublicOnly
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
					mcpLibraryURLPublicOnly = dbConfig.MCPLibraryURLPublicOnly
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

		PricingURLPublicOnly:         pricingURLPublicOnly,
		ModelParametersURLPublicOnly: modelParametersURLPublicOnly,
		MCPLibraryURLPublicOnly:      mcpLibraryURLPublicOnly,
	}, &modelcatalog.Config{
		PricingURL:             resolvedPricingURL,
		PricingSyncInterval:    resolvedSyncSeconds,
		ModelParametersURL:     resolvedModelParametersURL,
		MCPLibraryURL:          resolvedMCPLibraryURL,
		MCPLibrarySyncInterval: resolvedMCPLibrarySyncInterval,
		LiveModelsSyncInterval: resolvedLiveModelsSyncInterval,
		OpenAPIURL:             resolvedOpenAPIURL,

		PricingURLPublicOnly:         pricingURLPublicOnly,
		ModelParametersURLPublicOnly: modelParametersURLPublicOnly,
		MCPLibraryURLPublicOnly:      mcpLibraryURLPublicOnly,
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
func initFrameworkConfig(ctx context.Context, config *Config, configData *ConfigData) error {
	var frameworkConfigFromDB *configstoreTables.TableFrameworkConfig
	if config.ConfigStore != nil {
		frameworkConfig, err := config.ConfigStore.GetFrameworkConfig(ctx)
		if err != nil {
			logger.Warn("failed to get framework config from store: %v", err)
		}
		frameworkConfigFromDB = frameworkConfig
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

	// Initialize OAuth provider, its token and ID-JAG caches in the live store.
	var err error
	if config.OAuthProvider, err = oauth2.NewOAuth2Provider(config.ConfigStore, config.LiveStore, logger); err != nil {
		return fmt.Errorf("failed to create OAuth provider: %w", err)
	}
	// Initialize per-user-headers credential provider. Storage parallel of
	// OAuthProvider for MCPAuthTypePerUserHeaders clients.
	if config.MCPHeadersProvider, err = mcp_headers.NewProvider(config.ConfigStore, config.LiveStore, logger); err != nil {
		return fmt.Errorf("failed to create MCP headers provider: %w", err)
	}
	// Discovery store for per_user_discovery clients' tools, one per caller,
	// held in the live store's per-user discovery collection, which loads with
	// the rest of the store. The shared clients' store keeps its tools in the
	// live store too, filled from the rows, so it is built once that has
	// loaded (see LoadConfig).
	if config.MCPPerUserDiscoveryStore, err = mcpdiscovery.NewPerUserStore(config.ConfigStore, config.LiveStore, logger); err != nil {
		return fmt.Errorf("failed to create per-user discovery store: %w", err)
	}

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

	config.boot.framework = normalizedFrameworkConfig

	// Use default modelcatalog initialization when no enterprise overrides are provided
	pricingManager, err := modelcatalog.Init(ctx, pricingConfig, config.ConfigStore, config.LiveStore, logger)
	if err != nil {
		logger.Fatal("failed to initialize pricing manager: %v", err)
	}
	config.ModelCatalog = pricingManager

	// Initialize the MCP catalog, which prices tool calls from the MCP client
	// records the live store holds (each client's tool_pricing as stored).
	mcpCatalog, err := mcpcatalog.Init(ctx, config.LiveStore, logger)
	if err != nil {
		logger.Warn("failed to initialize MCP catalog: %v", err)
	}
	config.MCPCatalog = mcpCatalog

	loadDatasheetOverridesFromFile(ctx, config, configData)
	return nil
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
		if err := tx.WithContext(ctx).Model(&configstoreTables.TableModelConfig{}).
			Where("id = ? AND calendar_aligned <> ?", ids[0], *aligned).
			UpdateColumn("calendar_aligned", *aligned).Error; err != nil {
			return "", fmt.Errorf("failed to sync calendar alignment of model config %s: %w", ids[0], err)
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
		// A record holds the row outright; otherwise the declaration names its tier.
		ownedElsewhere := existing.OwnerType != nil && isRecordOwnerType(*existing.OwnerType)
		if ownedElsewhere {
			budget.ModelConfigID = nil
			budget.OwnerType, budget.OwnerID = existing.OwnerType, existing.OwnerID
		}
		budget.CreatedAt = existing.CreatedAt
		if err := store.UpdateBudget(ctx, &budget, tx); err != nil {
			return fmt.Errorf("failed to update budget %s: %w", budget.ID, err)
		}
		if ownedElsewhere {
			continue
		}
		// UpdateBudget keeps the stored model_config_id so config.json cannot revert the migration,
		// so the tier this declaration names is written here instead.
		if err := tx.WithContext(ctx).Model(&configstoreTables.TableBudget{}).
			Where("id = ?", budget.ID).UpdateColumns(map[string]any{
			"model_config_id":    mcID,
			"virtual_key_id":     nil,
			"provider_config_id": nil,
		}).Error; err != nil {
			return fmt.Errorf("failed to set the tier of budget %s: %w", budget.ID, err)
		}
	}
	return nil
}

// detachDeclaredTierLimits clears from a tier the budgets and rate limit the file still declares, so
// deleting that tier removes only what nothing declares any more.
func detachDeclaredTierLimits(ctx context.Context, tx *gorm.DB, vkID string, provider *string, stillDeclared, declaredRateLimits map[string]bool) error {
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
	owners := []struct {
		model any
		where string
		args  []any
	}{
		{&configstoreTables.TableModelConfig{}, "rate_limit_id = ? AND id <> ?", []any{rateLimitID, mcID}},
		{&configstoreTables.TableVirtualKey{}, "rate_limit_id = ?", []any{rateLimitID}},
		{&configstoreTables.TableVirtualKeyProviderConfig{}, "rate_limit_id = ?", []any{rateLimitID}},
		{&configstoreTables.TableRateLimit{}, "id = ? AND owner_type IN ?", []any{rateLimitID, []string{schemas.EntityTypeTeam, schemas.EntityTypeCustomer}}},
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
// - Configs in both file and DB → update from file
// - Configs only in file → create new
// - Configs only in DB → DELETE (file is source of truth, extra configs are removed)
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

	// Delete provider configs absent from the file, with the tier holding their limits.
	for provider, existing := range existingByProvider {
		if !newProviderSet[provider] {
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
			if err := detachDeclaredTierLimits(ctx, tx, vkID, &provider, stillDeclared, declaredRateLimitIDs); err != nil {
				return err
			}
			if err := deleteVirtualKeyTier(ctx, store, tx, vkID, &provider, fileModelConfigIDs); err != nil {
				return err
			}
			if err := store.DeleteVirtualKeyProviderConfig(ctx, existing.ID, tx); err != nil {
				return fmt.Errorf("failed to delete provider config for %s: %w", provider, err)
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
	config.boot.proxy = proxyConfig
}

// ProxyInheritingProviders lists the providers memory holds with no proxy_config of their own, whose
// instances resolve the global proxy when they are built.
func (c *Config) ProxyInheritingProviders() []schemas.ModelProvider {
	var inheriting []schemas.ModelProvider
	c.LiveStore.Collections.Providers.Range(func(p *registry.Provider) bool {
		if !hasOwnProxy(p.Config.ProxyConfig) {
			inheriting = append(inheriting, p.Name)
		}
		return true
	})
	return inheriting
}

// liveProvider returns a provider's record from the live store.
func (c *Config) liveProvider(provider schemas.ModelProvider) (*registry.Provider, bool) {
	return c.LiveStore.Collections.Providers.Get(string(provider))
}

// removeProvider drops a deleted provider and its keys from the live store without reading the
// database.
func (c *Config) removeProvider(ctx context.Context, provider schemas.ModelProvider) error {
	return c.refreshRef(ctx, "provider", livestore.Ref{Kind: livestore.KindProvider, ID: string(provider), Remove: true})
}

// refreshRef brings one record a write just changed into the live store through RefreshLiveStore;
// noun names the record's kind in the error it returns, which is a *SavedNotAppliedError. opts,
// when given, replace RefreshRetry for the read.
func (c *Config) refreshRef(ctx context.Context, noun string, ref livestore.Ref, opts ...livestore.RefreshOption) error {
	if err := RefreshLiveStore(ctx, c.LiveStore, []livestore.Ref{ref}, opts...); err != nil {
		return fmt.Errorf("failed to refresh %s %s: %w", noun, ref.ID, err)
	}
	return nil
}

// liveMCPClient returns an MCP client's record from the live store.
func (c *Config) liveMCPClient(id string) (*registry.MCPClient, bool) {
	return c.LiveStore.Collections.MCPClients.Get(id)
}

// refreshMCPClient re-reads an MCP client's row into the live store; a row that is gone removes it.
// opts, when given, replace RefreshRetry for the read.
func (c *Config) refreshMCPClient(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	return c.refreshRef(ctx, "MCP client", livestore.Ref{Kind: livestore.KindMCPClient, ID: id}, opts...)
}

// removeMCPClient drops a deleted MCP client from the live store without reading the database.
func (c *Config) removeMCPClient(ctx context.Context, id string) error {
	return c.refreshRef(ctx, "MCP client", livestore.Ref{Kind: livestore.KindMCPClient, ID: id, Remove: true})
}

// restoreMCPDiscovery gives the discovery store the discovery an MCP client's row holds, when the
// store holds none for the client, before the runtime connects the client: its record carries no
// tools, so this is how a client verified when it was written, or written by another process over
// the same database, serves the tools its row holds instead of discovering them again. A failed
// read is only logged: the runtime then discovers the tools itself.
func (c *Config) restoreMCPDiscovery(ctx context.Context, id string) {
	if err := c.MCPSharedDiscoveryStore.LoadClient(ctx, id); err != nil {
		logger.Warn("MCP client %s is discovered again: its stored discovery could not be read: %v", id, err)
	}
}

// mcpClientRegistered reports whether the runtime holds the MCP client.
func (c *Config) mcpClientRegistered(id string) bool {
	clients, err := c.client.GetMCPClients()
	if err != nil {
		return false
	}
	for _, client := range clients {
		if client.Config.ID == id {
			return true
		}
	}
	return false
}

// HandlerStore interface implementation

// ShouldAllowPerRequestStorageOverride returns whether per-request content storage overrides are permitted.
func (c *Config) ShouldAllowPerRequestStorageOverride() bool {
	return c.ClientSettings().AllowPerRequestContentStorageOverride
}

// ShouldAllowPerRequestRawOverride returns whether per-request raw request/response overrides are permitted.
func (c *Config) ShouldAllowPerRequestRawOverride() bool {
	return c.ClientSettings().AllowPerRequestRawOverride
}

// MCPOpenAPIMaxSpecBytes reports client.mcp_openapi_max_spec_mb in bytes, or 0 when it is unset
// (openapimcp then applies its built-in limit).
func (c *Config) MCPOpenAPIMaxSpecBytes() int {
	if c == nil {
		return 0
	}
	return mcpOpenAPIMaxSpecBytes(c.ClientSettings())
}

// mcpOpenAPIMaxSpecBytes converts cc's mcp_openapi_max_spec_mb to bytes, 0 when it is unset.
func mcpOpenAPIMaxSpecBytes(cc *configstore.ClientConfig) int {
	if cc == nil || cc.MCPOpenAPIMaxSpecMB <= 0 {
		return 0
	}
	return cc.MCPOpenAPIMaxSpecMB << 20
}

// ShouldEnforceVKObjectOwnership reports client.enforce_vk_object_ownership, on by default.
func (c *Config) ShouldEnforceVKObjectOwnership() bool {
	return c.ClientSettings().EnforceVKObjectOwnership
}

// ShouldIntersectEntityAccessProfiles reports client.entity_access_profile_mode == "intersect".
// Unset, or any other value, means union.
func (c *Config) ShouldIntersectEntityAccessProfiles() bool {
	return c.ClientSettings().EntityAccessProfileMode == configstoreTables.EntityAccessProfileModeIntersect
}

// SafeguardModels returns the classifier pair the provider names, the client-wide pair, and whether
// decisions are emulated through Responses (compat.convert_decision_to_responses).
func (c *Config) SafeguardModels(provider schemas.ModelProvider) (local, global *schemas.SafeguardsClassifier, emulate bool) {
	if p, ok := c.liveProvider(provider); ok {
		local = p.Config.SafeguardsClassifier
	}
	client := c.ClientSettings()
	return local, client.SafeguardsClassifier, client.Compat.ConvertDecisionToResponses
}

// SafeguardThresholds returns the stage 1 and stage 2 thresholds from the client config, each
// DefaultSafeguardThreshold when unset. Every provider and model reviews against the same two.
func (c *Config) SafeguardThresholds() (classifier, reviewer int) {
	classifier, reviewer = schemas.DefaultSafeguardThreshold, schemas.DefaultSafeguardThreshold
	client := c.ClientSettings()
	if t := client.SafeguardsClassifierThreshold; t != nil {
		classifier = *t
	}
	if t := client.SafeguardsReviewerThreshold; t != nil {
		reviewer = *t
	}
	return
}

// HasSafeguardModels reports whether any provider or the client config names a classifier pair.
func (c *Config) HasSafeguardModels() bool {
	if c.ClientSettings().SafeguardsClassifier != nil {
		return true
	}
	found := false
	c.LiveStore.Collections.Providers.Range(func(p *registry.Provider) bool {
		found = p.Config.SafeguardsClassifier != nil
		return !found
	})
	return found
}

// ShouldSendExtraFieldsInHeaders reports client.extra_fields_placement == "headers"; unset means body.
func (c *Config) ShouldSendExtraFieldsInHeaders() bool {
	return c.ClientSettings().ExtraFieldsPlacement == configstoreTables.ExtraFieldsPlacementHeaders
}

// ShouldCaptureClientIP returns whether request logs record client_ip; LogsStoreConfig is only set at startup.
func (c *Config) ShouldCaptureClientIP() bool {
	return c.LogsStoreConfig != nil && c.LogsStoreConfig.CaptureClientIP
}

// ShouldAllowDirectKeys returns whether callers may bypass the registered key pool via x-bf-direct-key header.
func (c *Config) ShouldAllowDirectKeys() bool {
	return c.ClientSettings().AllowDirectKeys
}

// IsProviderConfigured reports whether provider has a configuration on this gateway.
func (c *Config) IsProviderConfigured(provider schemas.ModelProvider) bool {
	_, exists := c.liveProvider(provider)
	return exists
}

// GetCustomProviderPassthrough returns a custom provider's base provider type and whether it
// set a passthrough policy, which is how a custom provider opts in to HTTP passthrough.
func (c *Config) GetCustomProviderPassthrough(provider schemas.ModelProvider) (schemas.ModelProvider, bool, bool) {
	p, exists := c.liveProvider(provider)
	if !exists || p.Config.CustomProviderConfig == nil {
		return "", false, false
	}
	return p.Config.CustomProviderConfig.BaseProviderType, p.Config.Passthrough != nil, true
}

// IsChatGPTPassthroughExcludedFromLimits reports whether the openai provider is configured to leave
// ChatGPT sign-in passthrough calls out of budgets and rate limits. It reads the provider config on
// every call, so a change to the provider applies to the next request.
func (c *Config) IsChatGPTPassthroughExcludedFromLimits() bool {
	p, ok := c.liveProvider(schemas.OpenAI)
	return ok && p.Config.OpenAIConfig != nil && p.Config.OpenAIConfig.ExcludeChatGPTPassthroughFromLimits
}

// GetMCPExternalClientURL returns the configured external base URL Bifrost uses as the
// redirect_uri when acting as an OAuth client to upstream MCP servers, or empty string
// if not configured. Resolves env var references automatically.
func (c *Config) GetMCPExternalClientURL() string {
	value := c.ClientSettings().MCPExternalClientURL.GetValue()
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
	return slices.Clone(c.ClientSettings().MCPOAuthReturnURLAllowlist)
}

// GetMCPClientMetadataURL returns where the admin hosts Bifrost's Client ID Metadata Document, or empty
// string when it is served under the MCP external client URL. Resolves env var references automatically.
func (c *Config) GetMCPClientMetadataURL() string {
	if c == nil {
		return ""
	}
	value := c.ClientSettings().MCPClientMetadataURL.GetValue()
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
	settings := c.ClientSettings()
	var identity oauth2.ClientIdentity
	if name := strings.TrimSpace(settings.MCPOAuthClientName); ValidateMCPOAuthClientName(name) == nil {
		identity.Name = name
	}
	if uri := strings.TrimSpace(settings.MCPOAuthClientURI); ValidateMCPOAuthClientLink(uri) == nil {
		identity.URI = uri
	}
	if uri := strings.TrimSpace(settings.MCPOAuthLogoURI); ValidateMCPOAuthClientLink(uri) == nil {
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
	cc := c.ClientSettings()
	if cc.BifrostURL == nil {
		return ""
	}
	value := strings.TrimRight(strings.TrimSpace(cc.BifrostURL.GetValue()), "/")
	if configstore.ValidatePublicBaseURL(value) != nil {
		return ""
	}
	return value
}

// GetBifrostMCPAllowWrites reports whether the Bifrost MCP serves non-GET /api tools
// (true unless turned off).
func (c *Config) GetBifrostMCPAllowWrites() bool {
	allow := c.ClientSettings().BifrostMCPAllowWrites
	return allow == nil || *allow
}

// GetOpenAPIURL returns the OpenAPI spec the Bifrost MCP builds its tools from: the
// framework config's openapi_url when one is set, else defaultURL, the build's spec
// (handlers.DefaultOpenAPIURL unless the build passes another).
func (c *Config) GetOpenAPIURL(defaultURL string) string {
	if openAPIURL := c.FrameworkSettings().Pricing.OpenAPIURL; openAPIURL != nil {
		if value := resolveOpenAPIURL(*openAPIURL); value != "" {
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
	cc := c.ClientSettings()
	if cc.A2AExternalClientURL == nil {
		return ""
	}
	value := cc.A2AExternalClientURL.GetValue()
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

// GetMCPHeaderCombinedAllowlist returns the combined allowlist for MCP headers across all MCP
// clients: every entry a client lists, and "*" once, last, when any client allows every header. It
// is the view rebuilt whenever a client changes, so a request reads one pointer. The list is
// shared; callers must not change it.
func (c *Config) GetMCPHeaderCombinedAllowlist() schemas.WhiteList {
	if allowlist := c.mcpHeaderAllowlist.Load(); allowlist != nil {
		return *allowlist
	}
	return schemas.WhiteList{}
}

// rebuildMCPHeaderAllowlist recomputes the MCP header allowlist view from the live store's MCP
// clients: the clients' lists join, and a client allowing every header adds "*" once, last, so the
// headers other clients name explicitly stay visible.
func (c *Config) rebuildMCPHeaderAllowlist() {
	allowlist := schemas.WhiteList{}
	unrestricted := false
	c.LiveStore.Collections.MCPClients.Range(func(client *registry.MCPClient) bool {
		if client.Config.AllowedExtraHeaders.IsUnrestricted() {
			unrestricted = true
			return true
		}
		allowlist = append(allowlist, client.Config.AllowedExtraHeaders...)
		return true
	})
	if unrestricted {
		allowlist = append(allowlist, "*")
	}
	c.mcpHeaderAllowlist.Store(&allowlist)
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
	if ttl := c.ClientSettings().AsyncJobResultTTL; ttl > 0 {
		return ttl
	}
	return logstore.DefaultAsyncJobResultTTL
}

// GetSharedTables returns the tables that keep state between requests.
func (c *Config) GetSharedTables() *SharedTables {
	return c.SharedTables
}

// Close gracefully shuts down all background components associated with the Config.
// This includes ModelCatalog sync worker, OAuthTokenRefreshWorker, the live store sweep,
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
	if c.LiveStore != nil {
		c.LiveStore.Close()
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

// initFeatureFlags constructs the feature flag store over the live store's
// records, which loadLiveStore loads later, and pins the flags config.json
// sets, so they cannot be toggled via the UI.
func initFeatureFlags(ctx context.Context, config *Config, configData *ConfigData) error {
	if config.boot != nil {
		config.boot.featureFlags = configData.FeatureFlags
	}
	// Type-assert to bool so a stored `false` (or non-bool / missing key)
	// resolves to OSS mode rather than the misleading "any non-nil = true"
	// behavior of the previous `!= nil` check. The schemas comment for this
	// context key declares it as bool, so the assertion is the documented
	// shape; the comma-ok zero-value handles the unset path cleanly.
	isEnterprise, _ := ctx.Value(schemas.BifrostContextKeyIsEnterprise).(bool)
	store, err := featureflags.New(config.LiveStore, featureflags.Config{IsEnterprise: isEnterprise})
	if err != nil {
		return fmt.Errorf("failed to initialize feature flags: %w", err)
	}
	config.FeatureFlags = store

	if configData != nil && configData.FeatureFlags != nil {
		for id, val := range configData.FeatureFlags.Flags {
			store.ApplyFile(id, val.Enabled)
		}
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

// GetProviderKeys returns a copy of provider's keys in creation order, nil when it has none. A caller
// may change the copy; the request path reads LiveStore.Views.ProviderKeyLists directly for the
// shared slice instead.
func (c *Config) GetProviderKeys(provider schemas.ModelProvider) []schemas.Key {
	list, ok := c.LiveStore.Views.ProviderKeyLists.Get(string(provider))
	if !ok {
		return nil
	}
	return append([]schemas.Key(nil), (*list)...)
}

// SetBifrostClient sets the Bifrost client in the store.
// This is used to allow the store to access the Bifrost client.
// This is useful for the MCP handler to access the Bifrost client.
func (c *Config) SetBifrostClient(client *bifrost.Bifrost) {
	c.client = client
}

// ReloadMCPClient makes memory and the runtime follow an MCP client row the caller wrote: the live
// store re-reads the row and the discovery store takes the discovery the row holds when it has none
// for the client, then the runtime follows the record (bifrost.ReloadMCPClient): a client it does not
// hold is connected, and kept with a connection checker retrying when that connect fails; a held one
// is edited, and enabled or disabled when the edit did. The MCP catalog prices its tools from the
// record. A runtime busy with another operation on the client is asked again (retryWhileMCPClientBusy)
// with the record read once. A failed re-read is a *SavedNotAppliedError and leaves memory and the
// runtime as they were; a runtime that does not take the record is a *NotAppliedError, and memory
// keeps the record, so the next reload builds it again.
func (c *Config) ReloadMCPClient(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if c.client == nil {
		return fmt.Errorf("bifrost client not set")
	}
	if c.ConfigStore == nil {
		return ErrNoConfigStore
	}
	if err := c.refreshMCPClient(ctx, id, opts...); err != nil {
		return err
	}
	c.restoreMCPDiscovery(ctx, id)
	return NotApplied(livestore.KindMCPClient, id, retryWhileMCPClientBusy(id, func() error { return c.client.ReloadMCPClient(ctx, id) }))
}

// ReloadMCPClientCredentials reconnects an existing MCP client with the credentials the caller has
// written: the live store re-reads its row, the discovery store takes the discovery the row holds
// when it has none for the client, then the runtime reconnects from them, keeping the previous
// connection when the new one fails, and asked again while another operation holds the client. A
// failed re-read is a *SavedNotAppliedError; a reconnect that fails is a *NotAppliedError.
func (c *Config) ReloadMCPClientCredentials(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	if c.client == nil {
		return fmt.Errorf("bifrost client not set")
	}
	if c.ConfigStore == nil {
		return ErrNoConfigStore
	}
	if _, ok := c.liveMCPClient(id); !ok {
		return fmt.Errorf("MCP client %s not found in in-memory MCP config", id)
	}
	if err := c.refreshMCPClient(ctx, id, opts...); err != nil {
		return err
	}
	c.restoreMCPDiscovery(ctx, id)
	if err := retryWhileMCPClientBusy(id, func() error { return c.client.ReloadMCPClientCredentials(id) }); err != nil {
		return NotApplied(livestore.KindMCPClient, id, fmt.Errorf("failed to update MCP client credentials: %w", err))
	}
	return nil
}

// mcpClientBusyRetries and mcpClientBusyRetryDelay bound how long a reload waits out another
// operation holding the client (mcp.ErrMCPClientBusy) before it reports that the runtime did not
// follow.
const (
	mcpClientBusyRetries    = 3
	mcpClientBusyRetryDelay = 500 * time.Millisecond
)

// retryWhileMCPClientBusy runs apply until it returns anything but mcp.ErrMCPClientBusy, at most
// mcpClientBusyRetries times, and returns its last error: the operation holding the client ends
// shortly, and the record apply builds from is already read.
func retryWhileMCPClientBusy(id string, apply func() error) error {
	var err error
	for attempt := 1; attempt <= mcpClientBusyRetries; attempt++ {
		if err = apply(); !errors.Is(err, mcp.ErrMCPClientBusy) || attempt == mcpClientBusyRetries {
			return err
		}
		logger.Warn("MCP client %s is busy with another operation (attempt %d/%d); retrying in %s", id, attempt, mcpClientBusyRetries, mcpClientBusyRetryDelay)
		time.Sleep(mcpClientBusyRetryDelay)
	}
	return err
}

// RemoveMCPClient makes memory and the runtime follow an MCP client delete the caller committed: the
// runtime stops serving the client, and its record is dropped without reading the database, so the
// records that named it follow their links in the same refresh (the virtual keys it was granted to
// are re-read). The MCP catalog prices tools from the record, so its prices, keyed by client name,
// go with it and do not apply to the next client registered under that name. The record is dropped
// whatever the runtime returned, since the row is gone: a runtime that cannot stop the client is
// returned as a *SavedNotAppliedError, joined with a failed re-read's.
func (c *Config) RemoveMCPClient(ctx context.Context, id string) error {
	if c.client == nil {
		return fmt.Errorf("bifrost client not set")
	}
	if c.ConfigStore == nil {
		return ErrNoConfigStore
	}
	var stopErr error
	// A client is configured but not registered at runtime when its initialization failed.
	if c.mcpClientRegistered(id) {
		if err := c.client.RemoveMCPClient(id); err != nil {
			stopErr = &SavedNotAppliedError{Err: fmt.Errorf("failed to remove MCP client: %w", err)}
		}
	}
	return errors.Join(stopErr, c.removeMCPClient(ctx, id))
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
	return c.oauth2SigningKey.Get(ctx, oauth2SigningKeyCacheKey)
}

// loadOAuth2SigningKey is the signing key cache's loader: it reads the key from
// the config store, and fails when no config store is wired. The cache holds
// one entry, whose key is the request, so the request carries nothing the load
// needs.
func (c *Config) loadOAuth2SigningKey(ctx context.Context, _ string) (*configstoreTables.OAuth2SigningKey, string, error) {
	if c.ConfigStore == nil {
		return nil, "", fmt.Errorf("config store unavailable")
	}
	k, err := c.ConfigStore.GetOAuth2SigningKey(ctx)
	return k, "", err
}

// Webhook endpoint config is served from the live store on the submit path and by the delivery
// worker, so neither performs a database read. Every write refreshes the endpoint's record.
// Operational counters are read from the store, not from the record.

// WebhookEndpointByID returns the endpoint for id, or false when it does not exist. Callers must
// treat the returned endpoint as read-only.
func (c *Config) WebhookEndpointByID(id string) (*configstoreTables.TableWebhookEndpoint, bool) {
	endpoint, ok := c.LiveStore.Collections.WebhookEndpoints.Get(id)
	if !ok {
		return nil, false
	}
	return &endpoint.TableWebhookEndpoint, true
}

// WebhookEndpointByName returns the endpoint with the given unique name, or false when it does
// not exist. Callers must treat the returned endpoint as read-only.
func (c *Config) WebhookEndpointByName(name string) (*configstoreTables.TableWebhookEndpoint, bool) {
	endpoint, ok := c.LiveStore.Collections.WebhookEndpoints.GetBy(registry.WebhookEndpointByName, name)
	if !ok {
		return nil, false
	}
	return &endpoint.TableWebhookEndpoint, true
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
//
// Detected providers are added to providers, and their keys to keys; loadProviders writes them to
// the config store with the rest of the merged providers.
func autoDetectProviders(providers map[schemas.ModelProvider]configstore.ProviderConfig, keys map[schemas.ModelProvider][]schemas.Key) {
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
				// Create default provider configuration and its key
				providers[provider] = configstore.ProviderConfig{
					ConcurrencyAndBufferSize: &schemas.DefaultConcurrencyAndBufferSize,
				}
				keys[provider] = []schemas.Key{
					{
						ID:     keyID,
						Name:   fmt.Sprintf("%s_auto_detected", envVar),
						Value:  *schemas.NewSecretVar("env." + envVar),
						Models: schemas.WhiteList{"*"},
						Weight: 1.0,
					},
				}
				logger.Info("auto-detected %s provider from environment variable %s", provider, envVar)
				detectedCount++
				break // Only use the first found env var for each provider
			}
		}
	}
	if detectedCount > 0 {
		logger.Info("auto-configured %d provider(s) from environment variables", detectedCount)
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
// API. mcpClientExists reports whether an MCP client with a name is configured.
//
// Names must be unique: the name is what the model calls, and also what decides which
// client tool an entry replaces, so two entries with one name would be ambiguous. The
// same MCP tool twice would offer the model one tool under two names.
//
// The referenced client must exist now. At request time a missing client fails open,
// so a typo here would otherwise leave the provider serving requests without the tool
// the operator configured and with no error anywhere. The tool itself is not checked:
// a client's tool list is only known once it connects, and that is a runtime concern.
func ValidateInjectedTools(tools []schemas.InjectedTool, mcpClientExists func(name string) bool) error {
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
	for i, tool := range tools {
		if !mcpClientExists(tool.MCPClientName) {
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
func unresolvedInjectedTools(providers map[schemas.ModelProvider]configstore.ProviderConfig, mcpClientExists func(name string) bool) []string {
	var problems []string
	for provider, config := range providers {
		if err := ValidateInjectedTools(config.InjectedTools, mcpClientExists); err != nil {
			problems = append(problems, fmt.Sprintf("provider %s: %v", provider, err))
		}
	}
	sort.Strings(problems)
	return problems
}

// bedrockKeysRefusingCallerBuckets returns one line per Bedrock provider (or custom provider built
// on it) naming its keys that list no buckets in batch_s3_config and do not set allow_any_bucket.
// Such a key refuses every S3 location a virtual-key caller names (file, batch and s3:// media
// requests), so operators who relied on naming buckets per request learn at boot which keys
// changed and the two ways to allow them. keys are boot's, held apart from the provider configs.
// Lines and names are sorted so the boot log is stable.
func bedrockKeysRefusingCallerBuckets(providers map[schemas.ModelProvider]configstore.ProviderConfig, keys map[schemas.ModelProvider][]schemas.Key) []string {
	var lines []string
	for provider, config := range providers {
		base := provider
		if config.CustomProviderConfig != nil && config.CustomProviderConfig.BaseProviderType != "" {
			base = config.CustomProviderConfig.BaseProviderType
		}
		if base != schemas.Bedrock {
			continue
		}
		var names []string
		for _, key := range keys[provider] {
			if key.BedrockKeyConfig != nil && key.BedrockKeyConfig.BatchS3Config != nil &&
				(len(key.BedrockKeyConfig.BatchS3Config.Buckets) > 0 || key.BedrockKeyConfig.BatchS3Config.AllowAnyBucket) {
				continue
			}
			names = append(names, strconv.Quote(key.Name))
		}
		if len(names) == 0 {
			continue
		}
		sort.Strings(names)
		lines = append(lines, fmt.Sprintf("provider %s keys %s list no buckets in batch_s3_config: virtual-key requests that name an S3 location with these keys are refused; list the buckets in batch_s3_config.buckets, or set batch_s3_config.allow_any_bucket to accept any bucket", provider, strings.Join(names, ", ")))
	}
	sort.Strings(lines)
	return lines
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
	// Boot validates stored plugins before the live store loads, against the providers it merged.
	if c.boot != nil {
		if _, ok := c.boot.providers[schemas.ModelProvider(provider)]; !ok {
			return fmt.Errorf("failed to get provider config for %s: %w", provider, ErrNotFound)
		}
	} else if _, ok := c.liveProvider(schemas.ModelProvider(provider)); !ok {
		return fmt.Errorf("failed to get provider config for %s: %w", provider, ErrNotFound)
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
	tx                        *gorm.DB // the sync's transaction, which the guard reads through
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
// The rate-limit reads, and the registered guard that says whether a profile governs an entity, run
// inside the caller's transaction, so they see what it has already written.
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
	customersToAdd, customersToUpdate []configstore.CustomerConfig,
	teamsToAdd, teamsToUpdate []configstore.TeamConfig,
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
		tx:                        tx,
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
	for _, customers := range [][]configstore.CustomerConfig{customersToAdd, customersToUpdate} {
		for i := range customers {
			customerCandidates[customers[i].ID] = len(customers[i].Budgets) > 0 || customers[i].RateLimit != nil || customers[i].BudgetID != nil
		}
	}
	teamCandidates := map[string]bool{}
	for _, teams := range [][]configstore.TeamConfig{teamsToAdd, teamsToUpdate} {
		for i := range teams {
			teamCandidates[teams[i].ID] = len(teams[i].Budgets) > 0 || teams[i].RateLimit != nil
		}
	}
	if config.boot.governance != nil {
		for i := range config.boot.governance.Customers {
			customer := &config.boot.governance.Customers[i]
			if customer.RateLimitID != nil && writing[*customer.RateLimitID] {
				customerCandidates[customer.ID] = true
			}
		}
		for i := range config.boot.governance.Teams {
			team := &config.boot.governance.Teams[i]
			if team.RateLimitID != nil && writing[*team.RateLimitID] {
				teamCandidates[team.ID] = true
			}
		}
	}

	// A governed owner keeps the rate-limit link it has, so its row is locked before the link is read: a
	// concurrent relink then waits for this sync instead of being overwritten with the link read here.
	// Owners are locked in id order (customers, teams, keys), before any limit.
	if err := lockGovernedOwnerCandidates(ctx, tx, configstoreTables.TableCustomer{}.TableName(), slices.Collect(maps.Keys(customerCandidates))); err != nil {
		return governedConfigEntities{}, err
	}
	if err := lockGovernedOwnerCandidates(ctx, tx, configstoreTables.TableTeam{}.TableName(), slices.Collect(maps.Keys(teamCandidates))); err != nil {
		return governedConfigEntities{}, err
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

	// Each touched key's owner, and the rate limit it links in the store: config.boot.governance already
	// carries the file's entry for a key being updated, whose rate limit adopt may have deleted.
	touched := make([]string, 0, len(candidates))
	for id, isTouched := range candidates {
		if isTouched {
			touched = append(touched, id)
		}
	}
	slices.Sort(touched)
	if err := lockGovernedOwnerCandidates(ctx, tx, configstoreTables.TableVirtualKey{}.TableName(), touched); err != nil {
		return governedConfigEntities{}, err
	}
	stored := map[string]*configstoreTables.TableVirtualKey{}
	if len(touched) > 0 {
		var rows []configstoreTables.TableVirtualKey
		if err := tx.Select("id", "owner_type", "owner_id", "rate_limit_id").Where("id IN ?", touched).Find(&rows).Error; err != nil {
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

// virtualKeyLegacyLimitHolder names the record that owns the key, in the guard's terms, or "" when no
// record does.
func virtualKeyLegacyLimitHolder(vk *configstoreTables.TableVirtualKey) (holderKind, holderID string) {
	if vk == nil || vk.OwnerType == nil || vk.OwnerID == nil || *vk.OwnerType == "user" {
		return "", ""
	}
	return *vk.OwnerType, *vk.OwnerID
}

// lookup names the profile governing an entity, "" for none, governorUnknown when the guard failed,
// asking the guard once per entity and recording the answer for the reason answers gives.
func (g *governedConfigEntities) lookup(ctx context.Context, holderKind, holderID string) string {
	key := holderKind + ":" + holderID
	if governedBy, asked := g.answers[key]; asked {
		return governedBy
	}
	governedBy, err := governance.LegacyLimitsGovernedBy(ctx, g.tx, holderKind, holderID)
	if err != nil {
		logger.Error("could not check whether %s %s is governed by an access profile, so its limits from config.json are skipped this boot: %v", holderKind, holderID, err)
		governedBy = governorUnknown
	}
	g.answers[key] = governedBy
	return governedBy
}

// preservedRateLimitIDs lists the stored rate limits governed teams, customers and keys keep linking.
func (g *governedConfigEntities) preservedRateLimitIDs() []string {
	var ids []string
	for _, links := range []map[string]*string{g.rateLimitOfCustomer, g.rateLimitOfTeam, g.rateLimitOfKey} {
		for _, id := range links {
			if id != nil && *id != "" {
				ids = append(ids, *id)
			}
		}
	}
	return ids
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
	governedBy, err = governance.LegacyLimitsGovernedBy(ctx, tx, holderKind, id)
	if err != nil {
		logger.Error("could not check whether %s %s is governed by an access profile, so its limits from config.json are skipped this boot: %v", holderKind, id, err)
		governedBy = governorUnknown
		warn = false
	}
	if governedBy == "" {
		return "", nil, nil
	}
	record, err := store.GetEntity(ctx, holderKind, id, tx)
	if errors.Is(err, configstore.ErrNotFound) {
		// The file is creating the entity in this same transaction, so it links nothing yet.
		return governedBy, nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("failed to read %s %s before applying its limits: %w", holderKind, id, err)
	}
	rateLimitID = record.RateLimitID()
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
	return c.ClientSettings().A2AStoreRawRequestResponse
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

// GetSkillsExternalClientURL returns the configured public marketplace URL without request-header fallbacks.
func (c *Config) GetSkillsExternalClientURL() string {
	value := c.ClientSettings().SkillsExternalClientURL.GetValue()
	if err := configstore.ValidatePublicBaseURL(value); err != nil {
		return ""
	}
	return strings.TrimRight(value, "/")
}

// GetA2APrivateAllowlist returns a copy of the permitted private Agent Gateway destinations.
func (c *Config) GetA2APrivateAllowlist() []string {
	return slices.Clone(c.ClientSettings().A2APrivateAllowlist)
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
// a datasheet-marked model on Alchemy (decision model IDs are not public, so fallback is false),
// a Gemini Decision model on Gemini or Vertex, Rune on Fireworks, a Microsoft decision model or the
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
	return c.usesDecisionClassifier(provider, listed, c.customDecisionProviderConfig)
}

// usesDecisionClassifier is UsesDecisionClassifier reading each provider's custom configuration
// through customOf, so a save can be checked against the configuration it has not stored yet.
func (c *Config) usesDecisionClassifier(provider schemas.ModelProvider, listed string, customOf func(schemas.ModelProvider) *schemas.CustomProviderConfig) bool {
	model := c.decisionAliasTarget(provider, listed)
	base := provider
	if custom := customOf(provider); custom != nil {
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
	return c.supportsClassifierScore(provider, listed, c.customDecisionProviderConfig)
}

// supportsClassifierScore is SupportsClassifierScore reading custom configurations through customOf.
func (c *Config) supportsClassifierScore(provider schemas.ModelProvider, listed string, customOf func(schemas.ModelProvider) *schemas.CustomProviderConfig) bool {
	return c.usesDecisionClassifier(provider, listed, customOf) || c.supportsClassifierText(provider, listed, customOf)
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
	case provider == schemas.Alchemy:
		// Alchemy's decision model IDs are not public, so only supports_decisions rows count.
		fallback = false
	case provider == schemas.Gemini || provider == schemas.Vertex:
		fallback = schemas.IsGeminiDecisionModel(model)
	case provider == schemas.Fireworks:
		fallback = schemas.IsFireworksDecisionModel(model)
	}
	return schemas.ResolveModelCaps(provider, model).SupportsDecisions(fallback)
}

// customDecisionProviderConfig returns the provider's custom configuration, or nil for
// a built-in provider or one that is not configured.
func (c *Config) customDecisionProviderConfig(provider schemas.ModelProvider) *schemas.CustomProviderConfig {
	p, ok := c.liveProvider(provider)
	if !ok {
		return nil
	}
	return p.Config.CustomProviderConfig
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

// ValidateSafeguardModels refuses a classifier pair whose models cannot serve their stages, so a
// save fails instead of review being skipped on every request: the classifier needs a decisions
// or chat model, and the reviewer a chat model, since it reasons and names the rule it applies.
// A nil pair clears the setting and is accepted.
func (c *Config) ValidateSafeguardModels(pair *schemas.SafeguardsClassifier) error {
	return c.validateSafeguardModels(pair, c.customDecisionProviderConfig)
}

// ValidateProviderSafeguardModels checks a provider save's classifier pair as
// ValidateSafeguardModels does, reading custom (nil for none) as the saved provider's custom
// configuration and the stored one for every other provider, since the save has not stored it yet.
func (c *Config) ValidateProviderSafeguardModels(provider schemas.ModelProvider, custom *schemas.CustomProviderConfig, pair *schemas.SafeguardsClassifier) error {
	return c.validateSafeguardModels(pair, func(p schemas.ModelProvider) *schemas.CustomProviderConfig {
		if p == provider {
			return custom
		}
		return c.customDecisionProviderConfig(p)
	})
}

// validateSafeguardModels checks the pair, reading each provider's custom configuration through customOf.
func (c *Config) validateSafeguardModels(pair *schemas.SafeguardsClassifier, customOf func(schemas.ModelProvider) *schemas.CustomProviderConfig) error {
	if pair == nil {
		return nil
	}
	if !c.supportsClassifierScore(pair.Classifier.Provider, pair.Classifier.Model, customOf) {
		return fmt.Errorf("classifier %s cannot score tool calls: use a decisions or chat model", pair.Classifier.QualifiedName())
	}
	if !c.supportsClassifierText(pair.Reviewer.Provider, pair.Reviewer.Model, customOf) {
		return fmt.Errorf("reviewer %s cannot review tool calls: the reviewer must be a chat model, not a decisions or completion-only model", pair.Reviewer.QualifiedName())
	}
	return nil
}

// SupportsClassifierText permits uncatalogued deployments and known conversational models.
func (c *Config) SupportsClassifierText(provider schemas.ModelProvider, model string) bool {
	return c.supportsClassifierText(provider, model, c.customDecisionProviderConfig)
}

// supportsClassifierText is SupportsClassifierText reading custom configurations through customOf.
func (c *Config) supportsClassifierText(provider schemas.ModelProvider, model string, customOf func(schemas.ModelProvider) *schemas.CustomProviderConfig) bool {
	// Classifier prompts are chat requests.
	if custom := customOf(provider); custom != nil && !custom.IsOperationAllowed(schemas.ChatCompletionRequest) {
		return false
	}
	if c.usesDecisionClassifier(provider, model, customOf) {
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

// runEntityCutover copies teams and customers into the entity tables and gives keys, budgets and rate
// limits their owners, once, before anything from config.json is written. It stops startup with the
// report when its check finds a difference. Afterwards writes to teams and customers are mirrored
// into the entity tables.
func runEntityCutover(ctx context.Context, store configstore.ConfigStore, logger schemas.Logger) error {
	db := store.DB()
	if db == nil {
		return nil
	}
	report, err := entitycutover.Run(ctx, db, logger, entitycutover.Core{})
	if err != nil {
		if report != nil {
			for _, f := range report.Findings {
				logger.Error("entity cutover: %s %s: %s", f.Severity, f.Code, f.Message)
			}
		}
		return fmt.Errorf("entity cutover: %w", err)
	}
	return nil
}

// isRecordOwnerType reports whether an owner pair names a record of an entity type, rather than a
// key, a provider or model config, or a user.
func isRecordOwnerType(ownerType string) bool {
	switch ownerType {
	case "", "user", "virtual_key", "provider_config", "model_config":
		return false
	}
	return true
}

// teamInlineBudgets returns a config.json team's inline budgets owned by the team. One without an id is
// skipped: it could never be matched to its stored row on the next load.
func teamInlineBudgets(team configstore.TeamConfig) []configstoreTables.TableBudget {
	var out []configstoreTables.TableBudget
	for _, b := range team.Budgets {
		if b.ID == "" {
			logger.Warn("config.json declares an inline budget without an id on team %s: it is skipped", team.ID)
			continue
		}
		ownBudget(&b, schemas.EntityTypeTeam, team.ID)
		out = append(out, b)
	}
	return out
}
