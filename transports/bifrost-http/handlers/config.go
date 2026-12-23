package handlers

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/plugins/compat"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// securityHeaders is the list of headers that cannot be configured in allowlist/denylist
// These headers are always blocked for security reasons regardless of user configuration
var securityHeaders = []string{
	"authorization",
	"proxy-authorization",
	"cookie",
	"host",
	"content-length",
	"connection",
	"transfer-encoding",
	"x-api-key",
	"x-goog-api-key",
	"xi-api-key",
	"x-bf-api-key",
	"x-bf-vk",
}

func getPasswordPolicyFailures(password string) []string {
	failures := make([]string, 0, 5)
	hasUppercase := false
	hasLowercase := false
	hasDigit := false
	hasSpecial := false

	for i := 0; i < len(password); i++ {
		char := password[i]
		switch {
		case char >= 'A' && char <= 'Z':
			hasUppercase = true
		case char >= 'a' && char <= 'z':
			hasLowercase = true
		case char >= '0' && char <= '9':
			hasDigit = true
		default:
			hasSpecial = true
		}
	}

	if len(password) < 12 {
		failures = append(failures, "at least 12 characters")
	}
	if !hasUppercase {
		failures = append(failures, "one uppercase letter")
	}
	if !hasLowercase {
		failures = append(failures, "one lowercase letter")
	}
	if !hasDigit {
		failures = append(failures, "one number")
	}
	if !hasSpecial {
		failures = append(failures, "one special character")
	}

	return failures
}

// ConfigManager is the interface for the config manager
type ConfigManager interface {
	UpdateAuthConfig(ctx context.Context, authConfig *configstore.AuthConfig) error
	// ValidateSetupToken checks the one-time bootstrap token required to create the
	// first admin account. Returns true once an admin account already exists.
	ValidateSetupToken(token string) bool
	// ValidateConfiguredSetupToken checks a token against the operator-configured setup
	// token regardless of whether an admin account exists; false when none is configured.
	ValidateConfiguredSetupToken(token string) bool
	ReloadClientConfigFromConfigStore(ctx context.Context) error
	UpdateSyncConfig(ctx context.Context) error
	ForceReloadPricing(ctx context.Context) error
	UpdateDropExcessRequests(ctx context.Context, value bool)
	UpdateMCPToolManagerConfig(ctx context.Context, maxAgentDepth int, toolExecutionTimeoutInSeconds int, codeModeBindingLevel string, disableAutoToolInject bool, maxInstructionsPerClient int, maxInstructionsTotal int, codeModeLimits *schemas.MCPCodeModeLimits) error
	ReloadPlugin(ctx context.Context, name string, path *string, pluginConfig any, placement *schemas.PluginPlacement, order *int) error
	RemovePlugin(ctx context.Context, name string) error
	ReloadProxyConfig(ctx context.Context, config *configstoreTables.GlobalProxyConfig) error
	ReloadHeaderFilterConfig(ctx context.Context, config *configstoreTables.GlobalHeaderFilterConfig) error
}

// ConfigHandler manages runtime configuration updates for Bifrost.
// It provides endpoints to update and retrieve settings persisted via the ConfigStore backed by sql database.
type ConfigHandler struct {
	store         *lib.Config
	configManager ConfigManager
	saveMu        sync.Mutex       // Serializes updateConfig from snapshot through publication
	sockets       DashboardSockets // closes this node's dashboard sockets when a credential change flushes the sessions; nil leaves them open
}

// SetDashboardSockets gives the handler the dashboard sockets a credential change closes.
func (h *ConfigHandler) SetDashboardSockets(sockets DashboardSockets) {
	h.sockets = sockets
}

// NewConfigHandler creates a new handler for configuration management.
// It requires the Bifrost client, a logger, and the config store.
func NewConfigHandler(configManager ConfigManager, store *lib.Config) *ConfigHandler {
	return &ConfigHandler{
		configManager: configManager,
		store:         store,
	}
}

// RegisterRoutes registers the configuration-related routes.
// It adds the `PUT /api/config` endpoint.
func (h *ConfigHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.GET("/api/config", lib.ChainMiddlewares(h.getConfig, middlewares...))
	r.PUT("/api/config", lib.ChainMiddlewares(h.updateConfig, middlewares...))
	r.POST("/api/config/metadata", lib.ChainMiddlewares(h.updateMetadata, middlewares...))
	r.GET("/api/version", lib.ChainMiddlewares(h.getVersion, middlewares...))
	r.GET("/api/proxy-config", lib.ChainMiddlewares(h.getProxyConfig, middlewares...))
	r.PUT("/api/proxy-config", lib.ChainMiddlewares(h.updateProxyConfig, middlewares...))
	r.POST("/api/pricing/force-sync", lib.ChainMiddlewares(h.forceSyncPricing, middlewares...))
}

// getVersion handles GET /api/version - Get the current version
func (h *ConfigHandler) getVersion(ctx *fasthttp.RequestCtx) {
	SendJSON(ctx, version)
}

// getConfig handles GET /config - Get the current configuration
func (h *ConfigHandler) getConfig(ctx *fasthttp.RequestCtx) {
	mapConfig := make(map[string]any)

	if query := string(ctx.QueryArgs().Peek("from_db")); query == "true" {
		if h.store.ConfigStore == nil {
			SendError(ctx, fasthttp.StatusServiceUnavailable, "config store not available")
			return
		}
		cc, err := h.store.ConfigStore.GetClientConfig(ctx)
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError,
				fmt.Sprintf("failed to fetch config from db: %v", err))
			return
		}
		if cc != nil {
			mapConfig["client_config"] = cc.Redacted()
		}
		// Fetching framework config
		fc, err := h.store.ConfigStore.GetFrameworkConfig(ctx)
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to fetch framework config from db: %v", err))
			return
		}
		normalizedFrameworkConfig, _, _ := lib.ResolveFrameworkPricingConfig(fc, nil)
		mapConfig["framework_config"] = *normalizedFrameworkConfig
	} else {
		mapConfig["client_config"] = h.store.ClientConfig.Redacted()
		// Snapshot under the read lock; updateConfig swaps this pointer from
		// another request goroutine.
		h.store.Mu.RLock()
		storedFrameworkConfig := h.store.FrameworkConfig
		h.store.Mu.RUnlock()
		normalizedFrameworkConfig, _, _ := lib.ResolveFrameworkPricingConfig(nil, storedFrameworkConfig)
		mapConfig["framework_config"] = *normalizedFrameworkConfig
	}
	if h.store.ConfigStore != nil {
		// Fetching governance config
		authConfig, err := h.store.ConfigStore.GetAuthConfig(ctx)
		if err != nil {
			logger.Warn("failed to get auth config from store: %v", err)
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get auth config from store: %v", err))
			return
		}
		// Getting username and password from auth config
		// This username password is for the dashboard authentication
		if authConfig != nil {
			// For password, return SecretVar structure with redacted value
			// If from env, preserve env_var reference but clear value
			// If not from env, show <redacted> as the value
			var passwordSecretVar *schemas.SecretVar
			if authConfig.AdminPassword != nil && authConfig.AdminPassword.IsFromSecret() {
				passwordSecretVar = authConfig.AdminPassword.FullyRedacted()
			} else {
				passwordSecretVar = &schemas.SecretVar{
					Val: "<redacted>",
				}
			}
			mapConfig["auth_config"] = map[string]any{
				"admin_username": authConfig.AdminUserName,
				"admin_password": passwordSecretVar,
				"is_enabled":     authConfig.IsEnabled,
			}
		}
		// When authConfig is nil, no admin account has been created yet: leave
		// auth_config unset (rather than a placeholder object) so the UI's
		// isFirstTimeSetup check (!bifrostConfig?.auth_config) can tell "no admin
		// configured yet" apart from "admin configured with empty fields" and show
		// the setup-token field / include setup_token in the create request.
	} else {
		mapConfig["auth_config"] = map[string]any{
			"admin_username": &schemas.SecretVar{},
			"admin_password": &schemas.SecretVar{},
			"is_enabled":     false,
		}
	}
	mapConfig["is_db_connected"] = h.store.ConfigStore != nil
	if h.store.EnvLabel != "" {
		mapConfig["env_label"] = h.store.EnvLabel
	}
	mapConfig["disable_onboarding"] = h.store.DisableOnboarding
	if h.store.ServerConfig != nil && h.store.ServerConfig.A2AGRPCBaseDomain != "" && h.store.ServerConfig.A2AGRPCPort > 0 {
		mapConfig["agent_gateway"] = map[string]any{
			"grpc_base_domain": h.store.ServerConfig.A2AGRPCBaseDomain,
			"grpc_port":        h.store.ServerConfig.A2AGRPCPort,
		}
	}
	mapConfig["is_git_available"] = CheckGitAvailability()
	mapConfig["skills_marketplace_base_url"] = h.store.GetSkillsExternalClientURL()
	mapConfig["is_cache_connected"] = h.store.VectorStore != nil
	mapConfig["is_logs_connected"] = h.store.LogsStore != nil
	mapConfig["is_object_storage_connected"] = h.store.LogsStoreConfig != nil && h.store.LogsStoreConfig.ObjectStorage != nil
	mapConfig["object_storage_tag_catalog"] = logstore.ObjectStorageTagCatalog()
	// Fetching proxy config
	if h.store.ConfigStore != nil {
		proxyConfig, err := h.store.ConfigStore.GetProxyConfig(ctx)
		if err != nil {
			logger.Warn("failed to get proxy config from store: %v", err)
		} else if proxyConfig != nil {
			// Redact password if present
			if proxyConfig.Password != "" {
				proxyConfig.Password = "<redacted>"
			}
			proxyConfig.URL = lib.RedactProxyURLPassword(proxyConfig.URL)
			mapConfig["proxy_config"] = proxyConfig
		}
		// Fetching restart required config
		restartConfig, err := h.store.ConfigStore.GetRestartRequiredConfig(ctx)
		if err != nil {
			logger.Warn("failed to get restart required config from store: %v", err)
		} else if restartConfig != nil {
			mapConfig["restart_required"] = restartConfig
		}
		// Fetching UI/admin metadata blob (onboarding_dismissed, etc.).
		// This is a free-form key/value store that bypasses config.json sync.
		if metadata, err := h.store.ConfigStore.GetClientMetadata(ctx); err != nil {
			if !errors.Is(err, configstore.ErrNotFound) {
				logger.Warn("failed to get client metadata from store: %v", err)
			}
		} else if len(metadata) > 0 {
			mapConfig["metadata"] = metadata
		}
	}
	SendJSON(ctx, mapConfig)
}

// updateMetadata handles POST /api/config/metadata - merges a JSON object of
// key/value pairs into the ClientConfig metadata blob. Keys with a nil value
// are removed. Intended for UI/admin preferences (onboarding state, dismissed
// tooltips, etc.) and is auth-gated by the same middleware as the rest of /api/config.
func (h *ConfigHandler) updateMetadata(ctx *fasthttp.RequestCtx) {
	if h.store.ConfigStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "config store not available")
		return
	}
	var patch map[string]any
	if err := json.Unmarshal(ctx.PostBody(), &patch); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}
	if len(patch) == 0 {
		SendError(ctx, fasthttp.StatusBadRequest, "patch body must contain at least one key")
		return
	}
	// A missing row reads as an empty map, so any error here is a real read failure.
	current, err := h.store.ConfigStore.GetClientMetadata(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to read metadata: %v", err))
		return
	}
	before := map[string]any{}
	for k := range patch {
		if v, ok := current[k]; ok {
			before[k] = v
		}
	}
	if err := h.store.ConfigStore.UpdateClientMetadata(ctx, patch); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusConflict, fmt.Sprintf("failed to update metadata: %v", err))
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to update metadata: %v", err))
		return
	}
	after := map[string]any{}
	for k, v := range patch {
		if v != nil {
			after[k] = v
		}
	}
	lib.RecordAuditChange(ctx, "config_metadata.updated", "config_metadata", "client_metadata", "Client metadata", before, after)
	SendJSON(ctx, map[string]any{"success": true})
}

// authConfigWithSetupToken extends the persisted AuthConfig shape with the
// one-time bootstrap setup_token field, for the auth_config object in PUT
// /api/config requests only. setup_token lives here (nested under auth_config
// on the wire) rather than directly on configstore.AuthConfig because that
// type is also what gets persisted to and read back from the DB via
// UpdateAuthConfig/GetAuthConfig; keeping SetupToken off it means there's no
// risk of it ever being written to storage or echoed back by GET /api/config.
type authConfigWithSetupToken struct {
	configstore.AuthConfig
	// SetupToken is the operator-configured bootstrap token (see AuthMiddleware.bootstrapToken):
	// required to create the very first admin account, and accepted as proof of control for
	// changes made while dashboard auth is disabled. It is never persisted.
	SetupToken      string `json:"setup_token,omitempty"`
	CurrentPassword string `json:"current_password,omitempty"` // stored admin password, proves control while auth is disabled; never persisted
}

