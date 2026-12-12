package nace

import (
	"strings"
	"time"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// ListModels fetches the caller's live catalog and applies normal key filtering.
func (provider *NaceProvider) ListModels(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Nace, provider.customProviderConfig, schemas.ListModelsRequest); err != nil {
		return nil, err
	}
	return providerUtils.HandleMultipleListModelsRequests(ctx, keys, request, provider.listModelsByKey)
}

// listModelsByKey lists the Drex models that one key can use. The shared pipeline applies the
// key's allowed models, blacklisted models and aliases.
func (provider *NaceProvider) listModelsByKey(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	pipeline := &providerUtils.ListModelsPipeline{AllowedModels: key.Models, BlacklistedModels: key.BlacklistedModels, Aliases: key.Aliases, Unfiltered: request.Unfiltered, ProviderKey: provider.GetProviderKey(), MatchFns: providerUtils.DefaultMatchFns()}
	response := &schemas.BifrostListModelsResponse{Data: []schemas.Model{}}
	if pipeline.ShouldEarlyExit() {
		return response, nil
	}
	req, resp := fasthttp.AcquireRequest(), fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)
	provider.setHeaders(ctx, req, key)
	req.SetRequestURI(provider.buildRequestURL(ctx, "/v1/models", schemas.ListModelsRequest))
	req.Header.SetMethod("GET")
	latency, err, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if err != nil {
		return nil, err
	}
	headers := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)
	if resp.StatusCode() != fasthttp.StatusOK {
		return nil, providerUtils.EnrichError(ctx, parseNaceError(resp), nil, nil, false, provider.sendBackRawResponse, latency)
	}
	body, decodeErr := providerUtils.CheckAndDecodeBody(resp)
	if decodeErr != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, decodeErr)
	}
	var native NaceListModelsResponse
	if decodeErr := sonic.Unmarshal(body, &native); decodeErr != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, decodeErr)
	}
	var nativeByName map[string]NaceModel
	if len(key.Aliases) > 0 {
		nativeByName = make(map[string]NaceModel, len(native.Models))
		for _, model := range native.Models {
			nativeByName[model.Name] = model
		}
	}
	included := make(map[string]bool, len(native.Models))
	for _, model := range native.Models {
		for _, result := range pipeline.FilterModel(model.Name) {
			served := model
			wire := result.AliasValue
			if alias := key.Aliases.ResolveConfig(result.ResolvedID); alias != nil {
				wire = alias.ModelID
				if wire != model.Name {
					var ok bool
					if served, ok = nativeByName[wire]; !ok {
						served = NaceModel{Name: wire}
					}
				}
			}
			entry := ToBifrostModel(served, provider.GetProviderKey())
			if wire != "" {
				entry.Alias = schemas.Ptr(wire)
				if raw := nativeByName[result.ResolvedID]; raw.AliasFor != nil && *raw.AliasFor == wire && served.AliasFor == nil {
					// The configured alias reaches the canonical row directly.
					entry.CanonicalSlug = schemas.Ptr(wire)
				}
				// Both rows of a shadowed native name describe the same wire
				// alias; only retain a canonical slug the native rows agree on.
				if raw, ok := nativeByName[result.ResolvedID]; ok && raw.Name != served.Name && entry.CanonicalSlug != nil &&
					(raw.AliasFor == nil || *raw.AliasFor != *entry.CanonicalSlug) {
					entry.CanonicalSlug = nil
				}
			}
			entry.ID = string(provider.GetProviderKey()) + "/" + result.ResolvedID
			response.Data = append(response.Data, entry)
			included[strings.ToLower(result.ResolvedID)] = true
		}
	}
	for _, backfilled := range pipeline.BackfillModels(included) {
		modelID := strings.TrimPrefix(backfilled.ID, string(provider.GetProviderKey())+"/")
		if backfilled.Alias != nil {
			modelID = *backfilled.Alias
		}
		entry := ToBifrostModel(NaceModel{Name: modelID}, provider.GetProviderKey())
		entry.ID, entry.Name, entry.Alias = backfilled.ID, backfilled.Name, backfilled.Alias
		response.Data = append(response.Data, entry)
	}
	// Capture the pricing name before merging keys. A provider-wide alias
	// index cannot tell which key actually contributed a filtered row.
	for i := range response.Data {
		row := &response.Data[i]
		name := strings.TrimPrefix(row.ID, string(provider.GetProviderKey())+"/")
		if key.Models.IsAllowed(name) && !key.BlacklistedModels.IsBlocked(name) {
			if alias := key.Aliases.ResolveConfig(name); alias != nil && alias.ModelName != nil {
				row.ConfiguredPricingName = *alias.ModelName
			}
		}
	}
	response.ExtraFields.Latency = latency.Milliseconds()
	response.ExtraFields.ProviderResponseHeaders = headers
	return response, nil
}

// ToBifrostModel preserves native catalog metadata. The gateway enriches limits and pricing from its datasheet.
func ToBifrostModel(native NaceModel, provider schemas.ModelProvider) schemas.Model {
	entry := schemas.Model{ID: string(provider) + "/" + native.Name, Name: schemas.Ptr(native.Name), Alias: native.AliasFor, CanonicalSlug: native.AliasFor, Description: schemas.Ptr(native.Description), OwnedBy: schemas.Ptr("nace"), SupportedMethods: []string{"decisions"}}
	if date, err := time.Parse("2006-01-02", native.ReleaseDate); err == nil {
		entry.Created = schemas.Ptr(date.Unix())
	}
	entry.IsDeprecated = strings.HasPrefix(native.Description, "Retired on ")
	if extra, err := providerUtils.MarshalSorted(native); err == nil {
		entry.ProviderExtra = extra
	}
	return entry
}
