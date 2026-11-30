// Package logging provides database operations for the GORM-based logging plugin
package logging

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/jobaccounting"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/streaming"
)

const realtimeMissingTranscriptText = "[Audio transcription unavailable]"

const (
	logStatusProcessing = "processing"
	logStatusSuccess    = "success"
	logStatusError      = "error"
	logStatusCancelled  = "cancelled"
	// An MCP round whose server asked the caller for input; the retry is its own row.
	logStatusInputRequired = "input_required"
)

func logStatusForError(err *schemas.BifrostError) string {
	if isCancelledLogError(err) {
		return logStatusCancelled
	}
	return logStatusError
}

func isCancelledLogError(err *schemas.BifrostError) bool {
	if err == nil {
		return false
	}
	if err.StatusCode != nil && *err.StatusCode == 499 {
		return true
	}
	if err.Error == nil || err.Error.Type == nil {
		return false
	}
	switch *err.Error.Type {
	case schemas.RequestCancelled:
		return true
	case schemas.RequestTimedOut:
		return isContextTimeoutLogError(err)
	default:
		return false
	}
}

func isContextTimeoutLogError(err *schemas.BifrostError) bool {
	if err == nil || err.Error == nil {
		return false
	}
	message := strings.ToLower(strings.TrimSpace(err.Error.Message))
	if message == "" || message == strings.ToLower(schemas.ErrProviderRequestTimedOut) {
		return false
	}
	return strings.Contains(message, "by context") ||
		strings.Contains(message, "context deadline exceeded")
}

// insertInitialLogEntry creates a new log entry in the database using GORM
func (p *LoggerPlugin) insertInitialLogEntry(
	ctx context.Context,
	requestID string,
	parentRequestID string,
	timestamp time.Time,
	fallbackIndex int,
	routingEnginesUsed []string, // list of routing engines used
	data *InitialLogData,
) error {
	entry := &logstore.Log{
		ID:            requestID,
		Timestamp:     timestamp,
		Object:        data.Object,
		Provider:      data.Provider,
		Model:         data.Model,
		FallbackIndex: fallbackIndex,
		Status:        logStatusProcessing,
		Stream:        false,
		CreatedAt:     timestamp,
		// Set parsed fields for serialization
		InputHistoryParsed:          data.InputHistory,
		ResponsesInputHistoryParsed: data.ResponsesInputHistory,
		ParamsParsed:                data.Params,
		ToolsParsed:                 data.Tools,
		SpeechInputParsed:           data.SpeechInput,
		TranscriptionInputParsed:    data.TranscriptionInput,
		OCRInputParsed:              data.OCRInput,
		ImageGenerationInputParsed:  data.ImageGenerationInput,
		ImageEditInputParsed:        data.ImageEditInput,
		ImageVariationInputParsed:   data.ImageVariationInput,
		RoutingEnginesUsed:          routingEnginesUsed,
		MetadataParsed:              data.Metadata,
		VideoGenerationInputParsed:  data.VideoGenerationInput,
		VideoEditInputParsed:        data.VideoEditInput,
		PassthroughRequestBody:      data.PassthroughRequestBody,
	}
	if parentRequestID != "" {
		entry.ParentRequestID = &parentRequestID
	}
	if data.UserAgent != "" {
		entry.UserAgent = new(clampString(data.UserAgent, maxPersistedUserAgentLen))
		if data.App == "" {
			data.App = p.detectAppFromUserAgent(data.UserAgent)
		}
	}
	if data.App != "" {
		entry.App = new(clampString(data.App, maxPersistedAppLen))
	}
	entry.ClientIP = optionalString(data.ClientIP)
	return p.store.CreateIfNotExists(ctx, entry)
}

// applySerializedLogUpdates copies serialized fields from a temporary log entry
// into the GORM update map, respecting content-logging gates.
func applySerializedLogUpdates(
	updates map[string]interface{},
	entry *logstore.Log,
	data *UpdateLogData,
	cacheMetadata *schemas.BifrostCacheMetadata,
	contentLoggingEnabled bool,
) {
	if data.ChatOutput != nil && contentLoggingEnabled {
		updates["output_message"] = entry.OutputMessage
		updates["content_summary"] = entry.ContentSummary
	}

	if contentLoggingEnabled {
		if data.ResponsesOutput != nil {
			updates["responses_output"] = entry.ResponsesOutput
		}
		if data.ListModelsOutput != nil {
			updates["list_models_output"] = entry.ListModelsOutput
		}
		if data.EmbeddingOutput != nil {
			updates["embedding_output"] = entry.EmbeddingOutput
		}
		if data.RerankOutput != nil {
			updates["rerank_output"] = entry.RerankOutput
			updates["content_summary"] = entry.ContentSummary
		}
		if data.OCROutput != nil {
			updates["ocr_output"] = entry.OCROutput
			updates["content_summary"] = entry.ContentSummary
		}
		if data.SpeechOutput != nil {
			updates["speech_output"] = entry.SpeechOutput
		}
		if data.TranscriptionOutput != nil {
			updates["transcription_output"] = entry.TranscriptionOutput
		}
		if data.ImageGenerationOutput != nil {
			updates["image_generation_output"] = entry.ImageGenerationOutput
		}
		if data.VideoGenerationOutput != nil {
			updates["video_generation_output"] = entry.VideoGenerationOutput
		}
		if data.VideoRetrieveOutput != nil {
			updates["video_retrieve_output"] = entry.VideoRetrieveOutput
		}
		if data.VideoDownloadOutput != nil {
			updates["video_download_output"] = entry.VideoDownloadOutput
		}
		if data.VideoListOutput != nil {
			updates["video_list_output"] = entry.VideoListOutput
		}
		if data.VideoDeleteOutput != nil {
			updates["video_delete_output"] = entry.VideoDeleteOutput
		}
	}

	if data.TokenUsage != nil {
		updates["token_usage"] = entry.TokenUsage
		updates["prompt_tokens"] = data.TokenUsage.PromptTokens
		updates["completion_tokens"] = data.TokenUsage.CompletionTokens
		updates["total_tokens"] = data.TokenUsage.TotalTokens
		updates["cached_read_tokens"] = entry.CachedReadTokens
	}

	if cacheMetadata != nil {
		updates["cache_debug"] = entry.CacheDebug
	}
	if data.ErrorDetails != nil {
		updates["error_details"] = entry.ErrorDetails
	}
}

// updateLogEntry updates an existing log entry using GORM
func (p *LoggerPlugin) updateLogEntry(
	ctx context.Context,
	requestID string,
	selectedKeyID string,
	selectedKeyName string,
	latency int64,
	virtualKeyID string,
	virtualKeyName string,
	routingRuleID string,
	routingRuleName string,
	numberOfRetries int,
	cacheMetadata *schemas.BifrostCacheMetadata,
	routingEngineLogs string,
	data *UpdateLogData,
	contentLoggingEnabled bool,
) error {
	updates := make(map[string]interface{})
	if selectedKeyID != "" {
		updates["selected_key_id"] = selectedKeyID
	}
	if selectedKeyName != "" {
		updates["selected_key_name"] = selectedKeyName
	}
	if latency != 0 {
		updates["latency"] = float64(latency)
	}
	updates["status"] = data.Status
	if virtualKeyID != "" {
		updates["virtual_key_id"] = virtualKeyID
	}
	if virtualKeyName != "" {
		updates["virtual_key_name"] = virtualKeyName
	}
	if routingRuleID != "" {
		updates["routing_rule_id"] = routingRuleID
	}
	if routingRuleName != "" {
		updates["routing_rule_name"] = routingRuleName
	}
	if numberOfRetries != 0 {
		updates["number_of_retries"] = numberOfRetries
	}
	if routingEngineLogs != "" {
		updates["routing_engine_logs"] = routingEngineLogs
	}
	tempEntry := &logstore.Log{}
	needsSerialization := false

	if contentLoggingEnabled {
		if data.ChatOutput != nil {
			tempEntry.OutputMessageParsed = data.ChatOutput
			needsSerialization = true
		}
		if data.ResponsesOutput != nil {
			tempEntry.ResponsesOutputParsed = data.ResponsesOutput
			needsSerialization = true
		}
		if data.ListModelsOutput != nil {
			tempEntry.ListModelsOutputParsed = data.ListModelsOutput
			needsSerialization = true
		}
		if data.EmbeddingOutput != nil {
			tempEntry.EmbeddingOutputParsed = data.EmbeddingOutput
			needsSerialization = true
		}
		if data.RerankOutput != nil {
			tempEntry.RerankOutputParsed = data.RerankOutput
			needsSerialization = true
		}
		if data.OCROutput != nil {
			tempEntry.OCROutputParsed = data.OCROutput
			needsSerialization = true
		}
		if data.SpeechOutput != nil {
			tempEntry.SpeechOutputParsed = data.SpeechOutput
			needsSerialization = true
		}
		if data.TranscriptionOutput != nil {
			tempEntry.TranscriptionOutputParsed = data.TranscriptionOutput
			needsSerialization = true
		}
		if data.ImageGenerationOutput != nil {
			tempEntry.ImageGenerationOutputParsed = data.ImageGenerationOutput
			needsSerialization = true
		}
		if data.VideoGenerationOutput != nil {
			tempEntry.VideoGenerationOutputParsed = data.VideoGenerationOutput
			needsSerialization = true
		}
		if data.VideoRetrieveOutput != nil {
			tempEntry.VideoRetrieveOutputParsed = data.VideoRetrieveOutput
			needsSerialization = true
		}
		if data.VideoDownloadOutput != nil {
			tempEntry.VideoDownloadOutputParsed = data.VideoDownloadOutput
			needsSerialization = true
		}
		if data.VideoListOutput != nil {
			tempEntry.VideoListOutputParsed = data.VideoListOutput
			needsSerialization = true
		}
		if data.VideoDeleteOutput != nil {
			tempEntry.VideoDeleteOutputParsed = data.VideoDeleteOutput
			needsSerialization = true
		}

		// Handle raw request marshaling and logging
		if data.IsLargePayloadRequest {
			// Large payload preview is already a string — skip sonic.Marshal to avoid
			// double-encoding a pre-truncated preview string.
			if str, ok := data.RawRequest.(string); ok {
				updates["raw_request"] = str
			}
		} else if data.RawRequest != nil {
			rawRequestBytes, err := sonic.Marshal(data.RawRequest)
			if err != nil {
				p.logger.Error("failed to marshal raw request: %v", err)
			} else {
				updates["raw_request"] = string(rawRequestBytes)
			}
		}
	}

	if data.TokenUsage != nil {
		tempEntry.TokenUsageParsed = data.TokenUsage
		needsSerialization = true
	}

	// Handle cost from pricing plugin
	if data.Cost != nil {
		updates["cost"] = *data.Cost
	}

	// Handle cache metadata.
	if cacheMetadata != nil {
		tempEntry.CacheDebugParsed = cacheMetadata
		needsSerialization = true
	}

	if data.ErrorDetails != nil {
		shouldStoreRaw, _ := ctx.Value(schemas.BifrostContextKeyShouldStoreRawInLogs).(bool)
		tempEntry.ErrorDetailsParsed = sanitizeErrorForLogging(data.ErrorDetails, contentLoggingEnabled, shouldStoreRaw)
		needsSerialization = true
	}

	if needsSerialization {
		if err := tempEntry.SerializeFields(); err != nil {
			p.logger.Error("failed to serialize log update fields: %v", err)
		} else {
			applySerializedLogUpdates(updates, tempEntry, data, cacheMetadata, contentLoggingEnabled)
		}
	}

	// Flag is set outside the content logging guard so the dashboard can always
	// tag large payload requests regardless of content logging settings.
	if data.IsLargePayloadRequest {
		updates["is_large_payload_request"] = true
	}

	if data.IsLargePayloadResponse {
		updates["is_large_payload_response"] = true
		// Large payload preview is already a string — skip sonic.Marshal.
		if contentLoggingEnabled {
			if str, ok := data.RawResponse.(string); ok {
				updates["raw_response"] = str
			}
		}
	} else if contentLoggingEnabled && data.RawResponse != nil {
		rawResponseBytes, err := sonic.Marshal(data.RawResponse)
		if err != nil {
			p.logger.Error("failed to marshal raw response: %v", err)
		} else {
			updates["raw_response"] = string(rawResponseBytes)
		}
	}
	return p.store.Update(ctx, requestID, updates)
}

// makePostWriteCallback creates a callback function for use after the batch writer commits.
// It receives the already-inserted entry directly (no DB re-read needed).
func (p *LoggerPlugin) makePostWriteCallback(enrichFn func(*logstore.Log)) func(entry *logstore.Log) {
	return func(entry *logstore.Log) {
		if entry == nil {
			return
		}
		if enrichFn != nil {
			enrichFn(entry)
		}
		p.notifyLogCallbacks(p.ctx, entry)
	}
}

