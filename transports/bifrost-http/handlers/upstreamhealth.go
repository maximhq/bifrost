package handlers

import (
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/plugins/governance"
)

// UpstreamHealthSource returns the gateway's current per provider/model upstream health of the
// providers include accepts, every provider for a nil include
// (bifrost.Bifrost.UpstreamHealthSnapshot).
type UpstreamHealthSource func(now time.Time, include func(schemas.ModelProvider) bool) []schemas.UpstreamHealth

// ModelConfigMatcher reports whether a model config for (configModel, configProvider) governs a
// request for model on provider sent through the keys keyIDs allows, the way inference resolves a
// request's model limits: by the model's canonical and base names and the models those keys'
// aliases map it to.
type ModelConfigMatcher func(configModel string, configProvider *string, provider schemas.ModelProvider, model string, keyIDs schemas.WhiteList) bool

// ModelAccessCheck reports whether a provider config with allowed and blacklisted models lets a
// request for model on provider through, sent through the keys keyIDs allows, the way inference
// decides it: by name through the model catalog, or as a key alias those keys map to an allowed
// model, and refused when the name or a model those keys' aliases map it to is blacklisted.
type ModelAccessCheck func(provider schemas.ModelProvider, model string, allowed schemas.WhiteList, blacklisted schemas.BlackList, keyIDs schemas.WhiteList) bool

// SetUpstreamHealthSource wires the snapshot the virtual-key quota endpoint reports as
// upstream_health. Without it the field is reported empty.
func (h *GovernanceHandler) SetUpstreamHealthSource(source UpstreamHealthSource) {
	h.upstreamHealth = source
}

// KeylessProviderCheck reports whether a provider serves requests without provider keys (a
// keyless custom provider), so a provider config's key restriction does not apply to it.
type KeylessProviderCheck func(provider schemas.ModelProvider) bool

// SetKeylessProviderCheck wires how upstream_health tells keyless providers apart. Without it
// every provider is treated as requiring keys.
func (h *GovernanceHandler) SetKeylessProviderCheck(keyless KeylessProviderCheck) {
	h.keylessProvider = keyless
}

// SetModelConfigMatcher wires how upstream_health matches the key's per-model limits to a pair.
// Without it a limit applies only to the model's catalog-independent canonical spelling.
func (h *GovernanceHandler) SetModelConfigMatcher(match ModelConfigMatcher) {
	h.modelConfigMatcher = match
}

// SetModelAccessCheck wires how upstream_health decides which of a provider config's pairs the key
// reaches. Without it a pair is reached when the config's lists allow its model by name.
func (h *GovernanceHandler) SetModelAccessCheck(check ModelAccessCheck) {
	h.modelAccessCheck = check
}

// canonicalModelConfigMatch is the matcher used without the governance store: a limit applies to
// the model it names, in any spelling that canonicalises to it.
func canonicalModelConfigMatch(configModel string, configProvider *string, _ schemas.ModelProvider, model string, _ schemas.WhiteList) bool {
	return governance.CanonicalModelConfigName(configModel, configProvider) == governance.CanonicalModelConfigName(model, configProvider)
}

// literalModelAccess is the access check used without the governance store: the lists decide the
// model by the name it was dispatched under.
func literalModelAccess(_ schemas.ModelProvider, model string, allowed schemas.WhiteList, blacklisted schemas.BlackList, _ schemas.WhiteList) bool {
	return allowed.IsAllowed(model) && !blacklisted.IsBlocked(model)
}

// vkReachableProviders returns the snapshot filter for a key: nil (every provider) when it allows
// all providers, otherwise the providers it has a config for. vkUpstreamHealth decides the rest;
// this only spares reading pairs no config can reach.
func vkReachableProviders(providerConfigs []configstoreTables.TableVirtualKeyProviderConfig, allowAllProviders bool) func(schemas.ModelProvider) bool {
	if allowAllProviders {
		return nil
	}
	return func(provider schemas.ModelProvider) bool {
		for i := range providerConfigs {
			if schemas.ModelProvider(providerConfigs[i].Provider) == provider {
				return true
			}
		}
		return false
	}
}

// allProviderKeys is the key restriction on a provider granted by allow_all_providers: none.
var allProviderKeys = schemas.WhiteList{"*"}

