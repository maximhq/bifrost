package modelcatalog

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
)

type BatchCostDetails = datasheet.BatchCostDetails

type (
	// VideoPricingDimensions is the request+response pricing basis for one video
	// job. See the datasheet type for why it is captured at submission.
	VideoPricingDimensions = datasheet.VideoPricingDimensions
	VideoCostDetails       = datasheet.VideoCostDetails
)

// GetModelCapabilityEntryForModel returns capability metadata for a
// (model, provider) pair. Alias lookups try the canonical model name, wire
// model ID, and original alias key in that order. Within each model, chat,
// responses, then text-completion entries are preferred.
func (mc *ModelCatalog) GetModelCapabilityEntryForModel(model string, provider schemas.ModelProvider) *PricingEntry {
	if alias, ok := mc.keyconf.ResolveAlias(provider, model); ok {
		if alias.Config.ModelName != nil && *alias.Config.ModelName != "" {
			if entry := mc.datasheet.GetCapabilityEntry(*alias.Config.ModelName, provider); entry != nil {
				return entry
			}
		}
		if entry := mc.datasheet.GetCapabilityEntry(alias.Config.ModelID, provider); entry != nil {
			return entry
		}
	}
	return mc.datasheet.GetCapabilityEntry(model, provider)
}

// naceListingPrice publishes a price only when every contributing key would
// use the same datasheet row. Different serving targets may still share an
// explicit contract, but cannot fall back to the same ambiguous alias name.
func (mc *ModelCatalog) naceListingPrice(model string, sources schemas.ListingSources) *PricingEntry {
	var price *PricingEntry
	var firstName, firstTarget string
	allExplicit := true
	differentTargets := false
	for i, source := range sources {
		target := strings.ToLower(cmp.Or(source.CanonicalSlug, source.WireAlias, model))
		if i == 0 {
			firstTarget = target
		}
		differentTargets = differentTargets || target != firstTarget
		var resolved string
		for _, name := range [...]string{source.ConfiguredName, source.CanonicalSlug, source.WireAlias, model} {
			if name == "" {
				continue
			}
			if entry := mc.GetPricingEntryForModel(name, schemas.Nace); entry != nil {
				resolved, price = name, entry
				break
			}
		}
		rowName := strings.ToLower(resolved)
		if rowName == "" || (i > 0 && rowName != firstName) {
			return nil
		}
		firstName = rowName
		allExplicit = allExplicit && resolved == source.ConfiguredName
	}
	if differentTargets && !allExplicit {
		return nil
	}
	return price
}

// ModelBillingRate pairs the model ID used to match runtime overrides with
// the datasheet entry supplying its base rate.
type ModelBillingRate struct {
	Model string
	Base  *PricingEntry
}

type naceKeyListing struct {
	key        KeyConfigEntry
	listing    map[string]schemas.ListingSources
	discovered bool
}

