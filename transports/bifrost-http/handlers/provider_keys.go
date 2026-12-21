package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/utils/tokencache"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

// ListProviderKeysResponse represents the response for listing keys for a provider.
type ListProviderKeysResponse struct {
	Keys  []schemas.Key `json:"keys"`
	Total int           `json:"total"`
}

func (h *ProviderHandler) listProviderKeys(ctx *fasthttp.RequestCtx) {
	provider, err := getProviderFromCtx(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid provider: %v", err))
		return
	}

	stored, err := h.providerKeys(ctx, provider)
	if err != nil {
		if errors.Is(err, lib.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider not found: %v", err))
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get provider keys: %v", err))
		return
	}
	keys := append([]schemas.Key(nil), configstore.RedactedKeys(stored)...)

	SendJSON(ctx, ListProviderKeysResponse{Keys: keys, Total: len(keys)})
}

func (h *ProviderHandler) getProviderKey(ctx *fasthttp.RequestCtx) {
	provider, err := getProviderFromCtx(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid provider: %v", err))
		return
	}

	keyID, err := getKeyIDFromCtx(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	key, err := h.redactedKeyOf(ctx, provider, keyID)
	if err != nil {
		if errors.Is(err, lib.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider key not found: %v", err))
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get provider key: %v", err))
		return
	}

	SendJSON(ctx, key)
}

func (h *ProviderHandler) createProviderKey(ctx *fasthttp.RequestCtx) {
	provider, err := getProviderFromCtx(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid provider: %v", err))
		return
	}

	var key schemas.Key
	if err := sonic.Unmarshal(ctx.PostBody(), &key); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}
	if err := rejectUnknownOAuthKeyConfigFields(ctx.PostBody()); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if err := rejectUnknownAnthropicKeyConfigFields(ctx.PostBody()); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	stored, ok := h.config.LiveStore.Collections.Providers.Get(string(provider))
	if !ok {
		SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider not found: %v", lib.ErrNotFound))
		return
	}
	providerConfig := stored.Config

	if providerConfig.CustomProviderConfig != nil && providerConfig.CustomProviderConfig.IsKeyLess {
		SendError(ctx, fasthttp.StatusBadRequest, "Cannot add keys to a keyless provider")
		return
	}

	baseProvider := provider
	if providerConfig.CustomProviderConfig != nil && providerConfig.CustomProviderConfig.BaseProviderType != "" {
		baseProvider = providerConfig.CustomProviderConfig.BaseProviderType
	}

	if requireGenuineAuthForEndpointChange(ctx, nil, key) {
		return
	}

	if !bifrost.CanProviderKeyValueBeEmpty(baseProvider) && key.Value.GetValue() == "" && key.OAuthKeyConfig == nil && !key.AnthropicKeyConfig.HasWorkloadIdentity() {
		SendError(ctx, fasthttp.StatusBadRequest, "Key value must not be empty")
		return
	}

	if err := validateProviderKeyURL(baseProvider, key); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	if err := validateProviderKeyServerURLs(key); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid key URL: %v", err))
		return
	}

	if err := validateVertexKeyAuth(baseProvider, key); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	if err := key.Models.Validate(); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid models: %v", err))
		return
	}
	if err := key.BlacklistedModels.Validate(); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid blacklisted_models: %v", err))
		return
	}

	if err := key.Aliases.Validate(baseProvider); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid aliases: %v", err))
		return
	}

	if err := validateWeight(key.Weight); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid weight: %v", err))
		return
	}
	if err := schemas.ValidateKeyServiceTier(baseProvider, key.ServiceTier); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid service_tier: %v", err))
		return
	}

	if key.ID == "" {
		key.ID = uuid.NewString()
	}
	if key.Enabled == nil {
		key.Enabled = bifrost.Ptr(true)
	}

	if err := h.writeProviderKey(ctx, provider, key, true); err != nil {
		logger.Warn("Failed to create key for provider %s: %v", provider, err)
		if errors.Is(err, lib.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider not found: %v", err))
			return
		}
		if errors.Is(err, lib.ErrAlreadyExists) {
			SendError(ctx, fasthttp.StatusConflict, "API key names must be unique across providers. Choose a different name")
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to create provider key: %v", err))
		return
	}
	written := configstore.RedactedKey(key)
	rec := lib.RecordAuditChange(ctx, "provider_key.created", "provider_key", written.ID, written.Name, nil, written)

	if err := h.manager.ReloadProviderKey(ctx, provider, key); err != nil {
		if lib.IsSavedNotApplied(err) {
			logger.Warn("Failed to create key for provider %s: %v", provider, err)
			SendReloadFailure(ctx, "Provider key created")
			return
		}
		logger.Warn("Catalog refresh failed for provider %s after key create: %v", provider, err)
	}

	redactedKey, err := h.readBackKey(ctx, provider, key.ID)
	if err != nil {
		logger.Error("failed to read back created provider key %s: %v", key.ID, err)
		sendReadBackFailure(ctx, err, "Provider key created", func(error) { sendProviderKeyNotFound(ctx) })
		return
	}

	rec.SetAfter(redactedKey)
	SendJSON(ctx, redactedKey)
}

