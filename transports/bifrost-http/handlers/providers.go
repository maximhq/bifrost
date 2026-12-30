// Package handlers provides HTTP request handlers for the Bifrost HTTP transport.
// This file contains all provider management functionality including CRUD operations.
package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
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

// ProviderManager applies saved provider, key and model changes to the running server.
type ProviderManager interface {
	// ReloadProvider makes memory and the runtime follow a provider write the handler committed: the
	// provider is re-read with its keys, its instance is built from the record, and the catalog
	// follows, whether the write added the provider or edited it. A failed re-read is a
	// *lib.SavedNotAppliedError; an instance that cannot be built is a *lib.NotAppliedError, with the
	// write in memory and the instance built before, if any, still serving. Both are saved but not
	// applied (lib.IsSavedNotApplied).
	ReloadProvider(ctx context.Context, provider schemas.ModelProvider, opts ...livestore.RefreshOption) error
	// RemoveProvider makes memory and the runtime follow a provider delete the handler committed:
	// the provider is dropped without reading the database, with the records it owns, the records
	// that named it are re-read, and the runtime stops serving the provider. A failure means memory
	// did not follow the saved delete.
	RemoveProvider(ctx context.Context, provider schemas.ModelProvider) error
	GetModelsForProvider(provider schemas.ModelProvider) []string
	GetUnfilteredModelsForProvider(provider schemas.ModelProvider) []string
	// ReloadPricing re-reads the pricing rows into the model catalog after the handler wrote them.
	// A failure means memory did not follow the saved write.
	ReloadPricing(ctx context.Context) error
	// ReloadModelTags makes memory follow the model tags the handler wrote: every tagged model is
	// re-read into the live store, which the model listings read their tags from. A failure means
	// memory did not follow the saved write.
	ReloadModelTags(ctx context.Context) error
	// ReloadProviderKey makes memory and the runtime follow a key the handler added or updated: the
	// key is re-read and the provider's instance rebuilt, then the catalog follows. A failed re-read
	// is a *lib.SavedNotAppliedError and a failed rebuild a *lib.NotAppliedError, both saved but not
	// applied (lib.IsSavedNotApplied); any other error is the catalog's.
	ReloadProviderKey(ctx context.Context, provider schemas.ModelProvider, key schemas.Key, opts ...livestore.RefreshOption) error
	// RemoveProviderKey makes memory and the runtime follow a key delete the handler committed: the key is
	// dropped without reading the database, the live store re-reading the virtual keys that granted
	// it, the provider's instance is rebuilt and the catalog follows. A failed re-read is a
	// *lib.SavedNotAppliedError and a failed rebuild a *lib.NotAppliedError; the removal stands
	// either way.
	RemoveProviderKey(ctx context.Context, provider schemas.ModelProvider, keyID string) error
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
	configStore   configstore.ConfigStore
	config        *lib.Config
	client        *bifrost.Bifrost
	manager       ProviderManager
	providerLocks [providerLockStripes]sync.Mutex // serializes create/update/delete per provider name
}

// providerLockStripes bounds the per-name locks: names hash onto a fixed set of mutexes, so the
// memory is constant and nothing has to be freed when a provider goes away.
const providerLockStripes = 64

// lockProvider serializes create, update and delete for one provider name and returns the unlock,
// so a create's existence check, its write and the reload that builds the instance never interleave
// with another write of the same name on this node.
func (h *ProviderHandler) lockProvider(provider schemas.ModelProvider) func() {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(provider))
	mu := &h.providerLocks[hash.Sum32()%providerLockStripes]
	mu.Lock()
	return mu.Unlock
}

// NewProviderHandler creates a new provider handler instance. manager, config (with its live store)
// and client are required.
func NewProviderHandler(manager ProviderManager, config *lib.Config, client *bifrost.Bifrost) (*ProviderHandler, error) {
	if manager == nil {
		return nil, MissingDependency("provider", "manager")
	}
	if config == nil {
		return nil, MissingDependency("provider", "config")
	}
	if config.LiveStore == nil {
		return nil, MissingDependency("provider", "config.LiveStore")
	}
	if client == nil {
		return nil, MissingDependency("provider", "client")
	}
	return &ProviderHandler{
		configStore: config.ConfigStore,
		config:      config,
		client:      client,
		manager:     manager,
	}, nil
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
	NetworkConfig            ProviderNetworkConfigResponse    `json:"network_config"`                   // Network-related settings
	ConcurrencyAndBufferSize schemas.ConcurrencyAndBufferSize `json:"concurrency_and_buffer_size"`      // Concurrency settings
	ProxyConfig              *schemas.ProxyConfig             `json:"proxy_config"`                     // Proxy configuration
	SendBackRawRequest       bool                             `json:"send_back_raw_request"`            // Include raw request in BifrostResponse
	SendBackRawResponse      bool                             `json:"send_back_raw_response"`           // Include raw response in BifrostResponse
	StoreRawRequestResponse  bool                             `json:"store_raw_request_response"`       // Capture raw request/response for internal logging only
	IgnoreProviderCost       bool                             `json:"ignore_provider_cost"`             // Ignore provider-reported usage.cost and price from Bifrost's catalog
	RawRequestResponseMode   schemas.RawRequestResponseMode   `json:"raw_request_response_mode"`        // Which requests the raw toggles apply to: "all" or "errors_only"
	CustomProviderConfig     *schemas.CustomProviderConfig    `json:"custom_provider_config,omitempty"` // Custom provider configuration
	OpenAIConfig             *schemas.OpenAIConfig            `json:"openai_config,omitempty"`          // OpenAI-specific configuration
	SafeguardsClassifier     *schemas.SafeguardsClassifier    `json:"safeguards_classifier,omitempty"`
	PromptCache              *schemas.PromptCacheConfig       `json:"prompt_cache,omitempty"`         // Prompt-cache breakpoint injection
	InjectedTools            []schemas.InjectedTool           `json:"injected_tools,omitempty"`       // MCP tools injected and auto-executed server side
	Passthrough              *schemas.PassthroughPolicy       `json:"passthrough,omitempty"`          // Routes the HTTP passthrough endpoints may forward
	OnClientDisconnect       *schemas.ClientDisconnectPolicy  `json:"on_client_disconnect,omitempty"` // Whether upstream calls keep running after the client disconnects
	Metadata                 map[string]string                `json:"metadata,omitempty"`             // Operator-defined key/value metadata
	Tags                     []string                         `json:"tags,omitempty"`                 // Operator-defined tags
	ProviderStatus           ProviderStatus                   `json:"provider_status"`                // Health/initialization status of the provider
	Status                   string                           `json:"status,omitempty"`               // Operational status (e.g., list_models_failed)
	Description              string                           `json:"description,omitempty"`          // Error/status description
	ConfigHash               string                           `json:"config_hash,omitempty"`          // Hash of config.json version, used for change detection
}

// ProviderNetworkConfigResponse is a provider's network config as the API returns it: the
// stored shape, where extra_headers stays a string map, plus extra_headers_secret_vars, the
// same headers as SecretVar objects so clients can tell literals from env/vault references.
// The extra field exists only in responses; it is never stored or hashed.
type ProviderNetworkConfigResponse struct {
	schemas.NetworkConfig
}