// NaceModelDetailsPricing captures discovery and key configuration once per
// page. A native alias is sent to Nace under the advertised name. Only a
// configured key alias changes the wire ID used to match billing overrides.
func (mc *ModelCatalog) NaceModelDetailsPricing(unfiltered bool, keys []string) func(string) (*PricingEntry, []ModelBillingRate) {
	listings := mc.live.PricingByKey(schemas.Nace, unfiltered, keys)
	hasOverrides := mc.datasheet.HasPricingOverrides()
	var selected []naceKeyListing
	for _, key := range mc.KeyConfigEntries(schemas.Nace) {
		if len(keys) > 0 && !slices.Contains(keys, key.KeyID) {
			continue
		}
		listing, discovered := listings[key.KeyID]
		delete(listings, key.KeyID) // the outer map belongs to this snapshot
		if key.Enabled {
			selected = append(selected, naceKeyListing{key, listing, discovered})
		}
	}
	for _, listing := range listings {
		selected = append(selected, naceKeyListing{listing: listing, discovered: true})
	}
	return func(model string) (*PricingEntry, []ModelBillingRate) {
		type candidate struct {
			wire   string
			source schemas.ListingPricing
		}
		var candidates []candidate
		var sources schemas.ListingSources
		published := slices.ContainsFunc(selected, func(k naceKeyListing) bool { return len(k.listing[model]) > 0 })
		for _, k := range selected {
			rows := k.listing[model]
			if len(rows) == 0 && published && k.discovered {
				continue
			}
			wire := model
			allowed := true
			if len(rows) == 0 || hasOverrides {
				allowed = k.key.Allowed.IsAllowed(model) && !k.key.Blacklisted.IsBlocked(model)
				if len(rows) == 0 && !allowed {
					continue
				}
				var alias *schemas.AliasConfig
				if allowed {
					alias = k.key.Aliases.ResolveConfig(model)
				}
				if alias != nil {
					wire = alias.ModelID
				}
				if len(rows) == 0 {
					rows = schemas.ListingSources{naceAliasPrice(alias)}
				}
			}
			if len(sources) == 0 {
				sources = rows
			} else {
				sources = sources.With(rows)
			}
			if hasOverrides && allowed {
				for _, row := range rows {
					c := candidate{wire, row}
					if !slices.Contains(candidates, c) {
						candidates = append(candidates, c)
					}
				}
			}
		}
		if len(sources) == 0 {
			sources = schemas.ListingSources{{}}
		}
		base := mc.naceListingPrice(model, sources)
		if !hasOverrides || (len(candidates) == 0 && len(selected) > 0) {
			return base, nil
		}
		if len(candidates) == 0 {
			return base, []ModelBillingRate{{Model: model, Base: base}}
		}
		rates := make([]ModelBillingRate, 0, len(candidates))
		for _, c := range candidates {
			entry := base
			if base == nil && len(sources) > 1 {
				entry = mc.naceListingPrice(model, schemas.ListingSources{c.source})
			}
			rates = append(rates, ModelBillingRate{Model: c.wire, Base: entry})
		}
		return base, rates
	}
}

func naceAliasPrice(alias *schemas.AliasConfig) schemas.ListingPricing {
	var source schemas.ListingPricing
	if alias != nil {
		source.WireAlias = alias.ModelID
		if alias.ModelName != nil {
			source.ConfiguredName = *alias.ModelName
		}
	}
	return source
}

// GetMaxOutputTokens returns the datasheet max_output_tokens for a
// (model, provider) pair, or 0 when the catalog has none. Memoized per catalog
// generation, misses included: on a miss the capability lookup scans the whole
// sheet, which is too slow to repeat on every request.
func (mc *ModelCatalog) GetMaxOutputTokens(model string, provider schemas.ModelProvider) int {
	if mc == nil || model == "" {
		return 0
	}
	compute := func() int {
		if entry := mc.GetModelCapabilityEntryForModel(model, provider); entry != nil && entry.MaxOutputTokens != nil {
			return *entry.MaxOutputTokens
		}
		return 0
	}
	// "Nothing known" (0) is kept only for catalogNegativeTTL, so model names nobody serves do not
	// accumulate.
	return mc.maxOutputTokens.GetOrCompute(livestore.EncodeKey(string(provider), model), func() (int, time.Duration, bool) {
		tokens := compute()
		// So is a cap found for a name the provider does not list, such as a version suffix on a
		// listed model: callers can send any number of those.
		if tokens == 0 || !mc.listedFor(provider, model) {
			return tokens, catalogNegativeTTL, true
		}
		return tokens, 0, true
	})
}

// GetCatalogPricingOverrides returns the scoped pricing overrides relevant to
// a management-catalog row: the global/provider-scope winner for mode (the
// pricing the UI shows as overridden) plus every override matching
// (model, provider) for informational display.
func (mc *ModelCatalog) GetCatalogPricingOverrides(model string, provider schemas.ModelProvider, mode string) CatalogPricingOverrides {
	return mc.datasheet.CatalogPricingOverrides(model, provider, mode)
}