func (h *ProviderHandler) updateProviderKey(ctx *fasthttp.RequestCtx) {
	provider, err := getProviderFromCtx(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid provider: %v", err))
		return
	}

	keyID, err := getKeyIDFromCtx(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	stored, ok := h.config.LiveStore.Collections.Providers.Get(string(provider))
	if !ok {
		SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider not found: %v", lib.ErrNotFound))
		return
	}
	providerConfig := stored.Config

	if providerConfig.CustomProviderConfig != nil && providerConfig.CustomProviderConfig.IsKeyLess {
		SendError(ctx, fasthttp.StatusBadRequest, "Cannot update keys on a keyless provider")
		return
	}

	// The merge base is the key as stored, not the live record: fields the body leaves out and
	// redacted values it echoes back are filled from the database, so nothing memory holds is
	// written back to it.
	if h.config.ConfigStore == nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to update provider key: %v", lib.ErrNoConfigStore))
		return
	}
	defer h.lockProvider(provider)()
	storedKey, err := h.config.ConfigStore.GetProviderKey(ctx, provider, keyID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider key not found: %v", lib.ErrNotFound))
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to read provider key: %v", err))
		return
	}
	storedSchemaKey := configstore.SchemaKeyFromTableKey(*storedKey)
	oldRawKey := &storedSchemaKey
	before := lib.AuditSnapshot(configstore.RedactedKey(*oldRawKey))

	if err := rejectUnknownOAuthKeyConfigFields(ctx.PostBody()); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if err := rejectUnknownAnthropicKeyConfigFields(ctx.PostBody()); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	updateKey, err := decodeKeyUpdate(ctx.PostBody(), *oldRawKey)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}
	updateKey.ID = keyID
	mergedKey, err := h.mergeUpdatedKey(*oldRawKey, updateKey)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	if mergedKey.Name != oldRawKey.Name {
		if oldRawKey.ConfigHash == configstore.ConfigAcceptFileHashMarker {
			SendError(ctx, fasthttp.StatusBadRequest, configstore.ErrProviderKeyConfigAcceptancePending.Error())
			return
		}
		if oldRawKey.ConfigHash != "" && isExplicitConfigHashClear(ctx.PostBody()) {
			SendError(ctx, fasthttp.StatusBadRequest, configstore.ErrProviderKeyRenameConfigClear.Error())
			return
		}
	}
	resolveConfigHashUpdate(ctx.PostBody(), *oldRawKey, &mergedKey)

	baseProvider := provider
	if providerConfig.CustomProviderConfig != nil && providerConfig.CustomProviderConfig.BaseProviderType != "" {
		baseProvider = providerConfig.CustomProviderConfig.BaseProviderType
	}

	if requireGenuineAuthForEndpointChange(ctx, oldRawKey, mergedKey) {
		return
	}

	if !bifrost.CanProviderKeyValueBeEmpty(baseProvider) && mergedKey.Value.GetValue() == "" && mergedKey.OAuthKeyConfig == nil && !mergedKey.AnthropicKeyConfig.HasWorkloadIdentity() {
		SendError(ctx, fasthttp.StatusBadRequest, "Key value must not be empty")
		return
	}

	if err := mergedKey.Models.Validate(); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid models: %v", err))
		return
	}
	if err := mergedKey.BlacklistedModels.Validate(); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid blacklisted_models: %v", err))
		return
	}

	if err := mergedKey.Aliases.Validate(baseProvider); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid aliases: %v", err))
		return
	}

	if err := validateWeight(mergedKey.Weight); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid weight: %v", err))
		return
	}
	if err := schemas.ValidateKeyServiceTier(baseProvider, mergedKey.ServiceTier); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid service_tier: %v", err))
		return
	}

	if err := validateProviderKeyURL(baseProvider, mergedKey); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	if err := validateProviderKeyServerURLs(mergedKey); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid key URL: %v", err))
		return
	}

	if err := validateVertexKeyAuth(baseProvider, mergedKey); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	mergedKey.ID = keyID
	if err := h.writeProviderKey(ctx, provider, mergedKey, false); err != nil {
		logger.Warn("Failed to update key %s for provider %s: %v", keyID, provider, err)
		if errors.Is(err, lib.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider key not found: %v", err))
			return
		}
		if errors.Is(err, lib.ErrAlreadyExists) {
			SendError(ctx, fasthttp.StatusConflict, "API key names must be unique across providers. Choose a different name")
			return
		}
		if errors.Is(err, configstore.ErrProviderKeyConfigResolutionStale) {
			// Only reachable when another node replaces the stored row between this handler's read
			// and the store write; the sequential provider harness cannot produce that concurrent
			// change deterministically.
			SendError(ctx, fasthttp.StatusConflict, configstore.ErrProviderKeyConfigResolutionStale.Error())
			return
		}
		if errors.Is(err, configstore.ErrProviderKeyConfigAcceptancePending) || errors.Is(err, configstore.ErrProviderKeyRenameConfigClear) {
			if errors.Is(err, configstore.ErrProviderKeyConfigAcceptancePending) {
				SendError(ctx, fasthttp.StatusBadRequest, configstore.ErrProviderKeyConfigAcceptancePending.Error())
			} else {
				SendError(ctx, fasthttp.StatusBadRequest, configstore.ErrProviderKeyRenameConfigClear.Error())
			}
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to update provider key: %v", err))
		return
	}
	written := configstore.RedactedKey(mergedKey)
	rec := lib.RecordAuditChange(ctx, "provider_key.updated", "provider_key", keyID, written.Name, before, written)

	if err := h.manager.ReloadProviderKey(ctx, provider, mergedKey); err != nil {
		if lib.IsSavedNotApplied(err) {
			logger.Warn("Failed to update key %s for provider %s: %v", keyID, provider, err)
			SendReloadFailure(ctx, "Provider key updated")
			return
		}
		logger.Warn("Catalog refresh failed for provider %s after key update: %v", provider, err)
	}

	redactedKey, err := h.readBackKey(ctx, provider, keyID)
	if err != nil {
		logger.Error("failed to read back updated provider key %s: %v", keyID, err)
		sendReadBackFailure(ctx, err, "Provider key updated", func(error) { sendProviderKeyNotFound(ctx) })
		return
	}

	rec.SetAfter(redactedKey)
	SendJSON(ctx, redactedKey)
}