// speechSessionObject is the object of a speech session's row, which an HTTP speech stream's is not.
const speechSessionObject = "speech.session"

// applySpeechSessionInput records the text a speech session spoke as the row's input.
func applySpeechSessionInput(entry *logstore.Log, result *schemas.BifrostResponse, contentLoggingEnabled bool) {
	if !contentLoggingEnabled || result == nil || result.SpeechStreamResponse == nil || result.SpeechStreamResponse.SessionInput == "" {
		return
	}
	entry.SpeechInputParsed = &schemas.SpeechInput{Input: result.SpeechStreamResponse.SessionInput}
}

// applyStreamingOutputToEntry applies accumulated streaming data to a log entry.
// shouldStoreRaw gates whether raw request/response bytes are written to the entry.
func (p *LoggerPlugin) applyStreamingOutputToEntry(entry *logstore.Log, streamResponse *streaming.ProcessedStreamResponse, shouldStoreRaw bool, contentLoggingEnabled bool) {
	defer applyRefusalLogOutcome(entry)
	if streamResponse.Data == nil {
		return
	}

	// Handle error case first
	if streamResponse.Data.ErrorDetails != nil {
		entry.Status = logStatusForError(streamResponse.Data.ErrorDetails)
		entry.ErrorDetailsParsed = sanitizeErrorForLogging(streamResponse.Data.ErrorDetails, contentLoggingEnabled, shouldStoreRaw)
		latF := float64(streamResponse.Data.Latency)
		entry.Latency = &latF
	} else {
		entry.Status = logStatusSuccess
		latF := float64(streamResponse.Data.Latency)
		entry.Latency = &latF
	}

	// Update model and alias from resolved/requested model pair.
	applyModelAlias(entry, streamResponse.RequestedModel, streamResponse.ResolvedModel)

	// Token usage
	if streamResponse.Data.TokenUsage != nil {
		usage := streamResponse.Data.TokenUsage.DeepCopy()
		entry.TokenUsageParsed = usage
		p.dropIgnoredProviderCost(entry)
		entry.PromptTokens = usage.PromptTokens
		entry.CompletionTokens = usage.CompletionTokens
		entry.TotalTokens = usage.TotalTokens
	}
	if streamResponse.Data.ServiceTier != nil {
		entry.ServiceTier = new(string(*streamResponse.Data.ServiceTier))
	}
	// Speed/InferenceGeo come off the usage struct (the provider sets them there for
	// exactly this reason). ServiceTier is accumulated separately from the streamed
	// response envelope above.
	applyServedTierToEntry(entry, nil, streamResponse.Data.TokenUsage)

	// Cost
	if streamResponse.Data.Cost != nil {
		entry.Cost = streamResponse.Data.Cost
	}

	// Cache
	if streamResponse.Data.CacheDebug != nil {
		entry.CacheDebugParsed = streamResponse.Data.CacheDebug
	}
	if streamResponse.Data.GuardrailDebug != nil {
		entry.GuardrailDebugParsed = streamResponse.Data.GuardrailDebug
	}

	// Finish/stop reason - always persist regardless of content logging settings
	if streamResponse.Data.FinishReason != nil {
		entry.StopReason = streamResponse.Data.FinishReason
	}

	// Passthrough status code
	if streamResponse.Data.PassthroughOutput != nil {
		if params, ok := entry.ParamsParsed.(*schemas.PassthroughLogParams); ok {
			params.StatusCode = streamResponse.Data.PassthroughOutput.StatusCode
		}
	}

	if contentLoggingEnabled {
		// Transcription output
		if streamResponse.Data.TranscriptionOutput != nil {
			entry.TranscriptionOutputParsed = streamResponse.Data.TranscriptionOutput
		}
		// Speech output
		if streamResponse.Data.AudioOutput != nil && len(streamResponse.Data.AudioOutput.Audio) > 0 {
			entry.SpeechOutputParsed = streamResponse.Data.AudioOutput
		}
		// Image generation output
		if streamResponse.Data.ImageGenerationOutput != nil {
			entry.ImageGenerationOutputParsed = streamResponse.Data.ImageGenerationOutput
		}
		// Output message
		if streamResponse.Data.OutputMessage != nil {
			entry.OutputMessageParsed = streamResponse.Data.OutputMessage
		}
		// Responses output
		if streamResponse.Data.OutputMessages != nil {
			entry.ResponsesOutputParsed = streamResponse.Data.OutputMessages
		}
		// Passthrough output
		if streamResponse.Data.PassthroughOutput != nil {
			entry.PassthroughResponseBody = string(streamResponse.Data.PassthroughOutput.Body)
		}
		if shouldStoreRaw {
			// Raw request
			if streamResponse.RawRequest != nil && *streamResponse.RawRequest != nil {
				switch raw := (*streamResponse.RawRequest).(type) {
				case string:
					entry.RawRequest = strings.TrimSpace(raw)
				default:
					rawRequestBytes, err := sonic.Marshal(raw)
					if err == nil {
						entry.RawRequest = string(rawRequestBytes)
					}
				}
			}
			// Raw response
			if streamResponse.Data.RawResponse != nil {
				entry.RawResponse = *streamResponse.Data.RawResponse
				entry.RawResponseFormat = streamResponse.Data.RawResponseFormat
			}
		}
	}

	// Tool calls - names are always persisted, the full payload follows content policy
	applyToolCallsToEntry(entry, collectToolCalls(streamResponse.Data.OutputMessage, streamResponse.Data.OutputMessages), contentLoggingEnabled)
}

// applyServedTierToEntry records the billing tier the provider actually served —
// OpenAI's service_tier (priority/flex) and Anthropic's speed (fast mode) and
// inference_geo (data residency). All three scale token rates, so cost
// recomputation cannot reprice a row without them.
//
// These need dedicated columns rather than riding along in token_usage:
// BifrostLLMUsage tags Speed and InferenceGeo `json:"-"`, and service_tier lives on
// the response rather than on usage at all. The columns are also outside the
// payload set, so they survive hybrid offload and content-hidden rows.
//
// The values are the *served* tier, not the requested one. Providers echo what they
// actually did, so a request that asked for fast mode but fell back reports
// "standard" and must bill at standard rates.
// usage may be nil; it is the fallback source for Speed and InferenceGeo on the
// streaming path, where the accumulator rebuilds a response envelope that carries
// neither but the provider does populate them on the usage struct.
func applyServedTierToEntry(entry *logstore.Log, result *schemas.BifrostResponse, usage *schemas.BifrostLLMUsage) {
	if entry == nil {
		return
	}

	var (
		serviceTier  *schemas.BifrostServiceTier
		speed        *string
		inferenceGeo *string
	)
	if result != nil {
		switch {
		case result.ChatResponse != nil:
			serviceTier, speed, inferenceGeo = result.ChatResponse.ServiceTier, result.ChatResponse.Speed, result.ChatResponse.InferenceGeo
		case result.ResponsesResponse != nil:
			serviceTier, speed, inferenceGeo = result.ResponsesResponse.ServiceTier, result.ResponsesResponse.Speed, result.ResponsesResponse.InferenceGeo
		case result.ResponsesStreamResponse != nil && result.ResponsesStreamResponse.Response != nil:
			r := result.ResponsesStreamResponse.Response
			serviceTier, speed, inferenceGeo = r.ServiceTier, r.Speed, r.InferenceGeo
		case result.PassthroughResponse != nil && result.PassthroughResponse.PassthroughUsage != nil:
			serviceTier = result.PassthroughResponse.PassthroughUsage.ServiceTier
		}
	}
	if usage != nil {
		if speed == nil {
			speed = usage.Speed
		}
		if inferenceGeo == nil {
			inferenceGeo = usage.InferenceGeo
		}
	}

	// Only overwrite on a non-nil value. Streaming assembles an entry across many
	// chunks and the tier arrives on whichever chunk carries the response envelope;
	// a later usage-only chunk must not blank what an earlier one established.
	if serviceTier != nil {
		entry.ServiceTier = new(string(*serviceTier))
	}
	if speed != nil {
		entry.Speed = speed
	}
	if inferenceGeo != nil {
		entry.InferenceGeo = inferenceGeo
	}
}

// isPassthroughErrorResponse returns true when the result is a passthrough
// response with a provider-reported HTTP error status (4xx or 5xx).
func isPassthroughErrorResponse(result *schemas.BifrostResponse) bool {
	return result != nil &&
		result.PassthroughResponse != nil &&
		result.PassthroughResponse.StatusCode >= 400
}

// applyNonStreamingOutputToEntry applies non-streaming response data to a log entry.
// shouldStoreRaw gates whether raw request/response bytes are written to the entry.
// responseStopReason returns the stop reason a non-streaming response reports: the first choice's
// finish reason for text and chat completions, the response-level stop reason for Responses.
func responseStopReason(result *schemas.BifrostResponse) *string {
	var stopReason *string
	if result.TextCompletionResponse != nil && len(result.TextCompletionResponse.Choices) > 0 {
		if choice := result.TextCompletionResponse.Choices[0]; choice.FinishReason != nil {
			stopReason = choice.FinishReason
		}
	}
	if result.ChatResponse != nil && len(result.ChatResponse.Choices) > 0 {
		if choice := result.ChatResponse.Choices[0]; choice.FinishReason != nil {
			stopReason = choice.FinishReason
		}
	}
	if result.ResponsesResponse != nil && result.ResponsesResponse.StopReason != nil {
		stopReason = result.ResponsesResponse.StopReason
	}
	return stopReason
}

// recordSearchResultCount writes how many results a Search matched onto the row. This is not
// content: it is how cost recomputation tells a billed Search from an empty, free one, because
// the response it rebuilds has no result pages to count (the count is all of a Search that the
// row keeps — see rawResponseIsLoggable). It is therefore recorded whatever the content policy
// decided, unlike the parsed output beside it, and an empty result set is recorded as 0 so that
// "matched nothing" stays distinguishable from a row written before the column existed.
func recordSearchResultCount(entry *logstore.Log, result *schemas.BifrostResponse) {
	if entry == nil || result == nil || result.SearchResponse == nil {
		return
	}
	n := len(result.SearchResponse.Results)
	entry.SearchResultCount = &n
}

// applyContentOutputToEntry sets the content output of a non-streaming response on entry: the
// conversation (text and chat completions as OutputMessage, Responses and compaction as
// ResponsesOutput) and the per-kind outputs (list models, embeddings, rerank, decisions, OCR,
// speech, transcription, images and video). Callers gate it on content logging. Passthrough log
// parsing applies it to the typed response decoded from a passthrough body, so both rows record
// the same fields.
func applyContentOutputToEntry(entry *logstore.Log, result *schemas.BifrostResponse) {
	if result.ListModelsResponse != nil && result.ListModelsResponse.Data != nil {
		entry.ListModelsOutputParsed = result.ListModelsResponse.Data
	}
	if result.TextCompletionResponse != nil {
		if len(result.TextCompletionResponse.Choices) > 0 {
			choice := result.TextCompletionResponse.Choices[0]
			if choice.TextCompletionResponseChoice != nil {
				entry.OutputMessageParsed = &schemas.ChatMessage{
					Role: schemas.ChatMessageRoleAssistant,
					Content: &schemas.ChatMessageContent{
						ContentStr: choice.TextCompletionResponseChoice.Text,
					},
				}
			}
		}
	}
	if result.ChatResponse != nil {
		if len(result.ChatResponse.Choices) > 0 {
			choice := result.ChatResponse.Choices[0]
			if choice.ChatNonStreamResponseChoice != nil {
				entry.OutputMessageParsed = choice.ChatNonStreamResponseChoice.Message
			}
		}
	}
	if result.ResponsesResponse != nil {
		entry.ResponsesOutputParsed = result.ResponsesResponse.Output
	}
	if result.CompactionResponse != nil {
		entry.ResponsesOutputParsed = result.CompactionResponse.Output
	}
	if result.EmbeddingResponse != nil && len(result.EmbeddingResponse.Data) > 0 {
		entry.EmbeddingOutputParsed = result.EmbeddingResponse.Data
	}
	if result.RerankResponse != nil && len(result.RerankResponse.Results) > 0 {
		entry.RerankOutputParsed = result.RerankResponse.Results
	}
	if result.DecisionResponse != nil && len(result.DecisionResponse.Answers) > 0 {
		if answersJSON, err := sonic.Marshal(result.DecisionResponse.Answers); err == nil {
			answers := string(answersJSON)
			entry.OutputMessageParsed = &schemas.ChatMessage{
				Role: schemas.ChatMessageRoleAssistant,
				Content: &schemas.ChatMessageContent{
					ContentStr: &answers,
				},
			}
		}
	}
	if result.OCRResponse != nil {
		entry.OCROutputParsed = result.OCRResponse
	}
	if result.SpeechResponse != nil {
		entry.SpeechOutputParsed = result.SpeechResponse
	}
	if result.TranscriptionResponse != nil {
		entry.TranscriptionOutputParsed = result.TranscriptionResponse
	}
	if result.ImageGenerationResponse != nil {
		entry.ImageGenerationOutputParsed = result.ImageGenerationResponse
	}
	if result.VideoGenerationResponse != nil {
		// Generation, remix and retrieve all return BifrostVideoGenerationResponse;
		// the request type is the only discriminator.
		if result.GetExtraFields().RequestType == schemas.VideoRetrieveRequest {
			entry.VideoRetrieveOutputParsed = result.VideoGenerationResponse
		} else {
			entry.VideoGenerationOutputParsed = result.VideoGenerationResponse
		}
	}
	if result.VideoDownloadResponse != nil {
		entry.VideoDownloadOutputParsed = result.VideoDownloadResponse
	}
	if result.VideoListResponse != nil {
		entry.VideoListOutputParsed = result.VideoListResponse
	}
	if result.VideoDeleteResponse != nil {
		entry.VideoDeleteOutputParsed = result.VideoDeleteResponse
	}
}