// vkUpstreamHealth returns the upstream health of the provider/model pairs the virtual key
// can reach, with each pair's EffectiveRemainingFraction narrowed by the static budgets and rate
// limits the key has on that provider (from its provider config, or from providerWide, the
// provider-scoped "*" model configs, which inference enforces on a provider allow_all_providers
// grants without a provider config), on that model under it (with or without a provider
// config), and on that model across all providers (a model config with no provider, which
// governance enforces on every provider). A pair is reachable through a provider config whose
// model lists let it through (access decides, as inference does, through the keys the config
// allows) and that allows at least one key (any config on a provider keyless says needs none),
// or, when the key allows all providers, through any provider it names no config for: inference
// grants those with every model. Every pair in the snapshot was dispatched to, so its provider is
// configured. match decides which per-model limits govern a pair, through the keys the key's
// provider config allows (every key on a provider granted by allow_all_providers). Limits are
// read at now, the snapshot's time.
func vkUpstreamHealth(now time.Time, snapshot []schemas.UpstreamHealth, providerConfigs []configstoreTables.TableVirtualKeyProviderConfig, allowAllProviders bool, models, providerWide []quotaModelUsage, match ModelConfigMatcher, access ModelAccessCheck, keyless KeylessProviderCheck) []schemas.UpstreamHealth {
	out := make([]schemas.UpstreamHealth, 0, len(snapshot))
	for _, entry := range snapshot {
		var pc *configstoreTables.TableVirtualKeyProviderConfig
		for i := range providerConfigs {
			if schemas.ModelProvider(providerConfigs[i].Provider) == entry.Provider {
				pc = &providerConfigs[i]
				break
			}
		}
		if pc == nil && !allowAllProviders {
			continue
		}
		keyIDs := allProviderKeys
		if pc != nil {
			keyIDs = pc.KeyIDs()
			// A config that allows no keys (deny-by-default) serves nothing on a provider that
			// needs keys; a keyless provider skips key selection, so the restriction does not apply.
			if len(keyIDs) == 0 && (keyless == nil || !keyless(entry.Provider)) {
				continue
			}
			if !access(entry.Provider, entry.Model, pc.AllowedModels, pc.BlacklistedModels, keyIDs) {
				continue
			}
		} else if !access(entry.Provider, entry.Model, allProviderKeys, nil, allProviderKeys) {
			// allow_all_providers grants every model on a provider it names no config for, but
			// the provider's own keys must still serve the model.
			continue
		}
		if entry.Available {
			if pc != nil {
				entry.EffectiveRemainingFraction = min(entry.EffectiveRemainingFraction, staticRemainingFraction(pc.Budgets, pc.RateLimit, now))
				for j := range pc.ModelBudgets {
					if mb := &pc.ModelBudgets[j]; match(mb.ModelName, &pc.Provider, entry.Provider, entry.Model, keyIDs) {
						entry.EffectiveRemainingFraction = min(entry.EffectiveRemainingFraction, staticRemainingFraction(mb.Budgets, mb.RateLimit, now))
					}
				}
			} else {
				// A provider config carries the provider-wide limits already (collectVKModelUsage
				// hydrates them into it); without one they live only in the "*" model configs.
				for j := range providerWide {
					if w := &providerWide[j]; *w.Provider == string(entry.Provider) {
						entry.EffectiveRemainingFraction = min(entry.EffectiveRemainingFraction, staticRemainingFraction(w.Budgets, w.RateLimit, now))
					}
				}
			}
			for j := range models {
				// A provider-scoped config can exist without a provider config (on a provider
				// allow_all_providers grants); one that has a provider config is also in
				// pc.ModelBudgets, and folding it twice changes nothing.
				if m := &models[j]; (m.Provider == nil || *m.Provider == string(entry.Provider)) && match(m.ModelName, m.Provider, entry.Provider, entry.Model, keyIDs) {
					entry.EffectiveRemainingFraction = min(entry.EffectiveRemainingFraction, staticRemainingFraction(m.Budgets, m.RateLimit, now))
				}
			}
		}
		out = append(out, entry)
	}
	return out
}

// staticRemainingFraction is the smallest remaining fraction at now across budgets and the token
// and request dimensions of a rate limit; 1 when none is capped. A budget or counter whose reset
// window has closed while its usage still counts that window is left out, as inference skips it
// (governance.BudgetWindowClosed, governance.RateLimitWindowsClosed) until the reset sweep runs.
func staticRemainingFraction(budgets []configstoreTables.TableBudget, rateLimit *configstoreTables.TableRateLimit, now time.Time) float64 {
	remaining := 1.0
	capped := func(used, limit float64) {
		if limit <= 0 {
			remaining = 0
			return
		}
		remaining = min(remaining, max(0, 1-used/limit))
	}
	for i := range budgets {
		if governance.BudgetWindowClosed(&budgets[i], now) {
			continue
		}
		capped(budgets[i].CurrentUsage, budgets[i].EffectiveMaxLimit())
	}
	if rateLimit != nil {
		tokensClosed, requestsClosed := governance.RateLimitWindowsClosed(rateLimit, now)
		if rateLimit.TokenMaxLimit != nil && !tokensClosed {
			capped(float64(rateLimit.TokenCurrentUsage), float64(*rateLimit.TokenMaxLimit))
		}
		if rateLimit.RequestMaxLimit != nil && !requestsClosed {
			capped(float64(rateLimit.RequestCurrentUsage), float64(*rateLimit.RequestMaxLimit))
		}
	}
	return remaining
}