// IsRequestTypeSupported preserves the historical (model, provider,
// requestType) signature; provider is ignored (the underlying datasheet
// index is keyed by model only).
func (mc *ModelCatalog) IsRequestTypeSupported(model string, provider schemas.ModelProvider, requestType schemas.RequestType) bool {
	return mc.datasheet.IsRequestTypeSupported(model, requestType)
}

func (mc *ModelCatalog) GetSupportedParameters(model string) []string {
	return mc.datasheet.GetSupportedParameters(model)
}

// ResolveModelParameters reads the model-parameters row for model, resolving
// provider-qualified or bare aliases to the datasheet's stored key (exact →
// provider-prefix-stripped → base model → provider-qualified variants).
func (mc *ModelCatalog) ResolveModelParameters(ctx context.Context, model string) (*configstoreTables.TableModelParameters, error) {
	return mc.datasheet.ResolveModelParameters(ctx, model)
}

func (mc *ModelCatalog) IsTextCompletionSupported(model string, provider schemas.ModelProvider) bool {
	return mc.datasheet.IsTextCompletionSupported(model, provider)
}

// GetPricingEntryForModel returns any pricing entry for the model across
// known modes. Used by the inference handler to enrich list-models responses.
func (mc *ModelCatalog) GetPricingEntryForModel(model string, provider schemas.ModelProvider) *PricingEntry {
	return mc.datasheet.GetPricingEntryForModel(model, provider)
}

// CalculateCost computes the dollar cost for a Bifrost response.
func (mc *ModelCatalog) CalculateCost(result *schemas.BifrostResponse, scopes *PricingLookupScopes) float64 {
	return mc.datasheet.CalculateCost(result, (*datasheet.LookupScopes)(scopes))
}

// SetIgnoreProviderCost toggles whether the provider's self-reported usage.cost
// is ignored, so the request is priced from the catalog and pricing overrides.
func (mc *ModelCatalog) SetIgnoreProviderCost(provider schemas.ModelProvider, ignore bool) {
	mc.datasheet.SetIgnoreProviderCost(provider, ignore)
}

// ReplaceIgnoreProviderCost resets the set of providers whose reported cost is ignored.
func (mc *ModelCatalog) ReplaceIgnoreProviderCost(providers []schemas.ModelProvider) {
	mc.datasheet.ReplaceIgnoreProviderCost(providers)
}

// IsProviderCostIgnored reports whether the provider's self-reported cost is ignored.
func (mc *ModelCatalog) IsProviderCostIgnored(provider schemas.ModelProvider) bool {
	if mc == nil {
		return false
	}
	return mc.datasheet.IsProviderCostIgnored(provider)
}

// CalculateCostBreakdown computes the per-category cost breakdown (input /
// output / cache) for a Bifrost response. Returns nil when there is no cost to
// record. TotalCost equals what CalculateCost returns for the same response.
func (mc *ModelCatalog) CalculateCostBreakdown(result *schemas.BifrostResponse, scopes *PricingLookupScopes) *schemas.BifrostCost {
	return mc.datasheet.CalculateCostBreakdown(result, (*datasheet.LookupScopes)(scopes))
}

// CalculateCostForUsage computes the dollar cost from a bare usage object when
// no full BifrostResponse is available — used to bill partial usage carried on
// a failed/cancelled request (BifrostError.ExtraFields.BilledUsage).
func (mc *ModelCatalog) CalculateCostForUsage(usage *schemas.BifrostLLMUsage, provider schemas.ModelProvider, model string, requestType schemas.RequestType, scopes *PricingLookupScopes) float64 {
	return mc.datasheet.CalculateCostForUsage(usage, provider, model, requestType, (*datasheet.LookupScopes)(scopes))
}

// CalculateCostBreakdownForUsage computes the per-category cost breakdown from a
// bare usage object when no full BifrostResponse is available. TotalCost equals
// what CalculateCostForUsage returns for the same usage.
func (mc *ModelCatalog) CalculateCostBreakdownForUsage(usage *schemas.BifrostLLMUsage, provider schemas.ModelProvider, model string, requestType schemas.RequestType, scopes *PricingLookupScopes) *schemas.BifrostCost {
	return mc.datasheet.CalculateCostBreakdownForUsage(usage, provider, model, requestType, (*datasheet.LookupScopes)(scopes))
}