// updateConfig updates the core configuration settings.
// Currently, it supports hot-reloading of the `drop_excess_requests` setting.
// Note that settings like `prometheus_labels` cannot be changed at runtime.
func (h *ConfigHandler) updateConfig(ctx *fasthttp.RequestCtx) {
	if h.store.ConfigStore == nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "Config store not initialized")
		return
	}
	// Overlapping saves would each snapshot the same live config and race its
	// publication, so a later save could undo an earlier one.
	h.saveMu.Lock()
	defer h.saveMu.Unlock()

	payload := struct {
		ClientConfig    configstore.ClientConfig               `json:"client_config"`
		FrameworkConfig configstoreTables.TableFrameworkConfig `json:"framework_config"`
		AuthConfig      *authConfigWithSetupToken              `json:"auth_config"`
	}{}

	if err := json.Unmarshal(ctx.PostBody(), &payload); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}
	var requestFields struct {
		ClientConfig map[string]json.RawMessage `json:"client_config"`
	}
	if err := json.Unmarshal(ctx.PostBody(), &requestFields); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}
	clientConfigFields := requestFields.ClientConfig

	// Validate MCP external URL overrides up front — the rest of this handler
	// applies live mutations (drop-excess flag, MCP tool-manager reload, compat
	// plugin reload, in-memory MCP config) before persisting, so a late
	// rejection would leave the process in a partially-updated state.
	if err := configstore.ValidateSafeguardThresholds(&payload.ClientConfig); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if _, present := clientConfigFields["safeguards_classifier"]; present {
		if !payload.ClientConfig.SafeguardsClassifier.Valid() {
			SendError(ctx, fasthttp.StatusBadRequest, "classifier and reviewer each require a provider and model")
			return
		}
		if err := h.store.ValidateSafeguardModels(payload.ClientConfig.SafeguardsClassifier); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
	}
	if err := configstore.ValidatePublicBaseURL(payload.ClientConfig.MCPExternalClientURL.GetValue()); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("mcp_external_client_url %v", err))
		return
	}
	if err := lib.ValidateClientMetadataURL(payload.ClientConfig.MCPClientMetadataURL.GetValue()); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("mcp_client_metadata_url %v", err))
		return
	}
	if err := lib.ValidateMCPOAuthReturnURLAllowlist(payload.ClientConfig.MCPOAuthReturnURLAllowlist); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("mcp_oauth_return_url_allowlist: %v", err))
		return
	}
	payload.ClientConfig.MCPOAuthClientName = strings.TrimSpace(payload.ClientConfig.MCPOAuthClientName)
	payload.ClientConfig.MCPOAuthClientURI = strings.TrimSpace(payload.ClientConfig.MCPOAuthClientURI)
	payload.ClientConfig.MCPOAuthLogoURI = strings.TrimSpace(payload.ClientConfig.MCPOAuthLogoURI)
	if err := lib.ValidateMCPOAuthClientName(payload.ClientConfig.MCPOAuthClientName); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("mcp_oauth_client_name %v", err))
		return
	}
	if err := lib.ValidateMCPOAuthClientLink(payload.ClientConfig.MCPOAuthClientURI); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("mcp_oauth_client_uri %v", err))
		return
	}
	if err := lib.ValidateMCPOAuthClientLink(payload.ClientConfig.MCPOAuthLogoURI); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("mcp_oauth_logo_uri %v", err))
		return
	}
	if err := configstore.ValidatePublicBaseURL(payload.ClientConfig.SkillsExternalClientURL.GetValue()); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("skills_external_client_url %v", err))
		return
	}
	_, objectStorageTagsSent := clientConfigFields["object_storage_tags"]
	h.store.Mu.RLock()
	storedObjectStorageTags := h.store.ClientConfig.ObjectStorageTags
	h.store.Mu.RUnlock()
	// Only a changed tag config is checked, so a save from another settings page is not blocked by an env var unset on this node.
	if objectStorageTagsSent && !configstore.ObjectStorageTagsEqual(payload.ClientConfig.ObjectStorageTags, storedObjectStorageTags) {
		if err := logstore.ValidateObjectStorageTags(payload.ClientConfig.ObjectStorageTags); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("object_storage_tags: %v", err))
			return
		}
	}
	if err := configstore.ValidatePublicBaseURL(payload.ClientConfig.A2AExternalClientURL.GetValue()); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("a2a_external_client_url %v", err))
		return
	}
	if err := configstore.ValidatePublicBaseURL(payload.ClientConfig.BifrostURL.GetValue()); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("bifrost_url %v", err))
		return
	}
	if payload.FrameworkConfig.OpenAPIURL != nil {
		if err := configstore.ValidateOpenAPIURL(*payload.FrameworkConfig.OpenAPIURL); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("openapi_url %v", err))
			return
		}
	}

	// enforce_vk_object_ownership is a plain bool that defaults to true, so a JSON null would
	// decode as true and silently re-enable ownership. Refuse it; omit the field to keep the stored value.
	if raw, present := clientConfigFields["enforce_vk_object_ownership"]; present && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		SendError(ctx, fasthttp.StatusBadRequest, "enforce_vk_object_ownership must be true or false")
		return
	}
	// The access-profile user key settings are plain bools that default to false, so a JSON null would
	// decode as false and silently hand user key creation or deletion back to access profiles. Refuse
	// it; omit the field to keep the stored value.
	for _, field := range []string{"skip_access_profile_user_virtual_key_creation", "skip_access_profile_user_virtual_key_deletion"} {
		if raw, present := clientConfigFields[field]; present && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			SendError(ctx, fasthttp.StatusBadRequest, field+" must be true or false")
			return
		}
	}
	// A JSON null would decode as 0 and silently reset the limit; an explicit 0 is the reset.
	if raw, present := clientConfigFields["mcp_openapi_max_spec_mb"]; present && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("mcp_openapi_max_spec_mb must be an integer between 0 (the default, 32) and %d", maxMCPOpenAPISpecMB))
		return
	}

	// vk_rotation_cooldown bounds: negative is meaningless, and anything past 30
	// days keeps a retired credential alive long enough to defeat the rotation.
	if payload.ClientConfig.VKRotationCooldown < 0 {
		SendError(ctx, fasthttp.StatusBadRequest, "vk_rotation_cooldown must not be negative")
		return
	}
	if payload.ClientConfig.VKRotationCooldown.D() > configstore.MaxVKRotationCooldown {
		SendError(ctx, fasthttp.StatusBadRequest, "vk_rotation_cooldown must not exceed 30 days")
		return
	}

	// Fetching existing framework config. The URL checks below skip a URL equal
	// to the stored one, so a save that sends the stored config back is not
	// refused for a URL only config.json may set, such as a file:// catalog.
	frameworkConfig, err := h.store.ConfigStore.GetFrameworkConfig(ctx)
	if err != nil {
		logger.Warn("failed to get framework config from store: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get framework config from store: %v", err))
		return
	}
	var storedPricingURL, storedModelParametersURL, storedMCPLibraryURL *string
	if frameworkConfig != nil {
		storedPricingURL, storedModelParametersURL, storedMCPLibraryURL = frameworkConfig.PricingURL, frameworkConfig.ModelParametersURL, frameworkConfig.MCPLibraryURL
	}

	// Validating framework config. An empty pricing_url or model_parameters_url
	// (what the UI sends when the field is cleared) resets it to the default.
	if payload.FrameworkConfig.PricingURL != nil && strings.TrimSpace(*payload.FrameworkConfig.PricingURL) == "" {
		payload.FrameworkConfig.PricingURL = bifrost.Ptr(modelcatalog.DefaultPricingURL)
	}
	if payload.FrameworkConfig.ModelParametersURL != nil && strings.TrimSpace(*payload.FrameworkConfig.ModelParametersURL) == "" {
		payload.FrameworkConfig.ModelParametersURL = bifrost.Ptr(modelcatalog.DefaultModelParametersURL)
	}
	if payload.FrameworkConfig.PricingURL != nil && *payload.FrameworkConfig.PricingURL != modelcatalog.DefaultPricingURL &&
		!sameAsStoredURL(*payload.FrameworkConfig.PricingURL, storedPricingURL) {
		if err := checkURLAccessibility(*payload.FrameworkConfig.PricingURL); err != nil {
			logger.Warn("failed to check the accessibility of the pricing URL: %v", err)
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("failed to check the accessibility of the pricing URL: %v", err))
			return
		}
	}
	if payload.FrameworkConfig.ModelParametersURL != nil && *payload.FrameworkConfig.ModelParametersURL != modelcatalog.DefaultModelParametersURL &&
		!sameAsStoredURL(*payload.FrameworkConfig.ModelParametersURL, storedModelParametersURL) {
		if err := checkURLAccessibility(*payload.FrameworkConfig.ModelParametersURL); err != nil {
			logger.Warn("failed to check the accessibility of the model parameters URL: %v", err)
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("failed to check the accessibility of the model parameters URL: %v", err))
			return
		}
	}

	// Checking the pricing sync interval
	if payload.FrameworkConfig.PricingSyncInterval != nil && *payload.FrameworkConfig.PricingSyncInterval <= 0 {
		logger.Warn("pricing sync interval must be greater than 0")
		SendError(ctx, fasthttp.StatusBadRequest, "pricing sync interval must be greater than 0")
		return
	}

	// Validate MCP library catalog URL override (only when set, non-default and changed)
	if payload.FrameworkConfig.MCPLibraryURL != nil && *payload.FrameworkConfig.MCPLibraryURL != "" && *payload.FrameworkConfig.MCPLibraryURL != modelcatalog.DefaultMCPLibraryURL &&
		!sameAsStoredURL(*payload.FrameworkConfig.MCPLibraryURL, storedMCPLibraryURL) {
		if err := checkURLAccessibility(*payload.FrameworkConfig.MCPLibraryURL); err != nil {
			logger.Warn("failed to check the accessibility of the MCP library URL: %v", err)
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("failed to check the accessibility of the MCP library URL: %v", err))
			return
		}
	}
	// Checking the MCP library sync interval: 0 disables background sync, as in
	// config.json; otherwise the same minimum the config schema enforces.
	if v := payload.FrameworkConfig.MCPLibrarySyncInterval; v != nil && *v != modelcatalog.MCPLibrarySyncDisabled && *v < modelcatalog.MinimumPricingSyncIntervalSec {
		msg := fmt.Sprintf("MCP library sync interval must be 0 (disabled) or at least %d seconds", modelcatalog.MinimumPricingSyncIntervalSec)
		logger.Warn(msg)
		SendError(ctx, fasthttp.StatusBadRequest, msg)
		return
	}
	// Checking the live models sync interval. Unlike the intervals above, 0 is
	// accepted: it is the documented way to turn the background refresher off.
	if payload.FrameworkConfig.LiveModelsSyncInterval != nil {
		interval := *payload.FrameworkConfig.LiveModelsSyncInterval
		if interval < 0 {
			logger.Warn("live models sync interval cannot be negative")
			SendError(ctx, fasthttp.StatusBadRequest, "live models sync interval cannot be negative (use 0 to disable background refresh)")
			return
		}
		if interval > 0 && interval < modelcatalog.MinimumLiveModelsSyncIntervalSec {
			logger.Warn("live models sync interval is below the minimum of %d seconds", modelcatalog.MinimumLiveModelsSyncIntervalSec)
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("live models sync interval must be 0 (disabled) or at least %d seconds", modelcatalog.MinimumLiveModelsSyncIntervalSec))
			return
		}
	}

	// Snapshot the live config under the same lock used by reloads and runtime readers.
	h.store.Mu.RLock()
	currentSnapshot := *h.store.ClientConfig
	currentSnapshot.A2APrivateAllowlist = slices.Clone(currentSnapshot.A2APrivateAllowlist)
	h.store.Mu.RUnlock()
	currentConfig := &currentSnapshot
	// Build the update on an independent copy: the live config must not
	// change until persistence succeeds, or a failed store write would leave
	// memory ahead of the database. A shallow copy is enough because every
	// edit below replaces a whole field; nothing mutates through the shared
	// pointer or slice fields.
	copied := *currentConfig
	updatedConfig := &copied
	before := lib.AuditSnapshot(currentConfig.Redacted())

	// Validate first-admin setup before any live mutation or persistence below.
	var existingAuthConfig *configstore.AuthConfig
	var initialPasswordHash string
	if payload.AuthConfig != nil {
		var err error
		existingAuthConfig, err = h.store.ConfigStore.GetAuthConfig(ctx)
		if err != nil && !errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get auth config from store: %v", err))
			return
		}
		if existingAuthConfig == nil && payload.AuthConfig.IsEnabled {
			if !isSetupTokenAuthenticated(ctx) && !h.configManager.ValidateSetupToken(payload.AuthConfig.SetupToken) {
				SendError(ctx, fasthttp.StatusForbidden, "a valid setup token is required to create the initial admin account")
				return
			}
			if payload.AuthConfig.AdminUserName == nil || payload.AuthConfig.AdminUserName.GetValue() == "" ||
				payload.AuthConfig.AdminPassword == nil || payload.AuthConfig.AdminPassword.GetValue() == "" || payload.AuthConfig.AdminPassword.ShouldPreserveStored() {
				SendError(ctx, fasthttp.StatusBadRequest, "auth username and password must be provided")
				return
			}
			if failures := getPasswordPolicyFailures(payload.AuthConfig.AdminPassword.GetValue()); len(failures) > 0 {
				SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("auth password must include %s", strings.Join(failures, ", ")))
				return
			}
			initialPasswordHash, err = encrypt.Hash(payload.AuthConfig.AdminPassword.GetValue())
			if err != nil {
				SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid auth password: %v", err))
				return
			}
		}
	}

	// Validate MCP auth-mode / OAuth2 server settings before any live mutation
	// below (drop-excess flag, MCP tool-manager reload, compat plugin reload,
	// in-memory MCP config). A late rejection would return 400 while runtime
	// state had already changed but DB persistence was skipped, diverging
	// in-memory, core, and DB state.

	// Validate the inbound MCP auth mode against the allowed enum
	// (config.schema.json is the source of truth: headers | both | oauth).
	switch payload.ClientConfig.MCPServerAuthMode {
	case "", configstoreTables.MCPServerAuthModeHeaders, configstoreTables.MCPServerAuthModeBoth, configstoreTables.MCPServerAuthModeOAuth:
		// valid; empty means the field was omitted from a partial update
	default:
		SendError(ctx, fasthttp.StatusBadRequest, "mcp_server_auth_mode must be one of: headers, both, oauth")
		return
	}

	// oauth2_server_config only applies when discovery is enabled (both | oauth).
	// Evaluate against the effective mode so a partial update that supplies only
	// the config cannot smuggle it in while the stored mode is headers.
	effectiveAuthMode := payload.ClientConfig.MCPServerAuthMode
	if effectiveAuthMode == "" {
		effectiveAuthMode = currentConfig.MCPServerAuthMode
	}
	// The config API redacts plain telemetry header values; a value sent back still redacted
	// keeps the stored one, as provider proxy and MCP credentials do.
	restoreRedactedTelemetryHeaders(payload.ClientConfig.OAuth2ServerConfig, currentConfig.OAuth2ServerConfig)
	// A redacted value that matched nothing (its collector's endpoint or the header's name
	// changed) would be saved as the credential itself, so it must be typed again.
	if endpoint, name, ok := unrestoredRedactedTelemetryHeader(payload.ClientConfig.OAuth2ServerConfig); ok {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("re-enter the value of the %s header for collector %s: a redacted value can only be kept as it is", name, endpoint))
		return
	}
	effectiveOAuth2Config := currentConfig.OAuth2ServerConfig
	if payload.ClientConfig.OAuth2ServerConfig != nil {
		effectiveOAuth2Config = payload.ClientConfig.OAuth2ServerConfig
		var previousRedirects []string
		if currentConfig.OAuth2ServerConfig != nil {
			previousRedirects = currentConfig.OAuth2ServerConfig.AllowedRedirectURIs
		}
		if isAuthBypassed(ctx) && !slices.Equal(previousRedirects, effectiveOAuth2Config.AllowedRedirectURIs) {
			SendError(ctx, fasthttp.StatusForbidden, "changing allowed_redirect_uris requires an authenticated admin session")
			return
		}
		// It decides where browsers carry the consent link, like a redirect URI.
		var previousBrowserBaseURL string
		if currentConfig.OAuth2ServerConfig != nil {
			previousBrowserBaseURL = currentConfig.OAuth2ServerConfig.BrowserBaseURL.GetValue()
		}
		if isAuthBypassed(ctx) && previousBrowserBaseURL != effectiveOAuth2Config.BrowserBaseURL.GetValue() {
			SendError(ctx, fasthttp.StatusForbidden, "changing browser_base_url requires an authenticated admin session")
			return
		}
		// Each one is an issuer every MCP client trusts.
		var previousIssuers []*schemas.SecretVar
		if currentConfig.OAuth2ServerConfig != nil {
			previousIssuers = currentConfig.OAuth2ServerConfig.AdditionalIssuerURLs
		}
		if isAuthBypassed(ctx) && !slices.Equal(secretVarValues(previousIssuers), secretVarValues(effectiveOAuth2Config.AdditionalIssuerURLs)) {
			SendError(ctx, fasthttp.StatusForbidden, "changing additional_issuer_urls requires an authenticated admin session")
			return
		}
		if isAuthBypassed(ctx) && clientGatewayTelemetryDestinationsChanged(currentConfig.OAuth2ServerConfig, effectiveOAuth2Config) {
			SendError(ctx, fasthttp.StatusForbidden, "changing client gateway telemetry destinations requires an authenticated admin session")
			return
		}
		if isAuthBypassed(ctx) && clientGatewayEnabled(currentConfig.OAuth2ServerConfig, effectiveOAuth2Config) {
			SendError(ctx, fasthttp.StatusForbidden, "enabling the client gateway requires an authenticated admin session")
			return
		}
		if isAuthBypassed(ctx) && clientGatewayManagedSettingsChanged(currentConfig.OAuth2ServerConfig, effectiveOAuth2Config) {
			SendError(ctx, fasthttp.StatusForbidden, "changing client gateway managed settings requires an authenticated admin session")
			return
		}
		if isAuthBypassed(ctx) && clientGatewayTelemetryDropAttributesChanged(currentConfig.OAuth2ServerConfig, effectiveOAuth2Config) {
			SendError(ctx, fasthttp.StatusForbidden, "changing client gateway telemetry drop_attributes requires an authenticated admin session")
			return
		}
		for _, uri := range effectiveOAuth2Config.AllowedRedirectURIs {
			if uri == configstoreTables.AllowAnyRedirectURI {
				continue
			}
			// Entries match exactly, so a partial pattern would silently match nothing.
			if strings.Contains(uri, "*") {
				SendError(ctx, fasthttp.StatusBadRequest, `allowed_redirect_uris supports only a bare "*" wildcard`)
				return
			}
			if !isAllowedRedirectScheme(uri) {
				SendError(ctx, fasthttp.StatusBadRequest, "allowed_redirect_uris contains an invalid callback URI")
				return
			}
		}
	}

	// disable_vk_identity only makes sense in oauth mode: in both mode virtual
	// keys can still authenticate via headers, so suppressing them in the consent
	// flow alone would be misleading. Evaluate the merged config so a partial
	// update that switches the mode away from oauth (without resending the config)
	// cannot leave a previously stored disable_vk_identity active.
	if effectiveOAuth2Config != nil &&
		effectiveOAuth2Config.DisableVKIdentity &&
		effectiveAuthMode != configstoreTables.MCPServerAuthModeOAuth {
		SendError(ctx, fasthttp.StatusBadRequest, "disable_vk_identity is only valid when mcp_server_auth_mode is oauth")
		return
	}

	// Client gateways derive every URL and token claim they issue from
	// issuer_url, independently of mcp_server_auth_mode, so they need one pinned
	// just as OAuth discovery does below. Evaluated on the merged config so a
	// partial update cannot clear the issuer while a gateway stays on.
	if effectiveOAuth2Config.AnyClientGatewayEnabled() &&
		(!effectiveOAuth2Config.IssuerURL.IsSet() || effectiveOAuth2Config.IssuerURL.GetValue() == "") {
		SendError(ctx, fasthttp.StatusBadRequest, "oauth2_server_config.issuer_url must be set to a non-empty value when a client gateway (oauth2_server_config.gateways) is enabled")
		return
	}
	if err := effectiveOAuth2Config.ValidateClientGateways(); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	// Enabling discovery without a pinned issuer_url would leave every issuer
	// reference (discovery documents, authorize redirect, JWT iss/aud) derived
	// from the unauthenticated, per-request Host header - reject the write here
	// rather than accepting it and requiring a restart to discover the
	// misconfiguration (validateClientConfig enforces the same invariant at
	// load time, for config.json and pre-existing DB rows).
	if (effectiveAuthMode == configstoreTables.MCPServerAuthModeOAuth || effectiveAuthMode == configstoreTables.MCPServerAuthModeBoth) &&
		(effectiveOAuth2Config == nil || !effectiveOAuth2Config.IssuerURL.IsSet() || effectiveOAuth2Config.IssuerURL.GetValue() == "") {
		SendError(ctx, fasthttp.StatusBadRequest, "oauth2_server_config.issuer_url must be set to a non-empty value when mcp_server_auth_mode is oauth or both")
		return
	}

	if err := configstore.ValidateOAuth2BrowserBaseURL(effectiveOAuth2Config); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if err := configstore.ValidateOAuth2AdditionalIssuers(effectiveOAuth2Config); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	// Cap auth_code_ttl so a leaked one-time code can't stay valid for long.
	// This is an unconditional invariant on the stored value — enforced in every
	// mode (not just both | oauth), mirroring the load-time validateClientConfig
	// check — so a save can never persist a value that would then fail boot on the
	// next restart. A zero/omitted value falls back to the default at issuance and
	// is left alone here.
	if effectiveOAuth2Config != nil &&
		effectiveOAuth2Config.AuthCodeTTL > configstoreTables.MaxAuthCodeTTL {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("auth_code_ttl must not exceed %d seconds (15 minutes)", configstoreTables.MaxAuthCodeTTL))
		return
	}

	// The 'error' behavior rejects exactly the requests token_exchange
	// clients rely on (an identity token alongside a virtual key), so the
	// two settings are mutually exclusive — mirrored by the MCP client
	// create path rejecting token_exchange while it is 'error'. Checked up
	// front, alongside the other validations above: everything below this
	// point applies live in-memory mutations before the DB write at the end
	// of this handler, so a rejection here must happen before any of that
	// runs — otherwise a 400 would leave runtime state changed with nothing
	// persisted.
	if payload.ClientConfig.DualCredentialConflictBehavior == configstoreTables.DualCredentialConflictBehaviorError && h.store.MCPConfig != nil {
		for _, mcpClient := range h.store.MCPConfig.ClientConfigs {
			if mcpClient.AuthType == schemas.MCPAuthTypeTokenExchange {
				SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("dual_credential_conflict_behavior cannot be set to 'error' while MCP client %q uses auth_type 'token_exchange'; delete that client first or choose 'prefer_idp'/'prefer_vk'", mcpClient.Name))
				return
			}
		}
	}

	// Only an omitted field keeps the stored placement; an explicit "" or null is a supplied
	// value and must be one of the two placements like any other.
	if _, present := clientConfigFields["extra_fields_placement"]; present &&
		payload.ClientConfig.ExtraFieldsPlacement != configstoreTables.ExtraFieldsPlacementBody &&
		payload.ClientConfig.ExtraFieldsPlacement != configstoreTables.ExtraFieldsPlacementHeaders {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("extra_fields_placement must be 'body' or 'headers', got %q", payload.ClientConfig.ExtraFieldsPlacement))
		return
	}
	// The same for the entity access profile mode: only an omitted field keeps the stored mode.
	if _, present := clientConfigFields["entity_access_profile_mode"]; present &&
		payload.ClientConfig.EntityAccessProfileMode != configstoreTables.EntityAccessProfileModeUnion &&
		payload.ClientConfig.EntityAccessProfileMode != configstoreTables.EntityAccessProfileModeIntersect {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("entity_access_profile_mode must be 'union' or 'intersect', got %q", payload.ClientConfig.EntityAccessProfileMode))
		return
	}

	if err := validateMCPInstructionCaps(payload.ClientConfig.MCPMaxInstructionsPerClient, payload.ClientConfig.MCPMaxInstructionsTotal); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if mb := payload.ClientConfig.MCPOpenAPIMaxSpecMB; mb < 0 || mb > maxMCPOpenAPISpecMB {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("mcp_openapi_max_spec_mb must be between 0 (the default, 32) and %d", maxMCPOpenAPISpecMB))
		return
	}
	if payload.ClientConfig.LogRetentionDays < 1 {
		logger.Warn("log_retention_days must be at least 1")
		SendError(ctx, fasthttp.StatusBadRequest, "log_retention_days must be at least 1")
		return
	}
	if limits := payload.ClientConfig.MCPCodeModeLimits; limits != nil {
		if err := limits.Validate(); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
	}
	// Omitted keeps the current allowlist. It widens what the MCP OAuth chain
	// may reach, so only an authenticated admin may change it; resending the
	// current value (the dashboard saves the whole client config) is fine.
	_, allowlistSent := clientConfigFields["mcp_oauth_private_allowlist"]
	allowlistChanged := allowlistSent && !slices.Equal(payload.ClientConfig.MCPOAuthPrivateAllowlist, currentConfig.MCPOAuthPrivateAllowlist)
	if allowlistChanged {
		if isAuthBypassed(ctx) {
			SendError(ctx, fasthttp.StatusForbidden, "changing mcp_oauth_private_allowlist requires an authenticated admin session; enable dashboard authentication first")
			return
		}
		if _, err := network.ValidatePrivateTargetAllowlist(payload.ClientConfig.MCPOAuthPrivateAllowlist); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("mcp_oauth_private_allowlist: %v", err))
			return
		}
	}

	_, a2aAllowlistSent := clientConfigFields["a2a_private_allowlist"]
	a2aAllowlistChanged := a2aAllowlistSent && !slices.Equal(payload.ClientConfig.A2APrivateAllowlist, currentConfig.A2APrivateAllowlist)
	if a2aAllowlistChanged {
		if isAuthBypassed(ctx) {
			SendError(ctx, fasthttp.StatusForbidden, "changing a2a_private_allowlist requires an authenticated admin session; enable dashboard authentication first")
			return
		}
		if _, err := network.ValidatePrivateTargetAllowlist(payload.ClientConfig.A2APrivateAllowlist); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("a2a_private_allowlist: %v", err))
			return
		}
	}

	// It decides where a browser lands after an MCP sign-in, so only an authenticated admin may change it.
	if _, sent := clientConfigFields["mcp_oauth_return_url_allowlist"]; sent && isAuthBypassed(ctx) &&
		!slices.Equal(payload.ClientConfig.MCPOAuthReturnURLAllowlist, currentConfig.MCPOAuthReturnURLAllowlist) {
		SendError(ctx, fasthttp.StatusForbidden, "changing mcp_oauth_return_url_allowlist requires an authenticated admin session; enable dashboard authentication first")
		return
	}

	// Omitted keeps the stored tokenizer families. Validated here, before any live
	// mutation below, so a rejected name never leaves the runtime changed.
	_, tokenizersSent := clientConfigFields["usage_estimation_tokenizers"]
	var tokenizers []string
	if tokenizersSent {
		var err error
		if tokenizers, err = lib.NormalizeUsageEstimationTokenizers(payload.ClientConfig.UsageEstimationTokenizers); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
	}

	// Checked before any live change below. Omitted keeps the current cap, so a caller unaware of
	// the field never lifts it; "auto" lifts it.
	if err := setMCPProtocolCap("mcp_max_protocol_version", payload.ClientConfig.MCPMaxProtocolVersion, &updatedConfig.MCPMaxProtocolVersion); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if err := setMCPProtocolCap("mcp_server_max_protocol_version", payload.ClientConfig.MCPServerMaxProtocolVersion, &updatedConfig.MCPServerMaxProtocolVersion); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	var restartReasons []string

	if payload.ClientConfig.DropExcessRequests != currentConfig.DropExcessRequests {
		h.configManager.UpdateDropExcessRequests(ctx, payload.ClientConfig.DropExcessRequests)
		updatedConfig.DropExcessRequests = payload.ClientConfig.DropExcessRequests
	}

	// No restart needed, and nothing is applied here: the reload after a successful
	// save hands the stored list to the client, so a rejected or failed request
	// leaves the runtime on the families it had.
	if tokenizersSent && !slices.Equal(tokenizers, currentConfig.UsageEstimationTokenizers) {
		updatedConfig.UsageEstimationTokenizers = tokenizers
	}

	if payload.ClientConfig.MCPCodeModeBindingLevel != "" {
		if payload.ClientConfig.MCPCodeModeBindingLevel != string(schemas.CodeModeBindingLevelServer) && payload.ClientConfig.MCPCodeModeBindingLevel != string(schemas.CodeModeBindingLevelTool) {
			logger.Warn("mcp_code_mode_binding_level must be 'server' or 'tool'")
			SendError(ctx, fasthttp.StatusBadRequest, "mcp_code_mode_binding_level must be 'server' or 'tool'")
			return
		}
	}

	shouldReloadMCPToolManagerConfig := false

	// Only process MCPAgentDepth if explicitly provided (> 0) and different from current
	if payload.ClientConfig.MCPAgentDepth > 0 && payload.ClientConfig.MCPAgentDepth != currentConfig.MCPAgentDepth {
		updatedConfig.MCPAgentDepth = payload.ClientConfig.MCPAgentDepth
		shouldReloadMCPToolManagerConfig = true
	}

	// Only process MCPToolExecutionTimeout if explicitly provided (> 0) and different from current
	if payload.ClientConfig.MCPToolExecutionTimeout > 0 && payload.ClientConfig.MCPToolExecutionTimeout != currentConfig.MCPToolExecutionTimeout {
		updatedConfig.MCPToolExecutionTimeout = payload.ClientConfig.MCPToolExecutionTimeout
		shouldReloadMCPToolManagerConfig = true
	}

	if payload.ClientConfig.MCPCodeModeBindingLevel != "" && payload.ClientConfig.MCPCodeModeBindingLevel != currentConfig.MCPCodeModeBindingLevel {
		updatedConfig.MCPCodeModeBindingLevel = payload.ClientConfig.MCPCodeModeBindingLevel
		shouldReloadMCPToolManagerConfig = true
	}

	if payload.ClientConfig.MCPDisableAutoToolInject != currentConfig.MCPDisableAutoToolInject {
		updatedConfig.MCPDisableAutoToolInject = payload.ClientConfig.MCPDisableAutoToolInject
		shouldReloadMCPToolManagerConfig = true
	}

	// Empty means "not supplied" rather than "off", so an update that omits the field
	// leaves the current mode alone instead of silently turning forwarding off.
	// 0 is a real value here — it selects the built-in default — so these compare against the
	// current value instead of using the > 0 guard the other numeric fields use.
	if payload.ClientConfig.MCPMaxInstructionsPerClient != currentConfig.MCPMaxInstructionsPerClient {
		updatedConfig.MCPMaxInstructionsPerClient = payload.ClientConfig.MCPMaxInstructionsPerClient
		shouldReloadMCPToolManagerConfig = true
	}
	if payload.ClientConfig.MCPMaxInstructionsTotal != currentConfig.MCPMaxInstructionsTotal {
		updatedConfig.MCPMaxInstructionsTotal = payload.ClientConfig.MCPMaxInstructionsTotal
		shouldReloadMCPToolManagerConfig = true
	}
	// Omitted limits keep the current ones; {} resets every limit to its default.
	if limits := payload.ClientConfig.MCPCodeModeLimits; limits != nil && (currentConfig.MCPCodeModeLimits == nil || *limits != *currentConfig.MCPCodeModeLimits) {
		updatedConfig.MCPCodeModeLimits = limits
		shouldReloadMCPToolManagerConfig = true
	}
	if err := validateGlobalToolSyncIntervalMinutes(payload.ClientConfig.MCPToolSyncInterval); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	// Omitted keeps the current list; [] clears it, which refuses every return_url.
	if _, present := clientConfigFields["mcp_oauth_return_url_allowlist"]; present {
		updatedConfig.MCPOAuthReturnURLAllowlist = slices.Clone(payload.ClientConfig.MCPOAuthReturnURLAllowlist)
	}
	// 0 means the built-in default, so compare against the current value
	// instead of the > 0 guard used by other numeric fields.
	if payload.ClientConfig.MCPToolSyncInterval != currentConfig.MCPToolSyncInterval {
		updatedConfig.MCPToolSyncInterval = payload.ClientConfig.MCPToolSyncInterval
	}
	updatedConfig.MCPEnableTempTokenAuth = payload.ClientConfig.MCPEnableTempTokenAuth
	updatedConfig.MCPLastUserCredential = payload.ClientConfig.MCPLastUserCredential
	if allowlistChanged {
		updatedConfig.MCPOAuthPrivateAllowlist = payload.ClientConfig.MCPOAuthPrivateAllowlist
	}
	if a2aAllowlistChanged {
		updatedConfig.A2APrivateAllowlist = slices.Clone(payload.ClientConfig.A2APrivateAllowlist)
	}

	if !slices.Equal(payload.ClientConfig.PrometheusLabels, currentConfig.PrometheusLabels) {
		updatedConfig.PrometheusLabels = payload.ClientConfig.PrometheusLabels
		restartReasons = append(restartReasons, "Prometheus labels")
	}

	if !slices.Equal(payload.ClientConfig.AllowedOrigins, currentConfig.AllowedOrigins) {
		updatedConfig.AllowedOrigins = payload.ClientConfig.AllowedOrigins
		restartReasons = append(restartReasons, "Allowed origins")
	}

	if !slices.Equal(payload.ClientConfig.AllowedHeaders, currentConfig.AllowedHeaders) {
		updatedConfig.AllowedHeaders = payload.ClientConfig.AllowedHeaders
		restartReasons = append(restartReasons, "Allowed headers")
	}

	// Only update InitialPoolSize if explicitly provided (> 0) to avoid clearing stored value
	if payload.ClientConfig.InitialPoolSize > 0 {
		if payload.ClientConfig.InitialPoolSize != currentConfig.InitialPoolSize {
			restartReasons = append(restartReasons, "Initial pool size")
		}
		updatedConfig.InitialPoolSize = payload.ClientConfig.InitialPoolSize
	}

	if payload.ClientConfig.EnableLogging != nil {
		payloadLogging := *payload.ClientConfig.EnableLogging
		currentLogging := currentConfig.EnableLogging == nil || *currentConfig.EnableLogging
		if payloadLogging != currentLogging {
			restartReasons = append(restartReasons, "Logging changed")
		}
		updatedConfig.EnableLogging = payload.ClientConfig.EnableLogging
	}

	// No restart needed - logging plugin holds a live pointer to ClientConfig.DisableContentLogging,
	// and ReloadClientConfigFromConfigStore mutates the struct in place so the next request picks up the new value.
	updatedConfig.DisableContentLogging = payload.ClientConfig.DisableContentLogging
	// No restart needed - logging plugin holds a live pointer to ClientConfig.RetainContentInObjectStorage.
	updatedConfig.RetainContentInObjectStorage = payload.ClientConfig.RetainContentInObjectStorage
	updatedConfig.DisableDBPingsInHealth = payload.ClientConfig.DisableDBPingsInHealth
	// No restart needed - ReloadClientConfigFromConfigStore calls CorsMiddleware.UpdateConfig,
	// which atomically swaps in a fresh immutable snapshot carrying the new value.
	updatedConfig.DumpErrorsInConsoleLogs = payload.ClientConfig.DumpErrorsInConsoleLogs

	enforceAuthOnInference := currentConfig.EnforceAuthOnInference
	if payload.ClientConfig.HasInferenceAuthSetting() {
		enforceAuthOnInference = payload.ClientConfig.EnforceAuthOnInference
	} else if payload.AuthConfig != nil && payload.AuthConfig.IsEnabled && existingAuthConfig == nil {
		enforceAuthOnInference = true
	}
	updatedConfig.EnforceAuthOnInference = enforceAuthOnInference
	// Sync deprecated columns to match new field so they stay consistent in the DB
	updatedConfig.EnforceGovernanceHeader = enforceAuthOnInference
	updatedConfig.EnforceSCIMAuth = enforceAuthOnInference

	// Only update when explicitly provided to avoid clearing the stored default (prefer_idp).
	// The conflict-vs-token_exchange validation already ran up front, before
	// any live mutation.
	if payload.ClientConfig.DualCredentialConflictBehavior != "" {
		updatedConfig.DualCredentialConflictBehavior = payload.ClientConfig.DualCredentialConflictBehavior
	}

	// Copied only when sent (validated up front), so an omitted field keeps the stored placement.
	if _, present := clientConfigFields["safeguards_classifier"]; present {
		updatedConfig.SafeguardsClassifier = payload.ClientConfig.SafeguardsClassifier
	}
	// Each threshold is copied only when sent, so an omitted one keeps its stored value and null clears it.
	if _, present := clientConfigFields["safeguards_classifier_threshold"]; present {
		updatedConfig.SafeguardsClassifierThreshold = payload.ClientConfig.SafeguardsClassifierThreshold
	}
	if _, present := clientConfigFields["safeguards_reviewer_threshold"]; present {
		updatedConfig.SafeguardsReviewerThreshold = payload.ClientConfig.SafeguardsReviewerThreshold
	}
	if _, present := clientConfigFields["extra_fields_placement"]; present {
		updatedConfig.ExtraFieldsPlacement = payload.ClientConfig.ExtraFieldsPlacement
	}

	// Only update MaxRequestBodySizeMB if explicitly provided (> 0) to avoid clearing stored value
	if payload.ClientConfig.MaxRequestBodySizeMB > 0 {
		if payload.ClientConfig.MaxRequestBodySizeMB != currentConfig.MaxRequestBodySizeMB {
			restartReasons = append(restartReasons, "Max request body size")
		}
		updatedConfig.MaxRequestBodySizeMB = payload.ClientConfig.MaxRequestBodySizeMB
	}

	// Compat plugin reload is applied after the save below
	newCompat := payload.ClientConfig.Compat
	shouldReloadCompat := newCompat != currentConfig.Compat
	updatedConfig.Compat = newCompat
	// Only update MCP fields if explicitly provided (non-zero) to avoid clearing stored values
	if payload.ClientConfig.MCPAgentDepth > 0 {
		updatedConfig.MCPAgentDepth = payload.ClientConfig.MCPAgentDepth
	}
	if payload.ClientConfig.MCPToolExecutionTimeout > 0 {
		updatedConfig.MCPToolExecutionTimeout = payload.ClientConfig.MCPToolExecutionTimeout
	}
	// 0 is a valid value (the built-in default), so persist it when changed.
	if payload.ClientConfig.MCPToolSyncInterval != currentConfig.MCPToolSyncInterval {
		updatedConfig.MCPToolSyncInterval = payload.ClientConfig.MCPToolSyncInterval
	}
	// Only update MCPCodeModeBindingLevel if payload is non-empty to avoid clearing stored value
	if payload.ClientConfig.MCPCodeModeBindingLevel != "" {
		updatedConfig.MCPCodeModeBindingLevel = payload.ClientConfig.MCPCodeModeBindingLevel
	}

	// Only update AsyncJobResultTTL if explicitly provided (> 0) to avoid clearing stored value
	if payload.ClientConfig.AsyncJobResultTTL > 0 {
		updatedConfig.AsyncJobResultTTL = payload.ClientConfig.AsyncJobResultTTL
	}

	// RequiredHeaders changes only when sent, so a save from another settings page keeps the
	// header gate; null or [] clears it. No restart needed: the governance plugin reads it via pointer.
	if _, present := clientConfigFields["required_headers"]; present {
		updatedConfig.RequiredHeaders = payload.ClientConfig.RequiredHeaders
	}

	// Handle LoggingHeaders changes (no restart needed - logging plugin reads via pointer)
	updatedConfig.LoggingHeaders = payload.ClientConfig.LoggingHeaders

	// Handle WhitelistedRoutes changes (updated dynamically via AuthMiddleware)
	updatedConfig.WhitelistedRoutes = payload.ClientConfig.WhitelistedRoutes

	// Toggle whether deleted virtual keys should appear in logs filter data.
	updatedConfig.HideDeletedVirtualKeysInFilters = payload.ClientConfig.HideDeletedVirtualKeysInFilters

	// Request types hidden from log reads. No restart needed: the log routes read the
	// live client config on every request, and the filter-data cache keys on the list.
	updatedConfig.HiddenRequestTypes = lib.NormalizeHiddenRequestTypes(payload.ClientConfig.HiddenRequestTypes)

	// Toggle allowing per-request override for content storage and raw request/response storage
	updatedConfig.AllowPerRequestContentStorageOverride = payload.ClientConfig.AllowPerRequestContentStorageOverride

	// Toggle allowing per-request override for raw request/response exposure
	updatedConfig.AllowPerRequestRawOverride = payload.ClientConfig.AllowPerRequestRawOverride

	// Toggle allowing direct key bypass via x-bf-direct-key header
	updatedConfig.AllowDirectKeys = payload.ClientConfig.AllowDirectKeys
	// Read by the daily expired-key cleanup job from the store, so no restart is needed.
	updatedConfig.DeleteExpiredVirtualKeys = payload.ClientConfig.DeleteExpiredVirtualKeys
	// Copied only when sent: an omitted field unmarshals as the default (true), which would
	// re-enable ownership on a partial save. Readers pick the saved value up on the next request.
	if _, present := clientConfigFields["enforce_vk_object_ownership"]; present {
		updatedConfig.EnforceVKObjectOwnership = payload.ClientConfig.EnforceVKObjectOwnership
	}
	// Copied only when sent, so a partial save doesn't silently hand key lifecycle back to access profiles.
	if _, present := clientConfigFields["skip_access_profile_user_virtual_key_creation"]; present {
		updatedConfig.SkipAccessProfileUserVirtualKeyCreation = payload.ClientConfig.SkipAccessProfileUserVirtualKeyCreation
	}
	if _, present := clientConfigFields["skip_access_profile_user_virtual_key_deletion"]; present {
		updatedConfig.SkipAccessProfileUserVirtualKeyDeletion = payload.ClientConfig.SkipAccessProfileUserVirtualKeyDeletion
	}
	// Copied only when sent, so a partial save keeps the limit; 0 resets it to the default.
	// The next spec load reads it, so no reload is needed.
	if _, present := clientConfigFields["mcp_openapi_max_spec_mb"]; present {
		updatedConfig.MCPOpenAPIMaxSpecMB = payload.ClientConfig.MCPOpenAPIMaxSpecMB
	}
	// Copied only when sent (validated up front), so a partial save keeps the stored entity access profile mode.
	if _, present := clientConfigFields["entity_access_profile_mode"]; present {
		updatedConfig.EntityAccessProfileMode = payload.ClientConfig.EntityAccessProfileMode
	}

	// Rotation grace period; bounds validated up front. Copied unconditionally
	// so 0 clears a previously stored cooldown.
	updatedConfig.VKRotationCooldown = payload.ClientConfig.VKRotationCooldown

	// No restart needed - routing engine reads via pointer, change is effective immediately.
	if payload.ClientConfig.RoutingChainMaxDepth > 0 {
		updatedConfig.RoutingChainMaxDepth = payload.ClientConfig.RoutingChainMaxDepth
	}

	// Update external base URL for OAuth client redirect_uri (nil clears the override).
	// Validation is performed up front in this handler so a failure here cannot leave the process in a partial state.
	updatedConfig.MCPExternalClientURL = payload.ClientConfig.MCPExternalClientURL

	// Preserve the stored Agent Gateway URL when an older or partial client omits
	// the field. An explicit null still clears the override.
	if _, present := clientConfigFields["a2a_store_raw_request_response"]; present {
		updatedConfig.A2AStoreRawRequestResponse = payload.ClientConfig.A2AStoreRawRequestResponse
	}
	if _, present := clientConfigFields["mcp_client_metadata_url"]; present {
		updatedConfig.MCPClientMetadataURL = payload.ClientConfig.MCPClientMetadataURL
	}
	// Copied only when sent, so a partial save keeps them; an empty value or null restores the default.
	if _, present := clientConfigFields["mcp_oauth_client_name"]; present {
		updatedConfig.MCPOAuthClientName = payload.ClientConfig.MCPOAuthClientName
	}
	if _, present := clientConfigFields["mcp_oauth_client_uri"]; present {
		updatedConfig.MCPOAuthClientURI = payload.ClientConfig.MCPOAuthClientURI
	}
	if _, present := clientConfigFields["mcp_oauth_logo_uri"]; present {
		updatedConfig.MCPOAuthLogoURI = payload.ClientConfig.MCPOAuthLogoURI
	}
	if _, present := clientConfigFields["skills_external_client_url"]; present {
		updatedConfig.SkillsExternalClientURL = payload.ClientConfig.SkillsExternalClientURL
	}
	// No restart needed: the reload below applies the tags to later uploads.
	if objectStorageTagsSent {
		updatedConfig.ObjectStorageTags = payload.ClientConfig.ObjectStorageTags
	}
	if _, present := clientConfigFields["a2a_external_client_url"]; present {
		updatedConfig.A2AExternalClientURL = payload.ClientConfig.A2AExternalClientURL
	}
	// Copied only when sent, so a partial save keeps them; an empty value or null resets
	// each to its default. The reload that follows the save rebuilds /v1/mcp.
	if _, present := clientConfigFields["bifrost_url"]; present {
		updatedConfig.BifrostURL = payload.ClientConfig.BifrostURL
	}
	if _, present := clientConfigFields["bifrost_mcp_allow_writes"]; present {
		updatedConfig.BifrostMCPAllowWrites = payload.ClientConfig.BifrostMCPAllowWrites
	}

	// Only update each field when explicitly provided so partial /api/config
	// payloads do not clear stored values (matches the MCP field handling above).
	// The enum, disable_vk_identity, and auth_code_ttl validations for these
	// fields run up front (before any live mutation) so a rejection can't leave
	// runtime and DB state diverged.
	if payload.ClientConfig.MCPServerAuthMode != "" {
		updatedConfig.MCPServerAuthMode = payload.ClientConfig.MCPServerAuthMode
	}
	if payload.ClientConfig.OAuth2ServerConfig != nil {
		updatedConfig.OAuth2ServerConfig = payload.ClientConfig.OAuth2ServerConfig
	}

	// Handle HeaderFilterConfig changes
	if !headerFilterConfigEqual(payload.ClientConfig.HeaderFilterConfig, currentConfig.HeaderFilterConfig) {
		// Validate that no security headers are in the allowlist or denylist
		if err := validateHeaderFilterConfig(payload.ClientConfig.HeaderFilterConfig); err != nil {
			logger.Warn("invalid header filter config: %v", err)
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
		updatedConfig.HeaderFilterConfig = payload.ClientConfig.HeaderFilterConfig
		if err := h.configManager.ReloadHeaderFilterConfig(ctx, payload.ClientConfig.HeaderFilterConfig); err != nil {
			logger.Warn("failed to reload header filter config: %v", err)
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to reload header filter config: %v", err))
			return
		}
	}

	updatedConfig.LogRetentionDays = payload.ClientConfig.LogRetentionDays

	if err := h.store.ConfigStore.UpdateClientConfig(ctx, updatedConfig); err != nil {
		logger.Warn("failed to save configuration: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to save configuration: %v", err))
		return
	}

	if shouldReloadCompat {
		compatCfg := &compat.Config{
			ConvertTextToChat:                   newCompat.ConvertTextToChat,
			ConvertChatToResponses:              newCompat.ConvertChatToResponses,
			ShouldDropParams:                    newCompat.ShouldDropParams,
			ShouldConvertParams:                 newCompat.ShouldConvertParams,
			AzureDeepseek:                       newCompat.AzureDeepseek,
			ForceReasoningOnlyModelsToResponses: newCompat.ForceReasoningOnlyModelsToResponses,
			ConvertDecisionToResponses:          newCompat.ConvertDecisionToResponses,
		}
		if err := h.configManager.ReloadPlugin(ctx, compat.PluginName, nil, compatCfg, nil, nil); err != nil {
			logger.Warn("failed to load compat plugin: %v", err)
			if rollbackErr := h.store.ConfigStore.UpdateClientConfig(ctx, currentConfig); rollbackErr != nil {
				logger.Error("failed to restore configuration after compat plugin reload failure, stored config now differs from the running gateway: %v", rollbackErr)
				SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to load compat plugin (%v) and the previous configuration could not be restored (%v); stored settings now differ from the running gateway, retry the save or restart", err, rollbackErr))
				return
			}
			SendError(ctx, 400, "Failed to load compat plugin")
			return
		}
	}

	// Apply the in-memory change only after persistence succeeds, copying
	// into the live struct (the same way ReloadClientConfigFromConfigStore
	// publishes) so every holder of the pointer observes it. Mu orders the
	// copy with readers such as the OAuth redirect policy check.
	h.store.Mu.Lock()
	*h.store.ClientConfig = *updatedConfig
	h.store.Mu.Unlock()
	// Recorded at the commit point: the reload, framework and auth steps below
	// can fail without undoing this write.
	lib.RecordAuditChange(ctx, "config.updated", "config", "client_config", "client_config", before, updatedConfig.Redacted())
	// Publish a saved allowlist change here rather than relying on the reload
	// below: if its store read fails, a removed host would stay reachable.
	if allowlistChanged {
		if err := lib.ApplyMCPOAuthPrivateAllowlist(updatedConfig.MCPOAuthPrivateAllowlist); err != nil {
			logger.Warn("failed to apply mcp_oauth_private_allowlist: %v", err)
		}
	}
	// Reloading client config from config store
	if err := h.configManager.ReloadClientConfigFromConfigStore(ctx); err != nil {
		logger.Warn("failed to reload client config from config store: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to reload client config from config store: %v", err))
		return
	}
	// MCP settings reach the runtime only once the save has persisted, so a
	// rejected or failed save never leaves them ahead of the database.
	// Reload MCP tool manager config with all current values in one call
	if shouldReloadMCPToolManagerConfig && h.store.MCPConfig != nil {
		if err := h.configManager.UpdateMCPToolManagerConfig(ctx, updatedConfig.MCPAgentDepth, updatedConfig.MCPToolExecutionTimeout, updatedConfig.MCPCodeModeBindingLevel, updatedConfig.MCPDisableAutoToolInject, updatedConfig.MCPMaxInstructionsPerClient, updatedConfig.MCPMaxInstructionsTotal, updatedConfig.MCPCodeModeLimits); err != nil {
			logger.Warn(fmt.Sprintf("failed to update mcp tool manager config: %v", err))
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to update mcp tool manager config: %v", err))
			return
		}
	}
	// Keep in-memory MCP config aligned with client-config-backed MCP settings.
	if h.store.MCPConfig != nil {
		if h.store.MCPConfig.ToolManagerConfig == nil {
			h.store.MCPConfig.ToolManagerConfig = &schemas.MCPToolManagerConfig{}
		}
		h.store.MCPConfig.ToolManagerConfig.MaxAgentDepth = updatedConfig.MCPAgentDepth
		h.store.MCPConfig.ToolManagerConfig.ToolExecutionTimeout = schemas.Duration(time.Duration(updatedConfig.MCPToolExecutionTimeout) * time.Second)
		h.store.MCPConfig.ToolManagerConfig.CodeModeBindingLevel = schemas.CodeModeBindingLevel(updatedConfig.MCPCodeModeBindingLevel)
		h.store.MCPConfig.ToolManagerConfig.DisableAutoToolInject = updatedConfig.MCPDisableAutoToolInject
		h.store.MCPConfig.ToolManagerConfig.MaxInstructionsPerClient = updatedConfig.MCPMaxInstructionsPerClient
		h.store.MCPConfig.ToolManagerConfig.MaxInstructionsTotal = updatedConfig.MCPMaxInstructionsTotal
		h.store.MCPConfig.ToolManagerConfig.CodeModeLimits = updatedConfig.MCPCodeModeLimits
		h.store.MCPConfig.ToolManagerConfig.OAuthPrivateAllowlist = updatedConfig.MCPOAuthPrivateAllowlist
	}

	// if framework config is nil, we will use the default pricing config
	if frameworkConfig == nil {
		frameworkConfig = &configstoreTables.TableFrameworkConfig{
			ID:                     0,
			PricingURL:             bifrost.Ptr(modelcatalog.DefaultPricingURL),
			PricingSyncInterval:    bifrost.Ptr(int64(modelcatalog.DefaultSyncInterval.Seconds())),
			ModelParametersURL:     bifrost.Ptr(modelcatalog.DefaultModelParametersURL),
			MCPLibraryURL:          bifrost.Ptr(modelcatalog.DefaultMCPLibraryURL),
			MCPLibrarySyncInterval: bifrost.Ptr(int64(modelcatalog.DefaultSyncInterval.Seconds())),
			LiveModelsSyncInterval: bifrost.Ptr(int64(modelcatalog.DefaultLiveModelsSyncInterval.Seconds())),
		}
	}
	// Handling individual nil cases
	if frameworkConfig.PricingURL == nil {
		frameworkConfig.PricingURL = bifrost.Ptr(modelcatalog.DefaultPricingURL)
	}
	if frameworkConfig.PricingSyncInterval == nil {
		frameworkConfig.PricingSyncInterval = bifrost.Ptr(int64(modelcatalog.DefaultSyncInterval.Seconds()))
	}
	if frameworkConfig.ModelParametersURL == nil {
		frameworkConfig.ModelParametersURL = bifrost.Ptr(modelcatalog.DefaultModelParametersURL)
	}
	if frameworkConfig.MCPLibraryURL == nil {
		frameworkConfig.MCPLibraryURL = bifrost.Ptr(modelcatalog.DefaultMCPLibraryURL)
	}
	if frameworkConfig.MCPLibrarySyncInterval == nil {
		frameworkConfig.MCPLibrarySyncInterval = bifrost.Ptr(int64(modelcatalog.DefaultSyncInterval.Seconds()))
	}
	if frameworkConfig.LiveModelsSyncInterval == nil {
		frameworkConfig.LiveModelsSyncInterval = bifrost.Ptr(int64(modelcatalog.DefaultLiveModelsSyncInterval.Seconds()))
	}
	// Updating framework config
	shouldReloadFrameworkConfig := false
	// URLs were already normalized and checked for accessibility above. A URL
	// this save changes was accepted as a public address, so it is stored as
	// public-only and every later sync fetches it under that rule. The built-in
	// default carries no mark, and a URL sent back unchanged keeps the mark it
	// has: that is how a config.json mirror stays reachable.
	if payload.FrameworkConfig.PricingURL != nil && *payload.FrameworkConfig.PricingURL != *frameworkConfig.PricingURL {
		frameworkConfig.PricingURL = payload.FrameworkConfig.PricingURL
		frameworkConfig.PricingURLPublicOnly = *frameworkConfig.PricingURL != modelcatalog.DefaultPricingURL
		shouldReloadFrameworkConfig = true
	}
	if payload.FrameworkConfig.PricingSyncInterval != nil {
		syncInterval := int64(*payload.FrameworkConfig.PricingSyncInterval)
		if syncInterval != *frameworkConfig.PricingSyncInterval {
			frameworkConfig.PricingSyncInterval = &syncInterval
			shouldReloadFrameworkConfig = true
		}
	}
	if payload.FrameworkConfig.ModelParametersURL != nil && *payload.FrameworkConfig.ModelParametersURL != *frameworkConfig.ModelParametersURL {
		frameworkConfig.ModelParametersURL = payload.FrameworkConfig.ModelParametersURL
		frameworkConfig.ModelParametersURLPublicOnly = *frameworkConfig.ModelParametersURL != modelcatalog.DefaultModelParametersURL
		shouldReloadFrameworkConfig = true
	}
	if payload.FrameworkConfig.MCPLibraryURL != nil {
		effectiveMCPLibraryURL := *payload.FrameworkConfig.MCPLibraryURL
		if effectiveMCPLibraryURL == "" {
			effectiveMCPLibraryURL = modelcatalog.DefaultMCPLibraryURL
		}
		if frameworkConfig.MCPLibraryURL == nil || effectiveMCPLibraryURL != *frameworkConfig.MCPLibraryURL {
			frameworkConfig.MCPLibraryURL = &effectiveMCPLibraryURL
			frameworkConfig.MCPLibraryURLPublicOnly = effectiveMCPLibraryURL != modelcatalog.DefaultMCPLibraryURL
			shouldReloadFrameworkConfig = true
		}
	}
	if payload.FrameworkConfig.MCPLibrarySyncInterval != nil {
		syncInterval := *payload.FrameworkConfig.MCPLibrarySyncInterval
		if frameworkConfig.MCPLibrarySyncInterval == nil || syncInterval != *frameworkConfig.MCPLibrarySyncInterval {
			frameworkConfig.MCPLibrarySyncInterval = &syncInterval
			shouldReloadFrameworkConfig = true
		}
	}
	if payload.FrameworkConfig.LiveModelsSyncInterval != nil {
		syncInterval := *payload.FrameworkConfig.LiveModelsSyncInterval
		if frameworkConfig.LiveModelsSyncInterval == nil || syncInterval != *frameworkConfig.LiveModelsSyncInterval {
			frameworkConfig.LiveModelsSyncInterval = &syncInterval
			shouldReloadFrameworkConfig = true
		}
	}
	// openapi_url is copied only when sent; empty clears it back to the build's
	// default spec. Validated up front; the reload below rebuilds /v1/mcp.
	if payload.FrameworkConfig.OpenAPIURL != nil {
		var next *string
		if trimmed := strings.TrimSpace(*payload.FrameworkConfig.OpenAPIURL); trimmed != "" {
			next = &trimmed
		}
		stored := ""
		if frameworkConfig.OpenAPIURL != nil {
			stored = strings.TrimSpace(*frameworkConfig.OpenAPIURL)
		}
		if (next == nil && stored != "") || (next != nil && *next != stored) {
			frameworkConfig.OpenAPIURL = next
			shouldReloadFrameworkConfig = true
		}
	}
	// Reload config if required
	if shouldReloadFrameworkConfig {
		var syncSeconds int64
		if frameworkConfig.PricingSyncInterval != nil {
			syncSeconds = *frameworkConfig.PricingSyncInterval
		} else {
			syncSeconds = int64(modelcatalog.DefaultSyncInterval.Seconds())
		}
		updatedFrameworkConfig := &framework.FrameworkConfig{
			Pricing: &modelcatalog.Config{
				PricingURL:             frameworkConfig.PricingURL,
				PricingSyncInterval:    &syncSeconds,
				ModelParametersURL:     frameworkConfig.ModelParametersURL,
				MCPLibraryURL:          frameworkConfig.MCPLibraryURL,
				MCPLibrarySyncInterval: frameworkConfig.MCPLibrarySyncInterval,
				LiveModelsSyncInterval: frameworkConfig.LiveModelsSyncInterval,
				OpenAPIURL:             frameworkConfig.OpenAPIURL,
				// The marks travel with the URLs, so the catalog fetches each under the rule it was saved under.
				PricingURLPublicOnly:         frameworkConfig.PricingURLPublicOnly,
				ModelParametersURLPublicOnly: frameworkConfig.ModelParametersURLPublicOnly,
				MCPLibraryURLPublicOnly:      frameworkConfig.MCPLibraryURLPublicOnly,
			},
		}
		// Persist first so a failed store write leaves the runtime config
		// untouched and in step with the database.
		if err := h.store.ConfigStore.UpdateFrameworkConfig(ctx, frameworkConfig); err != nil {
			logger.Warn("failed to save framework configuration: %v", err)
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to save framework configuration: %v", err))
			return
		}
		// Publish the new config under the write lock: other request goroutines
		// read this pointer through LiveModelsSyncInterval and UpdateSyncConfig.
		// A whole new struct is swapped in rather than mutated in place, which is
		// what lets readers use the pointer after releasing the lock. Scoped to
		// the assignment alone — the reload below takes the read lock itself,
		// and sync.RWMutex is not reentrant.
		h.store.Mu.Lock()
		h.store.FrameworkConfig = updatedFrameworkConfig
		h.store.Mu.Unlock()
		// Reloading pricing manager
		h.configManager.UpdateSyncConfig(ctx)
	}
	// Checking auth config and trying to update if required
	if payload.AuthConfig != nil {
		authConfig := existingAuthConfig

		// Check if auth config has changed
		authChanged := false
		if authConfig == nil {
			// No existing config, any enabled state is a change
			if payload.AuthConfig.IsEnabled {
				authChanged = true
			}
		} else {
			// Compare with existing config using value comparison (not pointer comparison)
			// Password is considered changed when it was intentionally submitted —
			// ShouldPreserveStored() returns false for both plain values and secret refs.
			passwordChanged := payload.AuthConfig.AdminPassword != nil &&
				!payload.AuthConfig.AdminPassword.ShouldPreserveStored()
			usernameChanged := payload.AuthConfig.AdminUserName != nil &&
				!payload.AuthConfig.AdminUserName.Equals(authConfig.AdminUserName)
			if payload.AuthConfig.IsEnabled != authConfig.IsEnabled ||
				usernameChanged ||
				passwordChanged {
				authChanged = true
			}
		}

		if payload.AuthConfig.IsEnabled {
			// Initialize nil pointers to empty SecretVar to prevent nil-pointer dereference
			if payload.AuthConfig.AdminUserName == nil {
				payload.AuthConfig.AdminUserName = &schemas.SecretVar{}
			}
			if payload.AuthConfig.AdminPassword == nil {
				payload.AuthConfig.AdminPassword = &schemas.SecretVar{}
			}

			// Validate env variables are set if referenced
			if payload.AuthConfig.AdminUserName.IsFromSecret() && payload.AuthConfig.AdminUserName.GetValue() == "" {
				SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("external reference %s for admin_username resolved to an empty value", payload.AuthConfig.AdminUserName.GetRawRef()))
				return
			}
			if payload.AuthConfig.AdminPassword.IsFromSecret() && payload.AuthConfig.AdminPassword.GetValue() == "" {
				SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("external reference %s for admin_password resolved to an empty value", payload.AuthConfig.AdminPassword.GetRawRef()))
				return
			}

			if authConfig == nil && (payload.AuthConfig.AdminUserName.GetValue() == "" || payload.AuthConfig.AdminPassword.GetValue() == "") {
				SendError(ctx, fasthttp.StatusBadRequest, "auth username and password must be provided")
				return
			}

			// Creating the very first admin account is the one config write this
			// endpoint allows while genuinely unauthenticated (no admin exists yet to
			// authenticate as). Require the operator-configured setup token (config.json
			// setup_token or BIFROST_SETUP_TOKEN env var) so that action can't be taken by
			// an unauthenticated network caller racing the real operator to a freshly
			// exposed instance.
			if authConfig == nil && !isSetupTokenAuthenticated(ctx) && !h.configManager.ValidateSetupToken(payload.AuthConfig.SetupToken) {
				SendError(ctx, fasthttp.StatusForbidden, "a valid setup token is required to create the initial admin account; configure setup_token in config.json (or the BIFROST_SETUP_TOKEN env var) and pass it in this request")
				return
			}
			// Stored credentials with auth switched off: the caller was admitted without any
			// credential check, so switching auth back on (or replacing the credentials in
			// the same request) must first prove control of the instance.
			if authConfig != nil && isAuthBypassed(ctx) && !h.verifyStoredAdminCredential(ctx, authConfig, payload.AuthConfig) {
				return
			}
			// Fetching current Auth config
			if payload.AuthConfig.AdminUserName.GetValue() != "" {
				if payload.AuthConfig.AdminPassword.ShouldPreserveStored() {
					if authConfig == nil || authConfig.AdminPassword.GetValue() == "" {
						SendError(ctx, fasthttp.StatusBadRequest, "auth password must be provided")
						return
					}
					// Assuming that password hasn't been changed
					payload.AuthConfig.AdminPassword = authConfig.AdminPassword
				} else {
					hashed, ok := h.hashAdminPassword(ctx, payload.AuthConfig.AdminPassword)
					if !ok {
						return
					}
					// First-time setup pre-hashed the password while validating the request
					// (initialPasswordHash); reuse that hash rather than computing a second one.
					if initialPasswordHash != "" {
						hashed.Val = initialPasswordHash
					}
					payload.AuthConfig.AdminPassword = hashed
				}
			}
			// Save auth config - this handles both first-time creation and updates
			err = h.configManager.UpdateAuthConfig(ctx, &payload.AuthConfig.AuthConfig)
			if err != nil {
				logger.Warn("failed to update auth config: %v", err)
				SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to update auth config: %v", err))
				return
			}
		} else if authConfig != nil {
			// Auth is being disabled (or kept disabled) over an existing config - preserve the
			// credentials that were not resubmitted and update the disabled state.
			passwordReplaced := !payload.AuthConfig.AdminPassword.ShouldPreserveStored()
			if !passwordReplaced {
				payload.AuthConfig.AdminPassword = authConfig.AdminPassword
			}
			if payload.AuthConfig.AdminUserName == nil || payload.AuthConfig.AdminUserName.GetValue() == "" {
				payload.AuthConfig.AdminUserName = authConfig.AdminUserName
			}
			// Replacing the stored credentials while auth stays off is the same exposure as
			// re-enabling with new ones, so it needs the same proof of control.
			credentialsReplaced := passwordReplaced || !payload.AuthConfig.AdminUserName.Equals(authConfig.AdminUserName)
			if credentialsReplaced && isAuthBypassed(ctx) && !h.verifyStoredAdminCredential(ctx, authConfig, payload.AuthConfig) {
				return
			}
			if passwordReplaced {
				hashed, ok := h.hashAdminPassword(ctx, payload.AuthConfig.AdminPassword)
				if !ok {
					return
				}
				payload.AuthConfig.AdminPassword = hashed
			}
			err = h.configManager.UpdateAuthConfig(ctx, &payload.AuthConfig.AuthConfig)
			if err != nil {
				logger.Warn("failed to update auth config: %v", err)
				SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to update auth config: %v", err))
				return
			}
		}

		// Flush all existing sessions if auth details have been changed
		if authChanged {
			err := h.store.ConfigStore.FlushSessions(ctx)
			// Sockets authenticate only at the upgrade, so they end with the credentials they were
			// opened under, whether or not the flush worked. Clients reconnect with new sessions.
			if h.sockets != nil {
				h.sockets.CloseAllClients()
			}
			if err != nil {
				logger.Warn("updated auth config but failed to flush existing sessions, please restart the server: %v", err)
				SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("updated auth config but failed to flush existing sessions, please restart the server: %v", err))
				return
			}
		}
		// Note: AuthMiddleware is updated via ServerCallbacks.UpdateAuthConfig (handled by BifrostHTTPServer)
	}

	// Set restart required flag if any restart-requiring configs changed
	if len(restartReasons) > 0 {
		reason := fmt.Sprintf("%s settings have been updated. A restart is required for changes to take full effect.", strings.Join(restartReasons, ", "))
		if err := h.store.ConfigStore.SetRestartRequiredConfig(ctx, &configstoreTables.RestartRequiredConfig{
			Required: true,
			Reason:   reason,
		}); err != nil {
			logger.Warn("failed to set restart required config: %v", err)
		}
	}

	ctx.SetStatusCode(fasthttp.StatusOK)
	SendJSON(ctx, map[string]any{
		"status":  "success",
		"message": "configuration updated successfully",
	})
}

