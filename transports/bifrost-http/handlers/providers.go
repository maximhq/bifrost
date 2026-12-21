// Package handlers provides HTTP request handlers for the Bifrost HTTP transport.
// This file contains all provider management functionality including CRUD operations.
package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/transports/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// validateProviderBaseURLShape keeps appended operation paths in the URL path.
// Destination validation follows authentication so anonymous callers cannot
// trigger DNS lookups while submitting endpoint changes.
func validateProviderBaseURLShape(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid base URL: %w", err)
	}
	if u.User != nil || strings.ContainsAny(raw, "?#") {
		return errors.New("base URL must not contain credentials, a query, or a fragment")
	}
	return nil
}

// ModelsManager defines the interface for managing provider models
type ModelsManager interface {
	ReloadProvider(ctx context.Context, provider schemas.ModelProvider) (*tables.TableProvider, error)
	RemoveProvider(ctx context.Context, provider schemas.ModelProvider) error
	GetModelsForProvider(provider schemas.ModelProvider) []string
	GetUnfilteredModelsForProvider(provider schemas.ModelProvider) []string
	UpsertModelPricingAttributes(ctx context.Context, entries []ModelPricingAttributesEntry) error
	// SetModelTags replaces the tags of each listed model and refreshes the in-memory overlay.
	SetModelTags(ctx context.Context, entries []ModelTagsEntry) error
	OnKeyAdded(ctx context.Context, provider schemas.ModelProvider, key schemas.Key) error
	OnKeyUpdated(ctx context.Context, provider schemas.ModelProvider, key schemas.Key) error
	OnKeyDeleted(ctx context.Context, provider schemas.ModelProvider, keyID string) error
	// RefreshLiveModelsForKey re-fetches list-models for a single key on
	// demand. Returns ErrRefreshInProgress when the provider is already being
	// refreshed.
	RefreshLiveModelsForKey(ctx context.Context, provider schemas.ModelProvider, keyID string) error
	// RefreshLiveModelsForAllKeys re-fetches list-models across every enabled
	// key of the provider on demand. Returns ErrRefreshInProgress when the
	// provider is already being refreshed.
	RefreshLiveModelsForAllKeys(ctx context.Context, provider schemas.ModelProvider) error
	// ResolveAccess answers what a request may reach, resolving it once onto the request's grant.
	// Listing routes run outside the request pipeline, so they ask for the answer here rather
	// than waiting for a hook to. Nil means nothing was resolved: no key was presented, or the
	// deployment has no governance at all. An error is a request nothing settled who it is.
	ResolveAccess(ctx *schemas.BifrostContext) (schemas.Access, error)
	// The models listing narrows its provider fan-out to what the request may reach, by the same
	// rule the integration routes use.
	NarrowListModelsProviders(bifrostCtx *schemas.BifrostContext)
}

// ErrRefreshInProgress is returned by the on-demand model refresh entrypoints
// when a refresh for the same provider is already running. Repeated presses of
// the UI refresh button collapse into the in-flight pass rather than each
// spawning their own (enabled keys x 2) burst of upstream calls.
var ErrRefreshInProgress = errors.New("model refresh already in progress for this provider")

// ModelPricingAttributesEntry is the wire shape for PUT /api/models/catalog.
// (model, provider) is the natural key on governance_model_pricing.
type ModelPricingAttributesEntry struct {
	Model                string            `json:"model"`
	Provider             string            `json:"provider"`
	AdditionalAttributes map[string]string `json:"additional_attributes,omitempty"`
}

// maxModelTagsBatch caps the entries in one PUT /api/models/tags: the batch is written in a single
// transaction, so an unbounded one would hold the write lock for its whole length.
const maxModelTagsBatch = 1000

// ModelTagsEntry is the wire shape for PUT /api/models/tags. Tags replace the model's tags as a
// whole; an empty list clears them, and a missing or null tags field is rejected.
type ModelTagsEntry struct {
	Provider string   `json:"provider"`
	Model    string   `json:"model"`
	Tags     []string `json:"tags"`
}

// ProviderHandler manages HTTP requests for provider operations
type ProviderHandler struct {
	dbStore       configstore.ConfigStore
	inMemoryStore *lib.Config
	client        *bifrost.Bifrost
	modelsManager ModelsManager
}

// NewProviderHandler creates a new provider handler instance
func NewProviderHandler(modelsManager ModelsManager, inMemoryStore *lib.Config, client *bifrost.Bifrost) *ProviderHandler {
	return &ProviderHandler{
		dbStore:       inMemoryStore.ConfigStore,
		inMemoryStore: inMemoryStore,
		client:        client,
		modelsManager: modelsManager,
	}
}

type ProviderStatus = string

const (
	ProviderStatusActive  ProviderStatus = "active"  // Provider is active and working
	ProviderStatusError   ProviderStatus = "error"   // Provider failed to initialize
	ProviderStatusDeleted ProviderStatus = "deleted" // Provider is deleted from the store
)

// ProviderResponse represents the response for provider operations
type ProviderResponse struct {
	Name                     schemas.ModelProvider            `json:"name"`
	NetworkConfig            schemas.NetworkConfig            `json:"network_config"`                   // Network-related settings
	ConcurrencyAndBufferSize schemas.ConcurrencyAndBufferSize `json:"concurrency_and_buffer_size"`      // Concurrency settings
	ProxyConfig              *schemas.ProxyConfig             `json:"proxy_config"`                     // Proxy configuration
	SendBackRawRequest       bool                             `json:"send_back_raw_request"`            // Include raw request in BifrostResponse
	SendBackRawResponse      bool                             `json:"send_back_raw_response"`           // Include raw response in BifrostResponse
	StoreRawRequestResponse  bool                             `json:"store_raw_request_response"`       // Capture raw request/response for internal logging only
	CustomProviderConfig     *schemas.CustomProviderConfig    `json:"custom_provider_config,omitempty"` // Custom provider configuration
	OpenAIConfig             *schemas.OpenAIConfig            `json:"openai_config,omitempty"`          // OpenAI-specific configuration
	PromptCache              *schemas.PromptCacheConfig       `json:"prompt_cache,omitempty"`           // Prompt-cache breakpoint injection
	Metadata                 map[string]string                `json:"metadata,omitempty"`               // Operator-defined key/value metadata
	Tags                     []string                         `json:"tags,omitempty"`                   // Operator-defined tags
	ProviderStatus           ProviderStatus                   `json:"provider_status"`                  // Health/initialization status of the provider
	Status                   string                           `json:"status,omitempty"`                 // Operational status (e.g., list_models_failed)
	Description              string                           `json:"description,omitempty"`            // Error/status description
	ConfigHash               string                           `json:"config_hash,omitempty"`            // Hash of config.json version, used for change detection
}

// ListProvidersResponse represents the response for listing all providers
type ListProvidersResponse struct {
	Providers []ProviderResponse `json:"providers"`
	Total     int                `json:"total"`
}

// ErrorResponse represents an error response
type ErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message,omitempty"`
}

type providerCreatePayload struct {
	Provider                 schemas.ModelProvider             `json:"provider"`
	NetworkConfig            *schemas.NetworkConfig            `json:"network_config,omitempty"`
	ConcurrencyAndBufferSize *schemas.ConcurrencyAndBufferSize `json:"concurrency_and_buffer_size,omitempty"`
	ProxyConfig              *schemas.ProxyConfig              `json:"proxy_config,omitempty"`
	SendBackRawRequest       *bool                             `json:"send_back_raw_request,omitempty"`
	SendBackRawResponse      *bool                             `json:"send_back_raw_response,omitempty"`
	StoreRawRequestResponse  *bool                             `json:"store_raw_request_response,omitempty"`
	CustomProviderConfig     *schemas.CustomProviderConfig     `json:"custom_provider_config,omitempty"`
	OpenAIConfig             *schemas.OpenAIConfig             `json:"openai_config,omitempty"` // OpenAI-specific configuration
	PromptCache              *schemas.PromptCacheConfig        `json:"prompt_cache,omitempty"`  // Prompt-cache breakpoint injection
	Metadata                 map[string]string                 `json:"metadata,omitempty"`      // Operator-defined key/value metadata
	Tags                     []string                          `json:"tags,omitempty"`          // Operator-defined tags
}

type providerUpdatePayload struct {
	NetworkConfig            schemas.NetworkConfig            `json:"network_config"`
	ConcurrencyAndBufferSize schemas.ConcurrencyAndBufferSize `json:"concurrency_and_buffer_size"`
	ProxyConfig              *schemas.ProxyConfig             `json:"proxy_config,omitempty"`
	SendBackRawRequest       *bool                            `json:"send_back_raw_request,omitempty"`
	SendBackRawResponse      *bool                            `json:"send_back_raw_response,omitempty"`
	StoreRawRequestResponse  *bool                            `json:"store_raw_request_response,omitempty"`
	CustomProviderConfig     *schemas.CustomProviderConfig    `json:"custom_provider_config,omitempty"`
	OpenAIConfig             *schemas.OpenAIConfig            `json:"openai_config,omitempty"` // OpenAI-specific configuration
	PromptCache              *schemas.PromptCacheConfig       `json:"prompt_cache,omitempty"`  // Prompt-cache breakpoint injection
	Metadata                 map[string]string                `json:"metadata,omitempty"`      // Replaces the metadata as a whole when carried
	Tags                     []string                         `json:"tags,omitempty"`          // Replaces the tags as a whole when carried
}

