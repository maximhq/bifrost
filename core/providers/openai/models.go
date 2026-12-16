package openai

import (
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// ToBifrostListModelsResponse converts an OpenAI list models response to a Bifrost list models response
func (response *OpenAIListModelsResponse) ToBifrostListModelsResponse(providerKey schemas.ModelProvider, allowedModels schemas.WhiteList, blacklistedModels schemas.BlackList, aliases schemas.KeyAliases, unfiltered bool) *schemas.BifrostListModelsResponse {
	if response == nil {
		return nil
	}

	bifrostResponse := &schemas.BifrostListModelsResponse{
		Data: make([]schemas.Model, 0, len(response.Data)),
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
			entry := schemas.Model{
				ID:                  string(providerKey) + "/" + result.ResolvedID,
				Created:             model.Created,
				OwnedBy:             schemas.Ptr(model.OwnedBy),
				ContextLength:       model.ContextWindow,
				Architecture:        model.Architecture.bifrostArchitecture(),
				Pricing:             model.Pricing.bifrostPricing(),
				SupportedParameters: model.SupportedParameters,
			}
			if result.AliasValue != "" {
				entry.Alias = schemas.Ptr(result.AliasValue)
			}
			bifrostResponse.Data = append(bifrostResponse.Data, entry)
			included[strings.ToLower(result.ResolvedID)] = true
		}
	}

	bifrostResponse.Data = append(bifrostResponse.Data,
		pipeline.BackfillModels(included)...)

	return bifrostResponse
}

// ToBifrostModelRetrieveResponse converts an OpenAI model object to a Bifrost model retrieve response
func (model *OpenAIModel) ToBifrostModelRetrieveResponse(providerKey schemas.ModelProvider) *schemas.BifrostModelRetrieveResponse {
	if model == nil {
		return nil
	}

	return &schemas.BifrostModelRetrieveResponse{
		Model: schemas.Model{
			ID:                  string(providerKey) + "/" + model.ID,
			Created:             model.Created,
			OwnedBy:             schemas.Ptr(model.OwnedBy),
			ContextLength:       model.ContextWindow,
			ShutdownDate:        model.ShutdownDate,
			Architecture:        model.Architecture.bifrostArchitecture(),
			Pricing:             model.Pricing.bifrostPricing(),
			SupportedParameters: model.SupportedParameters,
		},
	}
}

// ToOpenAIModelRetrieveResponse converts a Bifrost model retrieve response to an OpenAI model object.
// The ID keeps its provider prefix so this surface agrees with ToOpenAIListModelsResponse.
func ToOpenAIModelRetrieveResponse(response *schemas.BifrostModelRetrieveResponse) *OpenAIModel {
	if response == nil {
		return nil
	}

	openaiModel := &OpenAIModel{
		ID:                  response.ID,
		Object:              "model",
		Created:             response.Created,
		ShutdownDate:        response.ShutdownDate,
		Architecture:        (*OpenAIModelArchitecture)(response.Architecture),
		Pricing:             (*OpenAIModelPricing)(response.Pricing),
		SupportedParameters: response.SupportedParameters,
	}
	if response.OwnedBy != nil {
		openaiModel.OwnedBy = *response.OwnedBy
	}
	if response.ContextLength != nil {
		openaiModel.ContextWindow = response.ContextLength
	} else if response.MaxInputTokens != nil {
		openaiModel.ContextWindow = response.MaxInputTokens // Fallback to MaxInputTokens if ContextLength is not set
	}
	return openaiModel
}

// ToOpenAIListModelsResponse converts a Bifrost list models response to an OpenAI list models response
func ToOpenAIListModelsResponse(response *schemas.BifrostListModelsResponse) *OpenAIListModelsResponse {
	if response == nil {
		return nil
	}
	openaiResponse := &OpenAIListModelsResponse{
		Object: "list",
		Data:   make([]OpenAIModel, 0, len(response.Data)),
	}
	for _, model := range response.Data {
		openaiModel := OpenAIModel{
			ID:                  model.ID,
			Object:              "model",
			Architecture:        (*OpenAIModelArchitecture)(model.Architecture),
			Pricing:             (*OpenAIModelPricing)(model.Pricing),
			SupportedParameters: model.SupportedParameters,
		}
		if model.Created != nil {
			openaiModel.Created = model.Created
		}
		if model.OwnedBy != nil {
			openaiModel.OwnedBy = *model.OwnedBy
		}
		if model.ContextLength != nil {
			openaiModel.ContextWindow = model.ContextLength
		} else if model.MaxInputTokens != nil {
			openaiModel.ContextWindow = model.MaxInputTokens // Fallback to MaxInputTokens if ContextLength is not set
		}

		openaiResponse.Data = append(openaiResponse.Data, openaiModel)

	}
	return openaiResponse
}