// forceSyncPricing triggers an immediate pricing sync and resets the pricing sync timer
func (h *ConfigHandler) forceSyncPricing(ctx *fasthttp.RequestCtx) {
	if h.store.ConfigStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "config store not available")
		return
	}

	if err := h.configManager.ForceReloadPricing(ctx); err != nil {
		logger.Warn("failed to force pricing sync: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to force pricing sync: %v", err))
		return
	}
	lib.RecordAuditChange(ctx, "pricing.synced", "pricing", "pricing", "Pricing", nil, map[string]any{"forced": true})

	ctx.SetStatusCode(fasthttp.StatusOK)
	SendJSON(ctx, map[string]any{
		"status":  "success",
		"message": "pricing synced successfully",
	})
}

// getProxyConfig handles GET /api/proxy-config - Get the current proxy configuration
func (h *ConfigHandler) getProxyConfig(ctx *fasthttp.RequestCtx) {
	if h.store.ConfigStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "config store not available")
		return
	}
	proxyConfig, err := h.store.ConfigStore.GetProxyConfig(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get proxy config: %v", err))
		return
	}
	if proxyConfig == nil {
		// Return default empty config
		SendJSON(ctx, configstoreTables.GlobalProxyConfig{
			Enabled: false,
			Type:    network.GlobalProxyTypeHTTP,
		})
		return
	}
	// Redact password if present
	if proxyConfig.Password != "" {
		proxyConfig.Password = "<redacted>"
	}
	proxyConfig.URL = lib.RedactProxyURLPassword(proxyConfig.URL)
	SendJSON(ctx, proxyConfig)
}