// applyProviderConfigUpdates copies onto config only the nested config blocks the
// request actually carried, leaving the rest as they were saved.
//
// PUT on this endpoint is a partial update. These blocks were added to the payload one
// release at a time, so a client written against an earlier shape simply does not send
// the newer ones; assigning unconditionally erased whichever blocks that client had
// never heard of, on every unrelated update. Omission means "leave this alone".
//
// An explicit null still clears a block, which is why presence is read from the raw
// body rather than inferred from a nil pointer: both decode to nil, and only one of
// them is a request to delete anything.
//
// Replacement stays wholesale. A supplied block overwrites the saved one entirely
// rather than merging field by field, so clearing one setting inside a block does not
// require a separate delete verb.
//
// Split out of the update handler so this rule is testable without standing up a
// router and a store.
func applyProviderConfigUpdates(config *configstore.ProviderConfig, payload *providerUpdatePayload, bodyFields map[string]json.RawMessage) {
	carried := func(field string) bool {
		_, ok := bodyFields[field]
		return ok
	}
	if carried("proxy_config") {
		config.ProxyConfig = payload.ProxyConfig
	}
	if carried("custom_provider_config") {
		config.CustomProviderConfig = payload.CustomProviderConfig
	}
	if carried("openai_config") {
		config.OpenAIConfig = payload.OpenAIConfig
	}
	if carried("prompt_cache") {
		config.PromptCache = payload.PromptCache
	}
	// Labels follow the same rule: omitted leaves them alone, and a supplied map or list
	// (including {} / [] / null) replaces them as a whole. A supplied null becomes an explicit
	// empty value, because the config store keeps stored labels for nil (an update that does not
	// carry them) and clears them only for an empty map or list.
	if carried("metadata") {
		config.Metadata = payload.Metadata
		if config.Metadata == nil {
			config.Metadata = map[string]string{}
		}
	}
	if carried("tags") {
		config.Tags = payload.Tags
		if config.Tags == nil {
			config.Tags = []string{}
		}
	}
}

// RegisterRoutes registers all provider management routes
func (h *ProviderHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	// Provider CRUD operations
	r.GET("/api/providers", lib.ChainMiddlewares(h.listProviders, middlewares...))
	r.GET("/api/providers/{provider}", lib.ChainMiddlewares(h.getProvider, middlewares...))
	r.GET("/api/providers/{provider}/keys", lib.ChainMiddlewares(h.listProviderKeys, middlewares...))
	r.GET("/api/providers/{provider}/keys/{key_id}", lib.ChainMiddlewares(h.getProviderKey, middlewares...))
	r.POST("/api/providers", lib.ChainMiddlewares(h.addProvider, middlewares...))
	r.POST("/api/providers/{provider}/keys", lib.ChainMiddlewares(h.createProviderKey, middlewares...))
	r.PUT("/api/providers/{provider}", lib.ChainMiddlewares(h.updateProvider, middlewares...))
	r.PUT("/api/providers/{provider}/keys/{key_id}", lib.ChainMiddlewares(h.updateProviderKey, middlewares...))
	r.DELETE("/api/providers/{provider}", lib.ChainMiddlewares(h.deleteProvider, middlewares...))
	r.DELETE("/api/providers/{provider}/keys/{key_id}", lib.ChainMiddlewares(h.deleteProviderKey, middlewares...))
	// On-demand model discovery. The catalog otherwise refreshes on the
	// configured live_models_sync_interval, so these let an operator pick up a
	// newly served model (or re-check a failing key) without waiting.
	r.POST("/api/providers/{provider}/refresh-models", lib.ChainMiddlewares(h.refreshProviderModels, middlewares...))
	r.POST("/api/providers/{provider}/keys/{key_id}/refresh-models", lib.ChainMiddlewares(h.refreshProviderKeyModels, middlewares...))
	r.GET("/api/keys", lib.ChainMiddlewares(h.listKeys, middlewares...))
	r.GET("/api/models", lib.ChainMiddlewares(h.listModels, middlewares...))
	r.GET("/api/models/details", lib.ChainMiddlewares(h.listModelDetails, middlewares...))
	r.GET("/api/models/parameters", lib.ChainMiddlewares(h.getModelParameters, middlewares...))
	r.GET("/api/models/base", lib.ChainMiddlewares(h.listBaseModels, middlewares...))
	r.PUT("/api/models/catalog", lib.ChainMiddlewares(h.upsertModelCatalogEntries, middlewares...))
	r.PUT("/api/models/tags", lib.ChainMiddlewares(h.setModelTags, middlewares...))
}

// listProviders handles GET /api/providers - List all providers
//
// Query parameters (optional, AND-ed together):
//   - metadata_<key>=<value>: providers whose metadata has exactly this value for key
//   - tags=a,b: providers carrying every listed tag
func (h *ProviderHandler) listProviders(ctx *fasthttp.RequestCtx) {
	metadataFilters, err := parseMetadataLabelFilters(ctx.QueryArgs())
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	tagFilters, err := parseTagsFilter(ctx.QueryArgs())
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	// Fetching providers from database or in-memory store
	var providers map[schemas.ModelProvider]configstore.ProviderConfig
	if h.dbStore != nil {
		var err error
		providers, err = h.dbStore.GetProvidersConfig(ctx)
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get providers: %v", err))
			return
		}
	} else {
		h.inMemoryStore.Mu.RLock()
		providers = h.inMemoryStore.Providers
		h.inMemoryStore.Mu.RUnlock()
	}
	providersInClient, err := h.client.GetConfiguredProviders()
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get providers from client: %v", err))
		return
	}
	providerResponses := []ProviderResponse{}

	for providerName, provider := range providers {
		if !matchesLabelFilters(provider.Metadata, provider.Tags, metadataFilters, tagFilters) {
			continue
		}
		config := provider.Redacted()

		providerStatus := ProviderStatusError
		if slices.Contains(providersInClient, providerName) {
			providerStatus = ProviderStatusActive
		}
		providerResponses = append(providerResponses, h.getProviderResponseFromConfig(providerName, *config, providerStatus))
	}
	// Sort providers alphabetically
	sort.Slice(providerResponses, func(i, j int) bool {
		return providerResponses[i].Name < providerResponses[j].Name
	})
	response := ListProvidersResponse{
		Providers: providerResponses,
		Total:     len(providerResponses),
	}

	SendJSON(ctx, response)
}

// getProvider handles GET /api/providers/{provider} - Get specific provider
func (h *ProviderHandler) getProvider(ctx *fasthttp.RequestCtx) {
	provider, err := getProviderFromCtx(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid provider: %v", err))
		return
	}

	providersInClient, err := h.client.GetConfiguredProviders()
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get providers from client: %v", err))
		return
	}

	var config *configstore.ProviderConfig
	if h.dbStore != nil {
		config, err = h.dbStore.GetProviderConfig(ctx, provider)
		if err != nil {
			if errors.Is(err, configstore.ErrNotFound) {
				SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider not found: %v", err))
				return
			}
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get provider config: %v", err))
			return
		}
	} else {
		config, err = h.inMemoryStore.GetProviderConfigRaw(provider)
		if err != nil {
			if errors.Is(err, lib.ErrNotFound) {
				SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider not found: %v", err))
				return
			}
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get provider config: %v", err))
			return
		}
	}
	redactedConfig := config.Redacted()

	providerStatus := ProviderStatusError
	if slices.Contains(providersInClient, provider) {
		providerStatus = ProviderStatusActive
	}

	response := h.getProviderResponseFromConfig(provider, *redactedConfig, providerStatus)

	SendJSON(ctx, response)
}

