package gemini

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// ToGeminiBatchGenerateContentRequest converts one Bifrost batch request body into the
// Gemini GenerateContentRequest shape used for batch input. OpenAI-style bodies (with
// "messages") have their messages converted to Gemini "contents"/"systemInstruction";
// bodies already in Gemini form are unmarshaled directly. Shared by the Gemini and Vertex
// batch paths so both emit identical request bodies.
func ToGeminiBatchGenerateContentRequest(body map[string]interface{}) (GeminiBatchGenerateContentRequest, error) {
	var geminiReq GeminiBatchGenerateContentRequest

	requestBytes, err := providerUtils.MarshalSorted(body)
	if err != nil {
		return geminiReq, fmt.Errorf("failed to marshal gemini request: %w", err)
	}
	if err := sonic.Unmarshal(requestBytes, &geminiReq); err != nil {
		return geminiReq, fmt.Errorf("failed to unmarshal gemini request: %w", err)
	}

	// OpenAI-style body: convert "messages" into Gemini "contents"/"systemInstruction".
	if rawMessages, ok := body["messages"]; ok {
		messagesBytes, err := providerUtils.MarshalSorted(rawMessages)
		if err != nil {
			return geminiReq, fmt.Errorf("failed to marshal messages: %w", err)
		}
		var chatMessages []schemas.ChatMessage
		if err := sonic.Unmarshal(messagesBytes, &chatMessages); err != nil {
			return geminiReq, fmt.Errorf("failed to unmarshal messages: %w", err)
		}
		contents, systemInstruction, err := convertBifrostMessagesToGemini(chatMessages)
		if err != nil {
			if errors.Is(err, errUnresolvedAudioURL) {
				return geminiReq, fmt.Errorf("failed to resolve audio URLs: %w", err)
			}
			return geminiReq, fmt.Errorf("failed to convert messages: %w", err)
		}
		geminiReq.Contents = contents
		geminiReq.SystemInstruction = systemInstruction
	}

	return geminiReq, nil
}

// ResolveBatchAudioURLs fetches any URL-backed audio in an OpenAI-style batch body
// and returns a copy whose messages carry inline data. This is the network-bound
// half of batch conversion, kept separate so the conversion itself stays pure.
// Every item of one batch shares budget, so the batch as a whole is bounded. A body
// with no URL-only audio comes back as the same map, unchanged.
func ResolveBatchAudioURLs(ctx context.Context, body map[string]interface{}, budget *AudioURLBudget) (map[string]interface{}, error) {
	rawMessages, ok := body["messages"]
	if !ok || !BatchMessagesMayCarryInputAudio(rawMessages) {
		return body, nil
	}

	messagesBytes, err := providerUtils.MarshalSorted(rawMessages)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal messages: %w", err)
	}
	// Most batch items carry no audio at all; skip the decode for them.
	if !bytes.Contains(messagesBytes, []byte(`"input_audio"`)) {
		return body, nil
	}
	var chatMessages []schemas.ChatMessage
	if err := sonic.Unmarshal(messagesBytes, &chatMessages); err != nil {
		return nil, fmt.Errorf("failed to unmarshal messages: %w", err)
	}
	if !slices.ContainsFunc(chatMessages, chatMessageHasAudioURL) {
		return body, nil
	}
	resolvedMessages, err := resolveAudioURLs(ctx, chatMessages, budget)
	if err != nil {
		return nil, err
	}

	resolvedBody := make(map[string]interface{}, len(body))
	for key, value := range body {
		resolvedBody[key] = value
	}
	resolvedBody["messages"] = resolvedMessages
	return resolvedBody, nil
}