// rawResponseIsLoggable reports whether a non-streaming response body may be persisted when
// content logging and raw storage are both on.
//
// Search and Fetch are excluded because their raw bodies carry result content: a Fetch with
// need_content returns whole page text, and a Search result can carry page content too. The row
// keeps the query or URL that captureRequestInput records instead. ExtraFields.RawResponse is
// left as it is, so the API still returns it when send_back_raw_response is enabled — this
// filters the logger's write only.
func rawResponseIsLoggable(requestType schemas.RequestType) bool {
	return requestType != schemas.SearchRequest && requestType != schemas.FetchRequest
}

// rawRequestForLogging returns the request body to persist for a raw-storage row.
//
// A Fetch body carries its URL, and a caller can put a token in that URL's query string even
// though the handler refuses userinfo. The URL kept in Params is already redacted, so storing
// the body as captured would write the token to a column the caller can read back. Only the
// stored copy is changed: the body the provider received still carries the full URL.
func rawRequestForLogging(requestType schemas.RequestType, rawRequest any) any {
	if requestType != schemas.FetchRequest {
		return rawRequest
	}
	switch body := rawRequest.(type) {
	case map[string]any:
		if rawURL, ok := body["url"].(string); ok {
			redacted := make(map[string]any, len(body))
			for field, value := range body {
				redacted[field] = value
				if field == "url" {
					redacted[field] = redactFetchURL(rawURL)
				}
			}
			return redacted
		}
		return body
	case []byte:
		var decoded map[string]any
		if err := sonic.Unmarshal(body, &decoded); err == nil {
			if redacted, ok := rawRequestForLogging(requestType, decoded).(map[string]any); ok {
				if encoded, err := sonic.Marshal(redacted); err == nil {
					return encoded
				}
			}
		}
		return body
	case string:
		if redacted, ok := rawRequestForLogging(requestType, []byte(body)).([]byte); ok {
			return string(redacted)
		}
		return body
	default:
		return rawRequest
	}
}

func (p *LoggerPlugin) applyNonStreamingOutputToEntry(entry *logstore.Log, result *schemas.BifrostResponse, shouldStoreRaw bool, contentLoggingEnabled bool) {
	defer applyRefusalLogOutcome(entry)
	if result == nil {
		return
	}
	// Token usage, via the normalizer the span path also uses, so this row and
	// the span for the same request cannot report different token counts.
	usage := result.NormalizedUsage()
	if usage != nil {
		usage = usage.DeepCopy()
		entry.TokenUsageParsed = usage
		p.dropIgnoredProviderCost(entry)
		entry.PromptTokens = usage.PromptTokens
		entry.CompletionTokens = usage.CompletionTokens
		entry.TotalTokens = usage.TotalTokens
	}
	applyServedTierToEntry(entry, result, usage)

	// Extract raw request/response and output content
	extraFields := result.GetExtraFields()

	// Extract stop_reason - always persist regardless of content logging settings
	if stopReason := responseStopReason(result); stopReason != nil {
		entry.StopReason = stopReason
	}

	// How many results a Search matched is a pricing input, not output content, so it is
	// recorded even when content logging is off — the reprice needs it to bill the row.
	recordSearchResultCount(entry, result)

	if contentLoggingEnabled {
		if shouldStoreRaw {
			if extraFields.RawRequest != nil {
				rawRequestBytes, err := sonic.Marshal(rawRequestForLogging(extraFields.RequestType, extraFields.RawRequest))
				if err == nil {
					entry.RawRequest = string(rawRequestBytes)
				}
			}
			if extraFields.RawResponse != nil && rawResponseIsLoggable(extraFields.RequestType) {
				rawRespBytes, err := sonic.Marshal(extraFields.RawResponse)
				if err == nil {
					entry.RawResponse = string(rawRespBytes)
				}
			}
		}
		applyContentOutputToEntry(entry, result)
		if result.PassthroughResponse != nil && len(result.PassthroughResponse.Body) > 0 {
			entry.PassthroughResponseBody = string(result.PassthroughResponse.Body)
		}
	}

	if result.PassthroughResponse != nil {
		if params, ok := entry.ParamsParsed.(*schemas.PassthroughLogParams); ok {
			params.StatusCode = result.PassthroughResponse.StatusCode
		}
	}

	// Tool calls - names are always persisted, the full payload follows content policy
	applyToolCallsToEntry(entry, nonStreamingToolCalls(result), contentLoggingEnabled)
}

// nonStreamingToolCalls pulls the tool calls out of whichever response shape a
// non-streaming result carries.
func nonStreamingToolCalls(result *schemas.BifrostResponse) []schemas.ChatAssistantMessageToolCall {
	if result == nil {
		return nil
	}
	if result.ChatResponse != nil && len(result.ChatResponse.Choices) > 0 {
		if choice := result.ChatResponse.Choices[0].ChatNonStreamResponseChoice; choice != nil {
			return collectToolCalls(choice.Message, nil)
		}
	}
	if result.ResponsesResponse != nil {
		return collectToolCalls(nil, result.ResponsesResponse.Output)
	}
	if result.CompactionResponse != nil {
		return collectToolCalls(nil, result.CompactionResponse.Output)
	}
	return nil
}

func (p *LoggerPlugin) applyRealtimeOutputToEntry(entry *logstore.Log, result *schemas.BifrostResponse, shouldStoreRaw bool, contentLoggingEnabled bool) {
	defer applyRefusalLogOutcome(entry)
	if result == nil || result.ResponsesResponse == nil {
		return
	}

	// Stop reason - always persist regardless of content logging settings
	if result.ResponsesResponse.StopReason != nil {
		entry.StopReason = result.ResponsesResponse.StopReason
	}

	if usage := result.ResponsesResponse.Usage; usage != nil {
		bifrostUsage := usage.ToBifrostLLMUsage()
		entry.TokenUsageParsed = bifrostUsage
		p.dropIgnoredProviderCost(entry)
		entry.PromptTokens = bifrostUsage.PromptTokens
		entry.CompletionTokens = bifrostUsage.CompletionTokens
		entry.TotalTokens = bifrostUsage.TotalTokens
		applyServedTierToEntry(entry, result, bifrostUsage)
	}

	if contentLoggingEnabled {
		if outputMessage := extractRealtimeOutputMessage(result.ResponsesResponse.Output); outputMessage != nil {
			entry.OutputMessageParsed = outputMessage
		}
	}
	// Tool calls - names are always persisted, the full payload follows content policy
	applyToolCallsToEntry(entry, collectToolCalls(nil, result.ResponsesResponse.Output), contentLoggingEnabled)

	extraFields := result.GetExtraFields()
	applyRealtimeRawRequestBackfill(entry, extraFields.RawRequest, contentLoggingEnabled, shouldStoreRaw)
	if shouldStoreRaw && contentLoggingEnabled && extraFields.RawResponse != nil {
		switch raw := extraFields.RawResponse.(type) {
		case string:
			entry.RawResponse = strings.TrimSpace(raw)
		default:
			if rawResponseBytes, err := sonic.Marshal(extraFields.RawResponse); err == nil {
				entry.RawResponse = string(rawResponseBytes)
			}
		}
	}
}

// applyRealtimeRawRequestBackfill writes RawRequest onto entry from an
// ExtraFields.RawRequest value (string or marshalable) and rebuilds
// InputHistoryParsed from any embedded realtime user/transcript events.
// Used by both success and error paths so realtime turns that fail mid-stream
// still surface their input transcript in logs.
// shouldStoreRaw gates whether entry.RawRequest is populated; InputHistoryParsed
// (parsed content) is always extracted when contentLoggingEnabled regardless.
func applyRealtimeRawRequestBackfill(entry *logstore.Log, rawRequest any, contentLoggingEnabled bool, shouldStoreRaw bool) {
	if !contentLoggingEnabled || rawRequest == nil {
		return
	}
	var rawStr string
	switch raw := rawRequest.(type) {
	case string:
		rawStr = strings.TrimSpace(raw)
	default:
		if rawRequestBytes, err := sonic.Marshal(rawRequest); err == nil {
			rawStr = string(rawRequestBytes)
		}
	}
	if rawStr == "" {
		return
	}
	if shouldStoreRaw {
		entry.RawRequest = rawStr
	}
	if inputHistory := extractRealtimeInputHistoryFromRawRequest(rawStr); len(inputHistory) > 0 {
		entry.InputHistoryParsed = mergeRealtimeInputHistory(entry.InputHistoryParsed, inputHistory)
		recordRealtimeInputItems(entry, rawStr)
	}
}

func extractRealtimeInputHistoryFromRawRequest(rawRequest string) []schemas.ChatMessage {
	rawRequest = strings.TrimSpace(rawRequest)
	if rawRequest == "" {
		return nil
	}

	parts := strings.Split(rawRequest, "\n\n")
	messages := make([]schemas.ChatMessage, 0, len(parts))
	for _, part := range parts {
		event, err := schemas.ParseRealtimeEvent([]byte(strings.TrimSpace(part)))
		if err != nil || event == nil {
			continue
		}

		switch {
		case schemas.IsRealtimeInputTranscriptEvent(event):
			if transcript := extractRealtimeTranscript(event); transcript != "" {
				messages = append(messages, schemas.ChatMessage{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentStr: schemas.Ptr(transcript),
					},
				})
			}
		case schemas.IsRealtimeUserInputEvent(event):
			if content := extractRealtimeRawItemContent(event.Item); content != "" {
				messages = append(messages, schemas.ChatMessage{
					Role: schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{
						ContentStr: schemas.Ptr(content),
					},
				})
			}
		case schemas.IsRealtimeToolOutputEvent(event):
			if content := extractRealtimeRawItemContent(event.Item); content != "" {
				messages = append(messages, schemas.ChatMessage{
					Role: schemas.ChatMessageRoleTool,
					Content: &schemas.ChatMessageContent{
						ContentStr: schemas.Ptr(content),
					},
					ChatToolMessage: &schemas.ChatToolMessage{
						ToolCallID: schemas.Ptr(event.Item.CallID),
					},
				})
			}
		}
	}

	if len(messages) == 0 {
		return nil
	}
	return messages
}

func mergeRealtimeInputHistory(existing, backfill []schemas.ChatMessage) []schemas.ChatMessage {
	if len(backfill) == 0 {
		return existing
	}

	// Run dedupe even when existing is empty so duplicate events inside the
	// same raw-event blob (same turn captured twice) collapse instead of
	// getting written out verbatim.
	merged := append([]schemas.ChatMessage(nil), existing...)
	for _, candidate := range backfill {
		if realtimeInputHistoryContainsEquivalent(merged, candidate) {
			continue
		}
		if candidate.Role == schemas.ChatMessageRoleUser {
			inserted := false
			for idx, msg := range merged {
				if msg.Role == schemas.ChatMessageRoleTool {
					merged = append(merged[:idx], append([]schemas.ChatMessage{candidate}, merged[idx:]...)...)
					inserted = true
					break
				}
			}
			if inserted {
				continue
			}
		}
		merged = append(merged, candidate)
	}
	return merged
}

func realtimeInputHistoryContainsEquivalent(history []schemas.ChatMessage, candidate schemas.ChatMessage) bool {
	candidateContent := strings.TrimSpace(realtimeInputHistoryMessageContent(candidate))
	candidateToolCallID := strings.TrimSpace(realtimeInputHistoryToolCallID(candidate))

	for _, existing := range history {
		if existing.Role != candidate.Role {
			continue
		}
		if strings.TrimSpace(realtimeInputHistoryMessageContent(existing)) != candidateContent {
			continue
		}
		if strings.TrimSpace(realtimeInputHistoryToolCallID(existing)) != candidateToolCallID {
			continue
		}
		return true
	}

	return false
}

func realtimeInputHistoryMessageContent(message schemas.ChatMessage) string {
	if message.Content == nil || message.Content.ContentStr == nil {
		return ""
	}
	return *message.Content.ContentStr
}