// CalculateRoutingCallCost prices one routing-classification call — a
// semantic classification embed, or an llm classification completion when the
// call carries OutputTokens.
func (mc *ModelCatalog) CalculateRoutingCallCost(call schemas.BifrostRoutingCall, scopes *PricingLookupScopes) float64 {
	return mc.datasheet.RoutingCallCost(call, (*datasheet.LookupScopes)(scopes))
}

// CalculateGuardrailCost computes the aggregate cost of guardrail judge calls.
func (mc *ModelCatalog) CalculateGuardrailCost(metadata *schemas.BifrostGuardrailMetadata, scopes *PricingLookupScopes) float64 {
	return mc.datasheet.CalculateGuardrailCost(metadata, (*datasheet.LookupScopes)(scopes))
}

// CalculateCacheEmbeddingCost computes the semantic-cache embedding lookup cost.
func (mc *ModelCatalog) CalculateCacheEmbeddingCost(metadata *schemas.BifrostCacheMetadata, scopes *PricingLookupScopes) float64 {
	return mc.datasheet.CalculateCacheEmbeddingCost(metadata, (*datasheet.LookupScopes)(scopes))
}

// CalculateBatchCostDetailsForUsage computes batch cost and exposes the
// explicit batch rates used for durable accounting metadata.
func (mc *ModelCatalog) CalculateBatchCostDetailsForUsage(usage *schemas.BifrostLLMUsage, provider schemas.ModelProvider, model string, requestType schemas.RequestType, scopes *PricingLookupScopes) BatchCostDetails {
	return mc.datasheet.CalculateBatchCostDetailsForUsage(usage, provider, model, requestType, (*datasheet.LookupScopes)(scopes))
}

// UpsertModelPricingAttributes writes additional_attributes for every row
// matching (model, provider) and reloads the pricing cache.
func (mc *ModelCatalog) UpsertModelPricingAttributes(ctx context.Context, model string, provider schemas.ModelProvider, attrs map[string]string) (int64, error) {
	return mc.datasheet.UpsertModelPricingAttributes(ctx, model, provider, attrs)
}

// SetPricingOverrides replaces the overrides requests are priced with. A catalog
// from Init follows the live store's pricing overrides on its own; a test
// catalog, whose store loads nothing, sets them here.
func (mc *ModelCatalog) SetPricingOverrides(rows []configstoreTables.TablePricingOverride) error {
	return mc.datasheet.SetOverrides(rows)
}

// applyPricingOverrides prices requests with every override the live store
// holds, in the order the database lists them: creation time, then ID. A set
// that does not convert is logged and the previous set kept, as a reload that
// failed kept it.
func (mc *ModelCatalog) applyPricingOverrides() {
	var rows []configstoreTables.TablePricingOverride
	mc.store.Collections.PricingOverrides.Range(func(o *registry.PricingOverride) bool {
		rows = append(rows, o.TablePricingOverride)
		return true
	})
	slices.SortFunc(rows, func(a, b configstoreTables.TablePricingOverride) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	if err := mc.datasheet.SetOverrides(rows); err != nil {
		mc.logger.Error("failed to apply pricing overrides: %v", err)
	}
}

// CalculateVideoCostDetails prices a video job from its merged request/response
// dimensions, preferring a provider-reported cost over any catalog rate.
func (mc *ModelCatalog) CalculateVideoCostDetails(dims VideoPricingDimensions, provider schemas.ModelProvider, scopes *PricingLookupScopes) VideoCostDetails {
	return mc.datasheet.CalculateVideoCostDetails(dims, provider, (*datasheet.LookupScopes)(scopes))
}

// VideoDimensionsFromResponse reads the pricing dimensions a terminal video
// response reports; what it omits is filled from the dimensions captured at
// submission.
func VideoDimensionsFromResponse(resp *schemas.BifrostVideoGenerationResponse) VideoPricingDimensions {
	return datasheet.VideoDimensionsFromResponse(resp)
}
