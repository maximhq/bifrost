package openrouter

import (
	"regexp"
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// OpenRouter serves image models, FLUX among them, only through its dedicated images
// endpoint (POST /api/v1/images). The body is not OpenAI's /v1/images/generations: usage is
// reported as prompt/completion tokens plus a billed cost, images carry a media_type, and
// reference images go in input_references. So the request and response are converted here
// rather than through the OpenAI image handler.

// openRouterImagesPath is the images endpoint, relative to the provider base URL.
const openRouterImagesPath = "/v1/images"

// openRouterGenerationIDHeader carries the id of the generation, which the response body omits.
const openRouterGenerationIDHeader = "x-generation-id"

// OpenRouterImageGenerationRequest is the body of POST /api/v1/images.
type OpenRouterImageGenerationRequest struct {
	Model             string                   `json:"model"`
	Prompt            string                   `json:"prompt"`
	N                 *int                     `json:"n,omitempty"`
	Size              *string                  `json:"size,omitempty"`
	AspectRatio       *string                  `json:"aspect_ratio,omitempty"`
	Quality           *string                  `json:"quality,omitempty"`
	Background        *string                  `json:"background,omitempty"`
	OutputFormat      *string                  `json:"output_format,omitempty"`
	OutputCompression *int                     `json:"output_compression,omitempty"`
	ResponseFormat    *string                  `json:"response_format,omitempty"`
	Seed              *int                     `json:"seed,omitempty"`
	User              *string                  `json:"user,omitempty"`
	InputReferences   []OpenRouterImageContent `json:"input_references,omitempty"`
	ExtraParams       map[string]interface{}   `json:"-"`
}

// OpenRouterImageContent is an image reference in OpenRouter's content-part shape.
type OpenRouterImageContent struct {
	Type     string                `json:"type"`
	ImageURL OpenRouterImageSource `json:"image_url"`
}

// OpenRouterImageSource holds the URL or base64 data URL of a reference image.
type OpenRouterImageSource struct {
	URL string `json:"url"`
}

// GetExtraParams implements providerUtils.RequestBodyWithExtraParams.
func (r *OpenRouterImageGenerationRequest) GetExtraParams() map[string]interface{} {
	return r.ExtraParams
}

// OpenRouterImageGenerationResponse is the body OpenRouter returns for POST /api/v1/images.
type OpenRouterImageGenerationResponse struct {
	Created   int64                   `json:"created,omitempty"`
	ExpiresAt int64                   `json:"expires_at,omitempty"`
	Data      []OpenRouterImageResult `json:"data"`
	Usage     *OpenRouterImageUsage   `json:"usage,omitempty"`
}

// OpenRouterImageResult is one generated image: inline base64 bytes, or a signed URL when
// the request asked for response_format "url" and OpenRouter issued one.
type OpenRouterImageResult struct {
	B64JSON   string `json:"b64_json,omitempty"`
	URL       string `json:"url,omitempty"`
	MediaType string `json:"media_type,omitempty"`
}

// OpenRouterImageUsage is the usage block of an images response. Cost is the amount
// OpenRouter billed in USD.
type OpenRouterImageUsage struct {
	PromptTokens            int                           `json:"prompt_tokens"`
	CompletionTokens        int                           `json:"completion_tokens"`
	TotalTokens             int                           `json:"total_tokens"`
	CompletionTokensDetails *OpenRouterImageTokensDetails `json:"completion_tokens_details,omitempty"`
	Cost                    *float64                      `json:"cost,omitempty"`
}

// OpenRouterImageTokensDetails breaks the completion tokens down by modality.
type OpenRouterImageTokensDetails struct {
	ImageTokens     *int `json:"image_tokens,omitempty"`
	ReasoningTokens *int `json:"reasoning_tokens,omitempty"`
}

// ToOpenRouterImageGenerationRequest converts a Bifrost image generation request to the
// OpenRouter images request. Parameters OpenRouter's endpoint has no field for (moderation,
// style, negative prompt, inference steps, partial images) are not sent; anything
// provider-specific can still be sent through ExtraParams.
func ToOpenRouterImageGenerationRequest(request *schemas.BifrostImageGenerationRequest) (*OpenRouterImageGenerationRequest, error) {
	if request == nil || request.Input == nil || strings.TrimSpace(request.Input.Prompt) == "" {
		return nil, providerUtils.InvalidRequestErrorf("prompt is required for image generation")
	}

	body := &OpenRouterImageGenerationRequest{
		Model:  request.Model,
		Prompt: request.Input.Prompt,
	}

	if params := request.Params; params != nil {
		body.N = params.N
		body.Size = openRouterImageSize(params.Size)
		body.AspectRatio = params.AspectRatio
		body.Quality = params.Quality
		body.Background = params.Background
		body.OutputFormat = params.OutputFormat
		body.OutputCompression = params.OutputCompression
		body.ResponseFormat = params.ResponseFormat
		body.Seed = params.Seed
		body.User = params.User
		for _, image := range params.InputImages {
			if strings.TrimSpace(image) == "" {
				continue
			}
			// InputImages may hold bare base64, which OpenRouter reads as a (broken) URL, so it is
			// turned into a data URL here, as the other image providers do. Anything that is not an
			// http(s) or data URL is the caller's mistake.
			reference, err := schemas.SanitizeImageURL(image)
			if err != nil {
				return nil, providerUtils.InvalidRequestErrorf("invalid input image: %v", err)
			}
			body.InputReferences = append(body.InputReferences, OpenRouterImageContent{
				Type:     "image_url",
				ImageURL: OpenRouterImageSource{URL: reference},
			})
		}
		body.ExtraParams = params.ExtraParams
	}

	return body, nil
}

// ToBifrostImageGenerationResponse converts an OpenRouter images response to the Bifrost
// image generation response. The provider-billed cost is carried on Usage.Cost so that
// logging and budgets use what OpenRouter charged.
func (response *OpenRouterImageGenerationResponse) ToBifrostImageGenerationResponse() *schemas.BifrostImageGenerationResponse {
	if response == nil {
		return nil
	}

	bifrostResponse := &schemas.BifrostImageGenerationResponse{
		Created: response.Created,
		Data:    make([]schemas.ImageData, 0, len(response.Data)),
	}

	for index, image := range response.Data {
		bifrostResponse.Data = append(bifrostResponse.Data, schemas.ImageData{
			Index:   index,
			B64JSON: image.B64JSON,
			URL:     image.URL,
		})
	}

	// Every image in one response shares a format, and media_type is the only place
	// OpenRouter reports it.
	for _, image := range response.Data {
		if format := imageFormatFromMediaType(image.MediaType); format != "" {
			bifrostResponse.ImageGenerationResponseParameters = &schemas.ImageGenerationResponseParameters{OutputFormat: format}
			break
		}
	}

	if usage := response.Usage; usage != nil {
		imageUsage := &schemas.ImageUsage{
			InputTokens:  usage.PromptTokens,
			OutputTokens: usage.CompletionTokens,
			TotalTokens:  usage.TotalTokens,
		}
		// Bifrost's cost calculation always creates the output details (to count images) and
		// then prices only what they attribute, so the details must carry the image tokens
		// themselves: left empty, the output would be priced at zero or by the per-image rate.
		// OpenRouter's images endpoint outputs images, so without an image_tokens count every
		// completion token that is not reasoning is one.
		if usage.CompletionTokens > 0 {
			details := &schemas.ImageTokenDetails{}
			if usage.CompletionTokensDetails != nil && usage.CompletionTokensDetails.ReasoningTokens != nil {
				details.ReasoningTokens = *usage.CompletionTokensDetails.ReasoningTokens
			}
			if usage.CompletionTokensDetails != nil && usage.CompletionTokensDetails.ImageTokens != nil && *usage.CompletionTokensDetails.ImageTokens > 0 {
				details.ImageTokens = *usage.CompletionTokensDetails.ImageTokens
			} else {
				details.ImageTokens = max(usage.CompletionTokens-details.ReasoningTokens, 0)
			}
			imageUsage.OutputTokensDetails = details
		}
		if usage.Cost != nil && *usage.Cost > 0 {
			imageUsage.Cost = &schemas.BifrostCost{TotalCost: *usage.Cost}
		}
		bifrostResponse.Usage = imageUsage
	}

	return bifrostResponse
}

// imageFormatFromMediaType maps a media type such as "image/png" or "image/svg+xml" to the
// output_format value Bifrost uses ("png", "svg"). It returns "" for an empty or unrecognised
// media type.
func imageFormatFromMediaType(mediaType string) string {
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	subtype, found := strings.CutPrefix(mediaType, "image/")
	if !found {
		return ""
	}
	subtype, _, _ = strings.Cut(subtype, ";")
	subtype, _, _ = strings.Cut(subtype, "+")
	return strings.TrimSpace(subtype)
}

// openRouterImageSizePixels and openRouterImageSizeTier match the two spellings OpenRouter
// documents for size: explicit pixels ("1024x1024") and a resolution tier ("512", "1K", "1.5K").
var (
	openRouterImageSizePixels = regexp.MustCompile(`(?i)^(\d+)x(\d+)$`)
	openRouterImageSizeTier   = regexp.MustCompile(`(?i)^\d+(\.\d+)?k?$`)
)

// openRouterImageSize converts a Bifrost size to what OpenRouter's size field takes: a resolution
// tier ("512", "1K", "2K", "4K", ...) or explicit pixels ("1024x1024"). Bifrost's "auto" has no
// OpenRouter equivalent, so it is left out and the model picks its default. Tiers are upper-cased
// and the pixel separator lower-cased to the documented spelling. Anything else is sent as given,
// so OpenRouter reports a size the chosen model does not support.
func openRouterImageSize(size *string) *string {
	if size == nil {
		return nil
	}
	value := strings.TrimSpace(*size)
	switch {
	case value == "" || strings.EqualFold(value, "auto"):
		return nil
	case openRouterImageSizePixels.MatchString(value):
		value = strings.ToLower(value)
	case openRouterImageSizeTier.MatchString(value):
		value = strings.ToUpper(value)
	}
	return &value
}

// generationID returns the x-generation-id response header. Header names keep the casing the
// transport gave them, so the lookup ignores case.
func generationID(headers map[string]string) string {
	for name, value := range headers {
		if strings.EqualFold(name, openRouterGenerationIDHeader) {
			return value
		}
	}
	return ""
}
