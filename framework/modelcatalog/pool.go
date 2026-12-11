// Editing the model pool. These methods are the push surface server.go
// orchestrates against — fetched list-models responses go into live,
// configstore key edits go into keyconfig, and the composed pool is what
// the read methods in models.go return.
package modelcatalog

import (
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/modelcatalog/live"
)

// UpsertLive caches one (provider, keyID, unfiltered) list-models response.
func (mc *ModelCatalog) UpsertLive(provider schemas.ModelProvider, keyID string, unfiltered bool, models []string) {
	mc.live.Upsert(provider, keyID, unfiltered, models, nil)
}

// UpsertLiveFromResponse extracts model IDs from a BifrostListModelsResponse
// (parsing "provider/model" prefixes, filtering by provider match,
// deduplicating) and pushes them into the live cache. A nil resp is a no-op
// so callers can't accidentally clear an existing cache entry by handing in
// a missing response.
func (mc *ModelCatalog) UpsertLiveFromResponse(provider schemas.ModelProvider, keyID string, unfiltered bool, resp *schemas.BifrostListModelsResponse) {
	if resp == nil {
		return
	}
	mc.live.UpsertEntry(provider, keyID, unfiltered, extractLiveEntry(resp, provider))
}

// LiveGeneration returns the live cache's invalidation counter for the
// provider. Read it before issuing a list-models fetch and pass it back to
// UpsertLiveFromResponseIfCurrent when the response lands.
func (mc *ModelCatalog) LiveGeneration(provider schemas.ModelProvider) uint64 {
	return mc.live.Generation(provider)
}

// UpsertLiveFromResponseIfCurrent is UpsertLiveFromResponse with a staleness
// guard: the write is dropped, and false returned, if the provider was
// invalidated (key deleted or disabled, provider removed, entries pruned)
// after gen was read. A nil resp is a no-op and also reports false, matching
// UpsertLiveFromResponse's "never clear a cache entry with a missing
// response" contract.
func (mc *ModelCatalog) UpsertLiveFromResponseIfCurrent(provider schemas.ModelProvider, keyID string, unfiltered bool, resp *schemas.BifrostListModelsResponse, gen uint64) bool {
	if resp == nil {
		return false
	}
	return mc.live.UpsertEntryIfCurrent(provider, keyID, unfiltered, extractLiveEntry(resp, provider), gen)
}

// InvalidateLive drops both filtered + unfiltered live entries for one key.
func (mc *ModelCatalog) InvalidateLive(provider schemas.ModelProvider, keyID string) {
	mc.live.Invalidate(provider, keyID)
}

// InvalidateLiveProvider drops all live entries for a provider.
func (mc *ModelCatalog) InvalidateLiveProvider(provider schemas.ModelProvider) {
	mc.live.InvalidateProvider(provider)
}

// RetainLiveKeys prunes the provider's live entries down to the keys in keep,
// leaving those keys' cached models in place. Used before a re-fetch so a
// failed list-models call cannot empty a catalog that was valid a moment ago.
func (mc *ModelCatalog) RetainLiveKeys(provider schemas.ModelProvider, keep map[string]struct{}) {
	mc.live.RetainKeys(provider, keep)
}

// SetKeyConfigForProvider replaces the keyconfig snapshot for one provider.
// A provider left with no routable key serves no model.
func (mc *ModelCatalog) SetKeyConfigForProvider(provider schemas.ModelProvider, keys []schemas.Key) {
	mc.keyconf.SetProvider(provider, keys)
}

// SetKeyConfigForKeylessProvider is SetKeyConfigForProvider for a custom
// provider configured as keyless (is_key_less): with no keys it serves any model.
func (mc *ModelCatalog) SetKeyConfigForKeylessProvider(provider schemas.ModelProvider, keys []schemas.Key) {
	mc.keyconf.SetKeylessProvider(provider, keys)
}

// ReplaceKeyConfig atomically resets the keyconfig snapshot for all providers.
// keyless names the custom providers configured as keyless (is_key_less).
func (mc *ModelCatalog) ReplaceKeyConfig(snapshot map[schemas.ModelProvider][]schemas.Key, keyless ...schemas.ModelProvider) {
	mc.keyconf.Replace(snapshot, keyless...)
}