// BatchMessagesMayCarryInputAudio reports whether the raw "messages" value of an inline
// batch body could hold an input_audio block, without serializing it, so text-only items
// skip the marshal in ResolveBatchAudioURLs and the Vertex gs:// pass at no allocation.
// Decoded JSON ([]interface{} of map[string]interface{}) and typed []schemas.ChatMessage
// are walked in place; any other shape returns true and callers fall back to the
// serialized check.
func BatchMessagesMayCarryInputAudio(rawMessages interface{}) bool {
	switch messages := rawMessages.(type) {
	case nil:
		return false
	case []schemas.ChatMessage:
		for i := range messages {
			if content := messages[i].Content; content != nil {
				for bi := range content.ContentBlocks {
					if ActiveChatBlockAudio(&content.ContentBlocks[bi]) != nil {
						return true
					}
				}
			}
		}
		return false
	case []interface{}:
		return rawJSONHasInputAudio(messages)
	default:
		return true
	}
}

// rawJSONHasInputAudio walks decoded JSON for an "input_audio" key or type value.
// Strings are only compared, never copied, so the walk does not allocate. A nested value
// that is not a decoded JSON shape (a typed schemas.ChatMessage inside []interface{}, a
// pointer, a struct) returns true, so callers fall back to the serialized check rather than
// skip audio they cannot see.
func rawJSONHasInputAudio(value interface{}) bool {
	switch v := value.(type) {
	case nil, string, bool, float64, float32, int, int64, int32, uint, uint64, uint32:
		return false
	case []interface{}:
		for _, item := range v {
			if rawJSONHasInputAudio(item) {
				return true
			}
		}
	case map[string]interface{}:
		if _, ok := v["input_audio"]; ok {
			return true
		}
		if blockType, ok := v["type"].(string); ok && blockType == string(schemas.ChatContentBlockTypeInputAudio) {
			return true
		}
		for _, item := range v {
			if rawJSONHasInputAudio(item) {
				return true
			}
		}
	default:
		return true
	}
	return false
}

// BatchAudioURLError reports a ResolveBatchAudioURLs failure for one batch item. A caller
// fault (unreachable or refused URL, budget exceeded) becomes a 400 naming the item; anything
// else stays an operation error.
func BatchAudioURLError(index int, customID string, err error) *schemas.BifrostError {
	if badRequest, ok := providerUtils.AsBifrostBadRequestError(err); ok {
		badRequest.Error.Message = fmt.Sprintf("batch request item %d (custom_id %q): %s", index, customID, badRequest.Error.Message)
		return badRequest
	}
	// A deadline or cancellation while downloading audio gets the converter path's 504 or
	// RequestCancelled, so the same deadline reads the same on both paths.
	if contextErr, ok := providerUtils.AsBifrostContextError(err); ok {
		return contextErr
	}
	return providerUtils.NewBifrostOperationError(fmt.Sprintf("failed to resolve audio URLs for batch request item %d (custom_id %q)", index, customID), err)
}

// ToBifrostBatchStatus converts Gemini batch job state to Bifrost status.
func ToBifrostBatchStatus(geminiState string) schemas.BatchStatus {
	switch geminiState {
	case GeminiBatchStatePending, GeminiBatchStateRunning:
		return schemas.BatchStatusInProgress
	case GeminiBatchStateSucceeded:
		return schemas.BatchStatusCompleted
	case GeminiBatchStateFailed:
		return schemas.BatchStatusFailed
	case GeminiBatchStateCancelling:
		return schemas.BatchStatusCancelling
	case GeminiBatchStateCancelled:
		return schemas.BatchStatusCancelled
	case GeminiBatchStateExpired:
		return schemas.BatchStatusExpired
	default:
		return schemas.BatchStatus(geminiState)
	}
}

// ToGeminiBatchStatus converts Bifrost batch status to Gemini batch job state.
func ToGeminiBatchStatus(status schemas.BatchStatus) string {
	switch status {
	case schemas.BatchStatusValidating, schemas.BatchStatusInProgress:
		return GeminiBatchStateRunning
	case schemas.BatchStatusFinalizing:
		return GeminiBatchStateRunning
	case schemas.BatchStatusCompleted, schemas.BatchStatusEnded:
		return GeminiBatchStateSucceeded
	case schemas.BatchStatusFailed:
		return GeminiBatchStateFailed
	case schemas.BatchStatusCancelling:
		return GeminiBatchStateCancelling
	case schemas.BatchStatusCancelled:
		return GeminiBatchStateCancelled
	case schemas.BatchStatusExpired:
		return GeminiBatchStateExpired
	default:
		return GeminiBatchStateUnspecified
	}
}

