package gnani

import (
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
	for _, id := range []string{"evon-v3.5", "timbre-v2.5", "timbre-v3.0"} {
		for _, match := range pipeline.FilterModel(id) {
			model := schemas.Model{ID: string(schemas.Gnani) + "/" + match.ResolvedID}
			if match.AliasValue != "" {
				model.Alias = new(match.AliasValue)
			}
			response.Data = append(response.Data, model)
		}
	}
	return response, nil
}