// MarshalJSON emits the stored NetworkConfig JSON with extra_headers_secret_vars added.
func (r ProviderNetworkConfigResponse) MarshalJSON() ([]byte, error) {
	data, err := json.Marshal(r.NetworkConfig)
	if err != nil || len(r.ExtraHeaders) == 0 {
		return data, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	secretVars, err := json.Marshal(r.ExtraHeaders)
	if err != nil {
		return nil, err
	}
	fields["extra_headers_secret_vars"] = secretVars
	return json.Marshal(fields)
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
	IgnoreProviderCost       *bool                             `json:"ignore_provider_cost,omitempty"`
	RawRequestResponseMode   *schemas.RawRequestResponseMode   `json:"raw_request_response_mode,omitempty"`
	CustomProviderConfig     *schemas.CustomProviderConfig     `json:"custom_provider_config,omitempty"`
	OpenAIConfig             *schemas.OpenAIConfig             `json:"openai_config,omitempty"` // OpenAI-specific configuration
	SafeguardsClassifier     *schemas.SafeguardsClassifier     `json:"safeguards_classifier,omitempty"`
	PromptCache              *schemas.PromptCacheConfig        `json:"prompt_cache,omitempty"`         // Prompt-cache breakpoint injection
	InjectedTools            []schemas.InjectedTool            `json:"injected_tools,omitempty"`       // MCP tools injected and auto-executed server side
	Passthrough              *schemas.PassthroughPolicy        `json:"passthrough,omitempty"`          // Routes the HTTP passthrough endpoints may forward
	OnClientDisconnect       *schemas.ClientDisconnectPolicy   `json:"on_client_disconnect,omitempty"` // Whether upstream calls keep running after the client disconnects
	Metadata                 map[string]string                 `json:"metadata,omitempty"`             // Operator-defined key/value metadata
	Tags                     []string                          `json:"tags,omitempty"`                 // Operator-defined tags
}

type providerUpdatePayload struct {
	NetworkConfig            schemas.NetworkConfig            `json:"network_config"`
	ConcurrencyAndBufferSize schemas.ConcurrencyAndBufferSize `json:"concurrency_and_buffer_size"`
	ProxyConfig              *schemas.ProxyConfig             `json:"proxy_config,omitempty"`
	SendBackRawRequest       *bool                            `json:"send_back_raw_request,omitempty"`
	SendBackRawResponse      *bool                            `json:"send_back_raw_response,omitempty"`
	StoreRawRequestResponse  *bool                            `json:"store_raw_request_response,omitempty"`
	IgnoreProviderCost       *bool                            `json:"ignore_provider_cost,omitempty"`
	RawRequestResponseMode   *schemas.RawRequestResponseMode  `json:"raw_request_response_mode,omitempty"`
	CustomProviderConfig     *schemas.CustomProviderConfig    `json:"custom_provider_config,omitempty"`
	OpenAIConfig             *schemas.OpenAIConfig            `json:"openai_config,omitempty"` // OpenAI-specific configuration
	SafeguardsClassifier     *schemas.SafeguardsClassifier    `json:"safeguards_classifier,omitempty"`
	PromptCache              *schemas.PromptCacheConfig       `json:"prompt_cache,omitempty"`         // Prompt-cache breakpoint injection
	InjectedTools            []schemas.InjectedTool           `json:"injected_tools,omitempty"`       // MCP tools injected and auto-executed server side
	Passthrough              *schemas.PassthroughPolicy       `json:"passthrough,omitempty"`          // Routes the HTTP passthrough endpoints may forward
	OnClientDisconnect       *schemas.ClientDisconnectPolicy  `json:"on_client_disconnect,omitempty"` // Whether upstream calls keep running after the client disconnects
	Metadata                 map[string]string                `json:"metadata,omitempty"`             // Replaces the metadata as a whole when carried
	Tags                     []string                         `json:"tags,omitempty"`                 // Replaces the tags as a whole when carried
}

// rawRequestResponseModeOrDefault returns the mode, or "all" when unset.
func rawRequestResponseModeOrDefault(mode *schemas.RawRequestResponseMode) schemas.RawRequestResponseMode {
	if mode == nil || *mode == "" {
		return schemas.RawRequestResponseModeAll
	}
	return *mode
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
	if carried("safeguards_classifier") {
		config.SafeguardsClassifier = payload.SafeguardsClassifier
	}
	if carried("prompt_cache") {
		config.PromptCache = payload.PromptCache
	}
	if carried("injected_tools") {
		config.InjectedTools = payload.InjectedTools
	}
	if carried("passthrough") {
		config.Passthrough = payload.Passthrough
	}
	if carried("on_client_disconnect") {
		config.OnClientDisconnect = payload.OnClientDisconnect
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
	r.GET("/api/models/newest", lib.ChainMiddlewares(h.listNewestModels, middlewares...))
	r.PUT("/api/models/catalog", lib.ChainMiddlewares(h.upsertModelCatalogEntries, middlewares...))
	r.PUT("/api/models/tags", lib.ChainMiddlewares(h.setModelTags, middlewares...))
	r.GET("/api/models/datasheet", lib.ChainMiddlewares(h.listDatasheetEntries, middlewares...))
	r.GET("/api/models/datasheet/entry", lib.ChainMiddlewares(h.getDatasheetEntry, middlewares...))
	r.PUT("/api/models/datasheet/overrides", lib.ChainMiddlewares(h.saveDatasheetOverride, middlewares...))
	r.DELETE("/api/models/datasheet/overrides/{id}", lib.ChainMiddlewares(h.deleteDatasheetOverride, middlewares...))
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
	if h.configStore != nil {
		var err error
		providers, err = h.configStore.GetProvidersConfig(ctx)
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get providers: %v", err))
			return
		}
	} else {
		providers = make(map[schemas.ModelProvider]configstore.ProviderConfig)
		h.config.LiveStore.Collections.Providers.Range(func(p *registry.Provider) bool {
			providers[p.Name] = p.Config
			return true
		})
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
	if h.configStore != nil {
		config, err = h.configStore.GetProviderConfig(ctx, provider)
		if err != nil {
			if errors.Is(err, configstore.ErrNotFound) {
				SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider not found: %v", err))
				return
			}
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get provider config: %v", err))
			return
		}
	} else {
		stored, ok := h.config.LiveStore.Collections.Providers.Get(string(provider))
		if !ok {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider not found: %v", lib.ErrNotFound))
			return
		}
		copied := stored.Config
		config = &copied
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
// sendPayloadDecodeError rejects a provider write body the typed payload cannot decode.
// An injected_tools value of the wrong shape (the old object form, a non-array) is one
// such body, and its own message says what to fix instead of a generic one.
func sendPayloadDecodeError(ctx *fasthttp.RequestCtx) {
	if err := lib.ValidateInjectedToolsBody(ctx.PostBody()); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid injected tools config: %v", err))
		return
	}
	if err := lib.ValidatePassthroughBody(ctx.PostBody()); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid passthrough config: %v", err))
		return
	}
	SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
}

func (h *ProviderHandler) addProvider(ctx *fasthttp.RequestCtx) {
	var payload providerCreatePayload
	if err := sonic.Unmarshal(ctx.PostBody(), &payload); err != nil {
		sendPayloadDecodeError(ctx)
		return
	}
	// Validate provider
	if payload.Provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Missing provider")
		return
	}
	if payload.RawRequestResponseMode != nil && !payload.RawRequestResponseMode.IsValid() {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid raw_request_response_mode %q: must be \"all\" or \"errors_only\"", *payload.RawRequestResponseMode))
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
		// A new provider has no stored headers, so a masked value would be saved as-is
		if _, err := schemas.RestoreRedactedExtraHeaders(payload.NetworkConfig.ExtraHeaders, nil); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, err.Error())
			return
		}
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
	defer h.lockProvider(payload.Provider)() // covers the existence check through the reload
	// Check if provider already exists
	if _, exists := h.config.LiveStore.Collections.Providers.Get(string(payload.Provider)); exists {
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
		IgnoreProviderCost:       payload.IgnoreProviderCost != nil && *payload.IgnoreProviderCost,
		RawRequestResponseMode:   rawRequestResponseModeOrDefault(payload.RawRequestResponseMode),
		CustomProviderConfig:     payload.CustomProviderConfig,
		OpenAIConfig:             payload.OpenAIConfig,
		SafeguardsClassifier:     payload.SafeguardsClassifier,
		PromptCache:              payload.PromptCache,
		Metadata:                 payload.Metadata,
		Tags:                     payload.Tags,
		InjectedTools:            payload.InjectedTools,
		Passthrough:              payload.Passthrough,
		OnClientDisconnect:       payload.OnClientDisconnect,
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
	if !payload.SafeguardsClassifier.Valid() {
		SendError(ctx, fasthttp.StatusBadRequest, "classifier and reviewer each require a provider and model")
		return
	}
	if err := h.config.ValidateProviderSafeguardModels(payload.Provider, config.CustomProviderConfig, payload.SafeguardsClassifier); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if err := lib.ValidatePromptCache(config.PromptCache); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid prompt cache config: %v", err))
		return
	}
	if err := lib.ValidateInjectedToolsBody(ctx.PostBody()); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid injected tools config: %v", err))
		return
	}
	if err := lib.ValidateInjectedTools(config.InjectedTools, h.mcpClientExists); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid injected tools config: %v", err))
		return
	}
	if err := lib.ValidatePassthroughBody(ctx.PostBody()); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid passthrough config: %v", err))
		return
	}
	if err := config.Passthrough.Validate(); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid passthrough config: %v", err))
		return
	}
	if err := config.OnClientDisconnect.Validate(); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid on_client_disconnect config: %v", err))
		return
	}
	if err := lib.NormalizeProviderLabels(&config); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid provider labels: %v", err))
		return
	}
	// Add provider to store (env vars will be processed by store)
	if err := h.createProviderRow(ctx, payload.Provider, config); err != nil {
		logger.Warn("Failed to add provider %s: %v", payload.Provider, err)
		if errors.Is(err, lib.ErrAlreadyExists) {
			SendError(ctx, fasthttp.StatusConflict, err.Error())
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to add provider: %v", err))
		return
	}
	logger.Info("Provider %s added successfully", payload.Provider)
	rec := lib.RecordAuditChange(ctx, "provider.created", "provider", string(payload.Provider), string(payload.Provider), nil, auditProviderConfig(config.Redacted()))

	// The provider is saved whatever the reload returns, and nothing undoes the write: a re-read or
	// an instance build that fails is answered with SendReloadFailure.
	if err := h.reloadProviderAfterCreate(ctx, payload.Provider); err != nil {
		if lib.IsSavedNotApplied(err) {
			logger.Warn("Failed to reload provider %s after add: %v", payload.Provider, err)
			SendReloadFailure(ctx, "Provider created")
			return
		}
		logger.Warn("Provider %s added, but this node did not fully apply it: %v", payload.Provider, err)
	}
	// Get redacted config for response (in-memory store is now updated by updateKeyStatus)
	stored, ok := h.config.LiveStore.Collections.Providers.Get(string(payload.Provider))
	if !ok {
		logger.Warn("Failed to get redacted config for provider %s: %v", payload.Provider, lib.ErrNotFound)
		// Fall back to the saved config, redacted
		sanitized := config.Redacted()
		response := h.getProviderResponseFromConfig(payload.Provider, *sanitized, ProviderStatusActive)
		SendJSON(ctx, response)
		return
	}

	redactedConfig := stored.Config.Redacted()
	response := h.getProviderResponseFromConfig(payload.Provider, *redactedConfig, ProviderStatusActive)

	rec.SetAfter(auditProviderConfig(redactedConfig))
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
	defer h.lockProvider(provider)() // the upsert path below can create the provider

	payload := struct {
		Keys []schemas.Key `json:"keys"` // API keys for the provider
		providerUpdatePayload
	}{}

	if err := sonic.Unmarshal(ctx.PostBody(), &payload); err != nil {
		sendPayloadDecodeError(ctx)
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
	// the field silently would discard the caller's intent: the settings save
	// below never writes keys. Failing fast keeps the API contract honest.
	if len(payload.Keys) > 0 {
		SendError(
			ctx,
			fasthttp.StatusBadRequest,
			"keys are not accepted on this endpoint; use POST/PUT /api/providers/{provider}/keys[/{key_id}] to manage keys",
		)
		return
	}

	// The merge base for fields the body leaves alone and for redacted values it echoes back is the
	// provider as stored, read fresh, never the live record: nothing memory holds is written back.
	// A provider with no row starts from an empty base and is created below.
	if h.config.ConfigStore == nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to update provider: %v", lib.ErrNoConfigStore))
		return
	}
	oldConfigRaw := &configstore.ProviderConfig{}
	var oldRedactedConfig *configstore.ProviderConfig
	if stored, err := h.config.ConfigStore.GetProviderConfig(ctx, provider); err == nil {
		oldConfigRaw = stored // keys are managed by their own routes and never read or written here
		oldRedactedConfig = stored.Redacted()
	} else if !errors.Is(err, configstore.ErrNotFound) {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to read provider: %v", err))
		return
	}

	before := auditProviderConfig(oldRedactedConfig)
	if oldRedactedConfig == nil {
		oldRedactedConfig = &configstore.ProviderConfig{}
	}

	// Construct ProviderConfig from individual fields (keys are managed separately via /keys endpoints)
	config := configstore.ProviderConfig{
		NetworkConfig:            oldConfigRaw.NetworkConfig,
		ConcurrencyAndBufferSize: oldConfigRaw.ConcurrencyAndBufferSize,
		ProxyConfig:              oldConfigRaw.ProxyConfig,
		CustomProviderConfig:     oldConfigRaw.CustomProviderConfig,
		OpenAIConfig:             oldConfigRaw.OpenAIConfig,
		SafeguardsClassifier:     oldConfigRaw.SafeguardsClassifier,
		PromptCache:              oldConfigRaw.PromptCache,
		Metadata:                 oldConfigRaw.Metadata,
		Tags:                     oldConfigRaw.Tags,
		InjectedTools:            oldConfigRaw.InjectedTools,
		Passthrough:              oldConfigRaw.Passthrough,
		OnClientDisconnect:       oldConfigRaw.OnClientDisconnect,
		StoreRawRequestResponse:  oldConfigRaw.StoreRawRequestResponse,
		IgnoreProviderCost:       oldConfigRaw.IgnoreProviderCost,
		RawRequestResponseMode:   oldConfigRaw.RawRequestResponseMode,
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
	if !payload.SafeguardsClassifier.Valid() {
		SendError(ctx, fasthttp.StatusBadRequest, "classifier and reviewer each require a provider and model")
		return
	}
	if err := h.config.ValidateProviderSafeguardModels(provider, prospective.CustomProviderConfig, payload.SafeguardsClassifier); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if err := lib.ValidatePromptCache(payload.PromptCache); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid prompt cache config: %v", err))
		return
	}
	if err := lib.ValidateInjectedToolsBody(ctx.PostBody()); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid injected tools config: %v", err))
		return
	}
	if err := lib.ValidateInjectedTools(payload.InjectedTools, h.mcpClientExists); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid injected tools config: %v", err))
		return
	}
	if err := lib.ValidatePassthroughBody(ctx.PostBody()); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid passthrough config: %v", err))
		return
	}
	if err := payload.Passthrough.Validate(); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid passthrough config: %v", err))
		return
	}
	if err := payload.OnClientDisconnect.Validate(); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid on_client_disconnect config: %v", err))
		return
	}
	if payload.RawRequestResponseMode != nil && !payload.RawRequestResponseMode.IsValid() {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid raw_request_response_mode %q: must be \"all\" or \"errors_only\"", *payload.RawRequestResponseMode))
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
	// Merge network config - restore ca_cert_pem and extra header values if the redacted placeholders were sent back
	if oldConfigRaw.NetworkConfig != nil && oldRedactedConfig.NetworkConfig != nil && nc.CACertPEM != nil {
		if nc.CACertPEM.IsRedacted() && nc.CACertPEM.Equals(oldRedactedConfig.NetworkConfig.CACertPEM) {
			nc.CACertPEM = oldConfigRaw.NetworkConfig.CACertPEM
		}
	}
	var storedHeaders map[string]schemas.SecretVar
	if oldConfigRaw.NetworkConfig != nil {
		storedHeaders = oldConfigRaw.NetworkConfig.ExtraHeaders
	}
	restoredHeaders, err := schemas.RestoreRedactedExtraHeaders(nc.ExtraHeaders, storedHeaders)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	nc.ExtraHeaders = restoredHeaders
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
	if payload.IgnoreProviderCost != nil {
		config.IgnoreProviderCost = *payload.IgnoreProviderCost
	}
	if payload.RawRequestResponseMode != nil {
		config.RawRequestResponseMode = *payload.RawRequestResponseMode
	}

	// Add provider to store if it doesn't exist (upsert behavior)
	created := false
	if _, exists := h.config.LiveStore.Collections.Providers.Get(string(provider)); !exists {
		// Adding the provider to store
		if err := h.createProviderRow(ctx, provider, config); err != nil {
			// In an upsert flow, "already exists" is not fatal — the provider may have been
			// added concurrently or exist in the DB from a previous failed attempt.
			if !errors.Is(err, lib.ErrAlreadyExists) {
				logger.Warn("Failed to add provider %s: %v", provider, err)
				SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to add provider: %v", err))
				return
			}
			logger.Info("Provider %s already exists during upsert, proceeding with update", provider)
		} else {
			created = true
		}
	}

	// Update provider config in store (env vars will be processed by store)
	if err := h.updateProviderRow(ctx, provider, config); err != nil {
		logger.Warn("Failed to update provider %s: %v", provider, err)
		if created {
			// The add above committed this config, whatever the update did, so it is recorded and
			// memory follows it before the failed update is answered.
			lib.RecordAuditChange(ctx, "provider.created", "provider", string(provider), string(provider), nil, auditProviderConfig(config.Redacted()))
			if reloadErr := h.reloadProviderAfterCreate(ctx, provider); reloadErr != nil {
				logger.Warn("Failed to reload provider %s after its add: %v", provider, reloadErr)
			}
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to update provider: %v", err))
		return
	}
	// One event for the committed writes: an upsert that added the provider records its create.
	event, saved, eventBefore := "provider.updated", "Provider updated", before
	if created {
		event, saved, eventBefore = "provider.created", "Provider created", nil
	}
	rec := lib.RecordAuditChange(ctx, event, "provider", string(provider), string(provider), eventBefore, auditProviderConfig(config.Redacted()))
	// The reload re-reads the provider, rebuilds its instance and runs model discovery; for a
	// keyless provider discovery is skipped, but the reload still runs so memory, the instance and
	// cluster peers follow the change.
	if payload.CustomProviderConfig != nil && payload.CustomProviderConfig.IsKeyLess {
		ctxWithTimeout, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if reloadErr := h.manager.ReloadProvider(ctxWithTimeout, provider); reloadErr != nil {
			logger.Warn("ReloadProvider failed for keyless provider %s: %v", provider, reloadErr)
			if lib.IsSavedNotApplied(reloadErr) {
				SendReloadFailure(ctx, saved)
				return
			}
		}
	} else {
		err = h.attemptModelDiscovery(ctx, provider, payload.CustomProviderConfig)
		if err != nil {
			logger.Warn("Model discovery failed for provider %s: %v", provider, err)
			if lib.IsSavedNotApplied(err) {
				SendReloadFailure(ctx, saved)
				return
			}
		}
	}
	// Get redacted config for response (in-memory store is now updated by updateKeyStatus)
	stored, ok := h.config.LiveStore.Collections.Providers.Get(string(provider))
	if !ok {
		logger.Warn("Failed to get redacted config for provider %s: %v", provider, lib.ErrNotFound)
		// Fall back to the saved config, redacted
		sanitized := config.Redacted()
		response := h.getProviderResponseFromConfig(provider, *sanitized, ProviderStatusActive)
		SendJSON(ctx, response)
		return
	}

	redactedConfig := stored.Config.Redacted()
	response := h.getProviderResponseFromConfig(provider, *redactedConfig, ProviderStatusActive)

	rec.SetAfter(auditProviderConfig(redactedConfig))
	SendJSON(ctx, response)
}