// ToGeminiBatchJobResponse converts Bifrost batch create response to Gemini batch job response format.
func ToGeminiBatchJobResponse(resp *schemas.BifrostBatchCreateResponse) *GeminiBatchJobResponse {
	if resp == nil {
		return nil
	}

	succeededCount := resp.RequestCounts.Succeeded
	if succeededCount == 0 {
		succeededCount = resp.RequestCounts.Completed
	}

	geminiResp := &GeminiBatchJobResponse{
		Name: resp.ID,
		Metadata: &GeminiBatchMetadata{
			Name:       resp.ID,
			Type:       "type.googleapis.com/google.ai.generativelanguage.v1beta.BatchPredictionJob",
			CreateTime: formatGeminiTimestamp(resp.CreatedAt),
			UpdateTime: formatGeminiTimestamp(resp.CreatedAt),
			State:      ToGeminiBatchStatus(resp.Status),
			BatchStats: &GeminiBatchStats{
				RequestCount:           resp.RequestCounts.Total,
				PendingRequestCount:    max(0, resp.RequestCounts.Total-succeededCount-resp.RequestCounts.Failed),
				SuccessfulRequestCount: succeededCount,
			},
		},
	}

	if resp.OperationName != nil && *resp.OperationName != "" {
		geminiResp.Metadata.Name = *resp.OperationName
		geminiResp.Name = *resp.OperationName
	}

	if resp.InputFileID != "" {
		geminiResp.Metadata.InputConfig = &GeminiBatchMetadataInputConfig{
			FileName: resp.InputFileID,
		}
	}

	if resp.OutputFileID != nil && *resp.OutputFileID != "" {
		geminiResp.Dest = &GeminiBatchDest{
			FileName: *resp.OutputFileID,
		}
		geminiResp.Metadata.Output = &GeminiBatchMetadataOutputConfig{
			ResponsesFile: *resp.OutputFileID,
		}
	}

	if resp.Status == schemas.BatchStatusCompleted ||
		resp.Status == schemas.BatchStatusEnded ||
		resp.Status == schemas.BatchStatusFailed ||
		resp.Status == schemas.BatchStatusExpired ||
		resp.Status == schemas.BatchStatusCancelled {
		geminiResp.Done = true
	}

	return geminiResp
}

// ToGeminiBatchRetrieveResponse converts a Bifrost batch retrieve response to Gemini batch job response format.
func ToGeminiBatchRetrieveResponse(resp *schemas.BifrostBatchRetrieveResponse) *GeminiBatchJobResponse {
	if resp == nil {
		return nil
	}

	succeededCount := resp.RequestCounts.Succeeded
	if succeededCount == 0 {
		succeededCount = resp.RequestCounts.Completed
	}

	pendingCount := resp.RequestCounts.Pending
	if pendingCount == 0 && resp.RequestCounts.Total > 0 {
		processedCount := resp.RequestCounts.Completed
		if processedCount == 0 {
			processedCount = succeededCount
		}
		pendingCount = resp.RequestCounts.Total - processedCount - resp.RequestCounts.Failed
		if pendingCount < 0 {
			pendingCount = 0
		}
	}

	geminiResp := &GeminiBatchJobResponse{
		Name: resp.ID,
		Metadata: &GeminiBatchMetadata{
			Name:       resp.ID,
			Type:       "type.googleapis.com/google.ai.generativelanguage.v1beta.BatchPredictionJob",
			CreateTime: formatGeminiTimestamp(resp.CreatedAt),
			UpdateTime: formatGeminiTimestamp(resp.CreatedAt),
			State:      ToGeminiBatchStatus(resp.Status),
			BatchStats: &GeminiBatchStats{
				RequestCount:           resp.RequestCounts.Total,
				PendingRequestCount:    pendingCount,
				SuccessfulRequestCount: succeededCount,
			},
		},
	}

	if resp.OperationName != nil && *resp.OperationName != "" {
		geminiResp.Metadata.Name = *resp.OperationName
		geminiResp.Name = *resp.OperationName
	}

	if resp.Done != nil {
		geminiResp.Done = *resp.Done
	} else {
		geminiResp.Done = resp.Status == schemas.BatchStatusCompleted ||
			resp.Status == schemas.BatchStatusEnded ||
			resp.Status == schemas.BatchStatusFailed ||
			resp.Status == schemas.BatchStatusExpired ||
			resp.Status == schemas.BatchStatusCancelled
	}

	if resp.InputFileID != "" {
		geminiResp.Metadata.InputConfig = &GeminiBatchMetadataInputConfig{
			FileName: resp.InputFileID,
		}
	}

	if resp.OutputFileID != nil && *resp.OutputFileID != "" {
		geminiResp.Dest = &GeminiBatchDest{
			FileName: *resp.OutputFileID,
		}
		geminiResp.Metadata.Output = &GeminiBatchMetadataOutputConfig{
			ResponsesFile: *resp.OutputFileID,
		}
	}

	// Set end time from the most relevant terminal timestamp
	var endTime int64
	if resp.CompletedAt != nil {
		endTime = *resp.CompletedAt
	} else if resp.FailedAt != nil {
		endTime = *resp.FailedAt
	} else if resp.ExpiredAt != nil {
		endTime = *resp.ExpiredAt
	} else if resp.CancelledAt != nil {
		endTime = *resp.CancelledAt
	}
	if endTime > 0 {
		geminiResp.Metadata.EndTime = formatGeminiTimestamp(endTime)
	}

	return geminiResp
}

