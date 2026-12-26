package utils

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// ContentArrayStreamResponseHandler normalizes text and thinking arrays while keeping original
// provider bytes available for raw-response diagnostics, including parse failures.
// Invalid JSON frames return a terminal provider-unmarshal error.
func ContentArrayStreamResponseHandler(responseBody []byte, response *schemas.BifrostChatResponse, requestBody []byte, sendBackRawRequest bool, sendBackRawResponse bool) (rawRequest interface{}, rawResponse interface{}, bifrostErr *schemas.BifrostError) {
	return contentArrayStreamResponseHandler(responseBody, response, requestBody, sendBackRawRequest, sendBackRawResponse, false)
}

// LenientContentArrayStreamResponseHandler behaves like ContentArrayStreamResponseHandler,
// except invalid JSON, undecodable, and content-array shape-invalid frames are logged and
// skipped rather than failing the stream.
func LenientContentArrayStreamResponseHandler(responseBody []byte, response *schemas.BifrostChatResponse, requestBody []byte, sendBackRawRequest bool, sendBackRawResponse bool) (rawRequest interface{}, rawResponse interface{}, bifrostErr *schemas.BifrostError) {
	return contentArrayStreamResponseHandler(responseBody, response, requestBody, sendBackRawRequest, sendBackRawResponse, true)
}

func contentArrayStreamResponseHandler(responseBody []byte, response *schemas.BifrostChatResponse, requestBody []byte, sendBackRawRequest bool, sendBackRawResponse bool, skipMalformed bool) (rawRequest interface{}, rawResponse interface{}, bifrostErr *schemas.BifrostError) {
	if sendBackRawResponse {
		var raw bytes.Buffer
		if err := schemas.Compact(&raw, responseBody); err != nil {
			rawResponse = string(responseBody)
		} else {
			rawResponse = json.RawMessage(raw.Bytes())
		}
	}

	if !sonic.Valid(responseBody) {
		if sendBackRawRequest && requestBody != nil {
			rawRequest = compactRawJSON(requestBody)
		}
		var discarded schemas.BifrostChatResponse
		umErr := sonic.Unmarshal(responseBody, &discarded)
		if umErr == nil {
			umErr = fmt.Errorf("invalid JSON in stream response")
		}
		if skipMalformed {
			logSkippedStreamFrame(umErr, responseBody)
			return rawRequest, rawResponse, nil
		}
		return rawRequest, rawResponse, NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, umErr)
	}

	normalized, err := normalizeContentArrayStreamContent(responseBody)
	if err != nil {
		if sendBackRawRequest && requestBody != nil {
			rawRequest = compactRawJSON(requestBody)
		}
		if skipMalformed {
			logSkippedStreamFrame(err, responseBody)
			return rawRequest, rawResponse, nil
		}
		return rawRequest, rawResponse, NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err)
	}
	rawRequest, _, bifrostErr = HandleProviderResponse(normalized, response, requestBody, sendBackRawRequest, false)
	if bifrostErr != nil && skipMalformed {
		var cause interface{} = bifrostErr
		if bifrostErr.Error != nil {
			if bifrostErr.Error.Error != nil {
				cause = bifrostErr.Error.Error
			} else if bifrostErr.Error.Message != "" {
				cause = bifrostErr.Error.Message
			}
		}
		logSkippedStreamFrame(cause, responseBody)
		if response != nil {
			*response = schemas.BifrostChatResponse{}
		}
		return rawRequest, rawResponse, nil
	}
	return rawRequest, rawResponse, bifrostErr
}

func logSkippedStreamFrame(cause interface{}, responseBody []byte) {
	getLogger().Warn("Failed to parse stream response: %v", cause)
	getLogger().Debug("Skipped stream response chunk: %s", string(responseBody))
}

func normalizeContentArrayStreamContent(body []byte) ([]byte, error) {
	if !sonic.Valid(body) {
		return body, nil
	}
	choices := GetJSONField(body, "choices")
	if !choices.IsArray() {
		return body, nil
	}
	hasContentArray := false
	choices.ForEach(func(_, choice gjson.Result) bool {
		if choice.Get("delta.content").IsArray() {
			hasContentArray = true
			return false
		}
		return true
	})
	if !hasContentArray {
		return body, nil
	}

	// Rebuild choices once, avoiding a full response rewrite for every choice.
	var rebuilt bytes.Buffer
	rebuilt.Grow(len(choices.Raw))
	rebuilt.WriteByte('[')
	for choiceIndex, choice := range choices.Array() {
		choiceBody := []byte(choice.Raw)
		content := choice.Get("delta.content")
		if content.IsArray() {
			var text, reasoning strings.Builder
			hasText, hasReasoning := false, false
			for blockIndex, block := range content.Array() {
				blockType := block.Get("type")
				if !block.IsObject() || blockType.Type != gjson.String {
					return nil, fmt.Errorf("unsupported content block at choices[%d].delta.content[%d]: expected text or thinking block", choiceIndex, blockIndex)
				}
				switch blockType.String() {
				case "text":
					blockText := block.Get("text")
					if blockText.Type != gjson.String {
						return nil, fmt.Errorf("unsupported content block at choices[%d].delta.content[%d]: text must be a string", choiceIndex, blockIndex)
					}
					text.WriteString(blockText.String())
					hasText = true
				case "thinking":
					// Providers only emit a leading thinking chunk; one after text cannot be reordered into reasoning.
					if hasText {
						return nil, fmt.Errorf("unsupported content block at choices[%d].delta.content[%d]: thinking block after text", choiceIndex, blockIndex)
					}
					thinking := block.Get("thinking")
					if !thinking.IsArray() {
						return nil, fmt.Errorf("unsupported content block at choices[%d].delta.content[%d]: thinking must be an array", choiceIndex, blockIndex)
					}
					for _, chunk := range thinking.Array() {
						chunkText := chunk.Get("text")
						if chunk.Get("type").String() != "text" || chunkText.Type != gjson.String {
							return nil, fmt.Errorf("unsupported content block at choices[%d].delta.content[%d]: thinking must contain text blocks", choiceIndex, blockIndex)
						}
						reasoning.WriteString(chunkText.String())
					}
					hasReasoning = true
				default:
					return nil, fmt.Errorf("unsupported content block at choices[%d].delta.content[%d]: expected text or thinking block", choiceIndex, blockIndex)
				}
			}
			encodedText, err := MarshalSorted(text.String())
			if err != nil {
				return nil, err
			}
			choiceBody, err = SetRawJSONField(choiceBody, "delta.content", encodedText)
			if err != nil {
				return nil, err
			}
			if hasReasoning {
				encodedReasoning, err := MarshalSorted(reasoning.String())
				if err != nil {
					return nil, err
				}
				choiceBody, err = SetRawJSONField(choiceBody, "delta.reasoning", encodedReasoning)
				if err != nil {
					return nil, err
				}
			}
		}
		if choiceIndex > 0 {
			rebuilt.WriteByte(',')
		}
		rebuilt.Write(choiceBody)
	}
	rebuilt.WriteByte(']')
	return SetRawJSONField(body, "choices", rebuilt.Bytes())
}
