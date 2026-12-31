package openai

import (
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// ToBifrostEmbeddingRequest converts an OpenAI embedding request to Bifrost format.
func (request *OpenAIEmbeddingRequest) ToBifrostEmbeddingRequest(ctx *schemas.BifrostContext) (*schemas.BifrostEmbeddingRequest, error) {
	provider, model := schemas.ParseModelString(request.Model, "")

	var embeddingInput []schemas.EmbeddingInputItem
	if request.Input != nil {
		switch {
		case request.Input.Text != nil:
			t := *request.Input.Text
			embeddingInput = []schemas.EmbeddingInputItem{
				{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: &t}}},
			}
		case request.Input.Texts != nil:
			embeddingInput = make([]schemas.EmbeddingInputItem, len(request.Input.Texts))
			for i, text := range request.Input.Texts {
				t := text
				embeddingInput[i] = schemas.EmbeddingInputItem{Content: schemas.EmbeddingContent{
					{Type: schemas.EmbeddingContentPartTypeText, Text: &t},
				}}
			}
		case request.Input.Embedding != nil:
			tokens := request.Input.Embedding
			embeddingInput = []schemas.EmbeddingInputItem{
				{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeTokens, Tokens: tokens}}},
			}
		case request.Input.Embeddings != nil:
			embeddingInput = make([]schemas.EmbeddingInputItem, len(request.Input.Embeddings))
			for i, tokens := range request.Input.Embeddings {
				t := tokens
				embeddingInput[i] = schemas.EmbeddingInputItem{Content: schemas.EmbeddingContent{
					{Type: schemas.EmbeddingContentPartTypeTokens, Tokens: t},
				}}
			}
		case request.Input.ContentItems != nil:
			embeddingInput = make([]schemas.EmbeddingInputItem, len(request.Input.ContentItems))
			for i, item := range request.Input.ContentItems {
				content := make(schemas.EmbeddingContent, 0, len(item.Content))
				for _, part := range item.Content {
					switch part.Type {
					case string(schemas.EmbeddingContentPartTypeText):
						if part.Text == nil || *part.Text == "" {
							return nil, providerUtils.InvalidRequestErrorf("embedding input item %d: text content part requires non-empty text", i)
						}
						t := *part.Text
						content = append(content, schemas.EmbeddingContentPart{Type: schemas.EmbeddingContentPartTypeText, Text: &t})
					case "image_url":
						if part.ImageURL == nil || part.ImageURL.URL == "" {
							return nil, providerUtils.InvalidRequestErrorf("embedding input item %d: image_url content part requires a non-empty url", i)
						}
						u := part.ImageURL.URL
						content = append(content, schemas.EmbeddingContentPart{
							Type:  schemas.EmbeddingContentPartTypeImage,
							Image: &schemas.EmbeddingMediaPart{URL: &u},
						})
					default:
						return nil, providerUtils.InvalidRequestErrorf("embedding input item %d: unsupported content part type %q", i, part.Type)
					}
				}
				embeddingInput[i] = schemas.EmbeddingInputItem{Content: content}
			}
		}
	}

	return &schemas.BifrostEmbeddingRequest{
		Provider:  provider,
		Model:     model,
		Input:     embeddingInput,
		Params:    &request.EmbeddingParameters,
		Fallbacks: schemas.ParseFallbacks(request.Fallbacks),
	}, nil
}

