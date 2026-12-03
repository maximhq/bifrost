package anthropic

import (
	"strings"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

func (response *AnthropicListModelsResponse) ToBifrostListModelsResponse(providerKey schemas.ModelProvider, allowedModels schemas.WhiteList, blacklistedModels schemas.BlackList, aliases schemas.KeyAliases, unfiltered bool) *schemas.BifrostListModelsResponse {
	if response == nil {
		return nil
	}

	bifrostResponse := &schemas.BifrostListModelsResponse{
		Data:    make([]schemas.Model, 0, len(response.Data)),
		FirstID: response.FirstID,
		LastID:  response.LastID,
		HasMore: schemas.Ptr(response.HasMore),
	}

	// Map Anthropic's cursor-based pagination to Bifrost's token-based pagination.
	// If there are more results, set next_page_token to last_id for the next request.
	if response.HasMore && response.LastID != nil {
		bifrostResponse.NextPageToken = *response.LastID
	}

	pipeline := &providerUtils.ListModelsPipeline{
		AllowedModels:     allowedModels,
		BlacklistedModels: blacklistedModels,
		Aliases:           aliases,
		Unfiltered:        unfiltered,
		ProviderKey:       providerKey,
		MatchFns:          providerUtils.DefaultMatchFns(),
	}
	if pipeline.ShouldEarlyExit() {
		return bifrostResponse
	}

	included := make(map[string]bool)

	for _, model := range response.Data {
		for _, result := range pipeline.FilterModel(model.ID) {
			resolvedKey := strings.ToLower(result.ResolvedID)
			if included[resolvedKey] {
				continue
			}
			entry := schemas.Model{
				ID:              string(providerKey) + "/" + result.ResolvedID,
				Name:            schemas.Ptr(model.DisplayName),
				Created:         schemas.Ptr(model.CreatedAt.Unix()),
				MaxInputTokens:  model.MaxInputTokens,
				MaxOutputTokens: model.MaxTokens,
				ProviderExtra:   model.Capabilities,
			}
			if result.AliasValue != "" {
				entry.Alias = schemas.Ptr(result.AliasValue)
			}
			bifrostResponse.Data = append(bifrostResponse.Data, entry)
			included[resolvedKey] = true
		}
	}

	bifrostResponse.Data = append(bifrostResponse.Data,
		pipeline.BackfillModels(included)...)

	return bifrostResponse
}

func ToAnthropicListModelsResponse(response *schemas.BifrostListModelsResponse) *AnthropicListModelsResponse {
	if response == nil {
		return nil
	}

	anthropicResponse := &AnthropicListModelsResponse{
		Data: make([]AnthropicModel, 0, len(response.Data)),
	}
	if response.FirstID != nil {
		anthropicResponse.FirstID = response.FirstID
	}
	if response.LastID != nil {
		anthropicResponse.LastID = response.LastID
	}
	if response.HasMore != nil {
		anthropicResponse.HasMore = *response.HasMore
	}

	// The provider prefix is stripped, so several providers can serve the same id; keep one row per id.
	indexByID := make(map[string]int, len(response.Data))
	nameRanks := make([]int, 0, len(response.Data))
	for _, model := range response.Data {
		_, modelID := schemas.ParseModelString(model.ID, schemas.Anthropic)
		displayName, nameRank := listModelDisplayName(&model, modelID)
		description := listModelDescription(&model)
		if i, ok := indexByID[modelID]; ok {
			existing := &anthropicResponse.Data[i]
			if nameRank > nameRanks[i] {
				existing.DisplayName = displayName
				nameRanks[i] = nameRank
			}
			if existing.Description == "" {
				existing.Description = description
			}
			continue
		}
		anthropicModel := AnthropicModel{
			ID:             modelID,
			Type:           "model",
			DisplayName:    displayName,
			Description:    description,
			MaxInputTokens: model.MaxInputTokens,
			MaxTokens:      model.MaxOutputTokens,
			Capabilities:   model.ProviderExtra,
		}
		if model.Created != nil {
			anthropicModel.CreatedAt = time.Unix(*model.Created, 0)
		}
		indexByID[modelID] = len(anthropicResponse.Data)
		nameRanks = append(nameRanks, nameRank)
		anthropicResponse.Data = append(anthropicResponse.Data, anthropicModel)
	}

	return anthropicResponse
}

// listModelDisplayName picks the catalog display_name attribute, then a provider-reported name, then the catalog base-model name; higher rank wins on duplicates.
func listModelDisplayName(model *schemas.Model, modelID string) (string, int) {
	if name := strings.TrimSpace(model.AdditionalAttributes["display_name"]); name != "" {
		return name, 3
	}
	var reported string
	if model.Name != nil {
		reported = strings.TrimSpace(*model.Name)
	}
	// Names generated from the id ("Claude Fable 5 1") lose to the catalog name ("Claude Fable 5.1").
	generated := reported == "" || reported == modelID || reported == providerUtils.ToDisplayName(modelID)
	if !generated {
		return reported, 2
	}
	if model.NormalizedName != nil && *model.NormalizedName != "" {
		return *model.NormalizedName, 1
	}
	return reported, 0
}

// listModelDescription prefers the catalog description attribute over a provider-reported one.
func listModelDescription(model *schemas.Model) string {
	if desc := strings.TrimSpace(model.AdditionalAttributes["description"]); desc != "" {
		return desc
	}
	if model.Description != nil {
		return strings.TrimSpace(*model.Description)
	}
	return ""
}

// ToBifrostModelRetrieveResponse converts an Anthropic model object to a Bifrost model retrieve response
func (model *AnthropicModel) ToBifrostModelRetrieveResponse(providerKey schemas.ModelProvider) *schemas.BifrostModelRetrieveResponse {
	if model == nil {
		return nil
	}

	return &schemas.BifrostModelRetrieveResponse{
		Model: schemas.Model{
			ID:              string(providerKey) + "/" + model.ID,
			Name:            schemas.Ptr(model.DisplayName),
			Created:         schemas.Ptr(model.CreatedAt.Unix()),
			MaxInputTokens:  model.MaxInputTokens,
			MaxOutputTokens: model.MaxTokens,
			ProviderExtra:   model.Capabilities,
		},
	}
}