// deleteProvider handles DELETE /api/providers/{provider} - Remove provider
func (h *ProviderHandler) deleteProvider(ctx *fasthttp.RequestCtx) {
	provider, err := getProviderFromCtx(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid provider: %v", err))
		return
	}
	defer h.lockProvider(provider)()

	var existing *configstore.ProviderConfig
	if stored, ok := h.config.LiveStore.Collections.Providers.Get(string(provider)); ok {
		existing = stored.Config.Redacted()
	}
	if h.config.ConfigStore == nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to delete provider: config store is not available")
		return
	}
	// The delete takes the provider's keys, its model configs and the virtual keys' provider configs
	// with it; the provider's removal drops the records it owns and those naming it, and re-reads the
	// virtual keys that held a provider config, through the live store's links.
	if err := h.config.ConfigStore.DeleteProvider(ctx, provider); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "Provider not found")
			return
		}
		logger.Warn("Failed to delete provider %s: %v", provider, err)
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to delete provider")
		return
	}
	lib.RecordAuditChange(ctx, "provider.deleted", "provider", string(provider), string(provider), auditProviderConfig(existing), nil)
	if err := h.manager.RemoveProvider(ctx, provider); err != nil {
		logger.Error("Provider %s deleted but memory did not follow: %v", provider, err)
		SendReloadFailure(ctx, "Provider deleted")
		return
	}

	response := ProviderResponse{
		Name: provider,
	}

	SendJSON(ctx, response)
}

