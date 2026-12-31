package gnani

import (
	"slices"
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

var advertisedModels = []string{"evon-v3.5", "prisma-v2.5", "prisma-v3.0", "timbre-v2.5", "timbre-v3.0", "vachana-vc-v1"}

// Gnani has no models endpoint. Advertise the models supported by this adapter.
func (provider *GnaniProvider) ListModels(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return providerUtils.HandleMultipleListModelsRequests(ctx, keys, request, listModelsByKey)
}

func listModelsByKey(_ *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	const prefix = string(schemas.Gnani) + "/"
	response := &schemas.BifrostListModelsResponse{Data: make([]schemas.Model, 0, len(advertisedModels))}
	if request.Unfiltered {
		for _, id := range advertisedModels {
			response.Data = append(response.Data, schemas.Model{ID: prefix + id})
		}
		return response, nil
	}
	pipeline := providerUtils.ListModelsPipeline{
		AllowedModels: key.Models, BlacklistedModels: key.BlacklistedModels, Aliases: key.Aliases,
		ProviderKey: schemas.Gnani, MatchFns: providerUtils.DefaultMatchFns(),
	}
	if pipeline.ShouldEarlyExit() {
		return response, nil
	}
	hasModel := func(target string) bool {
		return slices.ContainsFunc(advertisedModels, func(id string) bool { return strings.EqualFold(id, target) })
	}
	included := make(map[string]bool)
	addModel := func(name string, model schemas.Model) {
		normalized := strings.ToLower(name)
		if included[normalized] {
			return
		}
		// Inference resolves aliases before sending the request, even when the alias is an upstream ID.
		if alias := key.Aliases.ResolveConfig(name); alias != nil {
			if !hasModel(alias.ModelID) {
				return
			}
			model.Alias = new(alias.ModelID)
		} else if !hasModel(name) {
			return
		}
		included[normalized] = true
		response.Data = append(response.Data, model)
	}
	for _, id := range advertisedModels {
		for _, match := range pipeline.FilterModel(id) {
			addModel(match.ResolvedID, schemas.Model{ID: prefix + match.ResolvedID})
		}
	}
	// A pattern can only name a concrete alias when the key lists it explicitly.
	for _, model := range pipeline.BackfillModels(included) {
		addModel(strings.TrimPrefix(model.ID, prefix), model)
	}
	return response, nil
}
