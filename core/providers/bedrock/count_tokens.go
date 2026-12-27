package bedrock

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const estimatedBytesPerToken = 4

// ToBifrostResponsesRequest converts a CountTokens request in either input form. An
// invokeModel body (what Claude Code sends) is decoded the way the InvokeModel route
// decodes one, so it is counted as the request it would send there.
func (r *BedrockCountTokensRequest) ToBifrostResponsesRequest(ctx *schemas.BifrostContext) (*schemas.BifrostResponsesRequest, error) {
	switch {
	case r.Input.Converse != nil:
		return r.Input.Converse.ToBifrostResponsesRequest(ctx)
	case r.Input.InvokeModel != nil:
		var invokeReq BedrockInvokeRequest
		if err := sonic.Unmarshal(r.Input.InvokeModel.Body, &invokeReq); err != nil {
			return nil, fmt.Errorf("input.invokeModel.body is not a JSON request body: %w", err)
		}
		if !invokeReq.IsMessagesRequest() {
			return nil, errors.New("input.invokeModel.body must be a Messages request")
		}
		invokeReq.ModelID = r.ModelID
		return invokeReq.ToBedrockConverseRequest().ToBifrostResponsesRequest(ctx)
	default:
		return nil, errors.New("input.converse or input.invokeModel is required for count-tokens")
	}
}

// dropCountTokensRefusedFields removes from a body Bifrost built the fields AWS
// CountTokens refuses with "Extra inputs are not permitted" although InvokeModel and
// Converse accept them: output_config.effort (at outputConfigPath) and, in an
// InvokeModel body, a tool's eager_input_streaming. Neither changes the input tokens.
func dropCountTokensRefusedFields(body []byte, outputConfigPath string) ([]byte, error) {
	var err error
	if effortPath := outputConfigPath + ".effort"; providerUtils.JSONFieldExists(body, effortPath) {
		if body, err = providerUtils.DeleteJSONField(body, effortPath); err != nil {
			return nil, err
		}
	}
	tools := providerUtils.GetJSONField(body, "tools")
	if !tools.IsArray() {
		return body, nil
	}
	// Look before allocating: on models Bifrost adds no eager_input_streaming to, no tool has it.
	refused := false
	tools.ForEach(func(_, tool gjson.Result) bool {
		refused = tool.Get("eager_input_streaming").Exists()
		return !refused
	})
	if !refused {
		return body, nil
	}
	// Rewrite each tool on its own into one array and write tools back once, so the body
	// is copied once rather than once per tool.
	rewritten := make([]byte, 0, len(tools.Raw))
	tools.ForEach(func(_, tool gjson.Result) bool {
		if len(rewritten) == 0 {
			rewritten = append(rewritten, '[')
		} else {
			rewritten = append(rewritten, ',')
		}
		if !tool.Get("eager_input_streaming").Exists() {
			rewritten = append(rewritten, tool.Raw...)
			return true
		}
		var trimmed string
		if trimmed, err = sjson.Delete(tool.Raw, "eager_input_streaming"); err != nil {
			return false
		}
		rewritten = append(rewritten, trimmed...)
		return true
	})
	if err != nil {
		return nil, err
	}
	return providerUtils.SetRawJSONField(body, "tools", append(rewritten, ']'))
}

// ToBifrostCountTokensResponse converts a Bedrock count tokens response to Bifrost format
func (resp *BedrockCountTokensResponse) ToBifrostCountTokensResponse(model string) *schemas.BifrostCountTokensResponse {
	if resp == nil {
		return nil
	}

	totalTokens := resp.InputTokens

	return &schemas.BifrostCountTokensResponse{
		Model:       model,
		InputTokens: resp.InputTokens,
		TotalTokens: &totalTokens,
		Object:      "response.input_tokens",
	}
}

// ToBedrockCountTokensResponse converts a Bifrost count tokens response to Bedrock native format
func ToBedrockCountTokensResponse(resp *schemas.BifrostCountTokensResponse) *BedrockCountTokensResponse {
	if resp == nil {
		return nil
	}

	return &BedrockCountTokensResponse{
		InputTokens: resp.InputTokens,
	}
}

// isCountTokensUnsupported checks whether a BifrostError indicates that the
// Bedrock model does not support the count-tokens operation.
func isCountTokensUnsupported(err *schemas.BifrostError) bool {
	if err == nil || err.Error == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error.Message), "doesn't support counting tokens")
}

// estimateTokenCount returns a rough token count derived from the byte length
// of the serialized request body. Claude's tokenizer averages ~4 bytes per
// token on mixed content; this intentionally rounds up so that context-window
// management decisions stay on the conservative side. An invokeModel body is
// measured decoded, since base64 makes it a third longer.
func estimateTokenCount(requestBody []byte) int {
	n := len(requestBody)
	if body := providerUtils.GetJSONField(requestBody, "input.invokeModel.body"); body.Exists() {
		n = base64.StdEncoding.DecodedLen(len(body.Str))
	}
	if n == 0 {
		return 0
	}
	return (n + estimatedBytesPerToken - 1) / estimatedBytesPerToken
}