// updateProxyConfig handles PUT /api/proxy-config - Update the proxy configuration
func (h *ConfigHandler) updateProxyConfig(ctx *fasthttp.RequestCtx) {
	if h.store.ConfigStore == nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "config store not initialized")
		return
	}

	var payload configstoreTables.GlobalProxyConfig
	if err := json.Unmarshal(ctx.PostBody(), &payload); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}
	// The settings form trims what it validates; store what the dialer will parse.
	payload.URL = strings.TrimSpace(payload.URL)
	// GET redacts a password in the URL, and the settings page sends back what it got:
	// restore the stored one before the URL is compared or validated.
	if strings.Contains(payload.URL, lib.RedactedProxyURLPassword) {
		existingConfig, err := h.store.ConfigStore.GetProxyConfig(ctx)
		if err != nil && !errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get existing proxy config: %v", err))
			return
		}
		stored := ""
		if existingConfig != nil {
			stored = existingConfig.URL
		}
		payload.URL = lib.RestoreProxyURLPassword(payload.URL, stored)
	}

	// Under the fail-open bypass (dashboard auth disabled/unconfigured), refuse to point the
	// global proxy somewhere new or to stop verifying its TLS: either lets whoever runs the
	// proxy read the provider credentials of every proxied request.
	if isAuthBypassed(ctx) {
		existingConfig, err := h.store.ConfigStore.GetProxyConfig(ctx)
		if err != nil && !errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get existing proxy config: %v", err))
			return
		}
		if changed := globalProxyInterceptionChanges(existingConfig, payload); len(changed) > 0 {
			SendError(ctx, fasthttp.StatusForbidden, fmt.Sprintf("Changing the global proxy (%s) requires an authenticated admin session; dashboard auth is currently disabled or unconfigured. Enable dashboard authentication first.", strings.Join(changed, ", ")))
			return
		}
	}

	// Validate proxy config
	if payload.Enabled {
		// Validate proxy type. http and socks5 have dialers in the HTTP client
		// factory and the provider stacks (network.DialViaProxy); tcp has none.
		switch payload.Type {
		case network.GlobalProxyTypeHTTP, network.GlobalProxyTypeSOCKS5:
		case network.GlobalProxyTypeTCP:
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("proxy type %s is not yet supported", payload.Type))
			return
		default:
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid proxy type: %s", payload.Type))
			return
		}

		// Validate URL is provided when enabled
		if payload.URL == "" {
			SendError(ctx, fasthttp.StatusBadRequest, "proxy URL is required when proxy is enabled")
			return
		}

		proxyURL, err := lib.ValidateGlobalProxyURL(payload.Type, payload.URL)
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
		// Every proxied request carries its provider credentials to this host, so the
		// proxy URL follows the same destination rule as a provider base URL. Private
		// and loopback hosts stay allowed (a self-hosted egress proxy is the normal
		// setup); link-local and unspecified addresses never are. The rule is about
		// the host, so it is checked the same way whatever the proxy scheme.
		if err := bifrost.ValidateExternalURL("http://"+proxyURL.Host, true); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid proxy URL: %v", err))
			return
		}

		// Validate timeout if provided
		if payload.Timeout < 0 {
			SendError(ctx, fasthttp.StatusBadRequest, "proxy timeout must be non-negative")
			return
		}
	}

	// A proxy CA that is not a PEM certificate would be ignored by every client that
	// should trust it, and proxied TLS would then fail with no hint why.
	if strings.TrimSpace(payload.CACertPEM) != "" && !x509.NewCertPool().AppendCertsFromPEM([]byte(payload.CACertPEM)) {
		SendError(ctx, fasthttp.StatusBadRequest, "proxy ca_cert_pem holds no valid PEM certificate")
		return
	}

	// Handle password - if it's "<redacted>", keep the existing password
	if payload.Password == "<redacted>" {
		existingConfig, err := h.store.ConfigStore.GetProxyConfig(ctx)
		if err != nil && !errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get existing proxy config: %v", err))
			return
		}
		if existingConfig != nil {
			payload.Password = existingConfig.Password
		} else {
			payload.Password = ""
		}
	}

	existingProxyConfig, err := h.store.ConfigStore.GetProxyConfig(ctx)
	if err != nil && !errors.Is(err, configstore.ErrNotFound) {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get existing proxy config: %v", err))
		return
	}
	before := auditProxyConfig(existingProxyConfig)
	// Save proxy config
	if err := h.store.ConfigStore.UpdateProxyConfig(ctx, &payload); err != nil {
		logger.Warn("failed to save proxy configuration: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to save proxy configuration: %v", err))
		return
	}
	// Recorded once saved: the reload below can fail without undoing the write.
	lib.RecordAuditChange(ctx, "proxy_config.updated", "proxy_config", "proxy_config", "proxy_config", before, auditProxyConfig(&payload))

	// Pulling the proxy config from the config store
	newProxyConfig, err := h.store.ConfigStore.GetProxyConfig(ctx)
	if err != nil {
		logger.Warn("failed to get proxy config from store: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get proxy config from store: %v", err))
		return
	}
	if newProxyConfig == nil {
		newProxyConfig = &configstoreTables.GlobalProxyConfig{
			Enabled:       false,
			Type:          network.GlobalProxyTypeHTTP,
			URL:           "",
			Username:      "",
			Password:      "",
			NoProxy:       "",
			Timeout:       0,
			SkipTLSVerify: false,
		}
	}

	// Reload proxy config in the server
	if err := h.configManager.ReloadProxyConfig(ctx, newProxyConfig); err != nil {
		logger.Warn("failed to reload proxy config: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to reload proxy config: %v", err))
		return
	}

	// Set restart required flag for proxy config changes
	if err := h.store.ConfigStore.SetRestartRequiredConfig(ctx, &configstoreTables.RestartRequiredConfig{
		Required: true,
		Reason:   "Proxy configuration has been updated. A restart is required for all changes to take full effect.",
	}); err != nil {
		logger.Warn("failed to set restart required config: %v", err)
	}

	ctx.SetStatusCode(fasthttp.StatusOK)
	SendJSON(ctx, map[string]any{
		"status":  "success",
		"message": "proxy configuration updated successfully",
	})
}