func realtimeInputHistoryToolCallID(message schemas.ChatMessage) string {
	if message.ChatToolMessage == nil || message.ChatToolMessage.ToolCallID == nil {
		return ""
	}
	return *message.ChatToolMessage.ToolCallID
}

func extractRealtimeTranscript(event *schemas.BifrostRealtimeEvent) string {
	if event == nil || event.ExtraParams == nil {
		return realtimeMissingTranscriptText
	}
	raw, ok := event.ExtraParams["transcript"]
	if !ok || len(raw) == 0 {
		return realtimeMissingTranscriptText
	}
	var transcript string
	if err := schemas.Unmarshal(raw, &transcript); err != nil {
		return realtimeMissingTranscriptText
	}
	transcript = strings.TrimSpace(transcript)
	if transcript == "" {
		return realtimeMissingTranscriptText
	}
	return transcript
}

func extractRealtimeRawItemContent(item *schemas.RealtimeItem) string {
	if item == nil {
		return ""
	}
	if content := extractRealtimeRawContent(item.Content); content != "" {
		return content
	}
	if item.Role == "user" && realtimeItemHasMissingAudioTranscript(item) {
		return realtimeMissingTranscriptText
	}
	switch {
	case strings.TrimSpace(item.Output) != "":
		return strings.TrimSpace(item.Output)
	case strings.TrimSpace(item.Arguments) != "":
		return strings.TrimSpace(item.Arguments)
	default:
		return ""
	}
}

func realtimeItemHasMissingAudioTranscript(item *schemas.RealtimeItem) bool {
	if item == nil || len(item.Content) == 0 {
		return false
	}

	var decoded []map[string]any
	if err := sonic.Unmarshal(item.Content, &decoded); err != nil {
		return false
	}

	for _, part := range decoded {
		partType, _ := part["type"].(string)
		if partType != "input_audio" {
			continue
		}
		transcript, exists := part["transcript"]
		if !exists || transcript == nil {
			return true
		}
		if text, ok := transcript.(string); ok && strings.TrimSpace(text) == "" {
			return true
		}
	}

	return false
}

func extractRealtimeRawContent(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}

	var decoded any
	if err := sonic.Unmarshal(raw, &decoded); err != nil {
		return strings.TrimSpace(string(raw))
	}

	var parts []string
	collectRealtimeRawTextFragments(decoded, &parts)
	return strings.TrimSpace(strings.Join(parts, " "))
}

func collectRealtimeRawTextFragments(value any, parts *[]string) {
	switch v := value.(type) {
	case map[string]any:
		for key, field := range v {
			switch key {
			case "text", "transcript", "input_text", "output_text", "output", "arguments":
				if text, ok := field.(string); ok {
					text = strings.TrimSpace(text)
					if text != "" {
						*parts = append(*parts, text)
					}
					continue
				}
			}
			collectRealtimeRawTextFragments(field, parts)
		}
	case []any:
		for _, item := range v {
			collectRealtimeRawTextFragments(item, parts)
		}
	}
}

func extractRealtimeOutputMessage(output []schemas.ResponsesMessage) *schemas.ChatMessage {
	var contentParts []string
	for _, item := range output {
		if item.Type == nil || *item.Type != schemas.ResponsesMessageTypeMessage {
			continue
		}
		if item.Role == nil || *item.Role != schemas.ResponsesInputMessageRoleAssistant {
			continue
		}
		if text := extractRealtimeResponsesContent(item.Content); text != "" {
			contentParts = append(contentParts, text)
		}
	}
	toolCalls := chatToolCallsFromResponsesOutput(output)

	if len(contentParts) == 0 && len(toolCalls) == 0 {
		return nil
	}

	message := &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant}
	if len(contentParts) > 0 {
		content := strings.Join(contentParts, "\n")
		message.Content = &schemas.ChatMessageContent{ContentStr: &content}
	}
	if len(toolCalls) > 0 {
		message.ChatAssistantMessage = &schemas.ChatAssistantMessage{
			ToolCalls: toolCalls,
		}
	}
	return message
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// SearchLogs searches logs with filters and pagination using GORM
func (p *LoggerPlugin) SearchLogs(ctx context.Context, filters logstore.SearchFilters, pagination logstore.PaginationOptions) (*logstore.SearchResult, error) {
	// Set default pagination if not provided
	if pagination.Limit == 0 {
		pagination.Limit = 50
	}
	if pagination.SortBy == "" {
		pagination.SortBy = "timestamp"
	}
	if pagination.Order == "" {
		pagination.Order = "desc"
	}
	// Build base query with all filters applied
	return p.store.SearchLogs(ctx, filters, pagination)
}

// GetSessionLogs returns paginated logs for a single parent_request_id session.
func (p *LoggerPlugin) GetSessionLogs(ctx context.Context, sessionID string, pagination logstore.PaginationOptions) (*logstore.SessionDetailResult, error) {
	if pagination.Limit == 0 {
		pagination.Limit = 50
	}
	if pagination.SortBy == "" {
		pagination.SortBy = "timestamp"
	}
	if pagination.Order == "" {
		pagination.Order = "asc"
	}
	return p.store.GetSessionLogs(ctx, sessionID, pagination)
}

// GetSessionSummary returns aggregate totals for a single parent_request_id session.
func (p *LoggerPlugin) GetSessionSummary(ctx context.Context, sessionID string) (*logstore.SessionSummaryResult, error) {
	return p.store.GetSessionSummary(ctx, sessionID)
}

// GetLog retrieves a single log entry by ID including all fields (raw_request, raw_response).
func (p *LoggerPlugin) GetLog(ctx context.Context, id string) (*logstore.Log, error) {
	return p.store.FindByID(ctx, id)
}

// GetMCPToolLog retrieves a single MCP tool log entry by ID.
func (p *LoggerPlugin) GetMCPToolLog(ctx context.Context, id string) (*logstore.MCPToolLog, error) {
	return p.store.FindMCPToolLog(ctx, id)
}

// GetStats calculates statistics for logs matching the given filters
func (p *LoggerPlugin) GetStats(ctx context.Context, filters logstore.SearchFilters) (*logstore.SearchStats, error) {
	return p.store.GetStats(ctx, filters)
}

// GetHistogram returns time-bucketed request counts for the given filters
func (p *LoggerPlugin) GetHistogram(ctx context.Context, filters logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.HistogramResult, error) {
	return p.store.GetHistogram(ctx, filters, bucketSizeSeconds)
}

// GetTokenHistogram returns time-bucketed token usage for the given filters
func (p *LoggerPlugin) GetTokenHistogram(ctx context.Context, filters logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.TokenHistogramResult, error) {
	return p.store.GetTokenHistogram(ctx, filters, bucketSizeSeconds)
}

// GetCostHistogram returns time-bucketed cost data with model breakdown for the given filters
func (p *LoggerPlugin) GetCostHistogram(ctx context.Context, filters logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.CostHistogramResult, error) {
	return p.store.GetCostHistogram(ctx, filters, bucketSizeSeconds)
}

// GetModelHistogram returns time-bucketed model usage with success/error breakdown for the given filters
func (p *LoggerPlugin) GetModelHistogram(ctx context.Context, filters logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ModelHistogramResult, error) {
	return p.store.GetModelHistogram(ctx, filters, bucketSizeSeconds)
}

// GetLatencyHistogram returns time-bucketed latency percentiles for the given filters
func (p *LoggerPlugin) GetLatencyHistogram(ctx context.Context, filters logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.LatencyHistogramResult, error) {
	return p.store.GetLatencyHistogram(ctx, filters, bucketSizeSeconds)
}

// GetProviderCostHistogram returns time-bucketed cost data with provider breakdown for the given filters
func (p *LoggerPlugin) GetProviderCostHistogram(ctx context.Context, filters logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderCostHistogramResult, error) {
	return p.store.GetProviderCostHistogram(ctx, filters, bucketSizeSeconds)
}

// GetProviderTokenHistogram returns time-bucketed token usage with provider breakdown for the given filters
func (p *LoggerPlugin) GetProviderTokenHistogram(ctx context.Context, filters logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderTokenHistogramResult, error) {
	return p.store.GetProviderTokenHistogram(ctx, filters, bucketSizeSeconds)
}

// GetProviderLatencyHistogram returns time-bucketed latency percentiles with provider breakdown for the given filters
func (p *LoggerPlugin) GetProviderLatencyHistogram(ctx context.Context, filters logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderLatencyHistogramResult, error) {
	return p.store.GetProviderLatencyHistogram(ctx, filters, bucketSizeSeconds)
}

// GetThroughputHistogram returns time-bucketed token-generation throughput (tokens/sec) for the given filters
func (p *LoggerPlugin) GetThroughputHistogram(ctx context.Context, filters logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ThroughputHistogramResult, error) {
	return p.store.GetThroughputHistogram(ctx, filters, bucketSizeSeconds)
}

// GetProviderThroughputHistogram returns time-bucketed tokens/sec with provider breakdown for the given filters
func (p *LoggerPlugin) GetProviderThroughputHistogram(ctx context.Context, filters logstore.SearchFilters, bucketSizeSeconds int64) (*logstore.ProviderThroughputHistogramResult, error) {
	return p.store.GetProviderThroughputHistogram(ctx, filters, bucketSizeSeconds)
}

func (p *LoggerPlugin) GetModelRankings(ctx context.Context, filters logstore.SearchFilters) (*logstore.ModelRankingResult, error) {
	return p.store.GetModelRankings(ctx, filters)
}

func (p *LoggerPlugin) GetDimensionRankings(ctx context.Context, filters logstore.SearchFilters, dimension logstore.RankingDimension) (*logstore.DimensionRankingResult, error) {
	return p.store.GetDimensionRankings(ctx, filters, dimension)
}

// GetAvailableModels returns all unique models from logs.
// Uses DISTINCT to avoid loading all rows (28K+) when only unique values are needed.
func (p *LoggerPlugin) GetAvailableModels(ctx context.Context, limit int, query string) ([]string, error) {
	models, err := p.store.GetDistinctModels(ctx, limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available models: %w", err)
	}
	return models, nil
}

// GetAvailableAliases returns all unique alias values from logs.
func (p *LoggerPlugin) GetAvailableAliases(ctx context.Context, limit int, query string) ([]string, error) {
	aliases, err := p.store.GetDistinctAliases(ctx, limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available aliases: %w", err)
	}
	return aliases, nil
}

func (p *LoggerPlugin) GetAvailableSelectedKeys(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	results, err := p.store.GetDistinctKeyPairs(ctx, "selected_key_id", "selected_key_name", limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available selected keys: %w", err)
	}
	return keyPairResultsToKeyPairs(results), nil
}

func (p *LoggerPlugin) GetAvailableVirtualKeys(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	results, err := p.store.GetDistinctKeyPairs(ctx, "virtual_key_id", "virtual_key_name", limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available virtual keys: %w", err)
	}
	return keyPairResultsToKeyPairs(results), nil
}

func (p *LoggerPlugin) GetAvailableRoutingRules(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	results, err := p.store.GetDistinctKeyPairs(ctx, "routing_rule_id", "routing_rule_name", limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available routing rules: %w", err)
	}
	return keyPairResultsToKeyPairs(results), nil
}

// GetAvailableTeams returns all unique team ID-Name pairs from logs.
// Uses DISTINCT to avoid loading all rows when only unique values are needed.
func (p *LoggerPlugin) GetAvailableTeams(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	results, err := p.store.GetDistinctKeyPairs(ctx, "team_id", "team_name", limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available teams: %w", err)
	}
	return keyPairResultsToKeyPairs(results), nil
}

// GetAvailableCustomers returns all unique customer ID-Name pairs from logs.
// Uses DISTINCT to avoid loading all rows when only unique values are needed.
func (p *LoggerPlugin) GetAvailableCustomers(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	results, err := p.store.GetDistinctKeyPairs(ctx, "customer_id", "customer_name", limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available customers: %w", err)
	}
	return keyPairResultsToKeyPairs(results), nil
}

// GetAvailableUsers returns all unique user ID-Name pairs from logs.
func (p *LoggerPlugin) GetAvailableUsers(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	results, err := p.store.GetDistinctKeyPairs(ctx, "user_id", "user_name", limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available users: %w", err)
	}
	return keyPairResultsToKeyPairs(results), nil
}

// GetAvailableBusinessUnits returns all unique business unit ID-Name pairs from logs.
// Uses DISTINCT to avoid loading all rows when only unique values are needed.
func (p *LoggerPlugin) GetAvailableBusinessUnits(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	results, err := p.store.GetDistinctKeyPairs(ctx, "business_unit_id", "business_unit_name", limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available business units: %w", err)
	}
	return keyPairResultsToKeyPairs(results), nil
}