// RemoveKeyConfigForProvider drops keyconfig state for the provider.
func (mc *ModelCatalog) RemoveKeyConfigForProvider(provider schemas.ModelProvider) {
	mc.keyconf.RemoveProvider(provider)
}

// KeyConfigEntries returns the per-key entries for one provider (used by
// orchestration to know which keys to fan list-models calls across).
func (mc *ModelCatalog) KeyConfigEntries(provider schemas.ModelProvider) []KeyConfigEntry {
	return mc.keyconf.EntriesFor(provider)
}

// ResolveAlias returns which key owns an alias on the provider and its
// AliasConfig.
func (mc *ModelCatalog) ResolveAlias(provider schemas.ModelProvider, model string) (AliasOwner, bool) {
	return mc.keyconf.ResolveAlias(provider, model)
}

// KeysAllowingModel returns the IDs of enabled keys that can serve the model.
func (mc *ModelCatalog) KeysAllowingModel(provider schemas.ModelProvider, model string) []string {
	return mc.keyconf.KeysAllowingModel(provider, model)
}

// AllowedModelsForProvider returns the aggregated whitelist for the
// provider (union of enabled keys' Models minus per-key blacklists, or
// ["*"] when any key is unrestricted). Used by the load balancer to know
// what each provider can serve without re-walking the configstore.
func (mc *ModelCatalog) AllowedModelsForProvider(provider schemas.ModelProvider) schemas.WhiteList {
	return mc.keyconf.AllowedFor(provider)
}

// BlacklistedModelsForProvider returns the intersection of enabled keys'
// BlacklistedModels for the provider — a model is included only when every
// enabled key blacklists it.
func (mc *ModelCatalog) BlacklistedModelsForProvider(provider schemas.ModelProvider) schemas.BlackList {
	return mc.keyconf.BlacklistedFor(provider)
}

// ConfiguredProviders returns every provider with at least one entry in
// keyconfig. Used by the load balancer's provider selection where the
// configured-provider set is the routing-eligible universe.
func (mc *ModelCatalog) ConfiguredProviders() []schemas.ModelProvider {
	return mc.keyconf.Providers()
}

// extractLiveEntry flattens a list-models response into bare model
// identifiers, filtering entries whose ID prefix doesn't match the
// requested provider. It retains provider-reported creation times and canonical alias targets.
func extractLiveEntry(resp *schemas.BifrostListModelsResponse, provider schemas.ModelProvider) live.Entry {
	if resp == nil {
		return live.Entry{}
	}
	seen := make(map[string]struct{}, len(resp.Data))
	entry := live.Entry{Models: make([]string, 0, len(resp.Data))}
	for _, m := range resp.Data {
		parsedProvider, parsedModel := schemas.ParseModelString(m.ID, "")
		if parsedProvider != "" && parsedProvider != provider {
			continue
		}
		if m.Created != nil && *m.Created > entry.Created[parsedModel] {
			if entry.Created == nil {
				entry.Created = make(map[string]int64)
			}
			entry.Created[parsedModel] = *m.Created
		}
		target := ""
		if m.CanonicalSlug != nil && *m.CanonicalSlug != parsedModel {
			target = *m.CanonicalSlug
		}
		if _, ok := seen[parsedModel]; ok {
			// A collision cannot identify one serving model. Once removed,
			// later rows must not restore the first (or last) target.
			if entry.CanonicalSlugs[parsedModel] != target {
				delete(entry.CanonicalSlugs, parsedModel)
			}
			continue
		}
		seen[parsedModel] = struct{}{}
		entry.Models = append(entry.Models, parsedModel)
		if target != "" {
			if entry.CanonicalSlugs == nil {
				entry.CanonicalSlugs = make(map[string]string)
			}
			entry.CanonicalSlugs[parsedModel] = target
		}
	}
	return entry
}

// LiveCanonicalSlugs returns the native targets advertised in the selected key listings.
func (mc *ModelCatalog) LiveCanonicalSlugs(provider schemas.ModelProvider, unfiltered bool, keys []string) map[string]string {
	return mc.live.CanonicalSlugs(provider, unfiltered, keys)
}
