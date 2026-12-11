package gnani

import (
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// Gnani has no models endpoint. Advertise the models supported by this adapter.
func (provider *GnaniProvider) ListModels(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return providerUtils.HandleMultipleListModelsRequests(ctx, keys, request, listModelsByKey)
}

func listModelsByKey(_ *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	pipeline := providerUtils.ListModelsPipeline{
		AllowedModels: key.Models, BlacklistedModels: key.BlacklistedModels, Aliases: key.Aliases,
		Unfiltered: request.Unfiltered, ProviderKey: schemas.Gnani, MatchFns: providerUtils.DefaultMatchFns(),
	}
	response := &schemas.BifrostListModelsResponse{Data: []schemas.Model{}}
	const advertisedModel = "evon-v3.5"
	included := make(map[string]bool)
	for _, match := range pipeline.FilterModel(advertisedModel) {
		model := schemas.Model{ID: string(schemas.Gnani) + "/" + match.ResolvedID}
		if match.AliasValue != "" {
			model.Alias = new(match.AliasValue)
		}
		response.Data = append(response.Data, model)
		included[strings.ToLower(match.ResolvedID)] = true
	}
	// A pattern can only name a concrete alias when the key lists it explicitly.
	for _, model := range pipeline.BackfillModels(included) {
		if model.Alias != nil && strings.EqualFold(*model.Alias, advertisedModel) {
			response.Data = append(response.Data, model)
		}
	}
	return response, nil
}