// listKeys handles GET /api/keys - List all keys. With a config store the keys are read from the
// database in creation order, as listProviders reads providers, so the list shows what is saved;
// without one they come from memory.
func (h *ProviderHandler) listKeys(ctx *fasthttp.RequestCtx) {
	keysByProvider := make(map[schemas.ModelProvider][]schemas.Key)
	if h.configStore != nil {
		providers, err := h.configStore.GetProvidersConfig(ctx)
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get keys: %v", err))
			return
		}
		if keysByProvider, err = lib.StoredProviderKeys(ctx, h.configStore, providers); err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get keys: %v", err))
			return
		}
	} else {
		h.config.LiveStore.Collections.Providers.Range(func(p *registry.Provider) bool {
			var keys []schemas.Key
			if list, ok := h.config.LiveStore.Views.ProviderKeyLists.Get(string(p.Name)); ok {
				keys = *list
			}
			keysByProvider[p.Name] = keys
			return true
		})
	}
	SendJSON(ctx, redactedKeys(keysByProvider))
}

// mcpClientExists reports whether an MCP client with this name is configured.
func (h *ProviderHandler) mcpClientExists(name string) bool {
	_, ok := h.config.LiveStore.Collections.MCPClients.GetBy(registry.MCPClientByName, name)
	return ok
}