// ToGeminiBatchListResponse converts a Bifrost batch list response to Gemini format.
func ToGeminiBatchListResponse(resp *schemas.BifrostBatchListResponse) *GeminiBatchListResponse {
	if resp == nil {
		return nil
	}

	operations := make([]GeminiBatchJobResponse, 0, len(resp.Data))
	for i := range resp.Data {
		if geminiResp := ToGeminiBatchRetrieveResponse(&resp.Data[i]); geminiResp != nil {
			operations = append(operations, *geminiResp)
		}
	}

	geminiListResp := &GeminiBatchListResponse{
		Operations: operations,
	}

	if resp.NextCursor != nil {
		geminiListResp.NextPageToken = *resp.NextCursor
	}

	return geminiListResp
}

// parseGeminiTimestamp converts Gemini RFC3339 timestamp to Unix timestamp.
func parseGeminiTimestamp(timestamp string) int64 {
	if timestamp == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339, timestamp)
	if err != nil {
		return 0
	}
	return t.Unix()
}

// downloadBatchResultsFile downloads and parses a batch results file from Gemini.
// Returns the parsed result items from the JSONL file and any parse errors encountered.
func (provider *GeminiProvider) downloadBatchResultsFile(ctx context.Context, key schemas.Key, fileName string) ([]schemas.BatchResultItem, []schemas.BatchError, *schemas.BifrostError) {
	// Create request to download the file
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Build download URL - use the download endpoint with alt=media
	// The base URL is like https://generativelanguage.googleapis.com/v1beta
	// We need to change it to https://generativelanguage.googleapis.com/download/v1beta
	baseURL := strings.Replace(provider.networkConfig.BaseURL, "/v1beta", "/download/v1beta", 1)

	filePath, bifrostErr := geminiResourcePath(fileName, "files", "file_id")
	if bifrostErr != nil {
		return nil, nil, bifrostErr
	}

	url := fmt.Sprintf("%s/%s:download?alt=media", baseURL, filePath)

	provider.logger.Debug("gemini batch results file download url: " + url)
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodGet)
	setGeminiAuthHeader(req, key.Value.GetValue())

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, nil, bifrostErr
	}

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		return nil, nil, providerUtils.SetErrorLatency(parseGeminiError(resp), latency)
	}

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}

	results, parseErrors := parseGeminiBatchResultsJSONL(body, provider.logger.Warn)
	return results, parseErrors, nil
}