// deleteProviderKey handles DELETE /api/providers/{provider}/keys/{key_id}: it deletes the key, drops
// it from memory and re-reads the virtual keys whose grants the delete took away, then rebuilds the
// provider and refreshes the catalog.
func (h *ProviderHandler) deleteProviderKey(ctx *fasthttp.RequestCtx) {
	provider, err := getProviderFromCtx(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid provider: %v", err))
		return
	}

	keyID, err := getKeyIDFromCtx(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	// Deletion stays allowed on keyless providers: a provider switched from
	// keyed to keyless keeps its old keys, and this is the only way to remove them.
	if _, ok := h.config.LiveStore.Collections.Providers.Get(string(provider)); !ok {
		SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider not found: %v", lib.ErrNotFound))
		return
	}

	redactedKey, err := h.redactedKeyOf(ctx, provider, keyID)
	if err != nil {
		if errors.Is(err, lib.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider key not found: %v", err))
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get provider key: %v", err))
		return
	}

	err = h.deleteProviderKeyRow(ctx, provider, keyID)
	if err != nil {
		logger.Warn("Failed to delete key %s for provider %s: %v", keyID, provider, err)
		if errors.Is(err, lib.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider key not found: %v", err))
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to delete provider key")
		return
	}
	lib.RecordAuditChange(ctx, "provider_key.deleted", "provider_key", redactedKey.ID, redactedKey.Name, redactedKey, nil)
	// The key's removal runs whatever the re-read of the keys that granted it returns, so the catalog
	// follows it either way.
	if err := h.manager.RemoveProviderKey(ctx, provider, keyID); err != nil {
		if lib.IsSavedNotApplied(err) {
			logger.Error("Key %s of provider %s deleted but memory did not follow: %v", keyID, provider, err)
			SendReloadFailure(ctx, "Provider key deleted")
			return
		}
		logger.Warn("Catalog refresh failed for provider %s after key delete: %v", provider, err)
	}
	SendJSON(ctx, redactedKey)
}

// writeProviderKey writes one key of a provider memory holds to the config store: a new row when
// create is set, otherwise the row of the key memory holds under that provider. A provider or key
// memory does not hold, or whose row is gone, is lib.ErrNotFound; a name or ID another key already
// uses is lib.ErrAlreadyExists. Memory is left to the manager.
func (h *ProviderHandler) writeProviderKey(ctx context.Context, provider schemas.ModelProvider, key schemas.Key, create bool) error {
	if create && !h.config.IsProviderConfigured(provider) {
		return lib.ErrNotFound
	}
	if !create && !h.holdsProviderKey(provider, key.ID) {
		return lib.ErrNotFound
	}
	if h.config.ConfigStore == nil {
		return lib.ErrNoConfigStore
	}
	var err error
	if create {
		err = h.config.ConfigStore.CreateProviderKey(ctx, provider, key)
	} else {
		err = h.config.ConfigStore.UpdateProviderKey(ctx, provider, key.ID, key)
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, configstore.ErrNotFound) {
		return lib.ErrNotFound
	}
	if errors.Is(err, configstore.ErrAlreadyExists) {
		// Wrap rather than discard: the store's message names the constraint that fired (key name
		// vs. key ID), which a bare lib.ErrAlreadyExists would erase from the warn log.
		return fmt.Errorf("%w: %w", lib.ErrAlreadyExists, err)
	}
	if create {
		return fmt.Errorf("failed to create provider key in store: %w", err)
	}
	return fmt.Errorf("failed to update provider key in store: %w", err)
}

// deleteProviderKeyRow deletes one key of a provider from the config store. A key memory does not
// hold under that provider, or whose row is already gone, is lib.ErrNotFound and deletes nothing.
// Memory is left to the manager.
func (h *ProviderHandler) deleteProviderKeyRow(ctx context.Context, provider schemas.ModelProvider, keyID string) error {
	if !h.holdsProviderKey(provider, keyID) {
		return lib.ErrNotFound
	}
	if h.config.ConfigStore == nil {
		return lib.ErrNoConfigStore
	}
	if err := h.config.ConfigStore.DeleteProviderKey(ctx, provider, keyID); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			return lib.ErrNotFound
		}
		return fmt.Errorf("failed to delete provider key from store: %w", err)
	}
	return nil
}

// holdsProviderKey reports whether memory holds the key under provider: a key held under another
// provider is not this provider's key.
func (h *ProviderHandler) holdsProviderKey(provider schemas.ModelProvider, keyID string) bool {
	rec, ok := h.config.LiveStore.Collections.ProviderKeys.Get(keyID)
	return ok && rec.Provider == provider
}

// refreshProviderModels handles POST /api/providers/{provider}/refresh-models.
// Re-runs list-models across every enabled key of the provider and returns the
// provider's keys with their freshly resolved discovery status.
func (h *ProviderHandler) refreshProviderModels(ctx *fasthttp.RequestCtx) {
	provider, err := getProviderFromCtx(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid provider: %v", err))
		return
	}

	if _, ok := h.config.LiveStore.Collections.Providers.Get(string(provider)); !ok {
		SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider not found: %v", lib.ErrNotFound))
		return
	}

	if err := h.manager.RefreshLiveModelsForAllKeys(ctx, provider); err != nil {
		if errors.Is(err, ErrRefreshInProgress) {
			SendError(ctx, fasthttp.StatusConflict, err.Error())
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to refresh models: %v", err))
		return
	}

	// Read back after the refresh so the caller sees the statuses this pass
	// produced rather than the ones it started from.
	stored, err := h.providerKeys(ctx, provider)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get provider keys: %v", err))
		return
	}
	keys := append([]schemas.Key(nil), configstore.RedactedKeys(stored)...)

	lib.RecordAuditChange(ctx, "provider.models_refreshed", "provider", string(provider), string(provider), nil, map[string]any{"key_count": len(keys)})
	SendJSON(ctx, ListProviderKeysResponse{Keys: keys, Total: len(keys)})
}

// refreshProviderKeyModels handles
// POST /api/providers/{provider}/keys/{key_id}/refresh-models. Re-runs
// list-models for one key and returns it with its freshly resolved status.
func (h *ProviderHandler) refreshProviderKeyModels(ctx *fasthttp.RequestCtx) {
	provider, err := getProviderFromCtx(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid provider: %v", err))
		return
	}

	keyID, err := getKeyIDFromCtx(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	if _, err := h.redactedKeyOf(ctx, provider, keyID); err != nil {
		if errors.Is(err, lib.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider key not found: %v", err))
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get provider key: %v", err))
		return
	}

	if err := h.manager.RefreshLiveModelsForKey(ctx, provider, keyID); err != nil {
		if errors.Is(err, ErrRefreshInProgress) {
			SendError(ctx, fasthttp.StatusConflict, err.Error())
			return
		}
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to refresh models: %v", err))
		return
	}

	refreshedKey, err := h.redactedKeyOf(ctx, provider, keyID)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get provider key: %v", err))
		return
	}

	lib.RecordAuditChange(ctx, "provider_key.models_refreshed", "provider_key", keyID, refreshedKey.Name, nil, map[string]any{"provider": string(provider), "key_id": keyID})
	SendJSON(ctx, refreshedKey)
}

// providerKeys reads a provider's keys for the management API, in creation order. With a config
// store they come from the database, as getProvider reads providers, so a route shows what is
// saved even when reloading a write into memory failed; without one they come from the live
// store's Views.ProviderKeyLists, whose shared slice callers only read. It answers
// lib.ErrNotFound when the provider is not configured.
func (h *ProviderHandler) providerKeys(ctx context.Context, provider schemas.ModelProvider) ([]schemas.Key, error) {
	if h.configStore != nil {
		keys, err := h.configStore.GetProviderKeys(ctx, provider)
		if errors.Is(err, configstore.ErrNotFound) {
			return nil, lib.ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		return keys, nil
	}
	if _, ok := h.config.LiveStore.Collections.Providers.Get(string(provider)); !ok {
		return nil, lib.ErrNotFound
	}
	if list, ok := h.config.LiveStore.Views.ProviderKeyLists.Get(string(provider)); ok {
		return *list, nil
	}
	return nil, nil
}

// readBackKey reads a key back after its write committed, as redactedKeyOf does, retrying a failed
// read within the request's deadline or the write budget, as a reload retries its re-read. A key
// not found is read again as lib.RefreshRetry waits for a missing row, then returned as
// configstore.ErrNotFound, which sendReadBackFailure answers with sendProviderKeyNotFound.
func (h *ProviderHandler) readBackKey(ctx context.Context, provider schemas.ModelProvider, keyID string) (schemas.Key, error) {
	return lib.ReadDBRowWithRetries(ctx, func(readCtx context.Context) (schemas.Key, error) {
		key, err := h.redactedKeyOf(readCtx, provider, keyID)
		if errors.Is(err, lib.ErrNotFound) {
			return key, configstore.ErrNotFound
		}
		return key, err
	})
}

// sendProviderKeyNotFound answers a request whose provider has no key with the requested ID, as
// every key route answers it.
func sendProviderKeyNotFound(ctx *fasthttp.RequestCtx) {
	SendError(ctx, fasthttp.StatusNotFound, fmt.Sprintf("Provider key not found: %v", lib.ErrNotFound))
}

// redactedKeyOf reads a provider's key with this ID as the keys API shows it, from the database
// when there is a config store and from the live store otherwise, as providerKeys does. It answers
// lib.ErrNotFound when the provider has no key with this ID.
func (h *ProviderHandler) redactedKeyOf(ctx context.Context, provider schemas.ModelProvider, keyID string) (schemas.Key, error) {
	var key schemas.Key
	if h.configStore != nil {
		row, err := h.configStore.GetProviderKey(ctx, provider, keyID)
		if errors.Is(err, configstore.ErrNotFound) {
			return schemas.Key{}, lib.ErrNotFound
		}
		if err != nil {
			return schemas.Key{}, err
		}
		key = configstore.SchemaKeyFromTableKey(*row)
	} else {
		rec, ok := h.config.LiveStore.Collections.ProviderKeys.Get(keyID)
		if !ok || rec.Provider != provider {
			return schemas.Key{}, lib.ErrNotFound
		}
		key = rec.Key
	}
	return configstore.RedactedKey(key), nil
}

// decodeKeyUpdate decodes a key update body with patch semantics: a field the
// body leaves out keeps its stored value, while a field sent as "", 0, [] or
// null is applied as given. Decoding into a bare schemas.Key cannot tell the
// two apart, so an update naming only models used to empty the key's value
// and zero its weight.
func decodeKeyUpdate(body []byte, oldRawKey schemas.Key) (schemas.Key, error) {
	var updateKey schemas.Key
	if err := sonic.Unmarshal(body, &updateKey); err != nil {
		return schemas.Key{}, err
	}
	for field, keep := range map[string]func(){
		"value":                      func() { updateKey.Value = oldRawKey.Value },
		"models":                     func() { updateKey.Models = oldRawKey.Models },
		"blacklisted_models":         func() { updateKey.BlacklistedModels = oldRawKey.BlacklistedModels },
		"weight":                     func() { updateKey.Weight = oldRawKey.Weight },
		"aliases":                    func() { updateKey.Aliases = oldRawKey.Aliases },
		"azure_key_config":           func() { updateKey.AzureKeyConfig = oldRawKey.AzureKeyConfig },
		"vertex_key_config":          func() { updateKey.VertexKeyConfig = oldRawKey.VertexKeyConfig },
		"bedrock_key_config":         func() { updateKey.BedrockKeyConfig = oldRawKey.BedrockKeyConfig },
		"bedrock_mantle_key_config":  func() { updateKey.BedrockMantleKeyConfig = oldRawKey.BedrockMantleKeyConfig },
		"sagemaker_key_config":       func() { updateKey.SageMakerKeyConfig = oldRawKey.SageMakerKeyConfig },
		"vllm_key_config":            func() { updateKey.VLLMKeyConfig = oldRawKey.VLLMKeyConfig },
		"replicate_key_config":       func() { updateKey.ReplicateKeyConfig = oldRawKey.ReplicateKeyConfig },
		"ollama_key_config":          func() { updateKey.OllamaKeyConfig = oldRawKey.OllamaKeyConfig },
		"sgl_key_config":             func() { updateKey.SGLKeyConfig = oldRawKey.SGLKeyConfig },
		"databricks_key_config":      func() { updateKey.DatabricksKeyConfig = oldRawKey.DatabricksKeyConfig },
		"cloudflare_key_config":      func() { updateKey.CloudflareKeyConfig = oldRawKey.CloudflareKeyConfig },
		"coreweave_forge_key_config": func() { updateKey.CoreWeaveForgeKeyConfig = oldRawKey.CoreWeaveForgeKeyConfig },
		"anthropic_key_config":       func() { updateKey.AnthropicKeyConfig = oldRawKey.AnthropicKeyConfig },
		"oauth_key_config":           func() { updateKey.OAuthKeyConfig = oldRawKey.OAuthKeyConfig },
		"enabled":                    func() { updateKey.Enabled = oldRawKey.Enabled },
		"use_for_batch_api":          func() { updateKey.UseForBatchAPI = oldRawKey.UseForBatchAPI },
		"use_anthropic_endpoints":    func() { updateKey.UseAnthropicEndpoints = oldRawKey.UseAnthropicEndpoints },
		"use_openai_endpoints":       func() { updateKey.UseOpenAIEndpoints = oldRawKey.UseOpenAIEndpoints },
		"service_tier":               func() { updateKey.ServiceTier = oldRawKey.ServiceTier },
		"description":                func() { updateKey.Description = oldRawKey.Description },
	} {
		if !gjson.GetBytes(body, field).Exists() {
			keep()
		}
	}
	return updateKey, nil
}

// mergeUpdatedKey merges an updated key with the old raw version, preserving
// stored values for masked placeholders. A placeholder without a stored
// counterpart is rejected so it can never reach persistence.
func (h *ProviderHandler) mergeUpdatedKey(oldRawKey, updateKey schemas.Key) (schemas.Key, error) {
	mergedKey := updateKey
	preserve := func(incoming, stored *schemas.SecretVar, field string) error {
		if !incoming.IsMaskedPlaceholder() {
			return nil
		}
		if stored == nil || !stored.IsSet() {
			return fmt.Errorf("masked preview cannot be used for %s without a stored value", field)
		}
		*incoming = *stored
		return nil
	}

	if err := preserve(&mergedKey.Value, &oldRawKey.Value, "value"); err != nil {
		return schemas.Key{}, err
	}

	if mergedKey.AzureKeyConfig != nil {
		var endpoint, clientID, clientSecret, tenantID *schemas.SecretVar
		if oldRawKey.AzureKeyConfig != nil {
			endpoint = &oldRawKey.AzureKeyConfig.Endpoint
			clientID = oldRawKey.AzureKeyConfig.ClientID
			clientSecret = oldRawKey.AzureKeyConfig.ClientSecret
			tenantID = oldRawKey.AzureKeyConfig.TenantID
		}
		for _, item := range []struct {
			incoming *schemas.SecretVar
			stored   *schemas.SecretVar
			field    string
		}{
			{&mergedKey.AzureKeyConfig.Endpoint, endpoint, "azure_key_config.endpoint"},
			{mergedKey.AzureKeyConfig.ClientID, clientID, "azure_key_config.client_id"},
			{mergedKey.AzureKeyConfig.ClientSecret, clientSecret, "azure_key_config.client_secret"},
			{mergedKey.AzureKeyConfig.TenantID, tenantID, "azure_key_config.tenant_id"},
		} {
			if err := preserve(item.incoming, item.stored, item.field); err != nil {
				return schemas.Key{}, err
			}
		}
	}

	if mergedKey.VertexKeyConfig != nil {
		var projectID, projectNumber, region, authCredentials *schemas.SecretVar
		if oldRawKey.VertexKeyConfig != nil {
			projectID = &oldRawKey.VertexKeyConfig.ProjectID
			projectNumber = &oldRawKey.VertexKeyConfig.ProjectNumber
			region = &oldRawKey.VertexKeyConfig.Region
			authCredentials = &oldRawKey.VertexKeyConfig.AuthCredentials
		}
		for _, item := range []struct {
			incoming *schemas.SecretVar
			stored   *schemas.SecretVar
			field    string
		}{
			{&mergedKey.VertexKeyConfig.ProjectID, projectID, "vertex_key_config.project_id"},
			{&mergedKey.VertexKeyConfig.ProjectNumber, projectNumber, "vertex_key_config.project_number"},
			{&mergedKey.VertexKeyConfig.Region, region, "vertex_key_config.region"},
			{&mergedKey.VertexKeyConfig.AuthCredentials, authCredentials, "vertex_key_config.auth_credentials"},
		} {
			if err := preserve(item.incoming, item.stored, item.field); err != nil {
				return schemas.Key{}, err
			}
		}
		// aws_workload_identity.aws_role_arn is the only masked field in the federation block.
		if wif := mergedKey.VertexKeyConfig.AWSWorkloadIdentity; wif != nil && wif.AWSRoleARN != nil {
			var storedRoleARN *schemas.SecretVar
			if oldRawKey.VertexKeyConfig != nil && oldRawKey.VertexKeyConfig.AWSWorkloadIdentity != nil {
				storedRoleARN = oldRawKey.VertexKeyConfig.AWSWorkloadIdentity.AWSRoleARN
			}
			if err := preserve(wif.AWSRoleARN, storedRoleARN, "vertex_key_config.aws_workload_identity.aws_role_arn"); err != nil {
				return schemas.Key{}, err
			}
		}
	}

	if mergedKey.BedrockKeyConfig != nil {
		var accessKey, secretKey, sessionToken, region, arn, roleARN, externalID, sessionName, profile, batchRoleARN *schemas.SecretVar
		if oldRawKey.BedrockKeyConfig != nil {
			accessKey = &oldRawKey.BedrockKeyConfig.AccessKey
			secretKey = &oldRawKey.BedrockKeyConfig.SecretKey
			sessionToken = oldRawKey.BedrockKeyConfig.SessionToken
			region = oldRawKey.BedrockKeyConfig.Region
			arn = oldRawKey.BedrockKeyConfig.ARN
			roleARN = oldRawKey.BedrockKeyConfig.RoleARN
			externalID = oldRawKey.BedrockKeyConfig.ExternalID
			sessionName = oldRawKey.BedrockKeyConfig.RoleSessionName
			profile = oldRawKey.BedrockKeyConfig.Profile
			batchRoleARN = oldRawKey.BedrockKeyConfig.BatchRoleARN
		}
		for _, item := range []struct {
			incoming *schemas.SecretVar
			stored   *schemas.SecretVar
			field    string
		}{
			{&mergedKey.BedrockKeyConfig.AccessKey, accessKey, "bedrock_key_config.access_key"},
			{&mergedKey.BedrockKeyConfig.SecretKey, secretKey, "bedrock_key_config.secret_key"},
			{mergedKey.BedrockKeyConfig.SessionToken, sessionToken, "bedrock_key_config.session_token"},
			{mergedKey.BedrockKeyConfig.Region, region, "bedrock_key_config.region"},
			{mergedKey.BedrockKeyConfig.ARN, arn, "bedrock_key_config.arn"},
			{mergedKey.BedrockKeyConfig.RoleARN, roleARN, "bedrock_key_config.role_arn"},
			{mergedKey.BedrockKeyConfig.ExternalID, externalID, "bedrock_key_config.external_id"},
			{mergedKey.BedrockKeyConfig.RoleSessionName, sessionName, "bedrock_key_config.session_name"},
			{mergedKey.BedrockKeyConfig.Profile, profile, "bedrock_key_config.profile"},
			{mergedKey.BedrockKeyConfig.BatchRoleARN, batchRoleARN, "bedrock_key_config.batch_role_arn"},
		} {
			if err := preserve(item.incoming, item.stored, item.field); err != nil {
				return schemas.Key{}, err
			}
		}
	}

	if mergedKey.BedrockMantleKeyConfig != nil {
		var accessKey, secretKey, sessionToken, region, roleARN, externalID, sessionName *schemas.SecretVar
		if oldRawKey.BedrockMantleKeyConfig != nil {
			accessKey = &oldRawKey.BedrockMantleKeyConfig.AccessKey
			secretKey = &oldRawKey.BedrockMantleKeyConfig.SecretKey
			sessionToken = oldRawKey.BedrockMantleKeyConfig.SessionToken
			region = oldRawKey.BedrockMantleKeyConfig.Region
			roleARN = oldRawKey.BedrockMantleKeyConfig.RoleARN
			externalID = oldRawKey.BedrockMantleKeyConfig.ExternalID
			sessionName = oldRawKey.BedrockMantleKeyConfig.RoleSessionName
		}
		for _, item := range []struct {
			incoming *schemas.SecretVar
			stored   *schemas.SecretVar
			field    string
		}{
			{&mergedKey.BedrockMantleKeyConfig.AccessKey, accessKey, "bedrock_mantle_key_config.access_key"},
			{&mergedKey.BedrockMantleKeyConfig.SecretKey, secretKey, "bedrock_mantle_key_config.secret_key"},
			{mergedKey.BedrockMantleKeyConfig.SessionToken, sessionToken, "bedrock_mantle_key_config.session_token"},
			{mergedKey.BedrockMantleKeyConfig.Region, region, "bedrock_mantle_key_config.region"},
			{mergedKey.BedrockMantleKeyConfig.RoleARN, roleARN, "bedrock_mantle_key_config.role_arn"},
			{mergedKey.BedrockMantleKeyConfig.ExternalID, externalID, "bedrock_mantle_key_config.external_id"},
			{mergedKey.BedrockMantleKeyConfig.RoleSessionName, sessionName, "bedrock_mantle_key_config.session_name"},
		} {
			if err := preserve(item.incoming, item.stored, item.field); err != nil {
				return schemas.Key{}, err
			}
		}
	}

	if mergedKey.SageMakerKeyConfig != nil {
		var accessKey, secretKey, sessionToken, region, roleARN, externalID, sessionName *schemas.SecretVar
		if oldRawKey.SageMakerKeyConfig != nil {
			accessKey = &oldRawKey.SageMakerKeyConfig.AccessKey
			secretKey = &oldRawKey.SageMakerKeyConfig.SecretKey
			sessionToken = oldRawKey.SageMakerKeyConfig.SessionToken
			region = oldRawKey.SageMakerKeyConfig.Region
			roleARN = oldRawKey.SageMakerKeyConfig.RoleARN
			externalID = oldRawKey.SageMakerKeyConfig.ExternalID
			sessionName = oldRawKey.SageMakerKeyConfig.RoleSessionName
		}
		for _, item := range []struct {
			incoming *schemas.SecretVar
			stored   *schemas.SecretVar
			field    string
		}{
			{&mergedKey.SageMakerKeyConfig.AccessKey, accessKey, "sagemaker_key_config.access_key"},
			{&mergedKey.SageMakerKeyConfig.SecretKey, secretKey, "sagemaker_key_config.secret_key"},
			{mergedKey.SageMakerKeyConfig.SessionToken, sessionToken, "sagemaker_key_config.session_token"},
			{mergedKey.SageMakerKeyConfig.Region, region, "sagemaker_key_config.region"},
			{mergedKey.SageMakerKeyConfig.RoleARN, roleARN, "sagemaker_key_config.role_arn"},
			{mergedKey.SageMakerKeyConfig.ExternalID, externalID, "sagemaker_key_config.external_id"},
			{mergedKey.SageMakerKeyConfig.RoleSessionName, sessionName, "sagemaker_key_config.session_name"},
		} {
			if err := preserve(item.incoming, item.stored, item.field); err != nil {
				return schemas.Key{}, err
			}
		}
	}

	if mergedKey.VLLMKeyConfig != nil {
		var stored *schemas.SecretVar
		if oldRawKey.VLLMKeyConfig != nil {
			stored = &oldRawKey.VLLMKeyConfig.URL
		}
		if err := preserve(&mergedKey.VLLMKeyConfig.URL, stored, "vllm_key_config.url"); err != nil {
			return schemas.Key{}, err
		}
	}

	// ReplicateKeyConfig has no sensitive fields — pass through as-is
	if updateKey.ReplicateKeyConfig == nil && oldRawKey.ReplicateKeyConfig != nil {
		mergedKey.ReplicateKeyConfig = oldRawKey.ReplicateKeyConfig
	}

	if mergedKey.OllamaKeyConfig != nil {
		var stored *schemas.SecretVar
		if oldRawKey.OllamaKeyConfig != nil {
			stored = &oldRawKey.OllamaKeyConfig.URL
		}
		if err := preserve(&mergedKey.OllamaKeyConfig.URL, stored, "ollama_key_config.url"); err != nil {
			return schemas.Key{}, err
		}
	}

	if mergedKey.SGLKeyConfig != nil {
		var stored *schemas.SecretVar
		if oldRawKey.SGLKeyConfig != nil {
			stored = &oldRawKey.SGLKeyConfig.URL
		}
		if err := preserve(&mergedKey.SGLKeyConfig.URL, stored, "sgl_key_config.url"); err != nil {
			return schemas.Key{}, err
		}
	}

	if mergedKey.CloudflareKeyConfig != nil {
		var stored *schemas.SecretVar
		if oldRawKey.CloudflareKeyConfig != nil {
			stored = &oldRawKey.CloudflareKeyConfig.AccountID
		}
		if err := preserve(&mergedKey.CloudflareKeyConfig.AccountID, stored, "cloudflare_key_config.account_id"); err != nil {
			return schemas.Key{}, err
		}
	}

	if mergedKey.AnthropicKeyConfig.HasWorkloadIdentity() {
		wif := mergedKey.AnthropicKeyConfig.WorkloadIdentity
		var ruleID, orgID, serviceAccountID, workspaceID, path, token *schemas.SecretVar
		if oldRawKey.AnthropicKeyConfig.HasWorkloadIdentity() {
			old := oldRawKey.AnthropicKeyConfig.WorkloadIdentity
			ruleID = &old.FederationRuleID
			orgID = &old.OrganizationID
			serviceAccountID = &old.ServiceAccountID
			workspaceID = old.WorkspaceID
			if old.IdentitySource != nil {
				path = old.IdentitySource.Path
				token = old.IdentitySource.Token
			}
		}
		var incomingPath, incomingToken *schemas.SecretVar
		if wif.IdentitySource != nil {
			incomingPath = wif.IdentitySource.Path
			incomingToken = wif.IdentitySource.Token
		}
		for _, item := range []struct {
			incoming *schemas.SecretVar
			stored   *schemas.SecretVar
			field    string
		}{
			{&wif.FederationRuleID, ruleID, "anthropic_key_config.workload_identity.federation_rule_id"},
			{&wif.OrganizationID, orgID, "anthropic_key_config.workload_identity.organization_id"},
			{&wif.ServiceAccountID, serviceAccountID, "anthropic_key_config.workload_identity.service_account_id"},
			{wif.WorkspaceID, workspaceID, "anthropic_key_config.workload_identity.workspace_id"},
			{incomingPath, path, "anthropic_key_config.workload_identity.identity_source.path"},
			{incomingToken, token, "anthropic_key_config.workload_identity.identity_source.token"},
		} {
			if err := preserve(item.incoming, item.stored, item.field); err != nil {
				return schemas.Key{}, err
			}
		}
	}

	if mergedKey.DatabricksKeyConfig != nil {
		var workspaceURL, clientID, clientSecret *schemas.SecretVar
		if oldRawKey.DatabricksKeyConfig != nil {
			workspaceURL = &oldRawKey.DatabricksKeyConfig.WorkspaceURL
			clientID = oldRawKey.DatabricksKeyConfig.ClientID
			clientSecret = oldRawKey.DatabricksKeyConfig.ClientSecret
		}
		for _, item := range []struct {
			incoming *schemas.SecretVar
			stored   *schemas.SecretVar
			field    string
		}{
			{&mergedKey.DatabricksKeyConfig.WorkspaceURL, workspaceURL, "databricks_key_config.workspace_url"},
			{mergedKey.DatabricksKeyConfig.ClientID, clientID, "databricks_key_config.client_id"},
			{mergedKey.DatabricksKeyConfig.ClientSecret, clientSecret, "databricks_key_config.client_secret"},
		} {
			if err := preserve(item.incoming, item.stored, item.field); err != nil {
				return schemas.Key{}, err
			}
		}
	}
	if mergedKey.OAuthKeyConfig != nil {
		var tokenURL, clientID, clientSecret, privateKey *schemas.SecretVar
		if old := oldRawKey.OAuthKeyConfig; old != nil {
			tokenURL = &old.TokenURL
			clientID = old.ClientID
			clientSecret = old.ClientSecret
			privateKey = old.PrivateKey
		}
		for _, item := range []struct {
			incoming *schemas.SecretVar
			stored   *schemas.SecretVar
			field    string
		}{
			{&mergedKey.OAuthKeyConfig.TokenURL, tokenURL, "oauth_key_config.token_url"},
			{mergedKey.OAuthKeyConfig.ClientID, clientID, "oauth_key_config.client_id"},
			{mergedKey.OAuthKeyConfig.ClientSecret, clientSecret, "oauth_key_config.client_secret"},
			{mergedKey.OAuthKeyConfig.PrivateKey, privateKey, "oauth_key_config.private_key"},
		} {
			if err := preserve(item.incoming, item.stored, item.field); err != nil {
				return schemas.Key{}, err
			}
		}
		// extra_params values come back masked from a GET; a mask resolves to the stored value.
		// The value is a literal form parameter, never a secret reference, so it is inspected as
		// the string it is (Redacted masks it the same way).
		for name, value := range mergedKey.OAuthKeyConfig.ExtraParams {
			if !(&schemas.SecretVar{Val: value}).IsMaskedPlaceholder() {
				continue
			}
			stored, ok := "", false
			if old := oldRawKey.OAuthKeyConfig; old != nil {
				stored, ok = old.ExtraParams[name]
			}
			if !ok || stored == "" {
				return schemas.Key{}, fmt.Errorf("masked preview cannot be used for oauth_key_config.extra_params.%s without a stored value", name)
			}
			mergedKey.OAuthKeyConfig.ExtraParams[name] = stored
		}
	}

	mergedKey.ConfigHash = oldRawKey.ConfigHash
	mergedKey.ConfigConflict = false
	mergedKey.Status = oldRawKey.Status

	// An update that omits name must not clear it: schemas.Key.Name is a plain
	// string, so an omitted field and an explicit "" are indistinguishable here.
	// Treating that as "clear the name" persists an empty name, and config_keys.name
	// carries a global unique index — the first cleared key claims "" and every
	// later update that also omits name then fails with a confusing 409.
	if mergedKey.Name == "" {
		mergedKey.Name = oldRawKey.Name
	}

	return mergedKey, nil
}

// resolveConfigHashUpdate applies the supported resolution paths for a config.json
// reconciliation conflict. An explicit empty or null config_hash in the update body clears the
// stored hash so the next restart accepts the config.json version. Otherwise saving the key
// acknowledges the file version recorded in the conflict marker, resolving in favor of the stored
// key values; updates to non-conflicted keys keep their existing ConfigHash.
func isExplicitConfigHashClear(body []byte) bool {
	raw := gjson.GetBytes(body, "config_hash")
	return raw.Exists() && (raw.Type == gjson.Null || raw.String() == "")
}

func resolveConfigHashUpdate(body []byte, oldRawKey schemas.Key, mergedKey *schemas.Key) {
	mergedKey.ConfigConflict = false
	if isExplicitConfigHashClear(body) {
		if oldRawKey.ConfigHash != "" {
			mergedKey.ConfigHash = configstore.ConfigAcceptFileHashMarker
		} else {
			mergedKey.ConfigHash = ""
		}
		return
	}
	if _, ok := configstore.ConfigConflictFileHash(oldRawKey.ConfigHash); ok {
		// Carry the full conflict marker so UpdateProviderKey can verify under its row lock that
		// no other node replaced it before converting it to the bare file hash.
		mergedKey.ConfigHash = oldRawKey.ConfigHash
		return
	}
	// Leave the hash empty so UpdateProviderKey preserves the current hash under its
	// row lock. Forwarding the previously read hash could restore a consumed
	// accept-file marker if another node reconciled the key in between.
	mergedKey.ConfigHash = ""
}

func getKeyIDFromCtx(ctx *fasthttp.RequestCtx) (string, error) {
	keyValue := ctx.UserValue("key_id")
	if keyValue == nil {
		return "", fmt.Errorf("missing key_id parameter")
	}

	keyID, ok := keyValue.(string)
	if !ok || keyID == "" {
		return "", fmt.Errorf("invalid key_id parameter")
	}

	decoded, err := url.PathUnescape(keyID)
	if err != nil {
		return "", fmt.Errorf("invalid key_id parameter encoding: %v", err)
	}

	return decoded, nil
}

// validateWeight rejects a provider key or virtual key provider-config weight that weighted
// selection cannot draw by: a negative one, or one that is not a finite number. Selection counts such
// a weight as zero, but storing it would leave an entry that is never drawn beside weighted siblings
// while reading as configured.
func validateWeight(weight float64) error {
	if weight < 0 || math.IsNaN(weight) || math.IsInf(weight, 0) {
		return fmt.Errorf("must be a finite number greater than or equal to 0, got %v", weight)
	}
	return nil
}

// validateProviderKeyServerURLs holds the key-level server URLs (Ollama/SGL/VLLM) to the
// same destination rule as a provider base URL: link-local (cloud metadata) and unspecified
// addresses are refused; private and loopback hosts stay allowed because a self-hosted
// server on the local network is the documented setup. Unresolved references are skipped -
// their presence is validateProviderKeyURL's job, and the dialer re-checks at connect time.
func validateProviderKeyServerURLs(key schemas.Key) error {
	type serverURL struct {
		name string
		v    *schemas.SecretVar
	}
	var urls []serverURL
	if c := key.OllamaKeyConfig; c != nil {
		urls = append(urls, serverURL{"ollama_key_config.url", &c.URL})
	}
	if c := key.SGLKeyConfig; c != nil {
		urls = append(urls, serverURL{"sgl_key_config.url", &c.URL})
	}
	if c := key.VLLMKeyConfig; c != nil {
		urls = append(urls, serverURL{"vllm_key_config.url", &c.URL})
	}
	for _, u := range urls {
		raw := u.v.GetValue()
		if !u.v.IsSet() || raw == "" {
			continue
		}
		if err := bifrost.ValidateExternalURL(raw, true); err != nil {
			return fmt.Errorf("%s: %w", u.name, err)
		}
	}
	return validateProviderKeyRegions(key)
}

// providerRegionPattern is the shape of a vendor region identifier (us-east-1, europe-west4,
// us-gov-west-1, global, us). Nothing that could change the host a region is interpolated
// into is allowed.
var providerRegionPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// validateProviderKeyRegions holds every key-level and per-alias region to
// providerRegionPattern. A region is not a dial target (see keyDialTargets): it selects a
// vendor region under a fixed host suffix (<region>-aiplatform.googleapis.com,
// <service>.<region>.amazonaws.com), which is why a region-only key stays creatable without an
// admin session. That only holds while the value cannot escape the suffix, so a host-shaped
// region (evil.example/#) is refused here. Unresolved references are skipped, as for URLs.
func validateProviderKeyRegions(key schemas.Key) error {
	type region struct {
		name string
		v    *schemas.SecretVar
	}
	var regions []region
	if c := key.VertexKeyConfig; c != nil {
		regions = append(regions, region{"vertex_key_config.region", &c.Region})
	}
	if c := key.BedrockKeyConfig; c != nil && c.Region != nil {
		regions = append(regions, region{"bedrock_key_config.region", c.Region})
	}
	if c := key.BedrockMantleKeyConfig; c != nil && c.Region != nil {
		regions = append(regions, region{"bedrock_mantle_key_config.region", c.Region})
	}
	if c := key.SageMakerKeyConfig; c != nil && c.Region != nil {
		regions = append(regions, region{"sagemaker_key_config.region", c.Region})
	}
	for alias, cfg := range key.Aliases {
		if cfg.Region != nil {
			regions = append(regions, region{"aliases." + alias + ".region", cfg.Region})
		}
	}
	for _, r := range regions {
		raw := r.v.GetValue()
		if !r.v.IsSet() || raw == "" || r.v.IsFromSecret() {
			continue
		}
		if !providerRegionPattern.MatchString(raw) {
			return fmt.Errorf("%s: invalid region %q: a region is a vendor region identifier such as us-east-1", r.name, raw)
		}
	}
	return nil
}

// validateProviderKeyURL checks that provider keys carry the nested fields
// config.schema.json marks as required, so a create or merge can never persist
// a key missing them (a masked update against a stored key lacking the section
// would otherwise only surface later as a downstream 500).
func validateProviderKeyURL(provider schemas.ModelProvider, key schemas.Key) error {
	switch provider {
	case schemas.Ollama:
		if key.OllamaKeyConfig == nil || !key.OllamaKeyConfig.URL.IsSet() {
			return fmt.Errorf("ollama_key_config.url is required for Ollama keys")
		}
	case schemas.SGL:
		if key.SGLKeyConfig == nil || !key.SGLKeyConfig.URL.IsSet() {
			return fmt.Errorf("sgl_key_config.url is required for SGL keys")
		}
	case schemas.Cloudflare:
		if key.CloudflareKeyConfig == nil || !key.CloudflareKeyConfig.AccountID.IsSet() {
			return fmt.Errorf("cloudflare_key_config.account_id is required for Cloudflare keys")
		}
	case schemas.Azure:
		if key.AzureKeyConfig == nil || !key.AzureKeyConfig.Endpoint.IsSet() {
			return fmt.Errorf("azure_key_config.endpoint is required for Azure keys")
		}
	case schemas.Bedrock:
		if key.BedrockKeyConfig == nil || key.BedrockKeyConfig.Region == nil || !key.BedrockKeyConfig.Region.IsSet() {
			return fmt.Errorf("bedrock_key_config.region is required for Bedrock keys")
		}
		if profile := key.BedrockKeyConfig.Profile; profile != nil {
			if !profile.IsSet() || (profile.GetValue() != "" && strings.TrimSpace(profile.GetValue()) == "") {
				return fmt.Errorf("bedrock_key_config.profile must be non-empty when configured")
			}
			if key.Value.IsSet() ||
				key.BedrockKeyConfig.AccessKey.IsSet() ||
				key.BedrockKeyConfig.SecretKey.IsSet() ||
				key.BedrockKeyConfig.SessionToken.IsSet() {
				return fmt.Errorf("bedrock_key_config.profile cannot be combined with explicit credentials or a Bedrock API key")
			}
		}
	case schemas.BedrockMantle:
		if key.BedrockMantleKeyConfig == nil || key.BedrockMantleKeyConfig.Region == nil || !key.BedrockMantleKeyConfig.Region.IsSet() {
			return fmt.Errorf("bedrock_mantle_key_config.region is required for Bedrock Mantle keys")
		}
	case schemas.SageMaker:
		if key.SageMakerKeyConfig == nil || key.SageMakerKeyConfig.Region == nil || !key.SageMakerKeyConfig.Region.IsSet() {
			return fmt.Errorf("sagemaker_key_config.region is required for SageMaker keys")
		}
	case schemas.VLLM:
		if key.VLLMKeyConfig == nil || !key.VLLMKeyConfig.URL.IsSet() {
			return fmt.Errorf("vllm_key_config.url is required for VLLM keys")
		}
		if key.VLLMKeyConfig.ModelName == "" {
			return fmt.Errorf("vllm_key_config.model_name is required for VLLM keys")
		}
	case schemas.Databricks:
		if key.DatabricksKeyConfig == nil || !key.DatabricksKeyConfig.WorkspaceURL.IsSet() {
			return fmt.Errorf("databricks_key_config.workspace_url is required for Databricks keys")
		}
		switch key.DatabricksKeyConfig.APIFormat {
		case "", schemas.DatabricksAPIFormatAuto, schemas.DatabricksAPIFormatModelServing, schemas.DatabricksAPIFormatAIGateway:
		default:
			return fmt.Errorf("databricks_key_config.api_format must be one of auto, model_serving, ai_gateway")
		}
		// Either a personal access token (the key value) or a full OAuth M2M service
		// principal pair is required; a half-configured service principal cannot authenticate.
		hasClientID := key.DatabricksKeyConfig.ClientID != nil && key.DatabricksKeyConfig.ClientID.IsSet()
		hasClientSecret := key.DatabricksKeyConfig.ClientSecret != nil && key.DatabricksKeyConfig.ClientSecret.IsSet()
		if !key.Value.IsSet() && !(hasClientID && hasClientSecret) {
			return fmt.Errorf("databricks keys require either a personal access token as the key value, or both databricks_key_config.client_id and databricks_key_config.client_secret for OAuth M2M")
		}
		if hasClientID != hasClientSecret {
			return fmt.Errorf("databricks_key_config.client_id and databricks_key_config.client_secret must be set together")
		}
		if err := key.DatabricksKeyConfig.ValidateScopes(); err != nil {
			return err
		}
	}
	// oauth_key_config is accepted on any provider's key and must be whole when present: a
	// half-filled block behind a value persists silently and only surfaces once the value
	// is removed and the key falls back to credentials that were never valid.
	if cfg := key.OAuthKeyConfig; cfg != nil {
		if !bifrost.ProviderSupportsOAuthKeyConfig(provider) {
			return fmt.Errorf("oauth_key_config is only supported on openai and on custom providers whose base_provider_type is openai")
		}
		if err := cfg.Validate(); err != nil {
			return err
		}
		// Literal values are shape-checked too; secret references resolve elsewhere.
		if !cfg.TokenURL.IsFromSecret() && !isHTTPSOrLoopbackURL(cfg.TokenURL.GetValue()) {
			return fmt.Errorf("oauth_key_config.token_url must use https (http is allowed for loopback hosts only)")
		}
		if cfg.GrantType == schemas.OAuthGrantJWTBearer && cfg.PrivateKey != nil && !cfg.PrivateKey.IsFromSecret() {
			key, ok := tokencache.ParsePEMPrivateKey(cfg.PrivateKey.GetValue())
			if !ok {
				return fmt.Errorf("oauth_key_config.private_key must be an RSA or EC private key in PEM form")
			}
			if err := tokencache.KeyMatchesSigningAlgorithm(key, cfg.SigningAlgorithm, "oauth_key_config.signing_algorithm"); err != nil {
				return err
			}
		}
	}
	// anthropic_key_config.workload_identity follows core's validateKey: anthropic-based providers
	// only, and the block must be whole when the key has no static value to fall back on.
	if key.AnthropicKeyConfig.HasWorkloadIdentity() {
		if !bifrost.ProviderSupportsAnthropicWorkloadIdentity(provider) {
			return fmt.Errorf("anthropic_key_config.workload_identity is only supported on anthropic and on custom providers whose base_provider_type is anthropic")
		}
		if strings.TrimSpace(key.Value.GetValue()) == "" {
			if err := key.AnthropicKeyConfig.WorkloadIdentity.Validate(); err != nil {
				return err
			}
		}
	}
	return nil
}

// isHTTPSOrLoopbackURL reports whether a token endpoint is https, or http on a loopback
// host, which is the only place a client secret may travel in the clear.
func isHTTPSOrLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		// Case-insensitive, as in core's OAuthKeyConfig.Validate and the token cache, so a URL
		// accepted from config.json is not refused through the API.
		host := u.Hostname()
		return strings.EqualFold(host, "localhost") || net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()
	default:
		return false
	}
}

// keyDialTargets returns every caller-chosen host Bifrost will later dial with this key's
// credentials, keyed by its JSON path. It reads every provider's config block, not just the
// key's own provider: an unused block is harmless to include and fails closed, while a
// provider-type list silently misses new fields (Databricks workspace_url, Bedrock endpoints,
// the per-alias Azure endpoint and the Vertex credential JSON were all missed that way). Unset
// values are omitted.
//
// A Vertex auth_credentials JSON is a dial target as a whole, not only a secret: the Google
// client takes its destinations from it (a service account's token_uri, an impersonated
// account's impersonation URL, an external account's token_url and a credential_source file or
// url it reads and posts there). The value may be an env or vault reference the handler cannot
// open, and every accepted credential type carries a destination, so the field is compared
// whole rather than parsed for URLs. The aws_workload_identity block is not listed: its
// exchange goes to Google's fixed STS endpoint and it holds no URL.
//
// An Anthropic workload identity_source path is listed for the same reason as a Vertex
// credential_source file: Bifrost reads that local file and posts it to the token endpoint, so
// choosing the path chooses which local secret leaves the machine.
func keyDialTargets(key schemas.Key) map[string]*schemas.SecretVar {
	targets := make(map[string]*schemas.SecretVar)
	add := func(name string, v *schemas.SecretVar) {
		if v.IsSet() {
			targets[name] = v
		}
	}
	addBedrockEndpoints := func(prefix string, e *schemas.BedrockEndpoints) {
		if e == nil {
			return
		}
		add(prefix+".runtime", e.Runtime)
		add(prefix+".control_plane", e.ControlPlane)
		add(prefix+".mantle", e.Mantle)
		add(prefix+".agent_runtime", e.AgentRuntime)
		add(prefix+".s3", e.S3)
	}
	if c := key.OllamaKeyConfig; c != nil {
		add("ollama_key_config.url", &c.URL)
	}
	if c := key.SGLKeyConfig; c != nil {
		add("sgl_key_config.url", &c.URL)
	}
	if c := key.VLLMKeyConfig; c != nil {
		add("vllm_key_config.url", &c.URL)
	}
	if c := key.AzureKeyConfig; c != nil {
		add("azure_key_config.endpoint", &c.Endpoint)
	}
	if c := key.DatabricksKeyConfig; c != nil {
		add("databricks_key_config.workspace_url", &c.WorkspaceURL)
	}
	if c := key.OAuthKeyConfig; c != nil {
		add("oauth_key_config.token_url", &c.TokenURL)
	}
	if c := key.VertexKeyConfig; c != nil {
		add("vertex_key_config.auth_credentials", &c.AuthCredentials)
	}
	if c := key.AnthropicKeyConfig; c.HasWorkloadIdentity() && c.WorkloadIdentity.IdentitySource != nil {
		add("anthropic_key_config.workload_identity.identity_source.path", c.WorkloadIdentity.IdentitySource.Path)
	}
	if c := key.BedrockKeyConfig; c != nil {
		addBedrockEndpoints("bedrock_key_config.endpoints", c.Endpoints)
	}
	if c := key.BedrockMantleKeyConfig; c != nil {
		addBedrockEndpoints("bedrock_mantle_key_config.endpoints", c.Endpoints)
	}
	if c := key.SageMakerKeyConfig; c != nil && c.Endpoints != nil {
		add("sagemaker_key_config.endpoints.runtime", c.Endpoints.Runtime)
	}
	for alias, cfg := range key.Aliases {
		if cfg.AzureAliasCfg != nil {
			add("aliases."+alias+".endpoint", cfg.AzureAliasCfg.Endpoint)
		}
		if cfg.BasetenAliasCfg != nil {
			add("aliases."+alias+".deployment_url", cfg.BasetenAliasCfg.DeploymentURL)
		}
	}
	return targets
}

// changedDialTargets returns the sorted paths of dial targets next adds, removes or changes
// relative to old (nil on create, so every set target counts). Equality is SecretVar.Equals,
// so swapping an env or vault reference counts as a change even when the resolved value
// happens to match.
func changedDialTargets(old *schemas.Key, next schemas.Key) []string {
	nextTargets := keyDialTargets(next)
	oldTargets := map[string]*schemas.SecretVar{}
	if old != nil {
		oldTargets = keyDialTargets(*old)
	}
	var changed []string
	for name, v := range nextTargets {
		if !v.Equals(oldTargets[name]) {
			changed = append(changed, name)
		}
	}
	for name := range oldTargets {
		if _, ok := nextTargets[name]; !ok {
			changed = append(changed, name)
		}
	}
	slices.Sort(changed)
	return changed
}

// requireGenuineAuthForEndpointChange rejects a provider-key create/update that sets, moves
// or removes a dial target (see keyDialTargets) when the caller was only let through by the
// fail-open bypass (dashboard auth disabled/unconfigured), not by a real credential. The
// destination itself isn't inherently unsafe - self-hosted Ollama/vLLM on a loopback or
// private address is the normal, documented setup - the problem is that anyone
// unauthenticated can choose where Bifrost sends the key's credentials. oldKey is the
// persisted key on update and nil on create; an update that keeps every stored dial target
// passes, so bypassed callers can still edit weight, models and other non-endpoint fields.
// On rejection this sends the response and returns true; callers should return immediately.
func requireGenuineAuthForEndpointChange(ctx *fasthttp.RequestCtx, oldKey *schemas.Key, newKey schemas.Key) bool {
	if !isAuthBypassed(ctx) {
		return false
	}
	changed := changedDialTargets(oldKey, newKey)
	if len(changed) == 0 {
		return false
	}
	SendError(ctx, fasthttp.StatusForbidden, fmt.Sprintf("Changing where a provider key dials (%s) requires an authenticated admin session; dashboard auth is currently disabled or unconfigured. Enable dashboard authentication first.", strings.Join(changed, ", ")))
	return true
}

// validateVertexKeyAuth rejects Vertex keys that configure two identities at once: an
// aws_workload_identity block (AWS → GCP federation) together with a non-empty auth_credentials
// JSON. The core would silently prefer federation, and config.schema.json already refuses the
// combination for config.json, so the API applies the same rule instead of guessing.
func validateVertexKeyAuth(provider schemas.ModelProvider, key schemas.Key) error {
	if provider != schemas.Vertex || key.VertexKeyConfig == nil || key.VertexKeyConfig.AWSWorkloadIdentity == nil {
		return nil
	}
	cfg := key.VertexKeyConfig
	wif := cfg.AWSWorkloadIdentity
	// The block mirrors transports/config.schema.json: audience is required whenever the block is
	// present (an empty block is a broken federation config, not "no federation"), and a supplied
	// lifetime must sit within the IAM-accepted range.
	if !wif.Audience.IsSet() {
		return fmt.Errorf("vertex_key_config.aws_workload_identity.audience is required: set the workload identity pool provider resource name, or remove the aws_workload_identity block")
	}
	if l := wif.TokenLifetimeSeconds; l != 0 && (l < 600 || l > 43200) {
		return fmt.Errorf("vertex_key_config.aws_workload_identity.token_lifetime_seconds must be between 600 and 43200, got %d", l)
	}
	if cfg.AuthCredentials.IsSet() {
		return fmt.Errorf("vertex_key_config.auth_credentials must be empty when vertex_key_config.aws_workload_identity is configured: a key authenticates with either a credentials JSON or AWS workload identity federation, not both")
	}
	return nil
}

// rejectUnknownOAuthKeyConfigFields gives the API the strictness config.schema.json already
// has for oauth_key_config (additionalProperties: false). sonic drops unknown fields, so a
// misspelled "scope" would otherwise save a block that never requests its scopes and only
// fails at the first token exchange. Only the oauth block is checked: the rest of the key
// keeps its lenient decoding.
func rejectUnknownOAuthKeyConfigFields(body []byte) error {
	raw := gjson.GetBytes(body, "oauth_key_config")
	if !raw.Exists() || raw.Type == gjson.Null {
		return nil
	}
	decoder := json.NewDecoder(strings.NewReader(raw.Raw))
	decoder.DisallowUnknownFields()
	var cfg schemas.OAuthKeyConfig
	if err := decoder.Decode(&cfg); err != nil {
		return fmt.Errorf("oauth_key_config: %s", strings.TrimPrefix(err.Error(), "json: "))
	}
	return nil
}

// rejectUnknownAnthropicKeyConfigFields is rejectUnknownOAuthKeyConfigFields for
// anthropic_key_config, which config.schema.json also closes: a misspelled workspace_id would
// otherwise save a block that silently mints for the rule's default workspace.
func rejectUnknownAnthropicKeyConfigFields(body []byte) error {
	raw := gjson.GetBytes(body, "anthropic_key_config")
	if !raw.Exists() || raw.Type == gjson.Null {
		return nil
	}
	decoder := json.NewDecoder(strings.NewReader(raw.Raw))
	decoder.DisallowUnknownFields()
	var cfg schemas.AnthropicKeyConfig
	if err := decoder.Decode(&cfg); err != nil {
		return fmt.Errorf("anthropic_key_config: %s", strings.TrimPrefix(err.Error(), "json: "))
	}
	return nil
}