// GetAvailableProjects returns all unique project ID-Name pairs from logs.
// Uses DISTINCT to avoid loading all rows when only unique values are needed.
func (p *LoggerPlugin) GetAvailableProjects(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	results, err := p.store.GetDistinctKeyPairs(ctx, "project_id", "project_name", limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available projects: %w", err)
	}
	return keyPairResultsToKeyPairs(results), nil
}

// GetDimensionCostHistogram returns time-bucketed cost data grouped by the specified dimension.
// Delegates to the underlying log store which uses materialized views on PostgreSQL for performance.
func (p *LoggerPlugin) GetDimensionCostHistogram(ctx context.Context, filters logstore.SearchFilters, bucketSizeSeconds int64, dimension logstore.HistogramDimension) (*logstore.DimensionCostHistogramResult, error) {
	return p.store.GetDimensionCostHistogram(ctx, filters, bucketSizeSeconds, dimension)
}

// GetDimensionTokenHistogram returns time-bucketed token usage grouped by the specified dimension.
// Delegates to the underlying log store which uses materialized views on PostgreSQL for performance.
func (p *LoggerPlugin) GetDimensionTokenHistogram(ctx context.Context, filters logstore.SearchFilters, bucketSizeSeconds int64, dimension logstore.HistogramDimension) (*logstore.DimensionTokenHistogramResult, error) {
	return p.store.GetDimensionTokenHistogram(ctx, filters, bucketSizeSeconds, dimension)
}

// GetDimensionLatencyHistogram returns time-bucketed latency percentiles grouped by the specified dimension.
// Delegates to the underlying log store which uses materialized views on PostgreSQL for performance.
func (p *LoggerPlugin) GetDimensionLatencyHistogram(ctx context.Context, filters logstore.SearchFilters, bucketSizeSeconds int64, dimension logstore.HistogramDimension) (*logstore.DimensionLatencyHistogramResult, error) {
	return p.store.GetDimensionLatencyHistogram(ctx, filters, bucketSizeSeconds, dimension)
}

// GetAvailableRoutingEngines returns all unique routing engine types used in logs.
// Uses DISTINCT to avoid loading all rows when only unique values are needed.
func (p *LoggerPlugin) GetAvailableRoutingEngines(ctx context.Context, limit int, query string) ([]string, error) {
	engines, err := p.store.GetDistinctRoutingEngines(ctx, limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available routing engines: %w", err)
	}
	return engines, nil
}

// GetAvailableStopReasons returns all unique stop reason values from logs.
// Uses DISTINCT to avoid loading all rows when only unique values are needed.
func (p *LoggerPlugin) GetAvailableStopReasons(ctx context.Context, limit int, query string) ([]string, error) {
	stopReasons, err := p.store.GetDistinctStopReasons(ctx, limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available stop reasons: %w", err)
	}
	return stopReasons, nil
}

// GetAvailableToolCallNames returns all unique function names that responses called.
func (p *LoggerPlugin) GetAvailableToolCallNames(ctx context.Context, limit int, query string) ([]string, error) {
	names, err := p.store.GetDistinctToolCallNames(ctx, limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available tool call names: %w", err)
	}
	return names, nil
}

// GetAvailableUserAgents returns all unique raw User-Agent strings from logs.
// The UI maps each to a client app. Uses DISTINCT to avoid loading all rows.
func (p *LoggerPlugin) GetAvailableUserAgents(ctx context.Context, limit int, query string) ([]string, error) {
	userAgents, err := p.store.GetDistinctUserAgents(ctx, limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available user agents: %w", err)
	}
	return userAgents, nil
}

// GetAvailableApps returns all unique backend-detected app labels from logs.
func (p *LoggerPlugin) GetAvailableApps(ctx context.Context, limit int, query string) ([]string, error) {
	apps, err := p.store.GetDistinctApps(ctx, limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available apps: %w", err)
	}
	return apps, nil
}

// ErrInvalidUserAgentMapping marks client-fault validation failures so callers
// (e.g. HTTP handlers) can distinguish them from internal/store errors and map
// them to a 400 rather than a 500.
var ErrInvalidUserAgentMapping = errors.New("invalid user agent mapping")

// Character limits of a user-agent mapping, the column sizes of the mapping table.
const (
	maxUserAgentMappingPatternLen  = 512
	maxUserAgentMappingAppLen      = 128
	maxUserAgentMappingLogoMIMELen = 128
)

func validateUserAgentMapping(mapping *logstore.UserAgentMapping) error {
	mapping.Pattern = strings.TrimSpace(mapping.Pattern)
	mapping.App = strings.TrimSpace(mapping.App)
	mapping.MatchType = strings.TrimSpace(mapping.MatchType)
	if mapping.Pattern == "" {
		return fmt.Errorf("%w: pattern cannot be empty", ErrInvalidUserAgentMapping)
	}
	if mapping.App == "" {
		return fmt.Errorf("%w: app cannot be empty", ErrInvalidUserAgentMapping)
	}
	if utf8.RuneCountInString(mapping.Pattern) > maxUserAgentMappingPatternLen {
		return fmt.Errorf("%w: pattern exceeds %d characters", ErrInvalidUserAgentMapping, maxUserAgentMappingPatternLen)
	}
	if utf8.RuneCountInString(mapping.App) > maxUserAgentMappingAppLen {
		return fmt.Errorf("%w: app exceeds %d characters", ErrInvalidUserAgentMapping, maxUserAgentMappingAppLen)
	}
	if mapping.LogoMime != nil && utf8.RuneCountInString(*mapping.LogoMime) > maxUserAgentMappingLogoMIMELen {
		return fmt.Errorf("%w: logo_mime exceeds %d characters", ErrInvalidUserAgentMapping, maxUserAgentMappingLogoMIMELen)
	}
	switch schemas.UserAgentMappingMatchType(mapping.MatchType) {
	case schemas.UserAgentMappingMatchTypeContains,
		schemas.UserAgentMappingMatchTypeStartsWith,
		schemas.UserAgentMappingMatchTypeExact:
	case schemas.UserAgentMappingMatchTypeRegex:
		if _, err := regexp.Compile(mapping.Pattern); err != nil {
			return fmt.Errorf("%w: invalid regex pattern: %v", ErrInvalidUserAgentMapping, err)
		}
	default:
		return fmt.Errorf("%w: unsupported match_type %q", ErrInvalidUserAgentMapping, mapping.MatchType)
	}
	return nil
}

// ListUserAgentMappings returns all custom User-Agent mappings.
func (p *LoggerPlugin) ListUserAgentMappings(ctx context.Context) ([]logstore.UserAgentMapping, error) {
	return p.store.ListUserAgentMappings(ctx, false)
}

// CreateUserAgentMapping validates, stores, and activates a custom User-Agent mapping.
func (p *LoggerPlugin) CreateUserAgentMapping(ctx context.Context, mapping *logstore.UserAgentMapping) (*logstore.UserAgentMapping, error) {
	if err := validateUserAgentMapping(mapping); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	mapping.ID = uuid.NewString()
	mapping.CreatedAt = now
	mapping.UpdatedAt = now
	p.userAgentMappingMu.Lock()
	defer p.userAgentMappingMu.Unlock()
	if err := p.store.CreateUserAgentMapping(ctx, mapping); err != nil {
		return nil, err
	}
	// The write is committed; reload with a cancel-immune context and never fail the
	// operation on reload error, otherwise the client may retry and create a duplicate.
	if err := p.ReloadUserAgentMappings(context.WithoutCancel(ctx)); err != nil {
		p.logger.Warn("user-agent mapping created but cache reload failed: %v", err)
	}
	return mapping, nil
}

// UpdateUserAgentMapping validates, stores, and activates changes to a custom User-Agent mapping.
func (p *LoggerPlugin) UpdateUserAgentMapping(ctx context.Context, id string, mapping *logstore.UserAgentMapping) (*logstore.UserAgentMapping, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("%w: id cannot be empty", ErrInvalidUserAgentMapping)
	}
	if err := validateUserAgentMapping(mapping); err != nil {
		return nil, err
	}
	mapping.UpdatedAt = time.Now().UTC()
	p.userAgentMappingMu.Lock()
	defer p.userAgentMappingMu.Unlock()
	if err := p.store.UpdateUserAgentMapping(ctx, id, mapping); err != nil {
		return nil, err
	}
	if err := p.ReloadUserAgentMappings(context.WithoutCancel(ctx)); err != nil {
		p.logger.Warn("user-agent mapping updated but cache reload failed: %v", err)
	}
	mapping.ID = id
	return mapping, nil
}

// DeleteUserAgentMapping removes a custom User-Agent mapping and refreshes the matcher cache.
func (p *LoggerPlugin) DeleteUserAgentMapping(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%w: id cannot be empty", ErrInvalidUserAgentMapping)
	}
	p.userAgentMappingMu.Lock()
	defer p.userAgentMappingMu.Unlock()
	if err := p.store.DeleteUserAgentMapping(ctx, id); err != nil {
		return err
	}
	if err := p.ReloadUserAgentMappings(context.WithoutCancel(ctx)); err != nil {
		p.logger.Warn("user-agent mapping deleted but cache reload failed: %v", err)
	}
	return nil
}

// keyPairResultsToKeyPairs converts logstore.KeyPairResult slice to KeyPair slice
func keyPairResultsToKeyPairs(results []logstore.KeyPairResult) []KeyPair {
	pairs := make([]KeyPair, len(results))
	for i, r := range results {
		pairs[i] = KeyPair{ID: r.ID, Name: r.Name}
	}
	return pairs
}

// GetAvailableMCPVirtualKeys returns all unique virtual key ID-Name pairs from MCP tool logs
func (p *LoggerPlugin) GetAvailableMCPVirtualKeys(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	result, err := p.store.GetAvailableMCPVirtualKeys(ctx, limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available virtual keys from MCP logs: %w", err)
	}
	return p.extractUniqueMCPKeyPairs(result, func(log *logstore.MCPToolLog) KeyPair {
		if log.VirtualKeyID != nil && log.VirtualKeyName != nil {
			return KeyPair{
				ID:   *log.VirtualKeyID,
				Name: *log.VirtualKeyName,
			}
		}
		return KeyPair{}
	}), nil
}

// GetAvailableMCPUsers returns the users ID-Name pairs from MCP tool logs.
func (p *LoggerPlugin) GetAvailableMCPUsers(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	results, err := p.store.GetDistinctMCPKeyPairs(ctx, "user_id", "user_name", limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available users from MCP logs: %w", err)
	}
	return keyPairResultsToKeyPairs(results), nil
}

// GetAvailableMCPTeams returns the teams ID-Name pairs from MCP tool logs.
func (p *LoggerPlugin) GetAvailableMCPTeams(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	results, err := p.store.GetDistinctMCPKeyPairs(ctx, "team_id", "team_name", limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available teams from MCP logs: %w", err)
	}
	return keyPairResultsToKeyPairs(results), nil
}

// GetAvailableMCPCustomers returns the customers ID-Name pairs from MCP tool logs.
func (p *LoggerPlugin) GetAvailableMCPCustomers(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	results, err := p.store.GetDistinctMCPKeyPairs(ctx, "customer_id", "customer_name", limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available customers from MCP logs: %w", err)
	}
	return keyPairResultsToKeyPairs(results), nil
}

// GetAvailableMCPBusinessUnits returns the business units ID-Name pairs from MCP tool logs.
func (p *LoggerPlugin) GetAvailableMCPBusinessUnits(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	results, err := p.store.GetDistinctMCPKeyPairs(ctx, "business_unit_id", "business_unit_name", limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available business units from MCP logs: %w", err)
	}
	return keyPairResultsToKeyPairs(results), nil
}

// GetAvailableMCPProjects returns the projects ID-Name pairs from MCP tool logs.
func (p *LoggerPlugin) GetAvailableMCPProjects(ctx context.Context, limit int, query string) ([]KeyPair, error) {
	results, err := p.store.GetDistinctMCPKeyPairs(ctx, "project_id", "project_name", limit, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get available projects from MCP logs: %w", err)
	}
	return keyPairResultsToKeyPairs(results), nil
}

// extractUniqueMCPKeyPairs extracts unique non-empty key pairs from MCP logs using the provided extractor function
func (p *LoggerPlugin) extractUniqueMCPKeyPairs(logs []logstore.MCPToolLog, extractor func(*logstore.MCPToolLog) KeyPair) []KeyPair {
	uniqueSet := make(map[string]KeyPair)
	for i := range logs {
		pair := extractor(&logs[i])
		if pair.ID != "" && pair.Name != "" {
			uniqueSet[pair.ID] = pair
		}
	}

	result := make([]KeyPair, 0, len(uniqueSet))
	for _, pair := range uniqueSet {
		result = append(result, pair)
	}
	return result
}

// RecalculateCosts recomputes cost for all log entries that are missing cost values.
// The limit controls batch size, not the total number of rows processed.
func (p *LoggerPlugin) RecalculateCosts(ctx context.Context, filters logstore.SearchFilters, limit int) (*RecalculateCostResult, error) {
	return p.RecalculateCostsWithProgress(ctx, filters, limit, nil)
}