// headerFilterConfigEqual compares two GlobalHeaderFilterConfig for equality
func headerFilterConfigEqual(a, b *configstoreTables.GlobalHeaderFilterConfig) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return slices.Equal(a.Allowlist, b.Allowlist) && slices.Equal(a.Denylist, b.Denylist)
}

// validateHeaderFilterConfig validates that no exact security header names are in the allowlist or denylist
// and that wildcard patterns use valid syntax (only trailing * is supported).
// Wildcard patterns that would match security headers are allowed because security headers
// are unconditionally stripped at runtime regardless of configuration.
// Returns an error if any exact security headers are found or patterns are invalid.
func validateHeaderFilterConfig(config *configstoreTables.GlobalHeaderFilterConfig) error {
	if config == nil {
		return nil
	}

	// Validate pattern syntax and normalize entries (trim, lowercase, drop empties)
	filteredAllow := config.Allowlist[:0]
	for _, header := range config.Allowlist {
		h := strings.ToLower(strings.TrimSpace(header))
		if h == "" {
			continue
		}
		if idx := strings.Index(h, "*"); idx != -1 && idx != len(h)-1 {
			return fmt.Errorf("invalid pattern %q: wildcard (*) is only supported at the end of a pattern", h)
		}
		filteredAllow = append(filteredAllow, h)
	}
	config.Allowlist = filteredAllow
	filteredDeny := config.Denylist[:0]
	for _, header := range config.Denylist {
		h := strings.ToLower(strings.TrimSpace(header))
		if h == "" {
			continue
		}
		if idx := strings.Index(h, "*"); idx != -1 && idx != len(h)-1 {
			return fmt.Errorf("invalid pattern %q: wildcard (*) is only supported at the end of a pattern", h)
		}
		filteredDeny = append(filteredDeny, h)
	}
	config.Denylist = filteredDeny

	var foundSecurityHeaders []string

	// Check allowlist for exact security header names.
	// Wildcard patterns are allowed — security headers are always stripped at runtime
	// unconditionally in ctx.go, regardless of allowlist/denylist configuration.
	for _, header := range config.Allowlist {
		headerLower := strings.ToLower(strings.TrimSpace(header))
		if strings.Contains(headerLower, "*") {
			continue
		}
		if slices.Contains(securityHeaders, headerLower) {
			foundSecurityHeaders = append(foundSecurityHeaders, headerLower)
		}
	}

	// Check denylist for exact security header names.
	for _, header := range config.Denylist {
		headerLower := strings.ToLower(strings.TrimSpace(header))
		if strings.Contains(headerLower, "*") {
			continue
		}
		if slices.Contains(securityHeaders, headerLower) && !slices.Contains(foundSecurityHeaders, headerLower) {
			foundSecurityHeaders = append(foundSecurityHeaders, headerLower)
		}
	}

	if len(foundSecurityHeaders) > 0 {
		return fmt.Errorf("the following headers are not allowed to be configured: %s. These headers are security headers and are always blocked", strings.Join(foundSecurityHeaders, ", "))
	}

	return nil
}