// ToOpenAIEmbeddingRequest converts a Bifrost embedding request to OpenAI format.
func ToOpenAIEmbeddingRequest(bifrostReq *schemas.BifrostEmbeddingRequest, providerName schemas.ModelProvider) (*OpenAIEmbeddingRequest, error) {
	if bifrostReq == nil {
		return nil, nil
	}

	if err := schemas.EmbeddingInput(bifrostReq.Input).RejectPerItemParams(); err != nil {
		return nil, providerUtils.InvalidRequestErrorf("%s", err)
	}

	var input *OpenAIEmbeddingInput
	if len(bifrostReq.Input) > 0 && embeddingInputHasImage(bifrostReq.Input) {
		contentItems, err := toOpenAIEmbeddingContentItems(bifrostReq.Input)
		if err != nil {
			return nil, err
		}
		input = &OpenAIEmbeddingInput{ContentItems: contentItems}
	} else if len(bifrostReq.Input) > 0 {
		var texts []string
		var tokenBatches [][]int
		for _, item := range bifrostReq.Input {
			content := item.Content
			var sb strings.Builder
			var tokens []int
			for _, part := range content {
				switch part.Type {
				case schemas.EmbeddingContentPartTypeText:
					if part.Text != nil {
						if sb.Len() > 0 {
							sb.WriteString(" \n")
						}
						sb.WriteString(*part.Text)
					}
				case schemas.EmbeddingContentPartTypeTokens:
					if part.Tokens != nil {
						tokens = append(tokens, part.Tokens...)
					}
				default:
					return nil, providerUtils.InvalidRequestErrorf("this provider does not support %q embedding input", part.Type)
				}
			}
			if sb.Len() > 0 && len(tokens) > 0 {
				return nil, providerUtils.InvalidRequestErrorf("this provider does not support mixing text and token embedding inputs within a single content entry")
			}
			if sb.Len() > 0 {
				texts = append(texts, sb.String())
			} else if len(tokens) > 0 {
				tokenBatches = append(tokenBatches, tokens)
			}
		}

		if len(texts) > 0 && len(tokenBatches) > 0 {
			return nil, providerUtils.InvalidRequestErrorf("this provider does not support mixing text and token embedding inputs in the same request")
		}
		switch {
		// github copilot only accepts string[]
		case len(texts) == 1 && providerName != schemas.GithubCopilot:
			input = &OpenAIEmbeddingInput{Text: &texts[0]}
		case len(texts) > 0:
			input = &OpenAIEmbeddingInput{Texts: texts}
		case len(tokenBatches) == 1:
			input = &OpenAIEmbeddingInput{Embedding: tokenBatches[0]}
		case len(tokenBatches) > 1:
			input = &OpenAIEmbeddingInput{Embeddings: tokenBatches}
		}
	}

	openaiReq := &OpenAIEmbeddingRequest{
		Model: bifrostReq.Model,
		Input: input,
	}

	if bifrostReq.Params != nil {
		openaiReq.EncodingFormat = bifrostReq.Params.EncodingFormat
		openaiReq.Dimensions = bifrostReq.Params.Dimensions
		openaiReq.ExtraParams = bifrostReq.Params.ExtraParams
	}

	return openaiReq, nil
}

// embeddingInputHasImage reports whether any input item carries an image part,
// which switches the whole request to the multimodal content-array shape.
func embeddingInputHasImage(input []schemas.EmbeddingInputItem) bool {
	for _, item := range input {
		for _, part := range item.Content {
			if part.Type == schemas.EmbeddingContentPartTypeImage {
				return true
			}
		}
	}
	return false
}

// toOpenAIEmbeddingContentItems renders every input item in the content-array
// shape multimodal OpenAI-compatible embedding servers (e.g. llama.cpp
// llama-server) accept: [{"content":[{"type":"text",...},
// {"type":"image_url","image_url":{"url":...}}]}]. Each item's parts are
// fused into one embedding upstream, so part order is preserved.
func toOpenAIEmbeddingContentItems(input []schemas.EmbeddingInputItem) ([]OpenAIEmbeddingContentItem, error) {
	items := make([]OpenAIEmbeddingContentItem, 0, len(input))
	for _, item := range input {
		parts := make([]OpenAIEmbeddingContentPart, 0, len(item.Content))
		for _, part := range item.Content {
			switch part.Type {
			case schemas.EmbeddingContentPartTypeText:
				if part.Text == nil {
					return nil, providerUtils.InvalidRequestErrorf("text embedding part has no text")
				}
				t := *part.Text
				parts = append(parts, OpenAIEmbeddingContentPart{Type: "text", Text: &t})
			case schemas.EmbeddingContentPartTypeImage:
				if err := part.Validate(); err != nil {
					return nil, providerUtils.InvalidRequestErrorf("%s", err)
				}
				parts = append(parts, OpenAIEmbeddingContentPart{
					Type:     "image_url",
					ImageURL: &OpenAIEmbeddingImageURL{URL: openAIEmbeddingImageURL(part.Image)},
				})
			case schemas.EmbeddingContentPartTypeTokens:
				return nil, providerUtils.InvalidRequestErrorf("this provider does not support mixing token and image embedding inputs in the same request")
			default:
				return nil, providerUtils.InvalidRequestErrorf("this provider does not support %q embedding input", part.Type)
			}
		}
		if len(parts) == 0 {
			return nil, providerUtils.InvalidRequestErrorf("embedding input item has no content")
		}
		items = append(items, OpenAIEmbeddingContentItem{Content: parts})
	}
	return items, nil
}

// openAIEmbeddingImageURL returns the image as a URL or a base64 data URI,
// mirroring the cohere and byteplus adaptors.
func openAIEmbeddingImageURL(media *schemas.EmbeddingMediaPart) string {
	if media.URL != nil {
		return *media.URL
	}
	if media.MIMEType != nil && *media.MIMEType != "" && !strings.HasPrefix(*media.Data, "data:") {
		return "data:" + *media.MIMEType + ";base64," + *media.Data
	}
	return *media.Data
}