func parseGeminiBatchResultsJSONL(body []byte, warnf func(string, ...any)) ([]schemas.BatchResultItem, []schemas.BatchError) {
	results := make([]schemas.BatchResultItem, 0)
	lineIndex := 0
	parseResult := providerUtils.ParseJSONL(body, func(line []byte) error {
		sourceIndex := lineIndex
		lineIndex++

		var resultLine GeminiBatchFileResultLine
		if err := sonic.Unmarshal(line, &resultLine); err != nil {
			if warnf != nil {
				warnf("gemini batch results file parse error: %s", strconv.QuoteToASCII(err.Error()))
			}
			return err
		}

		resultItem, err := geminiFileResultToBatchResultItem(resultLine, fmt.Sprintf("request-%d", sourceIndex))
		if err != nil {
			if warnf != nil {
				warnf("gemini batch results file response parse error: %s", strconv.QuoteToASCII(err.Error()))
			}
			return err
		}
		results = append(results, resultItem)
		return nil
	})

	return results, parseResult.Errors
}

func geminiFileResultToBatchResultItem(resultLine GeminiBatchFileResultLine, fallbackID string) (schemas.BatchResultItem, error) {
	customID := resultLine.CustomID
	if customID == "" {
		customID = resultLine.Key
	}
	if customID == "" {
		customID = fallbackID
	}
	item := schemas.BatchResultItem{CustomID: customID}
	if resultLine.Error != nil {
		item.Error = &schemas.BatchResultError{
			Code:    fmt.Sprintf("%d", resultLine.Error.Code),
			Message: resultLine.Error.Message,
		}
		return item, nil
	}
	if len(resultLine.Response) == 0 || strings.TrimSpace(string(resultLine.Response)) == "null" {
		return schemas.BatchResultItem{}, fmt.Errorf("gemini batch result line has neither response nor error")
	}

	var envelope GeminiFileResponseLine
	if err := sonic.Unmarshal(resultLine.Response, &envelope); err != nil {
		return item, err
	}
	if envelope.StatusCode != 0 || envelope.Body != nil {
		item.Response = &schemas.BatchResultResponse{
			StatusCode: envelope.StatusCode,
			Body:       normalizeBatchBody(envelope.Body),
		}
		return item, nil
	}

	var native GenerateContentResponse
	if err := sonic.Unmarshal(resultLine.Response, &native); err != nil {
		return item, err
	}
	item.Response = &schemas.BatchResultResponse{
		StatusCode: http.StatusOK,
		Body:       geminiGenerateContentToBatchResultBody(&native),
	}
	return item, nil
}

// geminiBatchOutput extracts the batch output (a responses file name or inline responses)
// from a Gemini batch job response. The generativelanguage REST API reports the output
// under the Operation's top-level `response` field, mirrored in `metadata.output`; the
// `dest` field is a client-SDK-only abstraction and is never present on the wire. The
// top-level response is preferred, with metadata.output as a fallback.
func geminiBatchOutput(resp *GeminiBatchJobResponse) (fileName string, inlined []GeminiInlinedResponse) {
	if resp == nil {
		return "", nil
	}
	if resp.Response != nil {
		fileName = resp.Response.ResponsesFile
		if resp.Response.InlinedResponses != nil {
			inlined = resp.Response.InlinedResponses.InlinedResponses
		}
	}
	if fileName == "" && len(inlined) == 0 && resp.Metadata != nil && resp.Metadata.Output != nil {
		fileName = resp.Metadata.Output.ResponsesFile
		if resp.Metadata.Output.InlinedResponses != nil {
			inlined = resp.Metadata.Output.InlinedResponses.InlinedResponses
		}
	}
	return fileName, inlined
}