// redactedKeys lists every key of every provider as /api/keys reports it, providers by name and
// each one's keys in the order given, each redacted by configstore.RedactedKey as the providers
// API redacts it: identifiers readable, credentials masked. The keys themselves, which may be the
// live store's, are left untouched. Status and description are left out, as this list has always
// left them.
func redactedKeys(keysByProvider map[schemas.ModelProvider][]schemas.Key) []tables.TableKey {
	keys := make([]tables.TableKey, 0)
	for _, provider := range slices.Sorted(maps.Keys(keysByProvider)) {
		for _, key := range keysByProvider[provider] {
			redacted := configstore.RedactedKey(key)
			keys = append(keys, tables.TableKey{
				KeyID:                   redacted.ID,
				Name:                    redacted.Name,
				Value:                   redacted.Value,
				Models:                  redacted.Models,
				BlacklistedModels:       redacted.BlacklistedModels,
				Weight:                  bifrost.Ptr(redacted.Weight),
				Provider:                string(provider),
				ConfigHash:              redacted.ConfigHash,
				Enabled:                 redacted.Enabled,
				Aliases:                 redacted.Aliases,
				UseForBatchAPI:          redacted.UseForBatchAPI,
				UseAnthropicEndpoints:   redacted.UseAnthropicEndpoints,
				UseOpenAIEndpoints:      redacted.UseOpenAIEndpoints,
				DisableContentLogging:   redacted.DisableContentLogging,
				AzureKeyConfig:          redacted.AzureKeyConfig,
				VertexKeyConfig:         redacted.VertexKeyConfig,
				BedrockKeyConfig:        redacted.BedrockKeyConfig,
				BedrockMantleKeyConfig:  redacted.BedrockMantleKeyConfig,
				SageMakerKeyConfig:      redacted.SageMakerKeyConfig,
				VLLMKeyConfig:           redacted.VLLMKeyConfig,
				ReplicateKeyConfig:      redacted.ReplicateKeyConfig,
				OllamaKeyConfig:         redacted.OllamaKeyConfig,
				SGLKeyConfig:            redacted.SGLKeyConfig,
				DatabricksKeyConfig:     redacted.DatabricksKeyConfig,
				CloudflareKeyConfig:     redacted.CloudflareKeyConfig,
				CoreWeaveForgeKeyConfig: redacted.CoreWeaveForgeKeyConfig,
				AnthropicKeyConfig:      redacted.AnthropicKeyConfig,
				OAuthKeyConfig:          redacted.OAuthKeyConfig,
			})
		}
	}
	return keys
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
	ClassifierScoreSupported *bool           `json:"classifier_score_supported,omitempty"`
	Models                   []ModelResponse `json:"models"`
	Total                    int             `json:"total"`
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
	// IncludeAliases adds key alias names to an unfiltered listing; a filtered one already has them.
	IncludeAliases bool
	// HideDeprecated drops deprecated models from the listing entirely, total included.
	// Only the browse listing sets it, and only when nothing was searched for.
	HideDeprecated bool
	// IncludeDeprecated is the caller's explicit opt-out of HideDeprecated.
	IncludeDeprecated bool
	// Decisions keeps only models that serve decisions natively, by the same
	// capability rule the provider applies at request time.
	Decisions       bool
	ClassifierText  bool
	ClassifierScore bool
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
//   - unfiltered: If true, list the provider's whole catalog: bypass provider-level model pool
//     restrictions, and do not narrow to what the caller's virtual key or access allows.
//   - include_aliases: If true with unfiltered, also list the alias names on the provider's keys.
//   - limit: Maximum number of results to return (default: 5)
//   - offset: Number of results to skip (for pagination)
//   - include_deprecated: If true, list deprecated models even when nothing is searched for.
//     Without it, deprecated models appear only in a search (`query`), sorted below live ones.
//   - decisions: If true, list only models that serve decisions natively: every model of a
//     Typesafe-based provider, Typesafe models on OpenRouter, and models the datasheet (or
//     built-in default) marks as decision models, such as OpenAI's gpt-6-luna.
//
// Request headers:
//   - x-bf-vk / Authorization: Bearer / x-api-key / x-goog-api-key: Virtual key (sk-bf-…) to scope
//     results to providers and models allowed by that virtual key.
func (h *ProviderHandler) listModels(ctx *fasthttp.RequestCtx) {
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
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
	allModels, total, err := h.listManagementModels(ctx, query)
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

	// A typed deployment need not appear in the provider listing. Check the exact
	// name with the same capability rule used when the gateway selects a classifier.
	if query.ClassifierScore && query.Provider != "" && query.Query != "" && !query.HasVKFilter {
		response.ClassifierScoreSupported = schemas.Ptr(h.config.SupportsClassifierScore(query.Provider, query.Query))
	}

	SendJSON(ctx, response)
}

// listModelDetails handles GET /api/models/details - List models with capability metadata.
// Query parameters:
//   - query: Filter models by name (case-insensitive partial match)
//   - provider: Filter by specific provider name
//   - keys: Comma-separated list of key IDs to filter models accessible by those keys
//   - unfiltered: If true, list the provider's whole catalog: bypass provider-level model pool
//     restrictions, and do not narrow to what the caller's virtual key or access allows.
//   - include_aliases: If true with unfiltered, also list the alias names on the provider's keys.
//   - limit: Maximum number of results to return (default: 20)
//   - offset: Number of results to skip (for pagination)
//
// Request headers:
//   - x-bf-vk / Authorization: Bearer / x-api-key / x-goog-api-key: Virtual key (sk-bf-…) to scope
//     results to providers and models allowed by that virtual key.
func (h *ProviderHandler) listModelDetails(ctx *fasthttp.RequestCtx) {
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	query, ok := h.parseModelListQuery(ctx, bifrostCtx, 20)
	if !ok {
		return
	}

	modelCatalog := h.config.ModelCatalog
	if modelCatalog == nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "model catalog not available")
		return
	}

	allModels, total, err := h.listManagementModels(ctx, query)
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