// checkURLAccessibilityDialContext is the dial function checkURLAccessibility's
// HTTP client uses. Overridable in tests that need to reach a loopback-bound
// httptest.Server; production code must never reassign it.
var checkURLAccessibilityDialContext = network.SSRFSafeDialContext(10 * time.Second)

// errURLNotReachable is the only failure checkURLAccessibility reports for a
// URL that could not be fetched, whatever the cause.
var errURLNotReachable = errors.New("url is not reachable")

// sameAsStoredURL reports whether a framework URL in a config save equals the
// stored one. Such a URL needs no accessibility check: it was set in
// config.json, where file:// and private hosts are allowed, or it passed the
// check when it was first saved over the API. It also keeps its stored
// public-only mark, so the sync goes on fetching it under the rule it was
// accepted under.
func sameAsStoredURL(submitted string, stored *string) bool {
	return stored != nil && *stored == submitted
}

// errFileURLOverAPI is returned for a file:// URL supplied over the API.
var errFileURLOverAPI = errors.New("file:// URLs can only be configured in config.json, not over the API")

// checkURLAccessibility verifies that a datasheet or catalog URL supplied over
// the API is an http(s) URL that answers 200 OK.
//
// file:// URLs are refused here. They are an operator feature for values set
// in config.json (air-gapped deployments; see
// docs/deployment-guides/how-to/airgapped.mdx), where whoever writes the file
// already has the host's filesystem. Accepting one from an API caller would let
// that caller name any path on the host for the catalog loaders to read.
//
// This runs against an admin-supplied URL, and no documented deployment points
// these at a private-network HTTP(S) target, so private/link-local/CGNAT
// addresses are rejected outright: both the save-time hostname check
// (ValidateExternalURL) and the actual dial are guarded, since a save-time-only
// check leaves a DNS-rebinding window, and the dial guard applies to every
// redirect hop. A failed fetch reports only errURLNotReachable: the transport
// error names the address that was dialed and, for a non-HTTP service, quotes
// the bytes it could not parse, which would turn this endpoint into a
// port-scan and banner oracle for anyone who can call it. That detail is
// useful to the operator, so it goes to the server log only.
func checkURLAccessibility(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if strings.EqualFold(parsed.Scheme, "file") {
		return errFileURLOverAPI
	}
	if err := bifrost.ValidateExternalURL(rawURL, false); err != nil {
		return fmt.Errorf("URL validation failed: %w", err)
	}
	client := &http.Client{
		Timeout: 60 * time.Second,
		// The global proxy when it is enabled for API traffic, else the environment's:
		// the sync that follows a successful check uses the same. A direct dial keeps
		// the public-only check; a proxied request dials only the proxy, which may be
		// on a private address, and goes to the host ValidateExternalURL just checked.
		Transport: &network.ProxyAwareTransport{
			Proxy:    network.DefaultProxyFunc(network.ClientPurposeAPI),
			Direct:   &http.Transport{DialContext: checkURLAccessibilityDialContext},
			ViaProxy: &http.Transport{Proxy: network.DefaultProxyFunc(network.ClientPurposeAPI), DialContext: network.PrivateNetworkDialContext(10 * time.Second)},
		},
		// The operator validated this URL, not wherever it redirects: a redirect
		// is returned as-is and fails the 200 check below instead of being followed.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	reqCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		// Log the host and the underlying transport error only: the full URL
		// can carry userinfo or query secrets, and *url.Error echoes it back.
		logErr := err
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			logErr = urlErr.Err
		}
		logger.Warn(fmt.Sprintf("URL accessibility check failed for host %s: %v", parsed.Hostname(), logErr))
		return errURLNotReachable
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		logger.Debug("url accessibility check for host %s returned HTTP %d", parsed.Hostname(), resp.StatusCode)
		return errURLNotReachable
	}
	return nil
}