// geminiGenerateContentToBatchResultBody flattens a Gemini GenerateContentResponse into
// the compact result body shape shared by the inline and file-based batch result paths.
func geminiGenerateContentToBatchResultBody(resp *GenerateContentResponse) map[string]interface{} {
	body := make(map[string]interface{})
	if resp == nil {
		return body
	}
	if len(resp.Candidates) > 0 {
		candidate := resp.Candidates[0]
		if candidate.Content != nil && len(candidate.Content.Parts) > 0 {
			var textParts []string
			for _, part := range candidate.Content.Parts {
				if part == nil {
					continue
				}
				if part.Text != "" {
					textParts = append(textParts, part.Text)
				}
			}
			if len(textParts) > 0 {
				body["text"] = strings.Join(textParts, "")
			}
		}
		body["finish_reason"] = string(candidate.FinishReason)
	}
	if resp.UsageMetadata != nil {
		completionTokens := resp.UsageMetadata.CandidatesTokenCount + resp.UsageMetadata.ThoughtsTokenCount
		usage := map[string]interface{}{
			"prompt_tokens":     resp.UsageMetadata.PromptTokenCount,
			"completion_tokens": completionTokens,
			"total_tokens":      resp.UsageMetadata.TotalTokenCount,
		}
		if resp.UsageMetadata.ThoughtsTokenCount > 0 {
			usage["completion_tokens_details"] = map[string]interface{}{
				"reasoning_tokens": resp.UsageMetadata.ThoughtsTokenCount,
			}
		}
		// Surface cached input tokens in OpenAI's shape so batch accounting can
		// apply the cache-read discount. Like OpenAI's prompt_tokens, Gemini's
		// PromptTokenCount already includes these, so this is a breakdown of
		// prompt_tokens rather than an addition to it.
		if resp.UsageMetadata.CachedContentTokenCount > 0 {
			usage["prompt_tokens_details"] = map[string]interface{}{
				"cached_tokens": resp.UsageMetadata.CachedContentTokenCount,
			}
		}
		body["usage"] = usage
	}
	return body
}

// geminiInlineResponseToBatchResultItem converts a single Gemini inline batch response
// into a Bifrost BatchResultItem. customIDFallback is used when the response carries no
// metadata key.
func geminiInlineResponseToBatchResultItem(inlineResp GeminiInlinedResponse, customIDFallback string) schemas.BatchResultItem {
	customID := customIDFallback
	if inlineResp.Metadata != nil && inlineResp.Metadata.Key != "" {
		customID = inlineResp.Metadata.Key
	}

	resultItem := schemas.BatchResultItem{CustomID: customID}
	if inlineResp.Error != nil {
		resultItem.Error = &schemas.BatchResultError{
			Code:    fmt.Sprintf("%d", inlineResp.Error.Code),
			Message: inlineResp.Error.Message,
		}
	} else if inlineResp.Response != nil {
		resultItem.Response = &schemas.BatchResultResponse{
			StatusCode: 200,
			Body:       geminiGenerateContentToBatchResultBody(inlineResp.Response),
		}
	}
	return resultItem
}

// normalizeBatchBody converts camelCase usage keys (promptTokens, completionTokens,
// totalTokens) to snake_case as expected by the batch accounting pricing code.
func normalizeBatchBody(body map[string]interface{}) map[string]interface{} {
	if body == nil {
		return nil
	}
	out := make(map[string]interface{}, len(body))
	for k, v := range body {
		out[k] = v
	}
	if raw, ok := body["usage"]; ok {
		if usage, ok := raw.(map[string]interface{}); ok {
			normalized := make(map[string]interface{}, len(usage))
			for k, v := range usage {
				switch k {
				case "promptTokens":
					normalized["prompt_tokens"] = v
				case "completionTokens":
					normalized["completion_tokens"] = v
				case "totalTokens":
					normalized["total_tokens"] = v
				default:
					normalized[k] = v
				}
			}
			out["usage"] = normalized
		}
	}
	return out
}

// extractGeminiUsageMetadata extracts usage metadata (as ints) from Gemini response
func extractGeminiUsageMetadata(geminiResponse *GenerateContentResponse) (int, int, int) {
	var inputTokens, outputTokens, totalTokens int
	if geminiResponse.UsageMetadata != nil {
		usageMetadata := geminiResponse.UsageMetadata
		inputTokens = int(usageMetadata.PromptTokenCount)
		outputTokens = int(usageMetadata.CandidatesTokenCount)
		totalTokens = int(usageMetadata.TotalTokenCount)
	}
	return inputTokens, outputTokens, totalTokens
}
