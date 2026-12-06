package cliproxyapi

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
)

// Credentials lists Bifrost virtual keys in CPA's credential shape. A virtual key
// is the Bifrost object that carries budgets, rate limits and provider access, so
// it is the closest equivalent to a CPA account whose quota T3 Code reads.
func (p *Plugin) Credentials(ctx context.Context) (CredentialsResponse, error) {
	keys, err := p.store.GetVirtualKeys(ctx)
	if err != nil {
		return CredentialsResponse{}, fmt.Errorf("list virtual keys: %w", err)
	}
	now := time.Now()
	files := make([]CredentialFile, 0, len(keys))
	for i := range keys {
		vk := &keys[i]
		file := CredentialFile{
			ID:        vk.ID,
			AuthIndex: vk.ID,
			Name:      vk.Name,
			Provider:  firstProvider(vk),
			Status:    "ready",
			Source:    "bifrost",
		}
		if !vk.IsActiveValue() {
			file.Status = "disabled"
			file.StatusMessage = "inactive"
			file.Disabled = true
		}
		if vk.IsExpiredAt(now) {
			file.Status = "unavailable"
			file.StatusMessage = "expired"
			file.Unavailable = true
		}
		if vk.AssignedUser != nil && vk.AssignedUser.Email != "" {
			file.Email = vk.AssignedUser.Email
		}
		files = append(files, file)
	}
	return CredentialsResponse{Files: files}, nil
}

// CredentialModels lists the models a virtual key may use, in CPA's shape. The
// models come from Bifrost's catalog for each provider the key allows, narrowed by
// that provider config's allow-list and deny-list.
func (p *Plugin) CredentialModels(ctx context.Context, id string) (ModelsResponse, error) {
	vk, err := p.store.GetVirtualKey(ctx, id)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			return ModelsResponse{}, ErrNotFound
		}
		return ModelsResponse{}, fmt.Errorf("read virtual key: %w", err)
	}
	return ModelsResponse{Models: toModels(p.modelsFor(vk))}, nil
}

// ResetCooldown reports that CPA's cooldown reset has no OSS Bifrost equivalent.
// Quota failures are classified per request and discarded with it, so there is
// no persisted cooldown to clear. The credential is still resolved first so a
// missing id answers 404 rather than looking like a bad request.
func (p *Plugin) ResetCooldown(ctx context.Context, authIndex string) (ResetResponse, error) {
	if _, err := p.store.GetVirtualKey(ctx, authIndex); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			return ResetResponse{}, ErrNotFound
		}
		return ResetResponse{}, fmt.Errorf("read virtual key: %w", err)
	}
	return ResetResponse{}, fmt.Errorf("%w: Bifrost has no persisted per-key cooldown state", ErrUnsupportedReset)
}

func firstProvider(vk *tables.TableVirtualKey) string {
	if vk == nil || len(vk.ProviderConfigs) == 0 {
		return "bifrost"
	}
	return vk.ProviderConfigs[0].Provider
}

func toModels(names []string) []Model {
	models := make([]Model, 0, len(names))
	for _, name := range names {
		models = append(models, Model{ID: name})
	}
	return models
}

func (p *Plugin) modelsFor(vk *tables.TableVirtualKey) []string {
	if vk == nil {
		return []string{}
	}
	seen := make(map[string]struct{})
	for i := range vk.ProviderConfigs {
		pc := &vk.ProviderConfigs[i]
		var candidates []string
		if p.catalog != nil {
			candidates = p.catalog.GetModelsForProvider(schemas.ModelProvider(pc.Provider))
		} else {
			// Without a catalog the key's allow-list is the only known set of models.
			candidates = append(candidates, []string(pc.AllowedModels)...)
		}
		for _, model := range candidates {
			if !modelAllowed(model, pc.AllowedModels, pc.BlacklistedModels) {
				continue
			}
			if _, ok := seen[model]; ok {
				continue
			}
			seen[model] = struct{}{}
		}
	}
	models := make([]string, 0, len(seen))
	for model := range seen {
		models = append(models, model)
	}
	sort.Strings(models)
	return models
}

func modelAllowed(model string, allowed schemas.WhiteList, blacklisted schemas.BlackList) bool {
	if model == "" || model == "*" {
		return false
	}
	if len(blacklisted) > 0 {
		for _, blocked := range blacklisted {
			if blocked == "*" || blocked == model {
				return false
			}
		}
	}
	if len(allowed) == 0 {
		// Deny-by-default: a provider config with no allow-list allows no models.
		return false
	}
	for _, name := range allowed {
		if name == "*" || name == model {
			return true
		}
	}
	return false
}