// validateGlobalToolSyncIntervalMinutes checks a client-config
// mcp_tool_sync_interval: 0 means the built-in default, negatives are
// rejected, and the ceiling is the minutes->Duration overflow edge shared
// with the per-client tool_sync_interval (maxToolSyncIntervalMinutes), since
// the stored minutes are multiplied by time.Minute on every reload.
func validateGlobalToolSyncIntervalMinutes(minutes int) error {
	if minutes < 0 {
		return fmt.Errorf("mcp_tool_sync_interval must be 0 (use the default) or a positive number of minutes")
	}
	if int64(minutes) > maxToolSyncIntervalMinutes {
		return fmt.Errorf("mcp_tool_sync_interval must be at most %d minutes", maxToolSyncIntervalMinutes)
	}
	return nil
}

// maxMCPOpenAPISpecMB bounds mcp_openapi_max_spec_mb; see configstore.MaxMCPOpenAPISpecMB.
const maxMCPOpenAPISpecMB = configstore.MaxMCPOpenAPISpecMB

// validateMCPInstructionCaps rejects bounds that cannot hold: a negative value, or a per-client
// cap larger than the total it must fit inside. 0 means "use the built-in default" for either.
// maxInstructionCapBytes bounds both caps: far above any real server, far below prompt bloat.
const maxInstructionCapBytes = 1 << 20