func (h *ProviderHandler) supportsDecisions(provider schemas.ModelProvider, model string) bool {
	return h.config.SupportsDecisions(provider, model)
}

// isModelDeprecated reports whether the catalog marks the model as deprecated.
func (h *ProviderHandler) isModelDeprecated(model string, provider schemas.ModelProvider) bool {
	modelCatalog := h.config.ModelCatalog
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
	query.IncludeAliases = string(queryArgs.Peek("include_aliases")) == "true"
	query.IncludeDeprecated = string(queryArgs.Peek("include_deprecated")) == "true"
	query.ClassifierScore = string(queryArgs.Peek("classifier_score")) == "true"
	query.ClassifierText = string(queryArgs.Peek("classifier_text")) == "true"
	query.Decisions = string(queryArgs.Peek("decisions")) == "true"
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

	// An unfiltered listing is the provider's whole catalog, which is what the pickers that configure
	// the gateway ask for (a key's allowed models, deployments), so it is not narrowed to what the
	// caller may reach. Every caller that reaches this route can already read every provider and key
	// through the provider routes, so narrowing here hid models from whoever was configuring them
	// without protecting anything.
	if query.Unfiltered {
		return query, true
	}

	// Resolve what a key-authenticated caller may reach, and filter the listing to it. This
	// route runs outside the request pipeline, so it asks governance directly rather than
	// waiting for a hook to.
	//
	// Nothing resolved leaves the listing unfiltered: an unknown key, or a deployment with no
	// governance at all, has nothing to narrow the listing by. So does a request nothing settled
	// who it is; it is refused where it matters, and a listing is not that.
	if access, err := h.manager.ResolveAccess(bifrostCtx); err == nil && access != nil {
		query.HasVKFilter = true
		query.Access = access
	}

	return query, true
}

// listManagementModels lists models across one or all providers and applies the top-level limit.
// It fails when a provider's keys cannot be read for the key filter.
func (h *ProviderHandler) listManagementModels(ctx context.Context, query modelListQuery) ([]listedModel, int, error) {
	providers := []schemas.ModelProvider{}
	if query.Provider != "" {
		providers = append(providers, query.Provider)
	} else {
		h.config.LiveStore.Collections.Providers.Range(func(p *registry.Provider) bool {
			providers = append(providers, p.Name)
			return true
		})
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
		listed, err := h.listManagementModelsForProvider(ctx, provider, query)
		if err != nil {
			return nil, 0, err
		}
		models = append(models, listed...)
	}

	if query.ClassifierScore {
		models = slices.DeleteFunc(models, func(m listedModel) bool { return !h.config.SupportsClassifierScore(m.Provider, m.Name) })
	} else if query.ClassifierText {
		models = slices.DeleteFunc(models, func(m listedModel) bool { return !h.config.SupportsClassifierText(m.Provider, m.Name) })
	} else if query.Decisions {
		models = slices.DeleteFunc(models, func(m listedModel) bool { return !h.supportsDecisions(m.Provider, m.Name) })
	}

	for i := range models {
		models[i].IsDeprecated = h.isModelDeprecated(models[i].Name, models[i].Provider)
	}
	// Filtered before the deprecation handling and pagination below, so total and the
	// offset/limit window count only matching models. The check reads the stored record in
	// place; tags are copied onto the returned page only, after pagination.
	if len(query.Tags) > 0 {
		models = slices.DeleteFunc(models, func(m listedModel) bool {
			return !h.config.ModelCatalog.ModelHasAllTags(m.Provider, m.Name, query.Tags)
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
		models[i].Tags = h.config.ModelCatalog.GetModelTags(models[i].Provider, models[i].Name)
	}

	return models, total, nil
}

// listManagementModelsForProvider applies provider-level model selection and key filtering. The key
// filter reads the provider's keys as the keys API does (providerKeys), and an error reading them
// is returned.
func (h *ProviderHandler) listManagementModelsForProvider(
	ctx context.Context,
	provider schemas.ModelProvider,
	query modelListQuery,
) ([]listedModel, error) {
	models := h.manager.GetModelsForProvider(provider)
	if query.Unfiltered {
		models = h.manager.GetUnfilteredModelsForProvider(provider)
		if catalog := h.config.ModelCatalog; query.IncludeAliases && catalog != nil {
			// slices.Concat copies: the listing may share the catalog's memory.
			models = slices.Concat(models, catalog.AliasNamesForProvider(provider))
			slices.Sort(models)
			models = slices.Compact(models)
		}
	}

	// Keep only the models the caller may use on this provider. A model granted only through
	// something composed onto the request is kept; one the composition removed is dropped.
	if query.HasVKFilter {
		models = slices.DeleteFunc(models, func(m string) bool {
			return !query.Access.IsModelAllowed(string(provider), m)
		})
	}

	if len(query.KeyIDs) == 0 || query.Unfiltered {
		return buildListedModels(provider, models, nil, query.Query), nil
	}

	keys, err := h.providerKeys(ctx, provider) // read only: may be the live store's
	if errors.Is(err, lib.ErrNotFound) {
		logger.Warn("Failed to get config for provider %s: %v", provider, err)
		return buildListedModels(provider, models, nil, query.Query), nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get keys of provider %s: %w", provider, err)
	}

	validKeyIDs := getValidKeyIDsForProvider(keys, query.KeyIDs)
	if len(validKeyIDs) == 0 {
		return buildListedModels(provider, models, nil, query.Query), nil
	}

	filteredModels, accessByModel := filterModelsByKeysWithAccessMap(
		keys,
		provider,
		h.config.ModelCatalog,
		models,
		validKeyIDs,
	)

	return buildListedModels(provider, filteredModels, accessByModel, query.Query), nil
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

	if h.configStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "database store not available")
		return
	}

	// Prefer catalog-aware resolution so provider-qualified IDs from
	// /v1/models ("openai/gpt-5.5", "openrouter/openai/gpt-5.5") and bare
	// aliases resolve to the datasheet's stored key instead of 404ing on an
	// exact-match miss.
	var params *tables.TableModelParameters
	var err error
	if h.config.ModelCatalog != nil {
		params, err = h.config.ModelCatalog.ResolveModelParameters(ctx, modelParam)
	} else {
		params, err = h.configStore.GetModelParametersByModel(ctx, modelParam)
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

// getValidKeyIDsForProvider keeps only the key IDs that name one of a provider's enabled keys,
// deduplicated.
func getValidKeyIDsForProvider(keys []schemas.Key, keyIDs []string) []string {
	if len(keyIDs) == 0 {
		return nil
	}

	existing := make(map[string]bool, len(keys))
	for _, key := range keys {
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
func filterModelsByKeysWithAccessMap(keys []schemas.Key, provider schemas.ModelProvider, modelCatalog *modelcatalog.ModelCatalog, models []string, keyIDs []string) ([]string, map[string][]string) {
	keysByID := make(map[string]schemas.Key, len(keys))
	for _, key := range keys {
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
			if provider == schemas.VLLM && !matched.key.SupportsVLLMModel(model) {
				continue
			}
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

	modelCatalog := h.config.ModelCatalog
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

	return h.manager.ReloadProvider(ctxWithTimeout, provider)
}

// attemptModelDiscovery performs model discovery with timeout after an update.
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

	return h.manager.ReloadProvider(ctxWithTimeout, provider)
}

// createProviderRow writes a new provider's settings row to the config store. It writes no keys: a
// provider starts with none, and the key routes add them. A provider memory already holds, or whose
// row the store already has, is lib.ErrAlreadyExists and writes nothing; memory is left to the
// manager either way.
func (h *ProviderHandler) createProviderRow(ctx context.Context, provider schemas.ModelProvider, config configstore.ProviderConfig) error {
	if h.config.IsProviderConfigured(provider) {
		return fmt.Errorf("provider %s: %w", provider, lib.ErrAlreadyExists)
	}
	if err := lib.ValidateCustomProvider(config, provider); err != nil {
		return err
	}
	if h.config.ConfigStore == nil {
		return lib.ErrNoConfigStore
	}
	if err := h.config.ConfigStore.AddProvider(ctx, provider, config); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			return lib.ErrNotFound
		}
		if errors.Is(err, configstore.ErrAlreadyExists) {
			return fmt.Errorf("provider/provider key name %s: %w", provider, lib.ErrAlreadyExists)
		}
		return fmt.Errorf("failed to update provider config in store: %w", err)
	}
	return nil
}

// updateProviderRow writes a provider's settings to the config store. Only settings are written:
// the key rows, the config hash (the config.json hash a restart compares, which keeps an
// operator's edits from being overwritten by the file) and the status stay as stored, so a
// settings save never brings back a deleted key or drops an added one, wherever that key write
// ran. A row that is gone is lib.ErrNotFound.
func (h *ProviderHandler) updateProviderRow(ctx context.Context, provider schemas.ModelProvider, config configstore.ProviderConfig) error {
	if h.config.ConfigStore == nil {
		return lib.ErrNoConfigStore
	}
	if err := h.config.ConfigStore.UpdateProvider(ctx, provider, config); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			return lib.ErrNotFound
		}
		return fmt.Errorf("failed to update provider config in store: %w", err)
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
		NetworkConfig:            ProviderNetworkConfigResponse{NetworkConfig: *config.NetworkConfig},
		ConcurrencyAndBufferSize: *config.ConcurrencyAndBufferSize,
		ProxyConfig:              config.ProxyConfig,
		SendBackRawRequest:       config.SendBackRawRequest,
		SendBackRawResponse:      config.SendBackRawResponse,
		StoreRawRequestResponse:  config.StoreRawRequestResponse,
		IgnoreProviderCost:       config.IgnoreProviderCost,
		RawRequestResponseMode:   rawRequestResponseModeOrDefault(&config.RawRequestResponseMode),
		CustomProviderConfig:     config.CustomProviderConfig,
		OpenAIConfig:             config.OpenAIConfig,
		SafeguardsClassifier:     config.SafeguardsClassifier,
		PromptCache:              config.PromptCache,
		Metadata:                 config.Metadata,
		Tags:                     config.Tags,
		InjectedTools:            config.InjectedTools,
		Passthrough:              config.Passthrough,
		OnClientDisconnect:       config.OnClientDisconnect,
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

	if err := h.writeModelPricingAttributes(ctx, payload); err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to upsert catalog entries: %v", err))
		return
	}
	lib.RecordAuditChange(ctx, "model_catalog.updated", "model_catalog", "model_catalog", "Model catalog", nil, map[string]any{"count": len(payload), "entries": payload})
	if err := h.manager.ReloadPricing(ctx); err != nil {
		logger.Error("failed to reload pricing after the model catalog update: %v", err)
		SendReloadFailure(ctx, "Model catalog updated")
		return
	}
	ctx.SetStatusCode(fasthttp.StatusNoContent)
}

