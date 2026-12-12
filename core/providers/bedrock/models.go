package bedrock

import (
	"strings"

	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// BedrockRerankRequest is the Bedrock Agent Runtime rerank request body.
type BedrockRerankRequest struct {
	Queries                []BedrockRerankQuery          `json:"queries"`
	Sources                []BedrockRerankSource         `json:"sources"`
	RerankingConfiguration BedrockRerankingConfiguration `json:"rerankingConfiguration"`
	NextToken              *string                       `json:"nextToken,omitempty"`
}

// GetExtraParams implements RequestBodyWithExtraParams.
func (*BedrockRerankRequest) GetExtraParams() map[string]interface{} {
	return nil
}

const (
	bedrockRerankQueryTypeText            = "TEXT"
	bedrockRerankSourceTypeInline         = "INLINE"
	bedrockRerankInlineDocumentTypeText   = "TEXT"
	bedrockRerankInlineDocumentTypeJSON   = "JSON"
	bedrockRerankConfigurationTypeBedrock = "BEDROCK_RERANKING_MODEL"

	// bedrockRerankChunksPerQuery is how many document chunks AWS bills as a single rerank query.
	bedrockRerankChunksPerQuery = 100
)

type BedrockRerankQuery struct {
	Type      string               `json:"type"`
	TextQuery BedrockRerankTextRef `json:"textQuery"`
}

type BedrockRerankSource struct {
	Type                 string                    `json:"type"`
	InlineDocumentSource BedrockRerankInlineSource `json:"inlineDocumentSource"`
}

type BedrockRerankInlineSource struct {
	Type         string                  `json:"type"`
	TextDocument *BedrockRerankTextValue `json:"textDocument,omitempty"`
	JSONDocument map[string]interface{}  `json:"jsonDocument,omitempty"`
}

type BedrockRerankTextRef struct {
	Text string `json:"text"`
}

type BedrockRerankTextValue struct {
	Text string `json:"text"`
}

type BedrockRerankingConfiguration struct {
	Type                          string                             `json:"type"`
	BedrockRerankingConfiguration BedrockRerankingModelConfiguration `json:"bedrockRerankingConfiguration"`
}

type BedrockRerankingModelConfiguration struct {
	ModelConfiguration BedrockRerankModelConfiguration `json:"modelConfiguration"`
	NumberOfResults    *int                            `json:"numberOfResults,omitempty"`
}

type BedrockRerankModelConfiguration struct {
	ModelARN                     string                 `json:"modelArn"`
	AdditionalModelRequestFields map[string]interface{} `json:"additionalModelRequestFields,omitempty"`
}

// BedrockRerankResponse is the Bedrock Agent Runtime rerank response body.
type BedrockRerankResponse struct {
	Results   []BedrockRerankResult `json:"results"`
	NextToken *string               `json:"nextToken,omitempty"`
}

type BedrockRerankResult struct {
	Index          int                            `json:"index"`
	RelevanceScore float64                        `json:"relevanceScore"`
	Document       *BedrockRerankResponseDocument `json:"document,omitempty"`
}

type BedrockRerankResponseDocument struct {
	Type         string                  `json:"type,omitempty"`
	TextDocument *BedrockRerankTextValue `json:"textDocument,omitempty"`
	JSONDocument map[string]interface{}  `json:"jsonDocument,omitempty"`
}

// ToBifrostModels filters ListFoundationModels output through the key's pipeline and marks each
// kept ID (exact case) in included. It does not backfill: listModelsByKey backfills once after every source.
func (response *BedrockListModelsResponse) ToBifrostModels(providerKey schemas.ModelProvider, pipeline *providerUtils.ListModelsPipeline, included map[string]bool) []schemas.Model {
	if response == nil {
		return nil
	}

	models := make([]schemas.Model, 0, len(response.ModelSummaries))
	for _, model := range response.ModelSummaries {
		for _, result := range pipeline.FilterModel(model.ModelID) {
			if included[result.ResolvedID] {
				continue
			}
			modelEntry := schemas.Model{
				ID:      string(providerKey) + "/" + result.ResolvedID,
				Name:    schemas.Ptr(model.ModelName),
				OwnedBy: schemas.Ptr(model.ProviderName),
				Architecture: &schemas.Architecture{
					InputModalities:  model.InputModalities,
					OutputModalities: model.OutputModalities,
				},
			}
			if result.AliasValue != "" {
				modelEntry.Alias = schemas.Ptr(result.AliasValue)
			}
			models = append(models, modelEntry)
			included[result.ResolvedID] = true
		}
	}
	return models
}

// ToBifrostModels converts ListInferenceProfiles output into Bifrost models keyed by
// the profile ID ("us.anthropic.claude-…", "global.…"), so cross-region IDs a key can invoke are
// listed next to the bare foundation-model IDs. Metadata is inherited from the profile's
// foundation model when foundationModels has it. requireFoundationModel drops profiles whose
// foundation model is absent, which carries ListFoundationModels' by* filters over to profiles.
// It skips IDs already in included, marks the ones it keeps, and does not backfill.
func (response *BedrockListInferenceProfilesResponse) ToBifrostModels(providerKey schemas.ModelProvider, pipeline *providerUtils.ListModelsPipeline, included map[string]bool, foundationModels map[string]*BedrockModel, requireFoundationModel bool) []schemas.Model {
	if response == nil {
		return nil
	}

	models := make([]schemas.Model, 0, len(response.InferenceProfileSummaries))
	for _, profile := range response.InferenceProfileSummaries {
		if profile.InferenceProfileID == "" || (profile.Status != "" && profile.Status != "ACTIVE") {
			continue
		}
		var foundation *BedrockModel
		for _, m := range profile.Models {
			if idx := strings.LastIndex(m.ModelArn, "foundation-model/"); idx >= 0 {
				if fm, ok := foundationModels[m.ModelArn[idx+len("foundation-model/"):]]; ok {
					foundation = fm
					break
				}
			}
		}
		if foundation == nil && requireFoundationModel {
			continue
		}
		for _, result := range pipeline.FilterModel(profile.InferenceProfileID) {
			if included[result.ResolvedID] {
				continue
			}
			modelEntry := schemas.Model{
				ID: string(providerKey) + "/" + result.ResolvedID,
			}
			if profile.InferenceProfileName != "" {
				modelEntry.Name = new(profile.InferenceProfileName)
			}
			if foundation != nil {
				modelEntry.OwnedBy = new(foundation.ProviderName)
				modelEntry.Architecture = &schemas.Architecture{
					InputModalities:  foundation.InputModalities,
					OutputModalities: foundation.OutputModalities,
				}
			}
			if result.AliasValue != "" {
				modelEntry.Alias = new(result.AliasValue)
			}
			models = append(models, modelEntry)
			included[result.ResolvedID] = true
		}
	}
	return models
}

// toBifrostMantleModels filters the Mantle /v1/models catalog through the key's pipeline, with the
// same entry shape as the OpenAI converter. It skips IDs already in included and does not backfill.
func toBifrostMantleModels(response *openai.OpenAIListModelsResponse, providerKey schemas.ModelProvider, pipeline *providerUtils.ListModelsPipeline, included map[string]bool) []schemas.Model {
	if response == nil {
		return nil
	}

	models := make([]schemas.Model, 0, len(response.Data))
	for _, model := range response.Data {
		for _, result := range pipeline.FilterModel(model.ID) {
			if included[result.ResolvedID] {
				continue
			}
			entry := schemas.Model{
				ID:            string(providerKey) + "/" + result.ResolvedID,
				Created:       model.Created,
				OwnedBy:       new(model.OwnedBy),
				ContextLength: model.ContextWindow,
			}
			if result.AliasValue != "" {
				entry.Alias = new(result.AliasValue)
			}
			models = append(models, entry)
			included[result.ResolvedID] = true
		}
	}
	return models
}