// RecalculateCostsWithProgress recomputes cost for all log entries that are missing cost values
// and invokes progress after each batch. The limit controls batch size, not the
// total number of rows processed.
func (p *LoggerPlugin) RecalculateCostsWithProgress(ctx context.Context, filters logstore.SearchFilters, limit int, progress func(RecalculateCostProgress)) (*RecalculateCostResult, error) {
	if p.pricingManager == nil {
		return nil, fmt.Errorf("pricing manager is not configured")
	}

	if limit <= 0 {
		limit = 200
	}
	// SearchLogsForBilling materializes DB-resident modality outputs, so cap the
	// query page itself to the same payload-safe size as the background job.
	if limit > costRecalcBatchSize {
		limit = costRecalcBatchSize
	}

	// filters.MissingCostOnly controls the scope:
	//   true  -> only rows without a cost are visited
	//   false -> every row matching the filters is visited
	// Either way the walk pages by a (timestamp, id) keyset: rows at or before the
	// cursor are never revisited, whether or not an update dropped them out of the
	// scope, so each in-scope row is visited exactly once, the same rows the old
	// offset walk visited, without an OFFSET scan or a COUNT per page.
	total, err := p.CountRecalcTargets(ctx, filters, filters.MissingCostOnly)
	if err != nil {
		return nil, err
	}
	result := &RecalculateCostResult{TotalMatched: total}

	pagination := logstore.PaginationOptions{
		Limit: limit,
		// Always look at the oldest requests first
		SortBy: "timestamp",
		Order:  "asc",
		// The total was counted once above; the page reads never need it.
		SkipCount: true,
	}
	processed := 0

	for {
		// Billing projection, not the list projection: see SearchLogsForBilling. The
		// list rows omit the modality output payloads and, where payloads are
		// offloaded, carry a usage stub that prices cached tokens at full rate.
		searchResult, err := p.store.SearchLogsForBilling(ctx, filters, pagination)
		if err != nil {
			return nil, fmt.Errorf("failed to search logs for cost recalculation: %w", err)
		}
		if len(searchResult.Logs) == 0 {
			break
		}
		processed += len(searchResult.Logs)

		outcomes, err := p.priceLogsInChunks(ctx, searchResult.Logs)
		if err != nil {
			return nil, err
		}

		tally, err := p.persistRecalcOutcomes(ctx, searchResult.Logs, outcomes)
		if err != nil {
			return nil, err
		}
		result.Updated += tally.updated
		result.Skipped += tally.skipped
		result.Unpriceable += tally.unpriceable

		// Advance the keyset cursor past the last row of the page.
		last := searchResult.Logs[len(searchResult.Logs)-1]
		cursor := last.Timestamp
		pagination.AfterTimestamp = &cursor
		pagination.AfterID = last.ID

		if progress != nil {
			progress(RecalculateCostProgress{
				TotalMatched: result.TotalMatched,
				Processed:    processed,
				Updated:      result.Updated,
				Skipped:      result.Skipped,
			})
		}
		if len(searchResult.Logs) < limit {
			break
		}
	}

	// Re-count how many logs still have no cost after updates. This is meaningful
	// regardless of the scope chosen above, so always count with MissingCostOnly set.
	remainingFilters := filters
	remainingFilters.MissingCostOnly = true
	remainingResult, err := p.store.SearchLogs(ctx, remainingFilters, logstore.PaginationOptions{
		Limit:  1, // we only need stats.TotalRequests for the count
		Offset: 0,
		SortBy: "timestamp",
		Order:  "asc",
	})
	if err != nil {
		p.logger.Warn("failed to recompute remaining missing-cost logs: %v", err)
	} else {
		result.Remaining = remainingResult.Stats.TotalRequests
	}
	if progress != nil {
		remaining := result.Remaining
		progress(RecalculateCostProgress{
			TotalMatched: result.TotalMatched,
			Processed:    processed,
			Updated:      result.Updated,
			Skipped:      result.Skipped,
			Remaining:    &remaining,
			Done:         true,
		})
	}

	return result, nil
}

// errPricingInputsUnavailable marks a log whose pricing inputs could not be
// recovered, as distinct from one that merely priced to zero. The recalc job
// reports the two separately so operators can tell "nothing to charge" from
// "could not compute a charge".
var errPricingInputsUnavailable = jobaccounting.ErrPricingInputsUnavailable

// billingOutcome is the per-row result of pricing a batch: the computed cost, or the
// reason the row was left alone.
type billingOutcome struct {
	cost float64
	// breakdown is the per-category split for the same reprice; nil when the row
	// priced to zero or errored. Recompute denormalizes it into the split columns.
	breakdown *schemas.BifrostCost
	err       error
	// knownZeroCost is captured while the row's payload is still hydrated, because it
	// is derived from the cache metadata compatibility field and ReleaseBillingPayloads clears that. Callers
	// run after the release, so they cannot re-derive it.
	knownZeroCost bool
	// debugUpdate is a job kind's re-serialized debug blob to persist alongside the
	// cost, and debugColumn is which column it belongs in. BulkUpdateCost writes
	// neither, so without this a repriced aggregate's detail would stay stuck
	// showing its pre-recalculation state while the cost moved.
	debugUpdate string
	debugColumn string
	// displayOnly marks a row that reprices for display but must leave its cost
	// column NULL — a batch /results echo row would otherwise bill once per fetch.
	displayOnly bool
	// settledZero marks a row a job kind priced at a real, final zero — a failed
	// video is not billed, and that is an answer about the money, not the absence
	// of one. Without it the row is skipped as "resolved cost is zero", never marked
	// priced, and matches MissingCostOnly (cost <= 0) on every subsequent pass.
	settledZero bool
	// kindOwned marks an outcome produced by a job kind rather than the generic
	// pricing path. The two carry their cost differently — see costUpdate.
	kindOwned bool
}

// costUpdate resolves what this outcome writes to the row's cost columns.
//
// The two pricing paths express a cost differently and must not be confused: the
// generic path fills in a per-category breakdown, while a job kind reprices an
// aggregate to a single scalar total and leaves breakdown nil. Reading the nil
// breakdown for a kind-owned outcome yielded CostUpdate{} — zeros — which
// overwrote real provider-reported costs and still reported the row as priced.
//
// Both persistence branches go through here so they can never disagree again.
func (o billingOutcome) costUpdate() logstore.CostUpdate {
	if o.kindOwned {
		return logstore.CostUpdateFromBreakdown(&schemas.BifrostCost{TotalCost: o.cost})
	}
	return logstore.CostUpdateFromBreakdown(o.breakdown)
}

// recalcTally is what persisting one page of billing outcomes did.
type recalcTally struct {
	updated     int
	skipped     int
	unpriceable int
	// priced[i] reports whether row i ended the pass carrying a positive cost. Rows
	// that did not (skips, zero-cost resolutions) still match a MissingCostOnly scan,
	// so both callers use this to advance their cursor without re-touching or
	// skipping a row.
	priced []bool
}

// persistRecalcOutcomes writes one page of repriced rows and reports what happened.
//
// Both recalculation entry points funnel through here. They used to persist the
// page independently, and the batch-aggregate case — a scalar total plus a
// batch_debug payload, with no breakdown — was only ever handled in one of them:
// the background job fed the nil breakdown to CostUpdateFromBreakdown and wrote
// the resulting zero straight over an already-correct batch cost.
func (p *LoggerPlugin) persistRecalcOutcomes(ctx context.Context, batch []logstore.Log, outcomes []billingOutcome) (recalcTally, error) {
	tally := recalcTally{priced: make([]bool, len(batch))}
	costUpdates := make(map[string]logstore.CostUpdate, len(batch))

	for i := range batch {
		logEntry := batch[i]
		cost, calcErr := outcomes[i].cost, outcomes[i].err
		if calcErr != nil {
			tally.skipped++
			if errors.Is(calcErr, errPricingInputsUnavailable) {
				tally.unpriceable++
			}
			p.logger.Debug("skipping cost recalculation for log %s: %v", logEntry.ID, calcErr)
			continue
		}
		// Four reasons to write: a real cost, a cache hit resolved to zero, a job
		// kind that settled at zero, or a refreshed debug blob. None of them and
		// there is nothing to record, so leave the row for a later pass.
		if cost <= 0 && !outcomes[i].knownZeroCost && !outcomes[i].settledZero && outcomes[i].debugUpdate == "" {
			tally.skipped++
			p.logger.Debug("skipping cost recalculation for log %s: resolved cost is zero", logEntry.ID)
			continue
		}
		if outcomes[i].debugUpdate != "" {
			// The cost and the kind's debug blob go in one write so a row's detail
			// can never disagree with what it was billed — including at zero, where
			// skipping the blob left stale model breakdowns behind. A display-only
			// row refreshes its detail alone and keeps a NULL cost.
			update := map[string]any{outcomes[i].debugColumn: outcomes[i].debugUpdate}
			if !outcomes[i].displayOnly {
				split := outcomes[i].costUpdate()
				update["cost"] = split.Total
				update["input_cost"] = split.Input
				update["output_cost"] = split.Output
				update["additional_cost"] = split.Additional
			}
			if err := p.store.Update(ctx, logEntry.ID, update); err != nil {
				return recalcTally{}, fmt.Errorf("failed to update settled cost for log %s: %w", logEntry.ID, err)
			}
			tally.updated++
		} else {
			costUpdates[logEntry.ID] = outcomes[i].costUpdate()
		}

		// priced means the row now carries a POSITIVE cost and will therefore drop
		// out of a MissingCostOnly scan. A zero — settled or cached — still matches
		// cost <= 0 and reappears at the head of the next page, so marking it priced
		// would stop the caller advancing its offset past it and the page would
		// repeat forever. Draining those rows needs the scan to exclude them, not
		// this flag to lie about them.
		if cost > 0 && !outcomes[i].displayOnly {
			tally.priced[i] = true
		}
	}

	if len(costUpdates) > 0 {
		if err := p.store.BulkUpdateCost(ctx, costUpdates); err != nil {
			return recalcTally{}, fmt.Errorf("failed to bulk update costs: %w", err)
		}
		tally.updated += len(costUpdates)
	}
	return tally, nil
}

// priceLogsInChunks hydrates and prices a batch a few rows at a time, releasing each
// chunk's payloads before moving to the next, and returns one outcome per input row.
//
// Billing query pages are capped at BillingHydrationChunkSize because DB-resident
// modality outputs are materialized by the query. Chunking at the same size bounds
// object-store hydration too: a hydrated row can include full message histories and
// raw request/response bodies. Each page is released before the next query, so peak
// payload memory does not scale with the recompute window.
//
// Rows the store could not hydrate are marked errPricingInputsUnavailable rather than
// priced, so an unrecoverable payload can never be billed from the lossy fallback.
func (p *LoggerPlugin) priceLogsInChunks(ctx context.Context, batch []logstore.Log) ([]billingOutcome, error) {
	outcomes := make([]billingOutcome, len(batch))

	// Pricing inputs recovered from object storage, written back once at the end so a
	// later recompute reads them from the DB instead of fetching again. Accumulating
	// across chunks rather than flushing per chunk keeps the write count down; it is
	// safe for memory because only the two small fields are kept, not the payloads the
	// release below drops.
	backfill := map[string]logstore.BillingPayloadBackfill{}

	for start := 0; start < len(batch); start += logstore.BillingHydrationChunkSize {
		end := min(start+logstore.BillingHydrationChunkSize, len(batch))

		chunk := make([]*logstore.Log, 0, end-start)
		for i := start; i < end; i++ {
			chunk = append(chunk, &batch[i])
		}

		hydration, err := p.store.HydrateBillingChunk(ctx, chunk)
		if err != nil {
			return nil, fmt.Errorf("failed to hydrate pricing inputs: %w", err)
		}
		blocked := make(map[string]struct{}, len(hydration.Unpriceable))
		for _, id := range hydration.Unpriceable {
			blocked[id] = struct{}{}
		}
		// Only rows the store actually fetched are worth writing back; everything else
		// already came from the database.
		fetched := make(map[string]struct{}, len(hydration.Hydrated))
		for _, id := range hydration.Hydrated {
			fetched[id] = struct{}{}
		}

		for i := start; i < end; i++ {
			if _, isBlocked := blocked[batch[i].ID]; isBlocked {
				// A direct cache hit costs nothing whether or not its payload came back —
				// cache_debug is a DB column, so the hit type survives a failed or refused
				// object fetch. Record the zero instead of leaving the row permanently
				// unpriced for every MissingCostOnly pass to revisit.
				if isKnownZeroCostLog(&batch[i]) {
					outcomes[i].knownZeroCost = true
					continue
				}
				outcomes[i].err = fmt.Errorf("%w: log %s", errPricingInputsUnavailable, batch[i].ID)
				continue
			}
			// An aggregate row is synthesized at settlement, not logged from a
			// provider response: no payload, no usage, and an Object naming the read
			// that produced it rather than the request that was priced. The generic
			// path below would reprice every one of them to nothing, so each kind
			// reprices its own from the debug blob it wrote.
			if repriced, err := jobaccounting.RepriceLog(&batch[i], p.pricingManager); err != nil || repriced != nil {
				outcomes[i].err = err
				if repriced != nil {
					outcomes[i].cost = repriced.Cost
					outcomes[i].debugUpdate = repriced.DebugJSON
					outcomes[i].debugColumn = repriced.DebugColumn
					outcomes[i].displayOnly = repriced.DisplayOnly
					outcomes[i].kindOwned = true
					// The kind answered, so a zero here is settled, not unresolved.
					outcomes[i].settledZero = repriced.Cost <= 0 && !repriced.DisplayOnly
				}
			} else {
				outcomes[i].breakdown, outcomes[i].err = p.calculateCostBreakdownForLog(&batch[i])
				if outcomes[i].breakdown != nil {
					outcomes[i].cost = outcomes[i].breakdown.TotalCost
				}
			}
			// Must be read here, before the release below drops cache_debug.
			outcomes[i].knownZeroCost = isKnownZeroCostLog(&batch[i])
			// Pricing metadata belongs in the log store even when request/response
			// content is hidden. Only the small token_usage and cache_debug fields are
			// backfilled; content-bearing payload fields remain in object storage.
			if _, wasFetched := fetched[batch[i].ID]; wasFetched {
				backfill[batch[i].ID] = logstore.BillingPayloadBackfill{
					TokenUsage: batch[i].TokenUsage,
					CacheDebug: batch[i].CacheDebug,
				}
			}
		}

		// Release before advancing so at most one chunk of payloads is ever resident.
		logstore.ReleaseBillingPayloads(chunk)
	}

	if len(backfill) > 0 {
		// Non-fatal: the cost update is this job's real output, and a missed backfill
		// only means the next run pays the fetches again.
		if err := p.store.BulkBackfillBillingPayloads(ctx, backfill); err != nil {
			p.logger.Warn("failed to backfill recovered pricing inputs for %d log(s); future recalculations will refetch them: %v", len(backfill), err)
		}
	}

	return outcomes, nil
}

