package ollama

import (
	"strings"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// OllamaListModelsResponse is the response from Ollama's native GET /api/tags endpoint.
type OllamaListModelsResponse struct {
	Models []OllamaListModel `json:"models"`
}

// OllamaListModel is one model entry in Ollama's native model catalog.
type OllamaListModel struct {
	Name         string             `json:"name"`
	Model        string             `json:"model"`
	ModifiedAt   time.Time          `json:"modified_at"`
	Size         int64              `json:"size"`
	Digest       string             `json:"digest"`
	Details      OllamaModelDetails `json:"details"`
	Capabilities []string           `json:"capabilities"`
}

// OllamaModelDetails carries the model metadata nested under details in /api/tags.
type OllamaModelDetails struct {
	ParentModel       string   `json:"parent_model"`
	Format            string   `json:"format"`
	Family            string   `json:"family"`
	Families          []string `json:"families"`
	ParameterSize     string   `json:"parameter_size"`
	QuantizationLevel string   `json:"quantization_level"`
	ContextLength     int      `json:"context_length"`
	EmbeddingLength   int      `json:"embedding_length"`
	Runner            string   `json:"runner"`
}

// ToBifrostListModelsResponse converts Ollama's native catalog into Bifrost's model list.
func (response *OllamaListModelsResponse) ToBifrostListModelsResponse(providerKey schemas.ModelProvider, allowedModels schemas.WhiteList, blacklistedModels schemas.BlackList, aliases schemas.KeyAliases, unfiltered bool) *schemas.BifrostListModelsResponse {
	if response == nil {
		return nil
	}

	bifrostResponse := &schemas.BifrostListModelsResponse{
		Data: make([]schemas.Model, 0, len(response.Models)),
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

	for _, model := range response.Models {
		modelID := model.Model
		if modelID == "" {
			modelID = model.Name
		}
		if modelID == "" {
			continue
		}

		for _, result := range pipeline.FilterModel(modelID) {
			key := strings.ToLower(result.ResolvedID)
			if included[key] {
				// A self-alias can arrive after its raw ID. Keep one entry with the alias.
				if result.AliasValue != "" {
					id := string(providerKey) + "/" + result.ResolvedID
					for i := range bifrostResponse.Data {
						if strings.EqualFold(bifrostResponse.Data[i].ID, id) {
							bifrostResponse.Data[i].Alias = schemas.Ptr(result.AliasValue)
							break
						}
					}
				}
				continue
			}
			supportedMethods, supportedParameters, supportsVision := ollamaModelCapabilities(model.Capabilities)
			entry := schemas.Model{
				ID:                  string(providerKey) + "/" + result.ResolvedID,
				OwnedBy:             schemas.Ptr(ollamaModelOwner(modelID)),
				SupportedMethods:    supportedMethods,
				SupportedParameters: supportedParameters,
			}
			if supportsVision {
				entry.Architecture = &schemas.Architecture{InputModalities: []string{"text", "image"}}
			}
			if model.Name != "" {
				entry.Name = schemas.Ptr(model.Name)
			}
			if !model.ModifiedAt.IsZero() {
				entry.Created = schemas.Ptr(model.ModifiedAt.Unix())
			}
			if model.Details.ContextLength > 0 {
				entry.ContextLength = schemas.Ptr(model.Details.ContextLength)
			}
			if result.AliasValue != "" {
				entry.Alias = schemas.Ptr(result.AliasValue)
			}
			bifrostResponse.Data = append(bifrostResponse.Data, entry)
			included[key] = true
		}
	}

	bifrostResponse.Data = append(bifrostResponse.Data,
		pipeline.BackfillModels(included)...)

	return bifrostResponse
}

// ollamaModelCapabilities separates callable request types from feature metadata.
func ollamaModelCapabilities(capabilities []string) ([]string, []string, bool) {
	var methods []string
	var parameters []string
	supportsVision := false

	for _, capability := range capabilities {
		switch capability {
		case "completion":
			if methods == nil {
				methods = make([]string, 0, 7)
			}
			methods = appendUniqueString(methods, string(schemas.ChatCompletionRequest))
			methods = appendUniqueString(methods, string(schemas.ChatCompletionStreamRequest))
			methods = appendUniqueString(methods, string(schemas.ResponsesRequest))
			methods = appendUniqueString(methods, string(schemas.ResponsesStreamRequest))
			methods = appendUniqueString(methods, string(schemas.TextCompletionRequest))
			methods = appendUniqueString(methods, string(schemas.TextCompletionStreamRequest))
		case "embedding":
			methods = appendUniqueString(methods, string(schemas.EmbeddingRequest))
		case "decision":
			methods = appendUniqueString(methods, string(schemas.DecisionRequest))
		case "tools", "thinking":
			parameters = appendUniqueString(parameters, capability)
		case "vision":
			supportsVision = true
		}
	}

	return methods, parameters, supportsVision
}

// appendUniqueString appends value to values unless it is already there.
func appendUniqueString(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

// ollamaModelOwner derives the owner namespace the same way Ollama's OpenAI-compatible
// model list does: unqualified model names belong to library, while qualified names use
// the namespace segment before the model name.
func ollamaModelOwner(modelID string) string {
	parts := strings.Split(modelID, "/")
	if len(parts) >= 2 && parts[len(parts)-2] != "" {
		return parts[len(parts)-2]
	}
	return "library"
}
