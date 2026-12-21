package typesafe

import (
	"strings"

	"github.com/bytedance/sonic"

	schemas "github.com/maximhq/bifrost/core/schemas"
)

// typesafeDefaultBaseURL is the default Typesafe API host.
const typesafeDefaultBaseURL = "https://api.typesafe.ai"

// typesafeSystemOnePath is the single evaluation endpoint for the System One
// model class; every jev model is served by it, selected via the request's
// model field.
const typesafeSystemOnePath = "/v1/systemone"

// typesafeModelsPath is the native model-listing endpoint.
const typesafeModelsPath = "/v1/models"

// typesafeImagesHeader turns on images and box questions, which Typesafe serves
// only to requests that send it.
const typesafeImagesHeader = "TypeSafe-Danger-Zone-Images"

// typesafeImagesHeaderAllowed reports whether the provider may send
// typesafeImagesHeader: it does unless its Beta Headers settings turn it off,
// stored in network_config.beta_header_overrides under the header's lowercased
// name.
func typesafeImagesHeaderAllowed(overrides map[string]bool) bool {
	allowed, set := overrides[strings.ToLower(typesafeImagesHeader)]
	return !set || allowed
}

// SetImagesHeader adds typesafeImagesHeader to headers when the request needs it and
// overrides (the provider's network_config.beta_header_overrides) do not turn it off.
// Gateways that serve Typesafe models on a systemone route require it too.
func SetImagesHeader(headers map[string]string, request *schemas.BifrostDecisionRequest, overrides map[string]bool) {
	if usesTypesafeImages(request) && typesafeImagesHeaderAllowed(overrides) {
		headers[typesafeImagesHeader] = "true"
	}
}

// TypesafeNativeModel is one entry of the native model-listing shape.
type TypesafeNativeModel struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	ReleaseDate string `json:"release_date,omitempty"`
}

// TypesafeNativeListModelsResponse is the native model-listing shape of
// GET /v1/models, served on /typesafe/v1/models.
type TypesafeNativeListModelsResponse struct {
	Models []TypesafeNativeModel `json:"models"`
}

// ToTypesafeNativeListModelsResponse converts a Bifrost model listing into the
// native shape, restoring bare upstream model names. Description and
// release_date come from the upstream entry the provider carried on
// ProviderExtra; a model the endpoint did not list carries neither.
func ToTypesafeNativeListModelsResponse(resp *schemas.BifrostListModelsResponse) *TypesafeNativeListModelsResponse {
	native := &TypesafeNativeListModelsResponse{Models: []TypesafeNativeModel{}}
	if resp == nil {
		return native
	}
	for _, model := range resp.Data {
		// IDs are "<provider>/<name>", where provider is "typesafe" or the
		// custom provider's name; the native shape carries the bare name.
		name := model.ID
		if _, bare, ok := strings.Cut(model.ID, "/"); ok {
			name = bare
		}
		entry := TypesafeNativeModel{Name: name}
		var upstream TypesafeNativeModel
		if len(model.ProviderExtra) > 0 && sonic.Unmarshal(model.ProviderExtra, &upstream) == nil {
			entry.Description = upstream.Description
			entry.ReleaseDate = upstream.ReleaseDate
		}
		native.Models = append(native.Models, entry)
	}
	return native
}
