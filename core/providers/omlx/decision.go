package omlx

import (
	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/providers/typesafe"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

// omlxDecisionPath is where oMLX serves its local System One models.
const omlxDecisionPath = "/v1/systemone"

// parseOmlxDecisionError builds the error from an oMLX error reply. oMLX
// answers with either an OpenAI-shaped {"error":{"message":...}} or a native
// {"error":"..."}; the native string is read here since the OpenAI parser
// cannot decode it.
func parseOmlxDecisionError(resp *fasthttp.Response) *schemas.BifrostError {
	bifrostErr := openai.ParseOpenAIError(resp)
	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return bifrostErr
	}
	if message := gjson.GetBytes(body, "error"); message.Type == gjson.String && message.String() != "" {
		if bifrostErr.Error == nil {
			bifrostErr.Error = &schemas.ErrorField{}
		}
		bifrostErr.Error.Message = message.String()
	}
	return bifrostErr
}

// omlxImagesOnlyState is the state oMLX's own /v1/decisions->systemone
// translation uses when a decision input carries images and no text is left:
// the model is pointed at the images instead of at a state.
const omlxImagesOnlyState = "(see image)"

// omlxDecisionRequest is Typesafe's systemone body plus oMLX's images extension:
// oMLX's /v1/systemone accepts a top-level images field, a list of base64 data
// URIs (or HTTP(S) URLs) it reads as the decision's visual evidence. Go's JSON
// encoding inlines the embedded struct's fields, so the wire body is the
// systemone shape with optional images.
type omlxDecisionRequest struct {
	*typesafe.TypesafeDecisionRequest
	Images []string `json:"images,omitempty"` // oMLX extension: inline image parts, in input order
}

// toOmlxDecisionRequest builds oMLX's systemone body. Inline image parts (image
// parts sent without an ID) leave the input and become the images field; a state
// left without text becomes omlxImagesOnlyState, matching oMLX's own translation.
// Asset parts (image parts with an ID) and every other validation stay in
// Typesafe's converter unchanged: the assets shape and the rejection of any
// non-text part that is not an inline image are the systemone contract.
func toOmlxDecisionRequest(request *schemas.BifrostDecisionRequest) (*omlxDecisionRequest, error) {
	input, images := splitOmlxInlineImages(request.Input)
	stripped := *request
	stripped.Input = input
	native, err := typesafe.ToTypesafeDecisionRequest(&stripped)
	if err != nil {
		return nil, err
	}
	if len(images) > 0 && native.State == nil {
		native.State = omlxImagesOnlyState
	}
	return &omlxDecisionRequest{TypesafeDecisionRequest: native, Images: images}, nil
}

// splitOmlxInlineImages returns the input with its inline image parts removed
// and the removed parts' image URLs, in input order. A message whose parts were
// all inline images is dropped unless it is a tool-call or tool-output item —
// one declaring a tool item type, or carrying CallID or Output — whose evidence
// lives outside the content parts. A plain message is not kept for its type:
// "message" and "reasoning" items whose parts end up empty are dropped, so an
// image-only input collapses to the placeholder state. A message whose content
// parts were nil or empty is kept as it is. Once no message remains, an
// images-only input reads as the empty input. An image part with neither an ID
// nor an image URL is not an inline image and stays, to be rejected by the
// converter's non-text part check. The original input's slices are not mutated.
func splitOmlxInlineImages(input schemas.DecisionInput) (schemas.DecisionInput, []string) {
	var images []string
	for _, message := range input.Messages {
		for _, part := range message.Content.Parts {
			if isOmlxInlineImage(part) {
				images = append(images, *part.ImageURL)
			}
		}
	}
	if len(images) == 0 {
		return input, nil
	}
	messages := make([]schemas.DecisionInputMessage, 0, len(input.Messages))
	for _, message := range input.Messages {
		if message.Content.Parts == nil || len(message.Content.Parts) == 0 {
			messages = append(messages, message)
			continue
		}
		parts := make([]schemas.DecisionInputPart, 0, len(message.Content.Parts))
		for _, part := range message.Content.Parts {
			if isOmlxInlineImage(part) {
				continue
			}
			parts = append(parts, part)
		}
		if len(parts) == 0 && !hasOmlxToolEvidence(message) {
			continue
		}
		message.Content.Parts = parts
		messages = append(messages, message)
	}
	if len(messages) == 0 {
		return schemas.DecisionInput{}, images
	}
	return schemas.DecisionInput{Messages: messages}, images
}

// hasOmlxToolEvidence reports whether the message is a tool call or tool output
// item: its payload lives in these fields rather than in the content parts, so
// an image lift that empties its parts does not make it evidence-free. Only the
// tool item types count — a plain message carrying type "message" or
// "reasoning", or a bare ID/Name/Arguments/Input/Status, is not tool evidence.
func hasOmlxToolEvidence(message schemas.DecisionInputMessage) bool {
	if message.CallID != nil || message.Output != nil {
		return true
	}
	if message.Type == nil {
		return false
	}
	switch *message.Type {
	case schemas.DecisionInputItemTypeFunctionCall,
		schemas.DecisionInputItemTypeFunctionCallOutput,
		schemas.DecisionInputItemTypeCustomToolCall,
		schemas.DecisionInputItemTypeCustomToolCallOutput:
		return true
	}
	return false
}

// isOmlxInlineImage reports whether the part is an image sent as evidence
// itself: an image part without an ID, carrying a URL.
func isOmlxInlineImage(part schemas.DecisionInputPart) bool {
	return part.Type == schemas.DecisionInputPartTypeImage && part.ID == nil && part.ImageURL != nil
}