func isKnownZeroCostLog(logEntry *logstore.Log) bool {
	if logEntry == nil || logEntry.CacheDebugParsed == nil || !logEntry.CacheDebugParsed.CacheHit {
		return false
	}
	return logEntry.CacheDebugParsed.HitType != nil && *logEntry.CacheDebugParsed.HitType == "direct"
}

func normalizeLogRequestType(object string) schemas.RequestType {
	switch object {
	case "chat.completion":
		return schemas.ChatCompletionRequest
	case "chat.completion.chunk":
		return schemas.ChatCompletionStreamRequest
	case "response":
		return schemas.ResponsesRequest
	default:
		return schemas.RequestType(object)
	}
}

// attachCostBreakdown fills entry.TokenUsageParsed.Cost with the per-category
// cost split (input / output / cache) computed from result, so log detail views
// can surface it alongside the total. entry.TokenUsageParsed is a logging-owned
// deep copy (see applyNonStreamingOutputToEntry / applyStreamingOutputToEntry),
// so this write never touches the usage object shared with the client-facing
// response. A provider-supplied breakdown already present is preserved.
func (p *LoggerPlugin) attachCostBreakdown(ctx *schemas.BifrostContext, entry *logstore.Log, result *schemas.BifrostResponse) {
	if p.pricingManager == nil || result == nil {
		return
	}
	pricingScopes := modelcatalog.PricingLookupScopesFromContext(ctx, string(entry.Provider))
	breakdown := p.pricingManager.CalculateCostBreakdown(result, pricingScopes)
	if breakdown == nil {
		return
	}
	if entry.TokenUsageParsed != nil && entry.TokenUsageParsed.Cost == nil {
		entry.TokenUsageParsed.Cost = breakdown
	} else if entry.TokenUsageParsed == nil {
		// No usage carrier (e.g. OCR: OCRUsageInfo has no tokens, so it is never
		// aliased into TokenUsageParsed). SerializeFields skips its cost block when
		// TokenUsageParsed is nil, so denormalize the split directly here for the
		// columns to reconcile to the cost column.
		entry.InputCost = breakdown.InputCost
		entry.OutputCost = breakdown.OutputCost
		entry.AdditionalCost = breakdown.AdditionalCost
	}
}

// dropIgnoredProviderCost clears a provider-reported cost from freshly copied usage
// when that provider is configured to ignore it, so Bifrost's own breakdown is stored.
// Call it only where provider usage is copied onto the entry, never after pricing.
func (p *LoggerPlugin) dropIgnoredProviderCost(entry *logstore.Log) {
	if p.pricingManager == nil || entry == nil || entry.TokenUsageParsed == nil || entry.TokenUsageParsed.Cost == nil {
		return
	}
	if p.pricingManager.IsProviderCostIgnored(schemas.ModelProvider(entry.Provider)) {
		entry.TokenUsageParsed.Cost = nil
	}
}

// calculateCostForLog reprices a stored log row and returns the total. Thin
// wrapper over calculateCostBreakdownForLog for callers that only need the scalar.
func (p *LoggerPlugin) calculateCostForLog(logEntry *logstore.Log) (float64, error) {
	bd, err := p.calculateCostBreakdownForLog(logEntry)
	if bd == nil {
		return 0, err
	}
	return bd.TotalCost, err
}

// calculateCostBreakdownForLog reprices a stored log row and returns the full
// per-category breakdown, so recompute can refresh the denormalized input/output/
// additional cost columns, not just the total. Returns (nil, nil) for a provably
// zero-cost row (e.g. a direct cache hit).
func (p *LoggerPlugin) calculateCostBreakdownForLog(logEntry *logstore.Log) (*schemas.BifrostCost, error) {
	if logEntry == nil {
		return nil, fmt.Errorf("log entry cannot be nil")
	}

	if (logEntry.TokenUsageParsed == nil && logEntry.TokenUsage != "") ||
		(logEntry.CacheDebugParsed == nil && logEntry.CacheDebug != "") ||
		(logEntry.GuardrailDebugParsed == nil && logEntry.GuardrailDebug != "") {
		if err := logEntry.DeserializeFields(); err != nil {
			return nil, fmt.Errorf("failed to deserialize fields for log %s: %w", logEntry.ID, err)
		}
	}

	usage := logEntry.TokenUsageParsed
	cacheMetadata := logEntry.CacheDebugParsed
	guardrailMetadata := logEntry.GuardrailDebugParsed

	// If no cache hit, guardrail call, or usage, we can't calculate cost.
	if usage == nil && (cacheMetadata == nil || !cacheMetadata.CacheHit) && guardrailMetadata == nil {
		return nil, fmt.Errorf("%w: token usage not available for log %s", errPricingInputsUnavailable, logEntry.ID)
	}

	// A direct cache hit was served without an LLM call, so pricing returns zero
	// regardless of the token breakdown (see calculateCostWithCache). Short-circuiting
	// ahead of the degraded gate keeps a provably-free row from being reported
	// unpriceable and revisited by every MissingCostOnly pass. A guardrail judge
	// call is billed separately (AdditionalCost) even on a cache hit, so fall
	// through when one ran instead of discarding that charge.
	if isKnownZeroCostLog(logEntry) && guardrailMetadata == nil {
		return nil, nil
	}

	// Refuse to price a usage stub rebuilt from denormalized columns. It lacks the
	// cache-write/1h split, the audio and search-query details, and cache_debug —
	// and because PromptTokens is inclusive of the cache buckets, pricing it charges
	// every cached token at the full input rate and can inflate a cache-heavy
	// request several fold. SearchLogsForBilling hydrates whatever it can, so a row
	// still degraded here is genuinely unpriceable (for example, the object fetch
	// failed). Erroring makes the recalc job count it as skipped instead of
	// writing a number that is wrong by multiples.
	if logEntry.IsUsageDegraded() {
		return nil, fmt.Errorf("%w: log %s", errPricingInputsUnavailable, logEntry.ID)
	}

	requestType := normalizeLogRequestType(logEntry.Object)
	if requestType == "" && (cacheMetadata == nil || !cacheMetadata.CacheHit) && guardrailMetadata == nil {
		p.logger.Warn("skipping cost calculation for log %s: object type is empty (timestamp: %s)", logEntry.ID, logEntry.Timestamp)
		return nil, fmt.Errorf("%w: object type is empty for log %s", errPricingInputsUnavailable, logEntry.ID)
	}

	// Build a minimal BifrostResponse matching the request type so that
	// extractCostInput routes usage into the correct field for each compute function.
	originalModelRequested := logEntry.Model
	if logEntry.Alias != nil && *logEntry.Alias != "" {
		originalModelRequested = *logEntry.Alias
	}

	extraFields := schemas.BifrostResponseExtraFields{
		RequestType:            requestType,
		Provider:               schemas.ModelProvider(logEntry.Provider),
		OriginalModelRequested: originalModelRequested,
		ResolvedModelUsed:      logEntry.Model,
		CacheDebug:             cacheMetadata,
		GuardrailDebug:         guardrailMetadata,
		RoutingInfo: schemas.RoutingInfo{
			Provider: schemas.ModelProvider(logEntry.Provider),
			Model:    originalModelRequested,
			// resolvePricing ranks ServerSideFallbackModel ahead of every other
			// candidate because the tokens being priced belong to the model that
			// actually ran, not the one the caller asked for. Anthropic's
			// server-side fallback is the only producer today.
			ServerSideFallbackModel: logEntry.ServerSideFallbackModel,
		},
	}

	// Reconstruct the resolved alias from the stored log columns so recalc feeds
	// pricing the same routing info live logging had. Without this the canonical
	// model name is dropped and pricing only tries the wire model / alias name,
	// nulling costs that live logging resolved via the canonical name.
	//
	// ModelID is populated whenever an alias matched, independent of whether a
	// canonical name was configured on it. resolvePricing derives its override key
	// from ModelID, so leaving it empty on a canonical-less alias would look up
	// per-deployment override pricing under the alias name instead of the wire
	// model and silently miss it.
	if logEntry.Alias != nil && *logEntry.Alias != "" {
		extraFields.RoutingInfo.ResolvedKeyAlias = &schemas.ResolvedKeyAlias{ModelID: logEntry.Model}
	}
	if logEntry.CanonicalModelName != nil && *logEntry.CanonicalModelName != "" {
		canonical := *logEntry.CanonicalModelName
		if extraFields.RoutingInfo.ResolvedKeyAlias == nil {
			extraFields.RoutingInfo.ResolvedKeyAlias = &schemas.ResolvedKeyAlias{ModelID: logEntry.Model}
		}
		extraFields.RoutingInfo.ResolvedKeyAlias.ModelName = &canonical
	}

	resp := buildResponseForRequestType(requestType, usage, extraFields, servedTierFromLog(logEntry), logEntry)

	// Put the served model back on the response body, which the reconstructed
	// response leaves empty. Pricing reads it in one place — the Azure Model Router
	// split, which bills the router's own row plus the model it routed to — so
	// without this a recalc drops the underlying model's leg. Every other row is
	// priced off RoutingInfo and is unaffected.
	if logEntry.ServedModel != nil {
		setResponseModel(resp, *logEntry.ServedModel)
	}

	// Patch modality-specific output fields that are not captured in BifrostLLMUsage
	// but are required for accurate cost calculation.

	// Transcription: restore Seconds (duration billing) and InputTokenDetails
	// (audio/text token breakdown) from the stored response object.
	if resp.TranscriptionResponse != nil &&
		logEntry.TranscriptionOutputParsed != nil &&
		logEntry.TranscriptionOutputParsed.Usage != nil {
		resp.TranscriptionResponse.Usage = logEntry.TranscriptionOutputParsed.Usage
	}

	// ImageGeneration: restore full ImageUsage (OutputTokensDetails/NImages for
	// per-image pricing), Data count, and Size from the stored response object.
	if resp.ImageGenerationResponse != nil && logEntry.ImageGenerationOutputParsed != nil {
		parsed := logEntry.ImageGenerationOutputParsed
		if parsed.Usage != nil {
			resp.ImageGenerationResponse.Usage = parsed.Usage
		}
		if resp.ImageGenerationResponse.ImageGenerationResponseParameters == nil &&
			parsed.ImageGenerationResponseParameters != nil {
			resp.ImageGenerationResponse.ImageGenerationResponseParameters = parsed.ImageGenerationResponseParameters
		}
		if len(resp.ImageGenerationResponse.Data) == 0 {
			resp.ImageGenerationResponse.Data = parsed.Data
		}
	}

	// VideoGeneration: patch in Seconds from the stored output so that
	// extractCostInput can compute the per-second cost.
	if resp.VideoGenerationResponse != nil && logEntry.VideoGenerationOutputParsed != nil {
		resp.VideoGenerationResponse.Seconds = logEntry.VideoGenerationOutputParsed.Seconds
	}

	// OCR: restore Pages and UsageInfo. OCR bills per page processed and nothing
	// else, so without this the reconstructed response reports zero pages and the
	// whole request prices to nothing.
	if resp.OCRResponse != nil && logEntry.OCROutputParsed != nil {
		resp.OCRResponse.Pages = logEntry.OCROutputParsed.Pages
		resp.OCRResponse.UsageInfo = logEntry.OCROutputParsed.UsageInfo
		resp.OCRResponse.DocumentAnnotation = logEntry.OCROutputParsed.DocumentAnnotation
	}

	// Speech: restore provider-specific usage (e.g. character-count billing) from
	// the stored response instead of relying solely on aggregate token counts.
	if resp.SpeechResponse != nil &&
		logEntry.SpeechOutputParsed != nil &&
		logEntry.SpeechOutputParsed.Usage != nil {
		resp.SpeechResponse.Usage = logEntry.SpeechOutputParsed.Usage
	}

	scopes := pricingScopesForLog(logEntry)
	return p.pricingManager.CalculateCostBreakdown(resp, &scopes), nil
}