func validateMCPInstructionCaps(perClient, total int) error {
	if perClient < 0 || total < 0 {
		return fmt.Errorf("mcp_max_instructions_per_client and mcp_max_instructions_total must not be negative")
	}
	if perClient > maxInstructionCapBytes || total > maxInstructionCapBytes {
		return fmt.Errorf("mcp_max_instructions_per_client and mcp_max_instructions_total must not exceed %d bytes", maxInstructionCapBytes)
	}
	// Both set only: a 0 means "default", which the aggregator clamps rather than rejects.
	if perClient > 0 && total > 0 && perClient > total {
		return fmt.Errorf("mcp_max_instructions_per_client (%d) must not exceed mcp_max_instructions_total (%d)", perClient, total)
	}
	return nil
}

// hashAdminPassword applies the password policy to a newly submitted admin password and
// returns its hash, keeping env/vault reference metadata so the stored value still records
// where the password came from. On failure it sends the response and returns false.
func (h *ConfigHandler) hashAdminPassword(ctx *fasthttp.RequestCtx, password *schemas.SecretVar) (*schemas.SecretVar, bool) {
	if failures := getPasswordPolicyFailures(password.GetValue()); len(failures) > 0 {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("auth password must include %s", strings.Join(failures, ", ")))
		return nil, false
	}
	hashed, err := encrypt.Hash(password.GetValue())
	if err != nil {
		logger.Warn("failed to hash password: %v", err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to hash password: %v", err))
		return nil, false
	}
	if password.IsFromSecret() {
		sv := *password
		sv.Val = hashed
		return &sv, true
	}
	return &schemas.SecretVar{Val: hashed}, true
}

// verifyStoredAdminCredential authorizes an auth_config change made while dashboard auth is
// disabled but admin credentials are stored. Such a request reached the handler without any
// credential check (BifrostContextKeyAuthBypassed), so switching auth back on or replacing
// the stored credentials must prove control of the instance: either current_password matches
// the stored admin password, or setup_token matches the operator-configured setup token
// (which, unlike the first-admin gate, stays valid for the life of the process). Without that
// proof anyone who can reach the port could install their own admin account. On failure it
// sends the 403 and returns false.
func (h *ConfigHandler) verifyStoredAdminCredential(ctx *fasthttp.RequestCtx, stored *configstore.AuthConfig, payload *authConfigWithSetupToken) bool {
	if payload.CurrentPassword != "" && stored.AdminPassword != nil {
		if ok, err := encrypt.CompareHash(stored.AdminPassword.GetValue(), payload.CurrentPassword); err == nil && ok {
			return true
		}
	}
	if payload.SetupToken != "" && h.configManager.ValidateConfiguredSetupToken(payload.SetupToken) {
		return true
	}
	SendError(ctx, fasthttp.StatusForbidden, "dashboard auth is disabled but an admin account exists; re-enabling it or changing the admin credentials requires current_password (the stored admin password) or a valid setup_token")
	return false
}

// globalProxyInterceptionChanges returns the global proxy settings next adds or changes,
// relative to old (nil when none is stored), that widen who can read proxied traffic: a new
// proxy URL or TLS verification turned off. Keeping the stored URL while editing other fields,
// disabling the proxy, or turning verification back on is not reported.
func globalProxyInterceptionChanges(old *configstoreTables.GlobalProxyConfig, next configstoreTables.GlobalProxyConfig) []string {
	var prev configstoreTables.GlobalProxyConfig
	if old != nil {
		prev = *old
	}
	var changed []string
	if next.URL != "" && next.URL != prev.URL {
		changed = append(changed, "url")
	}
	if next.SkipTLSVerify && !prev.SkipTLSVerify {
		changed = append(changed, "skip_tls_verify")
	}
	// The type picks the dialer, so the same URL under another type is another proxy
	// protocol (a bare host:port takes its scheme from the type, and no type dials as http).
	if (prev.Type != "" || prev.URL != "") && effectiveGlobalProxyType(next.Type) != effectiveGlobalProxyType(prev.Type) {
		changed = append(changed, "type")
	}
	// The proxy CA is trusted for targets reached through the proxy, so a new one lets
	// the proxy sign provider certificates. Removing it only narrows trust.
	if ca := strings.TrimSpace(next.CACertPEM); ca != "" && ca != strings.TrimSpace(prev.CACertPEM) {
		changed = append(changed, "ca_cert_pem")
	}
	return changed
}

// effectiveGlobalProxyType is the type the dialer uses: an empty type dials as http.
func effectiveGlobalProxyType(t network.GlobalProxyType) network.GlobalProxyType {
	if t == "" {
		return network.GlobalProxyTypeHTTP
	}
	return t
}

// setMCPProtocolCap validates v and stores it in dst; "" leaves dst as it is.
func setMCPProtocolCap(field, v string, dst *string) error {
	if v == "" {
		return nil
	}
	if err := schemas.ValidateMCPMaxProtocolVersion(field, v); err != nil {
		return err
	}
	*dst = v
	return nil
}

// clientGatewayEnabled reports whether the save switches the client gateway on. Switching it
// off needs no admin session, as pausing telemetry does not.
func clientGatewayEnabled(before, after *configstoreTables.OAuth2ServerConfig) bool {
	b, a := before.ClaudeCodeGateway(), after.ClaudeCodeGateway()
	return a != nil && a.Enabled && (b == nil || !b.Enabled)
}

// clientGatewayManagedSettingsChanged reports whether the managed settings pushed to every
// signed-in client change.
func clientGatewayManagedSettingsChanged(before, after *configstoreTables.OAuth2ServerConfig) bool {
	var b, a map[string]any
	if g := before.ClaudeCodeGateway(); g != nil {
		b = g.ManagedSettings
	}
	if g := after.ClaudeCodeGateway(); g != nil {
		a = g.ManagedSettings
	}
	bj, _ := json.Marshal(b)
	aj, _ := json.Marshal(a)
	return !bytes.Equal(bj, aj)
}

// clientGatewayTelemetryDropAttributesChanged reports whether the attributes dropped before
// forwarding change; removing one would start forwarding it.
func clientGatewayTelemetryDropAttributesChanged(before, after *configstoreTables.OAuth2ServerConfig) bool {
	return !slices.Equal(clientGatewayTelemetryDropAttributes(before), clientGatewayTelemetryDropAttributes(after))
}

func clientGatewayTelemetryDropAttributes(c *configstoreTables.OAuth2ServerConfig) []string {
	g := c.ClaudeCodeGateway()
	if g == nil || g.Telemetry == nil {
		return nil
	}
	return g.Telemetry.DropAttributes
}

// clientGatewayTelemetryDestinationsChanged reports whether the Claude Code telemetry
// destinations differ: any endpoint or header whose value, reference or type changed.
func clientGatewayTelemetryDestinationsChanged(before, after *configstoreTables.OAuth2ServerConfig) bool {
	b, a := clientGatewayTelemetryDestinations(before), clientGatewayTelemetryDestinations(after)
	if len(b) != len(a) {
		return true
	}
	for i := range b {
		if !b[i].Endpoint.Equals(a[i].Endpoint) || len(b[i].Headers) != len(a[i].Headers) {
			return true
		}
		for name, v := range b[i].Headers {
			if w, ok := a[i].Headers[name]; !ok || !v.Equals(w) {
				return true
			}
		}
	}
	return false
}

// restoreRedactedTelemetryHeaders puts the stored value back for each telemetry header sent
// back exactly as GET /api/config redacted it. Headers are matched by their collector's
// endpoint and name, not position, so removing a collector cannot shift a secret onto another.
func restoreRedactedTelemetryHeaders(next, stored *configstoreTables.OAuth2ServerConfig) {
	storedDests := clientGatewayTelemetryDestinations(stored)
	if len(storedDests) == 0 {
		return
	}
	redactedDests := clientGatewayTelemetryDestinations(stored.Redacted())
	nextDests := clientGatewayTelemetryDestinations(next)
	matches := func(d configstoreTables.ClientGatewayTelemetryDestination, i int) bool {
		return d.Endpoint.Equals(storedDests[i].Endpoint) || d.Endpoint.Equals(redactedDests[i].Endpoint)
	}
	for _, d := range nextDests {
		// Only an endpoint listed once on both sides identifies its collector; otherwise the
		// placeholder stays and the save is refused rather than guessing which secret is meant.
		match, storedCount, nextCount := -1, 0, 0
		for i := range storedDests {
			if matches(d, i) {
				match = i
				storedCount++
			}
		}
		for _, other := range nextDests {
			if other.Endpoint.Equals(d.Endpoint) {
				nextCount++
			}
		}
		if storedCount != 1 || nextCount != 1 {
			continue
		}
		for name, v := range d.Headers {
			if v.IsMaskedPlaceholder() && v.Equals(redactedDests[match].Headers[name]) {
				d.Headers[name] = storedDests[match].Headers[name]
			}
		}
	}
}

// unrestoredRedactedTelemetryHeader reports a telemetry header still holding a redaction
// placeholder after restoreRedactedTelemetryHeaders, with its collector's endpoint.
func unrestoredRedactedTelemetryHeader(c *configstoreTables.OAuth2ServerConfig) (endpoint, name string, ok bool) {
	for _, d := range clientGatewayTelemetryDestinations(c) {
		for n, v := range d.Headers {
			if v.IsMaskedPlaceholder() {
				if d.Endpoint.IsFromSecret() {
					return d.Endpoint.GetRawRef(), n, true
				}
				return d.Endpoint.GetValue(), n, true
			}
		}
	}
	return "", "", false
}

func clientGatewayTelemetryDestinations(c *configstoreTables.OAuth2ServerConfig) []configstoreTables.ClientGatewayTelemetryDestination {
	cc := c.ClaudeCodeGateway()
	if cc == nil || cc.Telemetry == nil {
		return nil
	}
	return cc.Telemetry.Destinations
}