// writeModelPricingAttributes writes the additional_attributes JSON of every entry onto the
// pricing row keyed by its (model, provider), in one transaction: a missing pricing row rolls back
// the whole batch. It refuses before writing when there is no model catalog to serve the rows or
// no config store to hold them.
func (h *ProviderHandler) writeModelPricingAttributes(ctx context.Context, entries []ModelPricingAttributesEntry) error {
	if h.config.ModelCatalog == nil {
		return fmt.Errorf("model catalog not initialized")
	}
	if h.configStore == nil {
		return fmt.Errorf("model catalog requires a config store")
	}
	return h.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		var missing []string
		for _, e := range entries {
			rows, err := h.configStore.UpsertModelPricingAttributes(ctx, e.Model, e.Provider, e.AdditionalAttributes, tx)
			if err != nil {
				return err
			}
			if rows == 0 {
				missing = append(missing, fmt.Sprintf("%s/%s", e.Provider, e.Model))
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("no pricing row for one or more (model, provider) entries: %s", strings.Join(missing, ", "))
		}
		return nil
	})
}

// setModelTags handles PUT /api/models/tags - replaces the tags of each listed model. The
// provider must be configured; the model name is not checked against the catalog, so models
// outside the pricing datasheet (fine-tunes, custom deployments) can be tagged too. The whole
// batch is validated before anything is written, and written in one transaction. Once the
// transaction has committed the write has taken effect, so a failed memory reload is answered
// as saved but not applied (SendReloadFailure), never as a failed write.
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
	if h.configStore == nil {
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
			if _, ok := h.config.LiveStore.Collections.Providers.Get(payload[i].Provider); !ok {
				SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("provider %s not found", payload[i].Provider))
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
	if err := h.writeModelTags(ctx, payload); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("failed to set model tags: %v", err))
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to set model tags: %v", err))
		return
	}
	lib.RecordAuditChange(ctx, "model_tags.updated", "model_tags", "model_tags", "Model tags", nil, map[string]any{"count": len(payload), "entries": payload})
	if err := h.manager.ReloadModelTags(ctx); err != nil {
		logger.Error("failed to reload model tags after the update: %v", err)
		SendReloadFailure(ctx, "Model tags updated")
		return
	}
	ctx.SetStatusCode(fasthttp.StatusNoContent)
}

// writeModelTags replaces the tags of every entry in one transaction, so an unknown provider rolls
// back the whole batch.
func (h *ProviderHandler) writeModelTags(ctx context.Context, entries []ModelTagsEntry) error {
	return h.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		for _, e := range entries {
			if err := h.configStore.SetModelTags(ctx, e.Provider, e.Model, e.Tags, tx); err != nil {
				return fmt.Errorf("%s/%s: %w", e.Provider, e.Model, err)
			}
		}
		return nil
	})
}

// ListDatasheetEntriesResponse is the response for GET /api/models/datasheet.
type ListDatasheetEntriesResponse struct {
	Entries    []modelcatalog.DatasheetEntry `json:"entries"`
	Count      int                           `json:"count"`
	TotalCount int                           `json:"total_count"`
	Limit      int                           `json:"limit"`
	Offset     int                           `json:"offset"`
}