// addProvider handles POST /api/providers - Add a new provider
// NOTE: This only gets called when a new custom provider is added
func (h *ProviderHandler) addProvider(ctx *fasthttp.RequestCtx) {
	var payload providerCreatePayload
	if err := sonic.Unmarshal(ctx.PostBody(), &payload); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}
	// Validate provider
	if payload.Provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Missing provider")
		return
	}
	if payload.CustomProviderConfig != nil {
		// custom provider key should not be same as standard provider names
		if bifrost.IsStandardProvider(payload.Provider) {
			SendError(ctx, fasthttp.StatusBadRequest, "Custom provider cannot be same as a standard provider")
			return
		}
		if payload.CustomProviderConfig.BaseProviderType == "" {
			SendError(ctx, fasthttp.StatusBadRequest, "BaseProviderType is required when CustomProviderConfig is provided")
			return
		}
		// check if base provider is a supported base provider
		if !bifrost.IsSupportedBaseProvider(payload.CustomProviderConfig.BaseProviderType) {
			SendError(ctx, fasthttp.StatusBadRequest, "BaseProviderType must be a standard provider")
			return
		}
	}
	if payload.ConcurrencyAndBufferSize != nil {
		if payload.ConcurrencyAndBufferSize.Concurrency == 0 {
			SendError(ctx, fasthttp.StatusBadRequest, "Concurrency must be greater than 0")
			return
		}
		if payload.ConcurrencyAndBufferSize.BufferSize == 0 {
			SendError(ctx, fasthttp.StatusBadRequest, "Buffer size must be greater than 0")
			return
		}
		if payload.ConcurrencyAndBufferSize.Concurrency > payload.ConcurrencyAndBufferSize.BufferSize {
			SendError(ctx, fasthttp.StatusBadRequest, "Concurrency must be less than or equal to buffer size")
			return
		}
	}
	// Validate retry backoff values if NetworkConfig is provided
	if payload.NetworkConfig != nil {
		if err := validateRetryBackoff(payload.NetworkConfig); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid retry backoff: %v", err))
			return
		}
		// Setting a provider's base URL or opting into private networks - like a provider
		// key's endpoint URL, see requireGenuineAuthForEndpointChange - requires genuine auth.
		// The destination check below (ValidateExternalURL) only blocks private-network
		// targets when allow_private_network is false; an unauthenticated caller under the
		// fail-open bypass could otherwise set both fields together and self-authorize its
		// own SSRF target. The flag alone also widens what ConfigureDialer lets key-level
		// URLs (Ollama/SGL/VLLM) reach.
		if err := validateProviderBaseURLShape(payload.NetworkConfig.BaseURL); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
		if isAuthBypassed(ctx) && providerDialTargetChanged(nil, *payload.NetworkConfig) {
			SendError(ctx, fasthttp.StatusForbidden, providerDialTargetForbiddenMsg)
			return
		}
		if payload.NetworkConfig.BaseURL != "" {
			if err := bifrost.ValidateExternalURL(payload.NetworkConfig.BaseURL, payload.NetworkConfig.AllowPrivateNetwork); err != nil {
				SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid base URL: %v", err))
				return
			}
		}
	}
	// Check if provider already exists
	if _, err := h.inMemoryStore.GetProviderConfigRedacted(payload.Provider); err != nil {
		if !errors.Is(err, lib.ErrNotFound) {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to check provider config: %v", err))
			return
		}
	} else {
		SendError(ctx, fasthttp.StatusConflict, fmt.Sprintf("Provider %s already exists", payload.Provider))
		return
	}

	// Construct ProviderConfig from individual fields
	config := configstore.ProviderConfig{
		NetworkConfig:            payload.NetworkConfig,
		ProxyConfig:              payload.ProxyConfig,
		ConcurrencyAndBufferSize: payload.ConcurrencyAndBufferSize,
		SendBackRawRequest:       payload.SendBackRawRequest != nil && *payload.SendBackRawRequest,
		SendBackRawResponse:      payload.SendBackRawResponse != nil && *payload.SendBackRawResponse,
		StoreRawRequestResponse:  payload.StoreRawRequestResponse != nil && *payload.StoreRawRequestResponse,
		CustomProviderConfig:     payload.CustomProviderConfig,
		OpenAIConfig:             payload.OpenAIConfig,
		PromptCache:              payload.PromptCache,
		Metadata:                 payload.Metadata,
		Tags:                     payload.Tags,
	}
	if requireGenuineAuthForInterception(ctx, configstore.ProviderConfig{}, config) {
		return
	}
	// Validate custom provider configuration before persisting
	if err := lib.ValidateCustomProvider(config, payload.Provider); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid custom provider config: %v", err))
		return
	}
	// The config-file path validates prompt_cache against config.schema.json; this is the
	// same contract on the API path, so a TTL the file would reject cannot be stored here
	// and then rejected by the provider at request time instead.
	if err := lib.ValidatePromptCache(config.PromptCache); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid prompt cache config: %v", err))
		return
	}
	if err := lib.NormalizeProviderLabels(&config); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid provider labels: %v", err))
		return
	}
	// Add provider to store (env vars will be processed by store)
	if err := h.inMemoryStore.AddProvider(ctx, payload.Provider, config); err != nil {
		logger.Warn("Failed to add provider %s: %v", payload.Provider, err)
		if errors.Is(err, lib.ErrAlreadyExists) {
			SendError(ctx, fasthttp.StatusConflict, err.Error())
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to add provider: %v", err))
		return
	}
	logger.Info("Provider %s added successfully", payload.Provider)

	if err := h.reloadProviderAfterCreate(ctx, payload.Provider); err != nil {
		logger.Warn("Failed to reload provider %s after add: %v", payload.Provider, err)
		if rollbackErr := h.inMemoryStore.RemoveProvider(context.Background(), payload.Provider); rollbackErr != nil {
			logger.Error("Failed to rollback provider %s after reload failure: %v", payload.Provider, rollbackErr)
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to initialize provider after add: %v (rollback failed: %v)", err, rollbackErr))
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to initialize provider after add: %v", err))
		return
	}

	// Get redacted config for response (in-memory store is now updated by updateKeyStatus)
	redactedConfig, err := h.inMemoryStore.GetProviderConfigRedacted(payload.Provider)
	if err != nil {
		logger.Warn("Failed to get redacted config for provider %s: %v", payload.Provider, err)
		// Fall back to the raw config (no keys)
		response := h.getProviderResponseFromConfig(payload.Provider, configstore.ProviderConfig{
			NetworkConfig:            config.NetworkConfig,
			ConcurrencyAndBufferSize: config.ConcurrencyAndBufferSize,
			ProxyConfig:              config.ProxyConfig,
			SendBackRawRequest:       config.SendBackRawRequest,
			SendBackRawResponse:      config.SendBackRawResponse,
			StoreRawRequestResponse:  config.StoreRawRequestResponse,
			CustomProviderConfig:     config.CustomProviderConfig,
			OpenAIConfig:             config.OpenAIConfig,
			PromptCache:              config.PromptCache,
			Metadata:                 config.Metadata,
			Tags:                     config.Tags,
			Status:                   config.Status,
			Description:              config.Description,
		}, ProviderStatusActive)
		SendJSON(ctx, response)
		return
	}

	response := h.getProviderResponseFromConfig(payload.Provider, *redactedConfig, ProviderStatusActive)

	SendJSON(ctx, response)
}

// updateProvider handles PUT /api/providers/{provider} - Update provider config
// NOTE: This endpoint expects ALL fields to be provided in the request body,
// including both edited and non-edited fields. Partial updates are not supported.
// The frontend should send the complete provider configuration.
// This flow upserts the config
func (h *ProviderHandler) updateProvider(ctx *fasthttp.RequestCtx) {
	provider, err := getProviderFromCtx(ctx)
	if err != nil {
		// If not found, then first we create and then update
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid provider: %v", err))
		return
	}

	var payload = struct {
		Keys []schemas.Key `json:"keys"` // API keys for the provider
		providerUpdatePayload
	}{}

	if err := sonic.Unmarshal(ctx.PostBody(), &payload); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}

	// Which top-level keys the body actually carried. A nested config block decodes to
	// nil both when it is omitted and when it is explicitly null, and those are
	// different requests: omitting means "leave this alone", null means "clear it".
	// Only a second pass over the raw body can tell them apart.
	var bodyFields map[string]json.RawMessage
	if err := sonic.Unmarshal(ctx.PostBody(), &bodyFields); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}

	// Reject `keys` in the request body. This endpoint manages provider-level
	// configuration only; keys are managed via the dedicated /keys endpoints
	// (POST/PUT/DELETE /api/providers/{provider}/keys[/{key_id}]). Accepting
	// the field silently would discard the caller's intent — the construction
	// below ignores `payload.Keys` and reuses `oldConfigRaw.Keys`. Failing
	// fast keeps the API contract honest.
	if len(payload.Keys) > 0 {
		SendError(
			ctx,
			fasthttp.StatusBadRequest,
			"keys are not accepted on this endpoint; use POST/PUT /api/providers/{provider}/keys[/{key_id}] to manage keys",
		)
		return
	}

	// Get the raw config to access actual values for merging with redacted request values
	oldConfigRaw, err := h.inMemoryStore.GetProviderConfigRaw(provider)
	if err != nil {
		if !errors.Is(err, lib.ErrNotFound) {
			logger.Warn("Failed to get old config for provider %s: %v", provider, err)
			SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
			return
		}
	}

	if oldConfigRaw == nil {
		oldConfigRaw = &configstore.ProviderConfig{}
	}

	oldRedactedConfig, err := h.inMemoryStore.GetProviderConfigRedacted(provider)
	if err != nil {
		if !errors.Is(err, lib.ErrNotFound) {
			logger.Warn("Failed to get old redacted config for provider %s: %v", provider, err)
			SendError(ctx, fasthttp.StatusInternalServerError, err.Error())
			return
		}
	}

	if oldRedactedConfig == nil {
		oldRedactedConfig = &configstore.ProviderConfig{}
	}

	// Construct ProviderConfig from individual fields (keys are managed separately via /keys endpoints)
	config := configstore.ProviderConfig{
		Keys:                     oldConfigRaw.Keys,
		NetworkConfig:            oldConfigRaw.NetworkConfig,
		ConcurrencyAndBufferSize: oldConfigRaw.ConcurrencyAndBufferSize,
		ProxyConfig:              oldConfigRaw.ProxyConfig,
		CustomProviderConfig:     oldConfigRaw.CustomProviderConfig,
		OpenAIConfig:             oldConfigRaw.OpenAIConfig,
		PromptCache:              oldConfigRaw.PromptCache,
		Metadata:                 oldConfigRaw.Metadata,
		Tags:                     oldConfigRaw.Tags,
		StoreRawRequestResponse:  oldConfigRaw.StoreRawRequestResponse,
		Status:                   oldConfigRaw.Status,
		Description:              oldConfigRaw.Description,
	}

	if payload.ConcurrencyAndBufferSize.Concurrency == 0 {
		SendError(ctx, fasthttp.StatusBadRequest, "Concurrency must be greater than 0")
		return
	}
	if payload.ConcurrencyAndBufferSize.BufferSize == 0 {
		SendError(ctx, fasthttp.StatusBadRequest, "Buffer size must be greater than 0")
		return
	}

	if payload.ConcurrencyAndBufferSize.Concurrency > payload.ConcurrencyAndBufferSize.BufferSize {
		SendError(ctx, fasthttp.StatusBadRequest, "Concurrency must be less than or equal to buffer size")
		return
	}

	// Build a prospective config with the requested CustomProviderConfig (including nil)
	prospective := config
	prospective.CustomProviderConfig = payload.CustomProviderConfig
	if err := lib.ValidateCustomProviderUpdate(prospective, *oldConfigRaw, provider); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid custom provider config: %v", err))
		return
	}
	if err := lib.ValidatePromptCache(payload.PromptCache); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid prompt cache config: %v", err))
		return
	}

	nc := payload.NetworkConfig

	// Validate retry backoff values
	if err := validateRetryBackoff(&nc); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid retry backoff: %v", err))
		return
	}
	if err := validateProviderBaseURLShape(nc.BaseURL); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if isAuthBypassed(ctx) && providerDialTargetChanged(oldConfigRaw.NetworkConfig, nc) {
		SendError(ctx, fasthttp.StatusForbidden, providerDialTargetForbiddenMsg)
		return
	}
	if nc.BaseURL != "" {
		if err := bifrost.ValidateExternalURL(nc.BaseURL, nc.AllowPrivateNetwork); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid base URL: %v", err))
			return
		}
	}

	config.ConcurrencyAndBufferSize = &payload.ConcurrencyAndBufferSize
	// Merge network config - restore ca_cert_pem if the redacted placeholder was sent back
	if oldConfigRaw.NetworkConfig != nil && oldRedactedConfig.NetworkConfig != nil && nc.CACertPEM != nil {
		if nc.CACertPEM.IsRedacted() && nc.CACertPEM.Equals(oldRedactedConfig.NetworkConfig.CACertPEM) {
			nc.CACertPEM = oldConfigRaw.NetworkConfig.CACertPEM
		}
	}
	config.NetworkConfig = &nc
	// Merge proxy config - preserve secrets if redacted values were sent back
	if payload.ProxyConfig != nil && oldConfigRaw.ProxyConfig != nil && oldRedactedConfig.ProxyConfig != nil {
		if payload.ProxyConfig.URL != nil && payload.ProxyConfig.URL.IsRedacted() && payload.ProxyConfig.URL.Equals(oldRedactedConfig.ProxyConfig.URL) {
			payload.ProxyConfig.URL = oldConfigRaw.ProxyConfig.URL
		}
		if payload.ProxyConfig.Username != nil && payload.ProxyConfig.Username.IsRedacted() && payload.ProxyConfig.Username.Equals(oldRedactedConfig.ProxyConfig.Username) {
			payload.ProxyConfig.Username = oldConfigRaw.ProxyConfig.Username
		}
		if payload.ProxyConfig.Password != nil && payload.ProxyConfig.Password.IsRedacted() && payload.ProxyConfig.Password.Equals(oldRedactedConfig.ProxyConfig.Password) {
			payload.ProxyConfig.Password = oldConfigRaw.ProxyConfig.Password
		}
		if payload.ProxyConfig.CACertPEM != nil && payload.ProxyConfig.CACertPEM.IsRedacted() && payload.ProxyConfig.CACertPEM.Equals(oldRedactedConfig.ProxyConfig.CACertPEM) {
			payload.ProxyConfig.CACertPEM = oldConfigRaw.ProxyConfig.CACertPEM
		}
	}

	applyProviderConfigUpdates(&config, &payload.providerUpdatePayload, bodyFields)
	if err := lib.NormalizeProviderLabels(&config); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid provider labels: %v", err))
		return
	}
	// Runs after the redacted-echo restores above, so a UI save that sends the stored proxy
	// and CA cert back masked compares equal to what is stored.
	if requireGenuineAuthForInterception(ctx, *oldConfigRaw, config) {
		return
	}
	if payload.SendBackRawRequest != nil {
		config.SendBackRawRequest = *payload.SendBackRawRequest
	}
	if payload.SendBackRawResponse != nil {
		config.SendBackRawResponse = *payload.SendBackRawResponse
	}
	if payload.StoreRawRequestResponse != nil {
		config.StoreRawRequestResponse = *payload.StoreRawRequestResponse
	}

	// Add provider to store if it doesn't exist (upsert behavior)
	if _, err := h.inMemoryStore.GetProviderConfigRaw(provider); err != nil {
		if !errors.Is(err, lib.ErrNotFound) {
			logger.Warn("Failed to get provider %s: %v", provider, err)
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get provider: %v", err))
			return
		}
		// Adding the provider to store
		if err := h.inMemoryStore.AddProvider(ctx, provider, config); err != nil {
			// In an upsert flow, "already exists" is not fatal — the provider may have been
			// added concurrently or exist in the DB from a previous failed attempt.
			if !errors.Is(err, lib.ErrAlreadyExists) {
				logger.Warn("Failed to add provider %s: %v", provider, err)
				SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to add provider: %v", err))
				return
			}
			logger.Info("Provider %s already exists during upsert, proceeding with update", provider)
		}
	}

	// Update provider config in store (env vars will be processed by store)
	if err := h.inMemoryStore.UpdateProviderConfig(ctx, provider, config); err != nil {
		logger.Warn("Failed to update provider %s: %v", provider, err)
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to update provider: %v", err))
		return
	}
	// Attempt model discovery (also triggers cluster broadcast via ReloadProvider).
	// For keyless providers, model discovery is skipped but we still need to
	// call ReloadProvider directly so the config change is broadcast to cluster peers.
	if payload.CustomProviderConfig != nil && payload.CustomProviderConfig.IsKeyLess {
		ctxWithTimeout, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, reloadErr := h.modelsManager.ReloadProvider(ctxWithTimeout, provider); reloadErr != nil {
			logger.Warn("ReloadProvider failed for keyless provider %s: %v", provider, reloadErr)
		}
	} else {
		err = h.attemptModelDiscovery(ctx, provider, payload.CustomProviderConfig)
		if err != nil {
			logger.Warn("Model discovery failed for provider %s: %v", provider, err)
		}
	}
	// A base URL, proxy, or credential fixed here is just as likely to be what
	// broke the complexity classifier's warmup as a disabled key was.
	h.rearmComplexitySemanticClassifier(provider)

	// Get redacted config for response (in-memory store is now updated by updateKeyStatus)
	redactedConfig, err := h.inMemoryStore.GetProviderConfigRedacted(provider)
	if err != nil {
		logger.Warn("Failed to get redacted config for provider %s: %v", provider, err)
		// Fall back to sanitized config (no keys)
		response := h.getProviderResponseFromConfig(provider, configstore.ProviderConfig{
			NetworkConfig:            config.NetworkConfig,
			ConcurrencyAndBufferSize: config.ConcurrencyAndBufferSize,
			ProxyConfig:              config.ProxyConfig,
			SendBackRawRequest:       config.SendBackRawRequest,
			SendBackRawResponse:      config.SendBackRawResponse,
			StoreRawRequestResponse:  config.StoreRawRequestResponse,
			CustomProviderConfig:     config.CustomProviderConfig,
			OpenAIConfig:             config.OpenAIConfig,
			PromptCache:              config.PromptCache,
			Metadata:                 config.Metadata,
			Tags:                     config.Tags,
			Status:                   config.Status,
			Description:              config.Description,
		}, ProviderStatusActive)
		SendJSON(ctx, response)
		return
	}

	response := h.getProviderResponseFromConfig(provider, *redactedConfig, ProviderStatusActive)

	SendJSON(ctx, response)
}

