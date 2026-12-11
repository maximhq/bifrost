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
		description := nonEmptyPtr(model.Description)
		for _, result := range pipeline.FilterModel(model.ID) {
			resolvedKey := strings.ToLower(result.ResolvedID)
			if included[resolvedKey] {
				continue
			}
			entry := schemas.Model{
				ID:              string(providerKey) + "/" + result.ResolvedID,
				Name:            schemas.Ptr(model.DisplayName),
				Description:     description,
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

// ToAnthropicListModelsResponse converts a Bifrost list-models response to the Anthropic Models API shape.
// max_input_tokens falls back to context_length for providers that only report the latter.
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
	descRanks := make([]int, 0, len(response.Data))
	for _, model := range response.Data {
		_, modelID := schemas.ParseModelString(model.ID, schemas.Anthropic)
		displayName, nameRank := listModelDisplayName(&model, modelID)
		description, descRank := listModelDescription(&model)
		if i, ok := indexByID[modelID]; ok {
			existing := &anthropicResponse.Data[i]
			if nameRank > nameRanks[i] {
				existing.DisplayName = displayName
				nameRanks[i] = nameRank
			}
			if descRank > descRanks[i] {
				existing.Description = description
				descRanks[i] = descRank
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
		// Many providers only report ContextLength; clients such as Claude Code read
		// max_input_tokens to size the context window, so fall back to it (the OpenAI
		// converter does the same in the other direction).
		if anthropicModel.MaxInputTokens == nil && model.ContextLength != nil {
			anthropicModel.MaxInputTokens = model.ContextLength
		}
		if model.Created != nil {
			anthropicModel.CreatedAt = time.Unix(*model.Created, 0)
		}
		indexByID[modelID] = len(anthropicResponse.Data)
		nameRanks = append(nameRanks, nameRank)
		descRanks = append(descRanks, descRank)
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
	generated := reported == "" || reported == modelID || nameGeneratedFromID(reported, modelID)
	if !generated {
		return reported, 2
	}
	if model.NormalizedName != nil && *model.NormalizedName != "" {
		return *model.NormalizedName, 1
	}
	return reported, 0
}

// nameGeneratedFromID reports whether name is the id's tokens split on "-" or "_" and joined with spaces (what ToDisplayName produces), without allocating.
func nameGeneratedFromID(name, id string) bool {
	isSep := func(c byte) bool { return c == '-' || c == '_' }
	i, j := 0, 0
	for {
		for i < len(id) && isSep(id[i]) {
			i++
		}
		for j < len(name) && name[j] == ' ' {
			j++
		}
		if i == len(id) || j == len(name) {
			return i == len(id) && j == len(name)
		}
		si, sj := i, j
		for i < len(id) && !isSep(id[i]) {
			i++
		}
		for j < len(name) && name[j] != ' ' {
			j++
		}
		if !strings.EqualFold(id[si:i], name[sj:j]) {
			return false
		}
	}
}

// listModelDescription prefers the catalog description attribute over a provider-reported one; higher rank wins on duplicates.
func listModelDescription(model *schemas.Model) (string, int) {
	if desc := strings.TrimSpace(model.AdditionalAttributes["description"]); desc != "" {
		return desc, 2
	}
	if model.Description != nil {
		if desc := strings.TrimSpace(*model.Description); desc != "" {
			return desc, 1
		}
	}
	return "", 0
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
			Description:     nonEmptyPtr(model.Description),
			Created:         schemas.Ptr(model.CreatedAt.Unix()),
			MaxInputTokens:  model.MaxInputTokens,
			MaxOutputTokens: model.MaxTokens,
			ProviderExtra:   model.Capabilities,
		},
	}
}

// nonEmptyPtr returns the trimmed string as a pointer, or nil when it is blank.
func nonEmptyPtr(s string) *string {
	if s = strings.TrimSpace(s); s == "" {
		return nil
	}
	return &s
}