// SaveDatasheetOverrideRequest is the body of PUT /api/models/datasheet/overrides.
// The (provider, model, mode) target identifies the override; saving it again
// replaces both patches.
type SaveDatasheetOverrideRequest struct {
	Provider     string          `json:"provider"`
	Model        string          `json:"model"`
	Mode         string          `json:"mode"`
	IsCustom     bool            `json:"is_custom"`
	PricingPatch json.RawMessage `json:"pricing_patch,omitempty"`
	ParamsPatch  json.RawMessage `json:"params_patch,omitempty"`
}

const (
	datasheetDefaultLimit = 50
	datasheetMaxLimit     = 500
)

// listDatasheetEntries handles GET /api/models/datasheet: the datasheet as
// the editor shows it, one row per (provider, model, mode) with upstream and
// effective values. Query: query, provider, overridden_only, limit, offset.
func (h *ProviderHandler) listDatasheetEntries(ctx *fasthttp.RequestCtx) {
	limit := datasheetDefaultLimit
	if n, err := ctx.QueryArgs().GetUint("limit"); err == nil && n > 0 {
		limit = min(n, datasheetMaxLimit)
	}
	offset := 0
	if n, err := ctx.QueryArgs().GetUint("offset"); err == nil {
		offset = n
	}
	catalog := h.config.ModelCatalog
	if catalog == nil {
		SendJSON(ctx, ListDatasheetEntriesResponse{Entries: []modelcatalog.DatasheetEntry{}, Limit: limit, Offset: offset})
		return
	}
	entries, total := catalog.ListDatasheetEntries(modelcatalog.DatasheetEntryQuery{
		Search:         string(ctx.QueryArgs().Peek("query")),
		Provider:       string(ctx.QueryArgs().Peek("provider")),
		OverriddenOnly: ctx.QueryArgs().GetBool("overridden_only"),
		Limit:          limit,
		Offset:         offset,
	})
	if entries == nil {
		entries = []modelcatalog.DatasheetEntry{}
	}
	SendJSON(ctx, ListDatasheetEntriesResponse{Entries: entries, Count: len(entries), TotalCount: total, Limit: limit, Offset: offset})
}

// getDatasheetEntry handles GET /api/models/datasheet/entry?provider=&model=&mode=:
// one entry including its model-parameters blob before and after overrides.
func (h *ProviderHandler) getDatasheetEntry(ctx *fasthttp.RequestCtx) {
	provider := strings.TrimSpace(string(ctx.QueryArgs().Peek("provider")))
	model := strings.TrimSpace(string(ctx.QueryArgs().Peek("model")))
	mode := strings.TrimSpace(string(ctx.QueryArgs().Peek("mode")))
	if provider == "" || model == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider and model query parameters are required")
		return
	}
	catalog := h.config.ModelCatalog
	if catalog == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "model catalog not available")
		return
	}
	entry, err := catalog.GetDatasheetEntry(ctx, provider, model, mode)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to read datasheet entry: %v", err))
		return
	}
	if entry == nil {
		SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("no datasheet entry for %s/%s (%s)", provider, model, mode))
		return
	}
	SendJSON(ctx, entry)
}

// saveDatasheetOverride handles PUT /api/models/datasheet/overrides. A body
// with no patches on a non-custom target removes that target's override, which
// is how resetting the last edited field restores the upstream entry.
func (h *ProviderHandler) saveDatasheetOverride(ctx *fasthttp.RequestCtx) {
	// Unknown fields are rejected: a misspelled patch name would otherwise read
	// as "no patches" and reset the target below.
	var req SaveDatasheetOverrideRequest
	dec := json.NewDecoder(bytes.NewReader(ctx.PostBody()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid request payload: %v", err))
		return
	}
	catalog := h.config.ModelCatalog
	if catalog == nil || h.configStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "datasheet overrides require a config store")
		return
	}
	row := &tables.TableDatasheetOverride{
		Provider:     strings.TrimSpace(req.Provider),
		Model:        strings.TrimSpace(req.Model),
		Mode:         strings.TrimSpace(req.Mode),
		IsCustom:     req.IsCustom,
		PricingPatch: req.PricingPatch,
		ParamsPatch:  req.ParamsPatch,
	}
	// The stored override for the target, not memory's, decides a reset and gives the audit's
	// before; the save takes its spelling and config hash from the store in its own transaction.
	existing, err := h.configStore.GetDatasheetOverrideByTarget(ctx, row.Provider, row.Model, row.Mode)
	if err != nil && !errors.Is(err, configstore.ErrNotFound) {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to read datasheet override: %v", err))
		return
	}
	if !row.IsCustom && isEmptyJSONPatch(row.PricingPatch) && isEmptyJSONPatch(row.ParamsPatch) && existing != nil {
		if err := catalog.DeleteDatasheetOverride(ctx, existing.ID); err != nil && !errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to remove datasheet override: %v", err))
			return
		}
		lib.RecordAuditChange(ctx, "datasheet_override.deleted", "datasheet_override", existing.ID, existing.Provider+"/"+existing.Model, existing, nil)
		SendJSON(ctx, map[string]any{"message": "Datasheet override removed", "override": nil})
		return
	}
	if err := modelcatalog.ValidateDatasheetOverride(row); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if err := catalog.SaveDatasheetOverride(ctx, row); err != nil {
		if errors.Is(err, configstore.ErrDatasheetPricingClaimTaken) {
			SendError(ctx, fasthttp.StatusConflict, err.Error())
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to save datasheet override: %v", err))
		return
	}
	action := "datasheet_override.created"
	var before any
	if existing != nil {
		action = "datasheet_override.updated"
		before = existing
	}
	lib.RecordAuditChange(ctx, action, "datasheet_override", row.ID, row.Provider+"/"+row.Model, before, row)
	SendJSON(ctx, map[string]any{"message": "Datasheet override saved", "override": row})
}

// deleteDatasheetOverride handles DELETE /api/models/datasheet/overrides/{id},
// restoring the upstream values the override replaced.
func (h *ProviderHandler) deleteDatasheetOverride(ctx *fasthttp.RequestCtx) {
	id, _ := ctx.UserValue("id").(string)
	catalog := h.config.ModelCatalog
	if catalog == nil || h.configStore == nil {
		SendError(ctx, fasthttp.StatusServiceUnavailable, "datasheet overrides require a config store")
		return
	}
	existing, _ := h.configStore.GetDatasheetOverrideByID(ctx, id)
	if err := catalog.DeleteDatasheetOverride(ctx, id); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "Datasheet override not found")
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("failed to delete datasheet override: %v", err))
		return
	}
	targetName := id
	var before any
	if existing != nil {
		targetName = existing.Provider + "/" + existing.Model
		before = existing
	}
	lib.RecordAuditChange(ctx, "datasheet_override.deleted", "datasheet_override", id, targetName, before, nil)
	SendJSON(ctx, map[string]any{"message": "Datasheet override deleted"})
}

// isEmptyJSONPatch reports whether raw is absent, null or an empty object,
// however it is spaced.
func isEmptyJSONPatch(raw json.RawMessage) bool {
	if len(bytes.TrimSpace(raw)) == 0 {
		return true
	}
	var patch map[string]any
	return sonic.Unmarshal(raw, &patch) == nil && len(patch) == 0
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