// deleteProvider handles DELETE /api/providers/{provider} - Remove provider
func (h *ProviderHandler) deleteProvider(ctx *fasthttp.RequestCtx) {
	provider, err := getProviderFromCtx(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid provider: %v", err))
		return
	}

	// Check if provider exists
	if _, err := h.inMemoryStore.GetProviderConfigRedacted(provider); err != nil && !errors.Is(err, lib.ErrNotFound) {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Failed to get provider: %v", err))
		return
	}

	if err := h.modelsManager.RemoveProvider(ctx, provider); err != nil {
		logger.Warn("Failed to delete models for provider %s: %v", provider, err)
	}

	response := ProviderResponse{
		Name: provider,
	}

	SendJSON(ctx, response)
}

// listKeys handles GET /api/keys - List all keys
func (h *ProviderHandler) listKeys(ctx *fasthttp.RequestCtx) {
	keys, err := h.inMemoryStore.GetAllKeys()
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get keys: %v", err))
		return
	}

	SendJSON(ctx, keys)
}

// ModelResponse represents a single model in the response
type ModelResponse struct {
	Name             string   `json:"name"`
	Provider         string   `json:"provider"`
	IsDeprecated     bool     `json:"is_deprecated,omitempty"`
	AccessibleByKeys []string `json:"accessible_by_keys,omitempty"`
	Tags             []string `json:"tags,omitempty"`
}

// ListModelsResponse represents the response for listing models
type ListModelsResponse struct {
	Models []ModelResponse `json:"models"`
	Total  int             `json:"total"`
}

// ModelDetailsResponse represents a model with capability metadata.
type ModelDetailsResponse struct {
	Name                 string                `json:"name"`
	Provider             string                `json:"provider"`
	ContextLength        *int                  `json:"context_length,omitempty"`
	MaxInputTokens       *int                  `json:"max_input_tokens,omitempty"`
	MaxOutputTokens      *int                  `json:"max_output_tokens,omitempty"`
	InputCostPerToken    *float64              `json:"input_cost_per_token,omitempty"`
	OutputCostPerToken   *float64              `json:"output_cost_per_token,omitempty"`
	CacheWriteCost       *float64              `json:"cache_creation_input_token_cost,omitempty"`
	CacheReadCost        *float64              `json:"cache_read_input_token_cost,omitempty"`
	Architecture         *schemas.Architecture `json:"architecture,omitempty"`
	IsDeprecated         bool                  `json:"is_deprecated,omitempty"`
	AdditionalAttributes map[string]string     `json:"additional_attributes,omitempty"`
	AccessibleByKeys     []string              `json:"accessible_by_keys,omitempty"`
	Tags                 []string              `json:"tags,omitempty"`

	// OverriddenPricing carries the post-override value of each cost field the
	// UI displays, and only for fields the applied override actually changes —
	// the client strikes through exactly the fields present here. Nil when no
	// global/provider-scoped override applies.
	OverriddenPricing *ModelOverriddenPricing `json:"overridden_pricing,omitempty"`
	// AppliedOverrideID identifies which override produced OverriddenPricing.
	AppliedOverrideID string `json:"applied_override_id,omitempty"`
	// PricingOverrideIDs lists every override matching this model, including
	// virtual-key/user/provider-key scoped ones that do NOT affect
	// OverriddenPricing and are shown informationally. Resolve against
	// ListModelDetailsResponse.PricingOverrides.
	PricingOverrideIDs []string `json:"pricing_override_ids,omitempty"`
}

// ModelOverriddenPricing carries the post-override value of each displayed
// cost field. A field is non-nil only when the applied override changes it.
type ModelOverriddenPricing struct {
	InputCostPerToken  *float64 `json:"input_cost_per_token,omitempty"`
	OutputCostPerToken *float64 `json:"output_cost_per_token,omitempty"`
	CacheWriteCost     *float64 `json:"cache_creation_input_token_cost,omitempty"`
	CacheReadCost      *float64 `json:"cache_read_input_token_cost,omitempty"`
}