// servedTier carries the billing tier a log row was served at, read back from the
// denormalized columns. CalculateCost derives its rate multipliers from these via
// tierFromResponse, so they have to be put back onto the reconstructed response or
// every row reprices at standard rates.
type servedTier struct {
	serviceTier  *schemas.BifrostServiceTier
	speed        *string
	inferenceGeo *string
}

// servedTierFromLog reads the served tier off the log's dedicated columns. These
// cannot come from token_usage: BifrostLLMUsage tags Speed and InferenceGeo
// `json:"-"`, and service_tier lives on the response rather than on usage at all.
// Rows written before those columns existed return an empty tier and reprice at
// standard rates — the honest outcome, since the information was never captured.
func servedTierFromLog(logEntry *logstore.Log) servedTier {
	if logEntry == nil {
		return servedTier{}
	}
	tier := servedTier{speed: logEntry.Speed, inferenceGeo: logEntry.InferenceGeo}
	if logEntry.ServiceTier != nil && *logEntry.ServiceTier != "" {
		st := schemas.BifrostServiceTier(*logEntry.ServiceTier)
		tier.serviceTier = &st
	}
	return tier
}

// setResponseModel writes model onto whichever response field the reconstructed
// response carries, covering the types schemas.BifrostResponse.ServedModel reads.
func setResponseModel(resp *schemas.BifrostResponse, model string) {
	if resp == nil {
		return
	}
	switch {
	case resp.ChatResponse != nil:
		resp.ChatResponse.Model = model
	case resp.ResponsesResponse != nil:
		resp.ResponsesResponse.Model = model
	case resp.ResponsesStreamResponse != nil && resp.ResponsesStreamResponse.Response != nil:
		resp.ResponsesStreamResponse.Response.Model = model
	case resp.TextCompletionResponse != nil:
		resp.TextCompletionResponse.Model = model
	}
}

// searchResultsFromLog rebuilds a Search response's result set from the row's result count.
//
// The reprice builds a response from the row, and that row deliberately keeps no result pages
// (see rawResponseIsLoggable), so its Search reprice would otherwise report an empty result set —
// which pricing reads as a free no-match call and so skips even when a per-request fee is
// configured. A row that recorded a count therefore gets that many placeholders, which is all
// pricing reads: an empty Search needs none, and a NULL count (a row written before the column
// existed) is left as it was, because the check that would tell its empty case from its billed
// one was never captured.
func searchResultsFromLog(logEntry *logstore.Log) []schemas.BifrostSearchResult {
	if logEntry == nil || logEntry.SearchResultCount == nil || *logEntry.SearchResultCount <= 0 {
		return nil
	}
	return make([]schemas.BifrostSearchResult, *logEntry.SearchResultCount)
}

// buildResponseForRequestType wraps BifrostLLMUsage into the correct response
// field so that CalculateCost's extractCostInput routes it properly.
func buildResponseForRequestType(requestType schemas.RequestType, usage *schemas.BifrostLLMUsage, extra schemas.BifrostResponseExtraFields, tier servedTier, logEntry *logstore.Log) *schemas.BifrostResponse {
	switch requestType {
	case schemas.TextCompletionRequest, schemas.TextCompletionStreamRequest:
		return &schemas.BifrostResponse{
			TextCompletionResponse: &schemas.BifrostTextCompletionResponse{
				Usage:       usage,
				ExtraFields: extra,
			},
		}
	case schemas.EmbeddingRequest:
		return &schemas.BifrostResponse{
			EmbeddingResponse: &schemas.BifrostEmbeddingResponse{
				Usage:       usage,
				ExtraFields: extra,
			},
		}
	case schemas.RerankRequest:
		return &schemas.BifrostResponse{
			RerankResponse: &schemas.BifrostRerankResponse{
				Usage:       usage,
				ExtraFields: extra,
			},
		}
	case schemas.SearchRequest:
		return &schemas.BifrostResponse{
			SearchResponse: &schemas.BifrostSearchResponse{
				Results:     searchResultsFromLog(logEntry),
				Usage:       usage,
				ExtraFields: extra,
			},
		}
	case schemas.FetchRequest:
		return &schemas.BifrostResponse{
			FetchResponse: &schemas.BifrostFetchResponse{
				Usage:       usage,
				ExtraFields: extra,
			},
		}
	case schemas.DecisionRequest:
		return &schemas.BifrostResponse{
			DecisionResponse: &schemas.BifrostDecisionResponse{
				Usage:       usage,
				ExtraFields: extra,
			},
		}
	case schemas.OCRRequest:
		return &schemas.BifrostResponse{
			OCRResponse: &schemas.BifrostOCRResponse{
				ExtraFields: extra,
			},
		}
	case schemas.ResponsesRequest, schemas.ResponsesStreamRequest:
		// Convert BifrostLLMUsage back to ResponsesResponseUsage, preserving token
		// detail breakdowns so CalculateCost can apply cache and search-query pricing.
		var respUsage *schemas.ResponsesResponseUsage
		if usage != nil {
			respUsage = &schemas.ResponsesResponseUsage{
				InputTokens:  usage.PromptTokens,
				OutputTokens: usage.CompletionTokens,
				TotalTokens:  usage.TotalTokens,
				Cost:         usage.Cost,
			}
			if usage.PromptTokensDetails != nil {
				respUsage.InputTokensDetails = &schemas.ResponsesResponseInputTokens{
					TextTokens:        usage.PromptTokensDetails.TextTokens,
					AudioTokens:       usage.PromptTokensDetails.AudioTokens,
					ImageTokens:       usage.PromptTokensDetails.ImageTokens,
					CachedReadTokens:  usage.PromptTokensDetails.CachedReadTokens,
					CachedWriteTokens: usage.PromptTokensDetails.CachedWriteTokens,
					// The 5m/1h split drives tieredCacheCreationInputAbove1hrTokenRate.
					// Dropping it silently bills 1h cache writes at the cheaper 5m rate.
					CachedWriteTokenDetails: usage.PromptTokensDetails.CachedWriteTokenDetails,
				}
			}
			if usage.CompletionTokensDetails != nil {
				respUsage.OutputTokensDetails = &schemas.ResponsesResponseOutputTokens{
					TextTokens:               usage.CompletionTokensDetails.TextTokens,
					AcceptedPredictionTokens: usage.CompletionTokensDetails.AcceptedPredictionTokens,
					AudioTokens:              usage.CompletionTokensDetails.AudioTokens,
					ImageTokens:              usage.CompletionTokensDetails.ImageTokens,
					ReasoningTokens:          usage.CompletionTokensDetails.ReasoningTokens,
					RejectedPredictionTokens: usage.CompletionTokensDetails.RejectedPredictionTokens,
					CitationTokens:           usage.CompletionTokensDetails.CitationTokens,
					NumSearchQueries:         usage.CompletionTokensDetails.NumSearchQueries,
				}
			}
			respUsage.ToolUsage = usage.ToolUsage.DeepCopy()
		}
		return &schemas.BifrostResponse{
			ResponsesResponse: &schemas.BifrostResponsesResponse{
				Usage:        respUsage,
				ExtraFields:  extra,
				ServiceTier:  tier.serviceTier,
				Speed:        tier.speed,
				InferenceGeo: tier.inferenceGeo,
			},
		}
	case schemas.SpeechRequest, schemas.SpeechStreamRequest:
		var speechUsage *schemas.SpeechUsage
		if usage != nil {
			speechUsage = &schemas.SpeechUsage{
				InputTokens:  usage.PromptTokens,
				OutputTokens: usage.CompletionTokens,
				TotalTokens:  usage.TotalTokens,
			}
		}
		return &schemas.BifrostResponse{
			SpeechResponse: &schemas.BifrostSpeechResponse{
				Usage:       speechUsage,
				ExtraFields: extra,
			},
		}
	case schemas.TranscriptionRequest, schemas.TranscriptionStreamRequest:
		var txUsage *schemas.TranscriptionUsage
		if usage != nil {
			txUsage = &schemas.TranscriptionUsage{
				InputTokens:  &usage.PromptTokens,
				OutputTokens: &usage.CompletionTokens,
				TotalTokens:  &usage.TotalTokens,
			}
		}
		return &schemas.BifrostResponse{
			TranscriptionResponse: &schemas.BifrostTranscriptionResponse{
				Usage:       txUsage,
				ExtraFields: extra,
			},
		}
	case schemas.ImageGenerationRequest, schemas.ImageGenerationStreamRequest,
		schemas.ImageEditRequest, schemas.ImageEditStreamRequest, schemas.ImageVariationRequest:
		// Log entries only store BifrostLLMUsage; convert to ImageUsage for proper routing
		var imgUsage *schemas.ImageUsage
		if usage != nil {
			imgUsage = &schemas.ImageUsage{
				InputTokens:  usage.PromptTokens,
				OutputTokens: usage.CompletionTokens,
				TotalTokens:  usage.TotalTokens,
			}
		}
		return &schemas.BifrostResponse{
			ImageGenerationResponse: &schemas.BifrostImageGenerationResponse{
				Usage:       imgUsage,
				ExtraFields: extra,
			},
		}
	case schemas.VideoGenerationRequest, schemas.VideoRemixRequest, schemas.VideoEditRequest:
		// Seconds is not stored in BifrostLLMUsage; the caller must patch it in from
		// the stored VideoGenerationOutputParsed after this function returns.
		return &schemas.BifrostResponse{
			VideoGenerationResponse: &schemas.BifrostVideoGenerationResponse{
				ExtraFields: extra,
			},
		}
	default:
		// Default to chat response for unknown or chat request types
		return &schemas.BifrostResponse{
			ChatResponse: &schemas.BifrostChatResponse{
				Usage:        usage,
				ExtraFields:  extra,
				ServiceTier:  tier.serviceTier,
				Speed:        tier.speed,
				InferenceGeo: tier.inferenceGeo,
			},
		}
	}
}

func pricingScopesForLog(logEntry *logstore.Log) modelcatalog.PricingLookupScopes {
	if logEntry == nil {
		return modelcatalog.PricingLookupScopes{}
	}

	virtualKeyID := ""
	if logEntry.VirtualKeyID != nil {
		virtualKeyID = *logEntry.VirtualKeyID
	}
	userID := ""
	if logEntry.UserID != nil {
		userID = *logEntry.UserID
	}

	return modelcatalog.PricingLookupScopes{
		Provider:      logEntry.Provider,
		SelectedKeyID: logEntry.SelectedKeyID,
		VirtualKeyID:  virtualKeyID,
		UserID:        userID,
		// Price against when the request ran, not when the reprice runs. The row's
		// Timestamp is stamped in PreLLMHook, so it is the same instant the live
		// path reads off the context. Without it a model on a peak/off-peak
		// schedule reprices against the wall clock and the same row yields a
		// different cost on every run.
		BilledAt: logEntry.Timestamp,
	}
}

// applyRefusalLogOutcome exposes explicit provider refusals as log errors without changing the inference response or retry policy.
func applyRefusalLogOutcome(entry *logstore.Log) {
	if entry == nil || entry.StopReason == nil || entry.ErrorDetailsParsed != nil || entry.Status == logStatusCancelled {
		return
	}
	switch *entry.StopReason {
	case "refusal", "content_filter", "safety":
		entry.Status = logStatusError
		entry.ErrorDetailsParsed = &schemas.BifrostError{
			Error: &schemas.ErrorField{
				Type:    schemas.Ptr("model_refusal"),
				Code:    schemas.Ptr(*entry.StopReason),
				Message: "The provider refused or safety-filtered this response (stop reason: " + *entry.StopReason + ").",
			},
		}
	}
}