// ModelPricingOverrideSummary describes one pricing override referenced by a
// model row.
type ModelPricingOverrideSummary struct {
	ID            string                      `json:"id"`
	Name          string                      `json:"name"`
	ScopeKind     modelcatalog.ScopeKind      `json:"scope_kind"`
	UserID        *string                     `json:"user_id,omitempty"`
	VirtualKeyID  *string                     `json:"virtual_key_id,omitempty"`
	ProviderID    *string                     `json:"provider_id,omitempty"`
	ProviderKeyID *string                     `json:"provider_key_id,omitempty"`
	MatchType     modelcatalog.MatchType      `json:"match_type"`
	Pattern       string                      `json:"pattern"`
	RequestTypes  []schemas.RequestType       `json:"request_types,omitempty"`
	Patch         modelcatalog.PricingOptions `json:"patch"`
}

// ListModelDetailsResponse represents the response for listing detailed models.
type ListModelDetailsResponse struct {
	Models []ModelDetailsResponse `json:"models"`
	Total  int                    `json:"total"`
	// PricingOverrides indexes every override referenced by any row, keyed by
	// ID. Deduplicated here rather than inlined per row: a single global
	// wildcard override would otherwise be serialized once for every model on
	// the page.
	PricingOverrides map[string]ModelPricingOverrideSummary `json:"pricing_overrides,omitempty"`
}

type modelListQuery struct {
	Provider   schemas.ModelProvider
	Query      string
	KeyIDs     []string
	Limit      int
	Offset     int
	Unfiltered bool
	// HideDeprecated drops deprecated models from the listing entirely, total included.
	// Only the browse listing sets it, and only when nothing was searched for.
	HideDeprecated bool
	// IncludeDeprecated is the caller's explicit opt-out of HideDeprecated.
	IncludeDeprecated bool
	// Tags keeps only models carrying every listed tag.
	Tags []string
	// VK-based filtering: populated when a virtual key is found in request headers.
	// HasVKFilter=true restricts providers/models to those allowed by the VK.
	HasVKFilter bool
	// Access is what the key-authenticated caller may reach; nil when no key was presented.
	Access schemas.Access
}

type listedModel struct {
	Name             string
	Provider         schemas.ModelProvider
	IsDeprecated     bool
	AccessibleByKeys []string
	Tags             []string
}

// listModels handles GET /api/models - List models with filtering
// Query parameters:
//   - query: Filter models by name (case-insensitive partial match)
//   - provider: Filter by specific provider name
//   - keys: Comma-separated list of provider key UUIDs to filter models accessible by those keys
//   - limit: Maximum number of results to return (default: 5)
//   - offset: Number of results to skip (for pagination)
//   - include_deprecated: If true, list deprecated models even when nothing is searched for.
//     Without it, deprecated models appear only in a search (`query`), sorted below live ones.
//   - tags: Comma-separated tags; only models carrying every listed tag are returned
//
// Request headers:
//   - x-bf-vk / Authorization: Bearer / x-api-key / x-goog-api-key: Virtual key (sk-bf-…) to scope
//     results to providers and models allowed by that virtual key.
func (h *ProviderHandler) listModels(ctx *fasthttp.RequestCtx) {
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.inMemoryStore)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	query, ok := h.parseModelListQuery(ctx, bifrostCtx, 5)
	if !ok {
		return
	}
	query.HideDeprecated = query.Query == "" && !query.IncludeDeprecated
	allModels, total, err := h.listManagementModels(query)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get providers: %v", err))
		return
	}

	responseModels := make([]ModelResponse, 0, len(allModels))
	for _, model := range allModels {
		entry := ModelResponse{
			Name:         model.Name,
			Provider:     string(model.Provider),
			IsDeprecated: model.IsDeprecated,
			Tags:         model.Tags,
		}
		if len(model.AccessibleByKeys) > 0 {
			entry.AccessibleByKeys = model.AccessibleByKeys
		}
		responseModels = append(responseModels, entry)
	}

	response := ListModelsResponse{
		Models: responseModels,
		Total:  total,
	}

	SendJSON(ctx, response)
}

// listModelDetails handles GET /api/models/details - List models with capability metadata.
// Query parameters:
//   - query: Filter models by name (case-insensitive partial match)
//   - provider: Filter by specific provider name
//   - keys: Comma-separated list of key IDs to filter models accessible by those keys
//   - unfiltered: If true, bypass provider-level model pool restrictions only
//   - tags: Comma-separated tags; only models carrying every listed tag are returned
//   - limit: Maximum number of results to return (default: 20)
//   - offset: Number of results to skip (for pagination)
//
// Request headers:
//   - x-bf-vk / Authorization: Bearer / x-api-key / x-goog-api-key: Virtual key (sk-bf-…) to scope
//     results to providers and models allowed by that virtual key.
func (h *ProviderHandler) listModelDetails(ctx *fasthttp.RequestCtx) {
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.inMemoryStore)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	query, ok := h.parseModelListQuery(ctx, bifrostCtx, 20)
	if !ok {
		return
	}

	modelCatalog := h.inMemoryStore.ModelCatalog
	if modelCatalog == nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "model catalog not available")
		return
	}

	allModels, total, err := h.listManagementModels(query)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get providers: %v", err))
		return
	}

	responseModels := make([]ModelDetailsResponse, 0, len(allModels))
	overrideIndex := map[string]ModelPricingOverrideSummary{}
	for _, model := range allModels {
		details := ModelDetailsResponse{
			Name:     model.Name,
			Provider: string(model.Provider),
			Tags:     model.Tags,
		}
		if len(model.AccessibleByKeys) > 0 {
			details.AccessibleByKeys = model.AccessibleByKeys
		}
		capabilities := modelCatalog.GetModelCapabilityEntryForModel(model.Name, model.Provider)
		if capabilities != nil {
			details.ContextLength = capabilities.ContextLength
			details.MaxInputTokens = capabilities.MaxInputTokens
			details.MaxOutputTokens = capabilities.MaxOutputTokens
			details.InputCostPerToken = capabilities.InputCostPerToken
			details.OutputCostPerToken = capabilities.OutputCostPerToken
			details.CacheWriteCost = capabilities.CacheCreationInputTokenCost
			details.CacheReadCost = capabilities.CacheReadInputTokenCost
			details.Architecture = capabilities.Architecture
			details.IsDeprecated = capabilities.IsDeprecated
			details.AdditionalAttributes = capabilities.AdditionalAttributes
		}

		// Resolve overrides against the mode the displayed base row came from
		// (usually chat, but embedding/responses for those models) so an
		// override scoped to a different mode never strikes this row's price.
		mode := defaultCatalogPricingMode
		if capabilities != nil && capabilities.Mode != "" {
			mode = capabilities.Mode
		}
		overrides := modelCatalog.GetCatalogPricingOverrides(model.Name, model.Provider, mode)
		if len(overrides.Matching) > 0 {
			details.PricingOverrideIDs = make([]string, 0, len(overrides.Matching))
			for _, o := range overrides.Matching {
				details.PricingOverrideIDs = append(details.PricingOverrideIDs, o.ID)
				if _, seen := overrideIndex[o.ID]; !seen {
					overrideIndex[o.ID] = toPricingOverrideSummary(o)
				}
			}
		}
		if overrides.AppliedPatch != nil {
			if overridden := buildOverriddenPricing(capabilities, overrides.AppliedPatch); overridden != nil {
				details.OverriddenPricing = overridden
				details.AppliedOverrideID = overrides.AppliedID
			}
		}

		responseModels = append(responseModels, details)
	}

	response := ListModelDetailsResponse{
		Models: responseModels,
		Total:  total,
	}
	if len(overrideIndex) > 0 {
		response.PricingOverrides = overrideIndex
	}
	SendJSON(ctx, response)
}

// defaultCatalogPricingMode is the pricing mode used to resolve overrides for
// a catalog row with no base pricing entry to read a mode from.
const defaultCatalogPricingMode = "chat"

// changedCost returns patched only when it differs from base, so the UI never
// strikes a price through with the identical number.
func changedCost(base, patched *float64) *float64 {
	if patched == nil {
		return nil
	}
	if base != nil && *base == *patched {
		return nil
	}
	return patched
}

// buildOverriddenPricing projects the four displayed costs through the applied
// patch. base may be nil (an override priced a model absent from the catalog).
// Returns nil when the patch changes none of the displayed fields.
func buildOverriddenPricing(base *modelcatalog.PricingEntry, patch *modelcatalog.PricingOptions) *ModelOverriddenPricing {
	if patch == nil {
		return nil
	}
	var baseOptions modelcatalog.PricingOptions
	if base != nil {
		baseOptions = base.Options
	}
	overridden := ModelOverriddenPricing{
		InputCostPerToken:  changedCost(baseOptions.InputCostPerToken, patch.InputCostPerToken),
		OutputCostPerToken: changedCost(baseOptions.OutputCostPerToken, patch.OutputCostPerToken),
		CacheWriteCost:     changedCost(baseOptions.CacheCreationInputTokenCost, patch.CacheCreationInputTokenCost),
		CacheReadCost:      changedCost(baseOptions.CacheReadInputTokenCost, patch.CacheReadInputTokenCost),
	}
	if overridden.InputCostPerToken == nil && overridden.OutputCostPerToken == nil &&
		overridden.CacheWriteCost == nil && overridden.CacheReadCost == nil {
		return nil
	}
	return &overridden
}

func toPricingOverrideSummary(o modelcatalog.PricingOverride) ModelPricingOverrideSummary {
	return ModelPricingOverrideSummary{
		ID:            o.ID,
		Name:          o.Name,
		ScopeKind:     o.ScopeKind,
		UserID:        o.UserID,
		VirtualKeyID:  o.VirtualKeyID,
		ProviderID:    o.ProviderID,
		ProviderKeyID: o.ProviderKeyID,
		MatchType:     o.MatchType,
		Pattern:       o.Pattern,
		RequestTypes:  o.RequestTypes,
		Patch:         o.Options,
	}
}

func (h *ProviderHandler) isModelDeprecated(model string, provider schemas.ModelProvider) bool {
	modelCatalog := h.inMemoryStore.ModelCatalog
	if modelCatalog == nil {
		return false
	}
	capabilities := modelCatalog.GetModelCapabilityEntryForModel(model, provider)
	return capabilities != nil && capabilities.IsDeprecated
}

// parseModelListQuery normalizes the management model-list query string and resolves what a
// virtual key presented in the request headers may reach, to populate provider/model filters.
//
// bifrostCtx is the caller's request context: it carries the presented key and whatever else
// the request was authenticated with, which is what access resolution reads. The caller owns
// its lifetime, because the request outlives this parse.
func (h *ProviderHandler) parseModelListQuery(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, defaultLimit int) (modelListQuery, bool) {
	queryArgs := ctx.QueryArgs()
	query := modelListQuery{
		Provider:   schemas.ModelProvider(string(queryArgs.Peek("provider"))),
		Query:      string(queryArgs.Peek("query")),
		Limit:      defaultLimit,
		Unfiltered: string(queryArgs.Peek("unfiltered")) == "true",
	}
	query.IncludeDeprecated = string(queryArgs.Peek("include_deprecated")) == "true"
	tags, err := parseTagsFilter(queryArgs)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return modelListQuery{}, false
	}
	query.Tags = tags

	if keysRaw := queryArgs.Peek("keys"); len(keysRaw) > 0 {
		keyIDs := strings.Split(string(keysRaw), ",")
		query.KeyIDs = make([]string, 0, len(keyIDs))
		for _, keyID := range keyIDs {
			trimmedKeyID := strings.TrimSpace(keyID)
			if trimmedKeyID == "" {
				continue
			}
			query.KeyIDs = append(query.KeyIDs, trimmedKeyID)
		}
	}

	if len(queryArgs.Peek("limit")) > 0 {
		if limit, err := queryArgs.GetUint("limit"); err == nil {
			query.Limit = limit
		}
	}
	if len(queryArgs.Peek("offset")) > 0 {
		if offset, err := queryArgs.GetUint("offset"); err == nil {
			query.Offset = offset
		}
	}

	// Resolve what a key-authenticated caller may reach, and filter the listing to it. This
	// route runs outside the request pipeline, so it asks governance directly rather than
	// waiting for a hook to.
	//
	// Nothing resolved leaves the listing unfiltered: an unknown key, or a deployment with no
	// governance at all, has nothing to narrow the listing by. So does a request nothing settled
	// who it is; it is refused where it matters, and a listing is not that.
	if access, err := h.modelsManager.ResolveAccess(bifrostCtx); err == nil && access != nil {
		query.HasVKFilter = true
		query.Access = access
	}

	return query, true
}

// listManagementModels lists models across one or all providers and applies the top-level limit.
func (h *ProviderHandler) listManagementModels(query modelListQuery) ([]listedModel, int, error) {
	providers := []schemas.ModelProvider{}
	if query.Provider != "" {
		providers = append(providers, query.Provider)
	} else {
		var err error
		providers, err = h.inMemoryStore.GetAllProviders()
		if err != nil {
			return nil, 0, err
		}
	}

	// When a virtual key is present, restrict the provider list to those explicitly
	// permitted for the caller. A caller granted no provider is shown nothing, even when
	// providers are configured: deny-by-default.
	if query.HasVKFilter {
		granted := query.Access.GrantedProvidersForModel("")
		providers = slices.DeleteFunc(providers, func(p schemas.ModelProvider) bool {
			return !slices.ContainsFunc(granted, func(grantedProvider string) bool {
				return strings.EqualFold(grantedProvider, string(p))
			})
		})
	}

	slices.Sort(providers)

	models := make([]listedModel, 0)
	for _, provider := range providers {
		models = append(models, h.listManagementModelsForProvider(provider, query)...)
	}

	for i := range models {
		models[i].IsDeprecated = h.isModelDeprecated(models[i].Name, models[i].Provider)
	}
	// Filtered before the deprecation handling and pagination below, so total and the
	// offset/limit window count only matching models. The check reads the overlay in place;
	// tags are copied onto the returned page only, after pagination.
	if len(query.Tags) > 0 {
		models = slices.DeleteFunc(models, func(m listedModel) bool {
			return !h.inMemoryStore.ModelCatalog.ModelHasAllTags(m.Provider, m.Name, query.Tags)
		})
	}

	// Browsing with nothing typed is someone looking for a model to use, so the retired
	// ones only get in the way. Searching is the opposite: a name typed in full is often
	// a deprecated model the caller already has configured, and hiding it would read as
	// "no such model". So they are dropped only while the listing is unsearched, and sink
	// below the live ones once it is.
	if query.HideDeprecated {
		models = slices.DeleteFunc(models, func(m listedModel) bool { return m.IsDeprecated })
	} else {
		slices.SortStableFunc(models, func(a, b listedModel) int {
			if a.IsDeprecated == b.IsDeprecated {
				return 0
			}
			if a.IsDeprecated {
				return 1
			}
			return -1
		})
	}

	total := len(models)
	if query.Offset > 0 {
		if query.Offset >= len(models) {
			models = models[:0]
		} else {
			models = models[query.Offset:]
		}
	}
	if query.Limit > 0 && query.Limit < len(models) {
		models = models[:query.Limit]
	}
	for i := range models {
		models[i].Tags = h.inMemoryStore.ModelCatalog.GetModelTags(models[i].Provider, models[i].Name)
	}

	return models, total, nil
}

// listManagementModelsForProvider applies provider-level model selection and key filtering.
func (h *ProviderHandler) listManagementModelsForProvider(
	provider schemas.ModelProvider,
	query modelListQuery,
) []listedModel {
	models := h.modelsManager.GetModelsForProvider(provider)
	if query.Unfiltered {
		models = h.modelsManager.GetUnfilteredModelsForProvider(provider)
	}

	// Keep only the models the caller may use on this provider. A model granted only through
	// something composed onto the request is kept; one the composition removed is dropped.
	if query.HasVKFilter {
		models = slices.DeleteFunc(models, func(m string) bool {
			return !query.Access.IsModelAllowed(string(provider), m)
		})
	}

	if len(query.KeyIDs) == 0 || query.Unfiltered {
		return buildListedModels(provider, models, nil, query.Query)
	}

	config, err := h.inMemoryStore.GetProviderConfigRaw(provider)
	if err != nil {
		logger.Warn("Failed to get config for provider %s: %v", provider, err)
		return buildListedModels(provider, models, nil, query.Query)
	}
	if config == nil {
		logger.Warn("Failed to get config for provider %s: nil provider config", provider)
		return buildListedModels(provider, models, nil, query.Query)
	}

	validKeyIDs := getValidKeyIDsForProvider(config, query.KeyIDs)
	if len(validKeyIDs) == 0 {
		return buildListedModels(provider, models, nil, query.Query)
	}

	filteredModels, accessByModel := filterModelsByKeysWithAccessMap(
		config,
		provider,
		h.inMemoryStore.ModelCatalog,
		models,
		validKeyIDs,
	)

	return buildListedModels(provider, filteredModels, accessByModel, query.Query)
}

// buildListedModels filters model names by query and projects them into internal rows.
func buildListedModels(
	provider schemas.ModelProvider,
	models []string,
	accessByModel map[string][]string,
	query string,
) []listedModel {
	listedModels := make([]listedModel, 0, len(models))
	for _, model := range models {
		if !matchesModelQuery(model, query) {
			continue
		}

		entry := listedModel{
			Name:     model,
			Provider: provider,
		}
		if len(accessByModel[model]) > 0 {
			entry.AccessibleByKeys = accessByModel[model]
		}
		listedModels = append(listedModels, entry)
	}
	return listedModels
}

// getModelParameters handles GET /api/models/parameters - Get model parameters for a specific model
// Query parameters:
//   - model: The model name to get parameters for (required)
func (h *ProviderHandler) getModelParameters(ctx *fasthttp.RequestCtx) {
	modelParam := string(ctx.QueryArgs().Peek("model"))
	if modelParam == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "model query parameter is required")
		return
	}

	if h.dbStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "database store not available")
		return
	}

	// Prefer catalog-aware resolution so provider-qualified IDs from
	// /v1/models ("openai/gpt-5.5", "openrouter/openai/gpt-5.5") and bare
	// aliases resolve to the datasheet's stored key instead of 404ing on an
	// exact-match miss.
	var params *tables.TableModelParameters
	var err error
	if h.inMemoryStore != nil && h.inMemoryStore.ModelCatalog != nil {
		params, err = h.inMemoryStore.ModelCatalog.ResolveModelParameters(ctx, modelParam)
	} else {
		params, err = h.dbStore.GetModelParametersByModel(ctx, modelParam)
	}
	if err == nil && params == nil {
		err = configstore.ErrNotFound
	}
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("no parameters found for model %s", modelParam))
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get model parameters: %v", err))
		return
	}

	ctx.SetContentType("application/json")
	ctx.SetStatusCode(fasthttp.StatusOK)
	ctx.SetBodyString(params.Data)
}

// keyAllowsModelForList reports whether a provider key permits model for catalog listing.
// When a non-nil catalog is provided, it also checks whether any allowlisted
// model resolves to the same base model name as the queried model (alias matching).
func keyAllowsModelForList(key schemas.Key, model string, catalog *modelcatalog.ModelCatalog) bool {
	if key.BlacklistedModels.IsBlocked(model) {
		return false
	}
	if len(key.Models) > 0 {
		if key.Models.IsAllowed(model) {
			return true
		}
		// Catalog-aware alias matching: a key allowlisting "gpt-4o-2024-08-06"
		// should also grant access to its base model "gpt-4o" in listings.
		if catalog != nil {
			for _, allowed := range key.Models {
				if schemas.IsRegexEntry(allowed) {
					continue
				}
				if strings.EqualFold(
					catalog.GetBaseModelName(allowed),
					catalog.GetBaseModelName(model),
				) {
					return true
				}
			}
		}
		return false
	}
	return true
}

// matchesModelQuery applies the shared query match used by /api/models,
// /api/models/details, and /api/models/base.
func matchesModelQuery(model, query string) bool {
	if query == "" {
		return true
	}

	queryLower := strings.ToLower(query)
	queryNormalized := strings.ReplaceAll(strings.ReplaceAll(queryLower, "-", ""), "_", "")
	modelLower := strings.ToLower(model)
	modelNormalized := strings.ReplaceAll(strings.ReplaceAll(modelLower, "-", ""), "_", "")

	return strings.Contains(modelLower, queryLower) ||
		strings.Contains(modelNormalized, queryNormalized) ||
		fuzzyMatch(modelLower, queryLower)
}

// getValidKeyIDsForProvider keeps only enabled, known, deduplicated key IDs.
func getValidKeyIDsForProvider(config *configstore.ProviderConfig, keyIDs []string) []string {
	if config == nil || len(keyIDs) == 0 {
		return nil
	}

	existing := make(map[string]bool, len(config.Keys))
	for _, key := range config.Keys {
		if key.Enabled != nil && !*key.Enabled {
			continue
		}
		existing[key.ID] = true
	}

	valid := make([]string, 0, len(keyIDs))
	seen := make(map[string]bool, len(keyIDs))
	for _, keyID := range keyIDs {
		if keyID == "" || seen[keyID] {
			continue
		}
		seen[keyID] = true
		if existing[keyID] {
			valid = append(valid, keyID)
		}
	}
	return valid
}

// filterModelsByKeysWithAccessMap filters models based on key-level model restrictions
// and returns the exact key IDs that grant access to each returned model.
func filterModelsByKeysWithAccessMap(config *configstore.ProviderConfig, provider schemas.ModelProvider, modelCatalog *modelcatalog.ModelCatalog, models []string, keyIDs []string) ([]string, map[string][]string) {
	if config == nil {
		return []string{}, map[string][]string{}
	}

	keysByID := make(map[string]schemas.Key, len(config.Keys))
	for _, key := range config.Keys {
		if key.Enabled != nil && !*key.Enabled {
			continue
		}
		keysByID[key.ID] = key
	}

	type matchedKey struct {
		id  string
		key schemas.Key
	}

	matchedKeys := make([]matchedKey, 0, len(keyIDs))
	for _, keyID := range keyIDs {
		key, ok := keysByID[keyID]
		if !ok {
			continue
		}
		matchedKeys = append(matchedKeys, matchedKey{id: keyID, key: key})
	}
	if len(matchedKeys) == 0 {
		return []string{}, map[string][]string{}
	}

	filtered := make([]string, 0, len(models))
	accessByModel := make(map[string][]string, len(models))
	for _, model := range models {
		grantedBy := make([]string, 0, len(matchedKeys))
		for _, matched := range matchedKeys {
			if keyAllowsModelForList(matched.key, model, modelCatalog) {
				grantedBy = append(grantedBy, matched.id)
			}
		}
		if len(grantedBy) == 0 {
			continue
		}
		filtered = append(filtered, model)
		accessByModel[model] = grantedBy
	}
	return filtered, accessByModel
}

// ListBaseModelsResponse represents the response for listing base models
type ListBaseModelsResponse struct {
	Models []string `json:"models"`
	Total  int      `json:"total"`
}

// listBaseModels handles GET /api/models/base - List distinct base model names from the catalog
// Query parameters:
//   - query: Filter base models by name (case-insensitive partial match)
//   - limit: Maximum number of results to return (default: 20)
func (h *ProviderHandler) listBaseModels(ctx *fasthttp.RequestCtx) {
	queryParam := string(ctx.QueryArgs().Peek("query"))
	limitParam := string(ctx.QueryArgs().Peek("limit"))

	limit := 20
	if limitParam != "" {
		if n, err := ctx.QueryArgs().GetUint("limit"); err == nil {
			limit = n
		}
	}

	modelCatalog := h.inMemoryStore.ModelCatalog
	if modelCatalog == nil {
		SendJSON(ctx, ListBaseModelsResponse{Models: []string{}, Total: 0})
		return
	}

	baseModels := modelCatalog.GetDistinctBaseModelNames()
	sort.Strings(baseModels)

	// Apply query filter if provided
	if queryParam != "" {
		filtered := []string{}
		for _, model := range baseModels {
			if matchesModelQuery(model, queryParam) {
				filtered = append(filtered, model)
			}
		}
		baseModels = filtered
	}

	total := len(baseModels)
	if limit > 0 && limit < len(baseModels) {
		baseModels = baseModels[:limit]
	}

	SendJSON(ctx, ListBaseModelsResponse{Models: baseModels, Total: total})
}

// reloadProviderAfterCreate performs a single bounded runtime reload after provider creation.
// ReloadProvider also refreshes model discovery, so create should not invoke a second discovery pass.
func (h *ProviderHandler) reloadProviderAfterCreate(ctx *fasthttp.RequestCtx, provider schemas.ModelProvider) error {
	ctxWithTimeout, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	_, err := h.modelsManager.ReloadProvider(ctxWithTimeout, provider)
	return err
}

// attemptModelDiscovery performs model discovery with timeout
func (h *ProviderHandler) attemptModelDiscovery(ctx *fasthttp.RequestCtx, provider schemas.ModelProvider, customProviderConfig *schemas.CustomProviderConfig) error {
	// Determine if we should attempt model discovery
	shouldDiscoverModels := customProviderConfig == nil ||
		!customProviderConfig.IsKeyLess

	if !shouldDiscoverModels {
		return nil
	}

	// Attempt model discovery with reasonable timeout
	ctxWithTimeout, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	_, err := h.modelsManager.ReloadProvider(ctxWithTimeout, provider)
	if err != nil {
		return err
	}

	return nil
}

func (h *ProviderHandler) getProviderResponseFromConfig(provider schemas.ModelProvider, config configstore.ProviderConfig, status ProviderStatus) ProviderResponse {
	if config.NetworkConfig == nil {
		config.NetworkConfig = &schemas.DefaultNetworkConfig
	}
	if config.ConcurrencyAndBufferSize == nil {
		config.ConcurrencyAndBufferSize = &schemas.DefaultConcurrencyAndBufferSize
	}

	return ProviderResponse{
		Name:                     provider,
		NetworkConfig:            *config.NetworkConfig,
		ConcurrencyAndBufferSize: *config.ConcurrencyAndBufferSize,
		ProxyConfig:              config.ProxyConfig,
		SendBackRawRequest:       config.SendBackRawRequest,
		SendBackRawResponse:      config.SendBackRawResponse,
		StoreRawRequestResponse:  config.StoreRawRequestResponse,
		CustomProviderConfig:     config.CustomProviderConfig,
		OpenAIConfig:             config.OpenAIConfig,
		PromptCache:              config.PromptCache,
		Metadata:                 config.Metadata,
		Tags:                     config.Tags,
		ProviderStatus:           status,
		Status:                   config.Status,
		Description:              config.Description,
		ConfigHash:               config.ConfigHash,
	}
}

func getProviderFromCtx(ctx *fasthttp.RequestCtx) (schemas.ModelProvider, error) {
	providerValue := ctx.UserValue("provider")
	if providerValue == nil {
		return "", fmt.Errorf("missing provider parameter")
	}
	providerStr, ok := providerValue.(string)
	if !ok {
		return "", fmt.Errorf("invalid provider parameter type")
	}

	decoded, err := url.PathUnescape(providerStr)
	if err != nil {
		return "", fmt.Errorf("invalid provider parameter encoding: %v", err)
	}

	return schemas.ModelProvider(decoded), nil
}

func validateRetryBackoff(networkConfig *schemas.NetworkConfig) error {
	if networkConfig != nil {
		if networkConfig.RetryBackoffInitial > 0 {
			if networkConfig.RetryBackoffInitial < lib.MinRetryBackoff {
				return fmt.Errorf("retry backoff initial must be at least %v", lib.MinRetryBackoff)
			}
			if networkConfig.RetryBackoffInitial > lib.MaxRetryBackoff {
				return fmt.Errorf("retry backoff initial must be at most %v", lib.MaxRetryBackoff)
			}
		}
		if networkConfig.RetryBackoffMax > 0 {
			if networkConfig.RetryBackoffMax < lib.MinRetryBackoff {
				return fmt.Errorf("retry backoff max must be at least %v", lib.MinRetryBackoff)
			}
			if networkConfig.RetryBackoffMax > lib.MaxRetryBackoff {
				return fmt.Errorf("retry backoff max must be at most %v", lib.MaxRetryBackoff)
			}
		}
		if networkConfig.RetryBackoffInitial > 0 && networkConfig.RetryBackoffMax > 0 {
			if networkConfig.RetryBackoffInitial > networkConfig.RetryBackoffMax {
				return fmt.Errorf("retry backoff initial must be less than or equal to retry backoff max")
			}
		}
	}
	return nil
}

// upsertModelCatalogEntries handles PUT /api/models/catalog — batch-upserts
// the additional_attributes JSON on the pricing rows keyed by
// (model, provider). Every requested (model, provider) must already exist in
// governance_model_pricing; the whole batch is rejected atomically if any
// entry is missing. An entry with an empty AdditionalAttributes map clears
// the column for that (model, provider).
func (h *ProviderHandler) upsertModelCatalogEntries(ctx *fasthttp.RequestCtx) {
	var payload []ModelPricingAttributesEntry
	if err := sonic.Unmarshal(ctx.PostBody(), &payload); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}
	for i := range payload {
		payload[i].Model = strings.TrimSpace(payload[i].Model)
		payload[i].Provider = strings.TrimSpace(payload[i].Provider)
		if payload[i].Model == "" || payload[i].Provider == "" {
			SendError(ctx, fasthttp.StatusBadRequest, "model and provider are required for every catalog entry")
			return
		}
	}

	if err := h.modelsManager.UpsertModelPricingAttributes(ctx, payload); err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to upsert catalog entries: %v", err))
		return
	}
	ctx.SetStatusCode(fasthttp.StatusNoContent)
}

// setModelTags handles PUT /api/models/tags - replaces the tags of each listed model. The
// provider must be configured; the model name is not checked against the catalog, so models
// outside the pricing datasheet (fine-tunes, custom deployments) can be tagged too. The whole
// batch is validated before anything is written, and written in one transaction.
func (h *ProviderHandler) setModelTags(ctx *fasthttp.RequestCtx) {
	// Decoded strictly, matching the ModelTagsEntry schema (additionalProperties: false): a
	// misspelled field would otherwise be dropped silently while the rest of the entry is written.
	var payload []ModelTagsEntry
	decoder := json.NewDecoder(bytes.NewReader(ctx.PostBody()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid request payload: %v", err))
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid request format: multiple JSON values")
		return
	}
	if len(payload) == 0 {
		SendError(ctx, fasthttp.StatusBadRequest, "at least one model tags entry is required")
		return
	}
	if h.dbStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "model tags require a config store")
		return
	}
	if len(payload) > maxModelTagsBatch {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("at most %d model tags entries are allowed per request", maxModelTagsBatch))
		return
	}
	// Each provider is looked up once per batch, not once per entry.
	checkedProviders := make(map[string]struct{})
	for i := range payload {
		payload[i].Provider = strings.TrimSpace(payload[i].Provider)
		payload[i].Model = strings.TrimSpace(payload[i].Model)
		if payload[i].Provider == "" || payload[i].Model == "" {
			SendError(ctx, fasthttp.StatusBadRequest, "provider and model are required for every model tags entry")
			return
		}
		if len(payload[i].Model) > tables.MaxModelNameLength {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("model name for provider %s can be at most %d bytes", payload[i].Provider, tables.MaxModelNameLength))
			return
		}
		if _, checked := checkedProviders[payload[i].Provider]; !checked {
			if _, err := h.inMemoryStore.GetProviderConfigRaw(schemas.ModelProvider(payload[i].Provider)); err != nil {
				if errors.Is(err, lib.ErrNotFound) {
					SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("provider %s not found", payload[i].Provider))
					return
				}
				SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to get provider %s: %v", payload[i].Provider, err))
				return
			}
			checkedProviders[payload[i].Provider] = struct{}{}
		}
		// A missing or null tags field is refused rather than read as "clear": an explicit []
		// is the only way to clear a model's tags.
		if payload[i].Tags == nil {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("tags is required for %s/%s; send [] to clear a model's tags", payload[i].Provider, payload[i].Model))
			return
		}
		tags, err := tables.NormalizeTags(payload[i].Tags)
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("invalid tags for %s/%s: %v", payload[i].Provider, payload[i].Model, err))
			return
		}
		payload[i].Tags = tags
	}
	if err := h.modelsManager.SetModelTags(ctx, payload); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("failed to set model tags: %v", err))
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to set model tags: %v", err))
		return
	}
	ctx.SetStatusCode(fasthttp.StatusNoContent)
}

// providerInterceptionChanges returns the settings next adds or changes, relative to old, that
// let a third party read credentials in flight without touching base_url: a caller-chosen
// proxy, a caller-trusted CA (for the provider or the proxy), skipped TLS verification, or an
// absolute request_path_overrides URL (GetRequestPath sends the request, key included, straight
// to it). Removing a proxy, CA or override, turning verification back on, or a path-only
// override (still sent to the stored base URL) only narrows the exposure and is not reported.
func providerInterceptionChanges(old, next configstore.ProviderConfig) []string {
	var oldNC, nextNC schemas.NetworkConfig
	if old.NetworkConfig != nil {
		oldNC = *old.NetworkConfig
	}
	if next.NetworkConfig != nil {
		nextNC = *next.NetworkConfig
	}
	var oldProxy, nextProxy schemas.ProxyConfig
	if old.ProxyConfig != nil {
		oldProxy = *old.ProxyConfig
	}
	if next.ProxyConfig != nil {
		nextProxy = *next.ProxyConfig
	}
	widened := func(oldV, nextV *schemas.SecretVar) bool {
		return nextV.IsSet() && !nextV.Equals(oldV)
	}
	var changed []string
	if nextNC.InsecureSkipVerify && !oldNC.InsecureSkipVerify {
		changed = append(changed, "network_config.insecure_skip_verify")
	}
	if widened(oldNC.CACertPEM, nextNC.CACertPEM) {
		changed = append(changed, "network_config.ca_cert_pem")
	}
	if widened(oldProxy.URL, nextProxy.URL) {
		changed = append(changed, "proxy_config.url")
	}
	if widened(oldProxy.CACertPEM, nextProxy.CACertPEM) {
		changed = append(changed, "proxy_config.ca_cert_pem")
	}
	var oldOverrides, nextOverrides map[schemas.RequestType]string
	if old.CustomProviderConfig != nil {
		oldOverrides = old.CustomProviderConfig.RequestPathOverrides
	}
	if next.CustomProviderConfig != nil {
		nextOverrides = next.CustomProviderConfig.RequestPathOverrides
	}
	for requestType, override := range nextOverrides {
		if providerUtils.IsAbsoluteRequestURL(override) && override != oldOverrides[requestType] {
			changed = append(changed, "custom_provider_config.request_path_overrides."+string(requestType))
		}
	}
	slices.Sort(changed)
	return changed
}

// requireGenuineAuthForInterception rejects a provider create/update under the fail-open
// bypass that would let a third party read provider credentials in flight (see
// providerInterceptionChanges) - the same credential exposure a caller-chosen base_url
// gives, reached without touching base_url. On rejection this sends the response and
// returns true; callers should return immediately.
func requireGenuineAuthForInterception(ctx *fasthttp.RequestCtx, old, next configstore.ProviderConfig) bool {
	if !isAuthBypassed(ctx) {
		return false
	}
	changed := providerInterceptionChanges(old, next)
	if len(changed) == 0 {
		return false
	}
	SendError(ctx, fasthttp.StatusForbidden, fmt.Sprintf("Changing a provider's proxy, TLS trust or absolute request URL settings (%s) requires an authenticated admin session; dashboard auth is currently disabled or unconfigured. Enable dashboard authentication first.", strings.Join(changed, ", ")))
	return true
}

const providerDialTargetForbiddenMsg = "Setting a provider's base URL or allow_private_network requires an authenticated admin session; dashboard auth is currently disabled or unconfigured. Enable dashboard authentication first."

// providerDialTargetChanged reports whether next widens where the provider can dial compared
// to the stored config (nil on create): a new or different base URL, or allow_private_network
// turned on. The flag counts even with no base URL, because ConfigureDialer applies it to
// key-level URLs too (Ollama/SGL/VLLM), and it counts behind an unchanged base URL because
// the dialer enforces it at connect time, where DNS can move an allowed hostname to a private
// IP. Clearing the base URL or turning the flag off only narrows the target and passes.
func providerDialTargetChanged(old *schemas.NetworkConfig, next schemas.NetworkConfig) bool {
	var oldBaseURL string
	var oldAllowPrivate bool
	if old != nil {
		oldBaseURL, oldAllowPrivate = old.BaseURL, old.AllowPrivateNetwork
	}
	if next.AllowPrivateNetwork && !oldAllowPrivate {
		return true
	}
	return next.BaseURL != "" && next.BaseURL != oldBaseURL
}

// parseMetadataLabelFilters collects metadata_<key>=<value> query parameters, the same shape the logs
// endpoints accept. An invalid key, including the empty key of a bare metadata_=<value>, is a 400
// rather than a silently ignored filter, which would return everything. Whether an invalid key
// was seen is tracked separately from the key itself because the empty key is also invalid.
func parseMetadataLabelFilters(args *fasthttp.Args) (map[string]string, error) {
	var filters map[string]string
	var invalid string
	hasInvalid := false
	for key, value := range args.All() {
		metadataKey, ok := strings.CutPrefix(string(key), "metadata_")
		if !ok {
			continue
		}
		if !tables.IsValidMetadataKey(metadataKey) {
			if !hasInvalid {
				hasInvalid = true
				invalid = metadataKey
			}
			continue
		}
		if filters == nil {
			filters = make(map[string]string)
		}
		if _, dup := filters[metadataKey]; dup {
			// Every filter is ANDed, so a repeated key would otherwise silently keep only the last value.
			return nil, fmt.Errorf("duplicate metadata filter key %q: each metadata_<key> parameter may be given once", metadataKey)
		}
		filters[metadataKey] = string(value)
	}
	if hasInvalid {
		return nil, fmt.Errorf("invalid metadata filter key %q: keys must be 1-%d characters of letters, digits, '.', '_' or '-'", invalid, tables.MaxMetadataKeyLength)
	}
	return filters, nil
}

// parseTagsFilter reads the tags query parameter: a comma-separated list (repeating the parameter
// also works) of tags that must all be present. An empty entry (tags=, tags=, or a trailing comma)
// is a 400 like any other invalid tag; skipping it would turn tags= into no filter at all and
// return everything.
func parseTagsFilter(args *fasthttp.Args) ([]string, error) {
	var tags []string
	for _, raw := range args.PeekMulti("tags") {
		for tag := range strings.SplitSeq(string(raw), ",") {
			tag = strings.TrimSpace(tag)
			if !tables.IsValidTag(tag) {
				return nil, fmt.Errorf("invalid tags filter %q: tags must be 1-%d characters of letters, digits, '.', '_' or '-'", tag, tables.MaxTagLength)
			}
			tags = append(tags, tag)
		}
	}
	return tags, nil
}

// matchesLabelFilters reports whether an entity's metadata carries every metadataFilters entry
// with the same value and its tags include every tag in tagFilters.
func matchesLabelFilters(metadata map[string]string, tags []string, metadataFilters map[string]string, tagFilters []string) bool {
	for key, want := range metadataFilters {
		if got, ok := metadata[key]; !ok || got != want {
			return false
		}
	}
	return tables.HasAllTags(tags, tagFilters)
}
