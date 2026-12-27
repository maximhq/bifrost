// Package tracing provides distributed tracing utilities for Bifrost.
package tracing

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

func formatTraceValue(v any) string {
	if v == nil {
		return ""
	}

	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return ""
		}
		rv = rv.Elem()
	}

	switch rv.Kind() {
	case reflect.Map, reflect.Slice, reflect.Array, reflect.Struct:
		if data, err := schemas.MarshalString(v); err == nil {
			return data
		}
	}

	return fmt.Sprint(rv.Interface())
}

// PopulateRequestAttributes extracts common request attributes from a BifrostRequest.
// This is the main entry point for populating request attributes on a span.
func PopulateRequestAttributes(req *schemas.BifrostRequest) map[string]any {
	attrs := make(map[string]any)
	if req == nil {
		return attrs
	}

	provider, model, _ := req.GetRequestFields()
	attrs[schemas.AttrProviderName] = schemas.OTelProviderName(provider)
	attrs[schemas.AttrBifrostProviderName] = string(provider) // raw Bifrost short name, mirrors canonical gen_ai.provider.name
	attrs[schemas.AttrRequestModel] = model
	attrs[schemas.AttrOperationName] = schemas.OTelOperationName(req.RequestType)

	switch req.RequestType {
	case schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest:
		PopulateChatRequestAttributes(req.ChatRequest, attrs)
	case schemas.TextCompletionRequest, schemas.TextCompletionStreamRequest:
		PopulateTextCompletionRequestAttributes(req.TextCompletionRequest, attrs)
	case schemas.EmbeddingRequest:
		PopulateEmbeddingRequestAttributes(req.EmbeddingRequest, attrs)
	case schemas.TranscriptionRequest, schemas.TranscriptionStreamRequest:
		PopulateTranscriptionRequestAttributes(req.TranscriptionRequest, attrs)
	case schemas.SpeechRequest, schemas.SpeechStreamRequest:
		PopulateSpeechRequestAttributes(req.SpeechRequest, attrs)
	case schemas.ResponsesRequest, schemas.ResponsesStreamRequest:
		PopulateResponsesRequestAttributes(req.ResponsesRequest, attrs)
	case schemas.BatchCreateRequest:
		PopulateBatchCreateRequestAttributes(req.BatchCreateRequest, attrs)
	case schemas.BatchListRequest:
		PopulateBatchListRequestAttributes(req.BatchListRequest, attrs)
	case schemas.BatchRetrieveRequest:
		PopulateBatchRetrieveRequestAttributes(req.BatchRetrieveRequest, attrs)
	case schemas.BatchCancelRequest:
		PopulateBatchCancelRequestAttributes(req.BatchCancelRequest, attrs)
	case schemas.BatchResultsRequest:
		PopulateBatchResultsRequestAttributes(req.BatchResultsRequest, attrs)
	case schemas.FileUploadRequest:
		PopulateFileUploadRequestAttributes(req.FileUploadRequest, attrs)
	case schemas.FileListRequest:
		PopulateFileListRequestAttributes(req.FileListRequest, attrs)
	case schemas.FileRetrieveRequest:
		PopulateFileRetrieveRequestAttributes(req.FileRetrieveRequest, attrs)
	case schemas.FileDeleteRequest:
		PopulateFileDeleteRequestAttributes(req.FileDeleteRequest, attrs)
	case schemas.FileContentRequest:
		PopulateFileContentRequestAttributes(req.FileContentRequest, attrs)
	}

	return attrs
}

// PopulateResponseAttributes extracts common response attributes from a BifrostResponse.
// This is the main entry point for populating response attributes on a span.
func PopulateResponseAttributes(resp *schemas.BifrostResponse) map[string]any {
	attrs := make(map[string]any)
	if resp == nil {
		return attrs
	}

	switch {
	case resp.ChatResponse != nil:
		PopulateChatResponseAttributes(resp.ChatResponse, attrs)
	case resp.TextCompletionResponse != nil:
		PopulateTextCompletionResponseAttributes(resp.TextCompletionResponse, attrs)
	case resp.EmbeddingResponse != nil:
		PopulateEmbeddingResponseAttributes(resp.EmbeddingResponse, attrs)
	case resp.TranscriptionResponse != nil:
		PopulateTranscriptionResponseAttributes(resp.TranscriptionResponse, attrs)
	case resp.SpeechResponse != nil:
		PopulateSpeechResponseAttributes(resp.SpeechResponse, attrs)
	case resp.ResponsesResponse != nil:
		PopulateResponsesResponseAttributes(resp.ResponsesResponse, attrs)
	case resp.BatchCreateResponse != nil:
		PopulateBatchCreateResponseAttributes(resp.BatchCreateResponse, attrs)
	case resp.BatchListResponse != nil:
		PopulateBatchListResponseAttributes(resp.BatchListResponse, attrs)
	case resp.BatchRetrieveResponse != nil:
		PopulateBatchRetrieveResponseAttributes(resp.BatchRetrieveResponse, attrs)
	case resp.BatchCancelResponse != nil:
		PopulateBatchCancelResponseAttributes(resp.BatchCancelResponse, attrs)
	case resp.BatchResultsResponse != nil:
		PopulateBatchResultsResponseAttributes(resp.BatchResultsResponse, attrs)
	case resp.FileUploadResponse != nil:
		PopulateFileUploadResponseAttributes(resp.FileUploadResponse, attrs)
	case resp.FileListResponse != nil:
		PopulateFileListResponseAttributes(resp.FileListResponse, attrs)
	case resp.FileRetrieveResponse != nil:
		PopulateFileRetrieveResponseAttributes(resp.FileRetrieveResponse, attrs)
	case resp.FileDeleteResponse != nil:
		PopulateFileDeleteResponseAttributes(resp.FileDeleteResponse, attrs)
	case resp.FileContentResponse != nil:
		PopulateFileContentResponseAttributes(resp.FileContentResponse, attrs)
	}

	return attrs
}

// PopulateErrorAttributes extracts error attributes from a BifrostError.
func PopulateErrorAttributes(err *schemas.BifrostError) map[string]any {
	attrs := make(map[string]any)
	if err == nil {
		return attrs
	}

	// Error is optional, so a status-only error must not return early here.
	if err.Error != nil {
		attrs[schemas.AttrError] = err.Error.Message
		if err.Error.Type != nil {
			attrs[schemas.AttrErrorTypeSpec] = *err.Error.Type
		}
		if err.Error.Code != nil {
			attrs[schemas.AttrErrorCode] = *err.Error.Code
		}
	}
	// Effective, not raw: an internal error has no StatusCode but still returns 500.
	attrs[schemas.AttrHTTPResponseStatusCode] = err.EffectiveHTTPStatus()

	// Usage the provider billed us for even though the request failed or was
	// cancelled (see BifrostError.ExtraFields.BilledUsage). Governance and the
	// logging plugin already charge for this; without emitting it here every
	// span-based consumer — the otel plugin and the BigQuery / Datadog / Kafka /
	// Pub-Sub connectors — records zero tokens for the same request.
	if u := err.ExtraFields.BilledUsage; u != nil {
		// Everything below is gated on > 0: attachBilledUsageFromContext
		// (core/providers/utils) attaches a BilledUsage when *any* of tokens,
		// details or cost is set, so a details-only usage reaches here with
		// zero totals; emitting those would stamp explicit zeros on the span
		// where the success paths only ever see provider-reported values.
		if u.PromptTokens > 0 {
			attrs[schemas.AttrInputTokens] = u.PromptTokens
		}
		if u.CompletionTokens > 0 {
			attrs[schemas.AttrOutputTokens] = u.CompletionTokens
		}
		if u.TotalTokens > 0 {
			attrs[schemas.AttrTotalTokens] = u.TotalTokens
		}

		if d := u.PromptTokensDetails; d != nil {
			// The nested cached-write detail keys are namespaced per request
			// type on the success paths (input_token_details.* for Responses,
			// prompt_token_details.* for chat); mirror that here instead of
			// emitting both families, which would break the otel plugin's
			// assumption that the two namespaces are mutually exclusive.
			isResponses := err.ExtraFields.RequestType == schemas.ResponsesRequest ||
				err.ExtraFields.RequestType == schemas.ResponsesStreamRequest
			if d.CachedReadTokens > 0 {
				attrs[schemas.AttrUsageCacheReadInputTokens] = d.CachedReadTokens
			}
			if d.CachedWriteTokens > 0 {
				attrs[schemas.AttrUsageCacheCreationInputTokens] = d.CachedWriteTokens
			}
			if wd := d.CachedWriteTokenDetails; wd != nil {
				if wd.CachedWriteTokens5m > 0 {
					if isResponses {
						attrs[schemas.AttrInputTokenDetailsCachedWrite5m] = wd.CachedWriteTokens5m
					} else {
						attrs[schemas.AttrPromptTokenDetailsCachedWrite5m] = wd.CachedWriteTokens5m
					}
				}
				if wd.CachedWriteTokens1h > 0 {
					if isResponses {
						attrs[schemas.AttrInputTokenDetailsCachedWrite1h] = wd.CachedWriteTokens1h
					} else {
						attrs[schemas.AttrPromptTokenDetailsCachedWrite1h] = wd.CachedWriteTokens1h
					}
				}
			}
		}
	}

	return attrs
}

// PopulateContextAttributes extracts context-related attributes (virtual keys, retries, model routers, etc.)
//
// Deprecated: has no callers. Superseded by the span-based context enrichment in
// core (applyContextSpanAttributes), which writes the same dimensions straight
// onto the span instead of into an attribute map.
func PopulateContextAttributes(
	attrs map[string]any,
	virtualKeyID, virtualKeyName string,
	selectedKeyID, selectedKeyName string,
	modelRouterID, modelRouterName string,
	teamID, teamName string,
	customerID, customerName string,
	businessUnitID, businessUnitName string,
	projectID, projectName string,
	userID, userName, userEmail string,
	numberOfRetries, fallbackIndex int,
) {
	if virtualKeyID != "" {
		attrs[schemas.AttrBifrostVirtualKeyID] = virtualKeyID
		attrs[schemas.AttrBifrostVirtualKeyName] = virtualKeyName
	}
	if selectedKeyID != "" {
		attrs[schemas.AttrBifrostSelectedKeyID] = selectedKeyID
		attrs[schemas.AttrBifrostSelectedKeyName] = selectedKeyName
	}
	if modelRouterID != "" {
		attrs[schemas.AttrBifrostModelRouterID] = modelRouterID
		attrs[schemas.AttrBifrostModelRouterName] = modelRouterName
	}
	if teamID != "" {
		attrs[schemas.AttrBifrostTeamID] = teamID
	}
	if teamName != "" {
		attrs[schemas.AttrBifrostTeamName] = teamName
	}
	if customerID != "" {
		attrs[schemas.AttrBifrostCustomerID] = customerID
	}
	if customerName != "" {
		attrs[schemas.AttrBifrostCustomerName] = customerName
	}
	if businessUnitID != "" {
		attrs[schemas.AttrBifrostBusinessUnitID] = businessUnitID
	}
	if businessUnitName != "" {
		attrs[schemas.AttrBifrostBusinessUnitName] = businessUnitName
	}
	if projectID != "" {
		attrs[schemas.AttrBifrostProjectID] = projectID
	}
	if projectName != "" {
		attrs[schemas.AttrBifrostProjectName] = projectName
	}
	if userID != "" {
		attrs[schemas.AttrBifrostUserID] = userID
	}
	if userName != "" {
		attrs[schemas.AttrBifrostUserName] = userName
	}
	if userEmail != "" {
		attrs[schemas.AttrBifrostUserEmail] = userEmail
	}
	attrs[schemas.AttrBifrostRetries] = numberOfRetries
	attrs[schemas.AttrBifrostFallbackIndex] = fallbackIndex
}

// ===============================================
// Chat Completion Request/Response
// ===============================================

// PopulateChatRequestAttributes extracts chat completion request attributes.
func PopulateChatRequestAttributes(req *schemas.BifrostChatRequest, attrs map[string]any) {
	if req == nil {
		return
	}

	if req.Params != nil {
		if req.Params.MaxCompletionTokens != nil {
			attrs[schemas.AttrMaxTokens] = *req.Params.MaxCompletionTokens
		}
		if req.Params.Temperature != nil {
			attrs[schemas.AttrTemperature] = *req.Params.Temperature
		}
		if req.Params.TopP != nil {
			attrs[schemas.AttrTopP] = *req.Params.TopP
		}
		if req.Params.Stop != nil {
			attrs[schemas.AttrStopSequences] = append([]string(nil), req.Params.Stop...)
			attrs[schemas.AttrBifrostStopSequencesJoined] = strings.Join(req.Params.Stop, ",") // legacy: comma-joined back-compat for dashboards predating the []string fix
		}
		if req.Params.PresencePenalty != nil {
			attrs[schemas.AttrPresencePenalty] = *req.Params.PresencePenalty
		}
		if req.Params.FrequencyPenalty != nil {
			attrs[schemas.AttrFrequencyPenalty] = *req.Params.FrequencyPenalty
		}
		if req.Params.ParallelToolCalls != nil {
			attrs[schemas.AttrParallelToolCall] = *req.Params.ParallelToolCalls
		}
		if req.Params.User != nil {
			attrs[schemas.AttrRequestUser] = *req.Params.User
		}
		// ExtraParams
		for k, v := range req.Params.ExtraParams {
			attrs[k] = formatTraceValue(v)
		}
	}

	// Extract input messages
	if req.Input != nil {
		attrs[schemas.AttrMessageCount] = len(req.Input)
		messages := schemas.ExtractChatMessages(req.Input, schemas.AttachmentOptions{})
		if len(messages) > 0 {
			if data, err := schemas.MarshalString(messages); err == nil {
				attrs[schemas.AttrInputMessages] = data
			}
		}
	}
}

// PopulateChatResponseAttributes extracts chat completion response attributes.
func PopulateChatResponseAttributes(resp *schemas.BifrostChatResponse, attrs map[string]any) {
	if resp == nil {
		return
	}

	attrs[schemas.AttrResponseID] = resp.ID
	attrs[schemas.AttrResponseModel] = resp.Model
	if resp.Object != "" {
		attrs[schemas.AttrObject] = resp.Object
	}
	if resp.SystemFingerprint != "" {
		attrs[schemas.AttrSystemFprint] = resp.SystemFingerprint
	}
	attrs[schemas.AttrCreated] = resp.Created
	if resp.ServiceTier != nil {
		attrs[schemas.AttrServiceTier] = string(*resp.ServiceTier)
	}

	// Extract output messages
	outputMessages := schemas.ExtractChatResponseMessages(resp, schemas.AttachmentOptions{})
	if len(outputMessages) > 0 {
		if data, err := schemas.MarshalString(outputMessages); err == nil {
			attrs[schemas.AttrOutputMessages] = data
		}
	}

	// Extract finish reasons from all choices
	var finishReasons []string
	for _, choice := range resp.Choices {
		if choice.FinishReason != nil {
			finishReasons = append(finishReasons, *choice.FinishReason)
		}
	}
	if len(finishReasons) > 0 {
		attrs[schemas.AttrFinishReasons] = finishReasons
	}

	// Usage
	if resp.Usage != nil {
		attrs[schemas.AttrTotalTokens] = resp.Usage.TotalTokens
		attrs[schemas.AttrInputTokens] = resp.Usage.PromptTokens
		attrs[schemas.AttrOutputTokens] = resp.Usage.CompletionTokens

		if resp.Usage.PromptTokensDetails != nil {
			if resp.Usage.PromptTokensDetails.TextTokens > 0 {
				attrs[schemas.AttrPromptTokenDetailsText] = resp.Usage.PromptTokensDetails.TextTokens
			}
			if resp.Usage.PromptTokensDetails.AudioTokens > 0 {
				attrs[schemas.AttrPromptTokenDetailsAudio] = resp.Usage.PromptTokensDetails.AudioTokens
			}
			if resp.Usage.PromptTokensDetails.ImageTokens > 0 {
				attrs[schemas.AttrPromptTokenDetailsImage] = resp.Usage.PromptTokensDetails.ImageTokens
			}
			if resp.Usage.PromptTokensDetails.CachedReadTokens > 0 {
				attrs[schemas.AttrUsageCacheReadInputTokens] = resp.Usage.PromptTokensDetails.CachedReadTokens
			}
			if resp.Usage.PromptTokensDetails.CachedWriteTokens > 0 {
				attrs[schemas.AttrUsageCacheCreationInputTokens] = resp.Usage.PromptTokensDetails.CachedWriteTokens
			}
			if d := resp.Usage.PromptTokensDetails.CachedWriteTokenDetails; d != nil {
				if d.CachedWriteTokens5m > 0 {
					attrs[schemas.AttrPromptTokenDetailsCachedWrite5m] = d.CachedWriteTokens5m
				}
				if d.CachedWriteTokens1h > 0 {
					attrs[schemas.AttrPromptTokenDetailsCachedWrite1h] = d.CachedWriteTokens1h
				}
			}
		}

		if resp.Usage.Cost != nil {
			attrs[schemas.AttrUsageCost] = resp.Usage.Cost.TotalCost
		}

		if resp.Usage.CompletionTokensDetails != nil {
			if resp.Usage.CompletionTokensDetails.TextTokens > 0 {
				attrs[schemas.AttrCompletionTokenDetailsText] = resp.Usage.CompletionTokensDetails.TextTokens
			}
			if resp.Usage.CompletionTokensDetails.AudioTokens > 0 {
				attrs[schemas.AttrCompletionTokenDetailsAudio] = resp.Usage.CompletionTokensDetails.AudioTokens
			}
			if resp.Usage.CompletionTokensDetails.ImageTokens != nil && *resp.Usage.CompletionTokensDetails.ImageTokens > 0 {
				attrs[schemas.AttrCompletionTokenDetailsImage] = *resp.Usage.CompletionTokensDetails.ImageTokens
			}
			if resp.Usage.CompletionTokensDetails.ReasoningTokens > 0 {
				attrs[schemas.AttrUsageReasoningOutputTokens] = resp.Usage.CompletionTokensDetails.ReasoningTokens
			}
			if resp.Usage.CompletionTokensDetails.AcceptedPredictionTokens > 0 {
				attrs[schemas.AttrCompletionTokenDetailsAccept] = resp.Usage.CompletionTokensDetails.AcceptedPredictionTokens
			}
			if resp.Usage.CompletionTokensDetails.RejectedPredictionTokens > 0 {
				attrs[schemas.AttrCompletionTokenDetailsReject] = resp.Usage.CompletionTokensDetails.RejectedPredictionTokens
			}
			if resp.Usage.CompletionTokensDetails.CitationTokens != nil && *resp.Usage.CompletionTokensDetails.CitationTokens > 0 {
				attrs[schemas.AttrCompletionTokenDetailsCite] = *resp.Usage.CompletionTokensDetails.CitationTokens
			}
			if resp.Usage.CompletionTokensDetails.NumSearchQueries != nil && *resp.Usage.CompletionTokensDetails.NumSearchQueries > 0 {
				attrs[schemas.AttrCompletionTokenDetailsSearch] = *resp.Usage.CompletionTokensDetails.NumSearchQueries
			}
		}
	}
}

// ===============================================
// Text Completion Request/Response
// ===============================================

// PopulateTextCompletionRequestAttributes extracts text completion request attributes.
func PopulateTextCompletionRequestAttributes(req *schemas.BifrostTextCompletionRequest, attrs map[string]any) {
	if req == nil {
		return
	}

	if req.Params != nil {
		if req.Params.MaxTokens != nil {
			attrs[schemas.AttrMaxTokens] = *req.Params.MaxTokens
		}
		if req.Params.Temperature != nil {
			attrs[schemas.AttrTemperature] = *req.Params.Temperature
		}
		if req.Params.TopP != nil {
			attrs[schemas.AttrTopP] = *req.Params.TopP
		}
		if req.Params.Stop != nil {
			attrs[schemas.AttrStopSequences] = append([]string(nil), req.Params.Stop...)
			attrs[schemas.AttrBifrostStopSequencesJoined] = strings.Join(req.Params.Stop, ",") // legacy: comma-joined back-compat for dashboards predating the []string fix
		}
		if req.Params.PresencePenalty != nil {
			attrs[schemas.AttrPresencePenalty] = *req.Params.PresencePenalty
		}
		if req.Params.FrequencyPenalty != nil {
			attrs[schemas.AttrFrequencyPenalty] = *req.Params.FrequencyPenalty
		}
		if req.Params.BestOf != nil {
			attrs[schemas.AttrBestOf] = *req.Params.BestOf
		}
		if req.Params.Echo != nil {
			attrs[schemas.AttrEcho] = *req.Params.Echo
		}
		if req.Params.LogitBias != nil {
			attrs[schemas.AttrLogitBias] = formatTraceValue(req.Params.LogitBias)
		}
		if req.Params.LogProbs != nil {
			attrs[schemas.AttrLogProbs] = *req.Params.LogProbs
		}
		if req.Params.N != nil {
			attrs[schemas.AttrChoiceCount] = *req.Params.N
		}
		if req.Params.Seed != nil {
			attrs[schemas.AttrSeed] = *req.Params.Seed
		}
		if req.Params.Suffix != nil {
			attrs[schemas.AttrSuffix] = *req.Params.Suffix
		}
		if req.Params.User != nil {
			attrs[schemas.AttrRequestUser] = *req.Params.User
		}
		// ExtraParams
		for k, v := range req.Params.ExtraParams {
			attrs[k] = formatTraceValue(v)
		}
	}

	// Extract input text
	if req.Input != nil {
		if req.Input.PromptStr != nil {
			attrs[schemas.AttrInputText] = *req.Input.PromptStr
		} else if req.Input.PromptArray != nil {
			attrs[schemas.AttrInputText] = strings.Join(req.Input.PromptArray, ",")
		}
	}
}

// PopulateTextCompletionResponseAttributes extracts text completion response attributes.
func PopulateTextCompletionResponseAttributes(resp *schemas.BifrostTextCompletionResponse, attrs map[string]any) {
	if resp == nil {
		return
	}

	attrs[schemas.AttrResponseID] = resp.ID
	attrs[schemas.AttrResponseModel] = resp.Model
	if resp.Object != "" {
		attrs[schemas.AttrObject] = resp.Object
	}
	if resp.SystemFingerprint != "" {
		attrs[schemas.AttrSystemFprint] = resp.SystemFingerprint
	}

	// Extract output text and finish reasons from all choices
	var outputs []string
	var finishReasons []string
	for _, choice := range resp.Choices {
		if choice.TextCompletionResponseChoice != nil && choice.TextCompletionResponseChoice.Text != nil {
			outputs = append(outputs, *choice.TextCompletionResponseChoice.Text)
		}
		if choice.FinishReason != nil {
			finishReasons = append(finishReasons, *choice.FinishReason)
		}
	}
	if len(outputs) > 0 {
		attrs[schemas.AttrOutputMessages] = outputs
	}
	if len(finishReasons) > 0 {
		attrs[schemas.AttrFinishReasons] = finishReasons
	}

	// Usage
	if resp.Usage != nil {
		attrs[schemas.AttrTotalTokens] = resp.Usage.TotalTokens
		attrs[schemas.AttrInputTokens] = resp.Usage.PromptTokens
		attrs[schemas.AttrOutputTokens] = resp.Usage.CompletionTokens
	}
}

// ===============================================
// Embedding Request/Response
// ===============================================

// PopulateEmbeddingRequestAttributes extracts embedding request attributes.
func PopulateEmbeddingRequestAttributes(req *schemas.BifrostEmbeddingRequest, attrs map[string]any) {
	if req == nil {
		return
	}

	if req.Params != nil {
		if req.Params.Dimensions != nil {
			attrs[schemas.AttrEmbeddingsDimensionCount] = *req.Params.Dimensions
		}
		if req.Params.EncodingFormat != nil {
			attrs[schemas.AttrEncodingFormats] = []string{*req.Params.EncodingFormat}
		}
		// ExtraParams
		for k, v := range req.Params.ExtraParams {
			attrs[k] = formatTraceValue(v)
		}
	}

	// Extract input
	if req.Input != nil {
		var texts []string
		for _, item := range req.Input {
			for _, part := range item.Content {
				if part.Type == schemas.EmbeddingContentPartTypeText && part.Text != nil {
					texts = append(texts, *part.Text)
				}
			}
		}
		if len(texts) > 0 {
			attrs[schemas.AttrInputText] = strings.Join(texts, ",")
		}
	}
}

// PopulateEmbeddingResponseAttributes extracts embedding response attributes.
func PopulateEmbeddingResponseAttributes(resp *schemas.BifrostEmbeddingResponse, attrs map[string]any) {
	if resp == nil {
		return
	}
	// Usage
	if resp.Usage != nil {
		attrs[schemas.AttrTotalTokens] = resp.Usage.TotalTokens
		attrs[schemas.AttrInputTokens] = resp.Usage.PromptTokens
		attrs[schemas.AttrOutputTokens] = resp.Usage.CompletionTokens
	}
}

// ===============================================
// Transcription Request/Response
// ===============================================

// PopulateTranscriptionRequestAttributes extracts transcription request attributes.
func PopulateTranscriptionRequestAttributes(req *schemas.BifrostTranscriptionRequest, attrs map[string]any) {
	if req == nil || req.Params == nil {
		return
	}

	if req.Params.Language != nil {
		attrs[schemas.AttrLanguage] = *req.Params.Language
	}
	if req.Params.Prompt != nil {
		attrs[schemas.AttrPrompt] = *req.Params.Prompt
	}
	if req.Params.ResponseFormat != nil {
		attrs[schemas.AttrResponseFormat] = *req.Params.ResponseFormat
	}
	if req.Params.Format != nil {
		attrs[schemas.AttrFormat] = *req.Params.Format
	}
}

// PopulateTranscriptionResponseAttributes extracts transcription response attributes.
func PopulateTranscriptionResponseAttributes(resp *schemas.BifrostTranscriptionResponse, attrs map[string]any) {
	if resp == nil {
		return
	}

	attrs[schemas.AttrOutputMessages] = resp.Text

	// Usage
	if resp.Usage != nil {
		if resp.Usage.InputTokens != nil {
			attrs[schemas.AttrInputTokens] = *resp.Usage.InputTokens
		}
		if resp.Usage.OutputTokens != nil {
			attrs[schemas.AttrOutputTokens] = *resp.Usage.OutputTokens
		}
		if resp.Usage.TotalTokens != nil {
			attrs[schemas.AttrTotalTokens] = *resp.Usage.TotalTokens
		}
		if resp.Usage.InputTokenDetails != nil {
			attrs[schemas.AttrInputTokenDetailsText] = resp.Usage.InputTokenDetails.TextTokens
			attrs[schemas.AttrInputTokenDetailsAudio] = resp.Usage.InputTokenDetails.AudioTokens
		}
	}
}

// ===============================================
// Speech Request/Response
// ===============================================

// PopulateSpeechRequestAttributes extracts speech request attributes.
func PopulateSpeechRequestAttributes(req *schemas.BifrostSpeechRequest, attrs map[string]any) {
	if req == nil {
		return
	}

	if req.Params != nil {
		if req.Params.VoiceConfig != nil {
			if req.Params.VoiceConfig.Voice != nil {
				attrs[schemas.AttrVoice] = *req.Params.VoiceConfig.Voice
			}
			if len(req.Params.VoiceConfig.MultiVoiceConfig) > 0 {
				voices := make([]string, len(req.Params.VoiceConfig.MultiVoiceConfig))
				for i, vc := range req.Params.VoiceConfig.MultiVoiceConfig {
					voices[i] = vc.Voice
				}
				attrs[schemas.AttrMultiVoiceConfig] = strings.Join(voices, ",")
			}
		}
		if req.Params.Instructions != "" {
			attrs[schemas.AttrInstructions] = req.Params.Instructions
		}
		if req.Params.ResponseFormat != "" {
			attrs[schemas.AttrResponseFormat] = req.Params.ResponseFormat
		}
		if req.Params.Speed != nil {
			attrs[schemas.AttrSpeed] = *req.Params.Speed
		}
	}

	if req.Input != nil && req.Input.Input != "" {
		attrs[schemas.AttrInputSpeech] = req.Input.Input
	}
}

// PopulateSpeechResponseAttributes extracts speech response attributes.
func PopulateSpeechResponseAttributes(resp *schemas.BifrostSpeechResponse, attrs map[string]any) {
	if resp == nil {
		return
	}

	// Usage
	if resp.Usage != nil {
		attrs[schemas.AttrInputTokens] = resp.Usage.InputTokens
		attrs[schemas.AttrOutputTokens] = resp.Usage.OutputTokens
		attrs[schemas.AttrTotalTokens] = resp.Usage.TotalTokens
	}
}

// ===============================================
// Responses API Request/Response
// ===============================================

// PopulateResponsesRequestAttributes extracts responses API request attributes.
func PopulateResponsesRequestAttributes(req *schemas.BifrostResponsesRequest, attrs map[string]any) {
	if req == nil || req.Params == nil {
		return
	}

	if req.Input != nil {
		attrs[schemas.AttrMessageCount] = len(req.Input)
		inputMessages := extractResponsesInputMessages(req.Input)
		if len(inputMessages) > 0 {
			if data, err := schemas.MarshalString(inputMessages); err == nil {
				attrs[schemas.AttrInputMessages] = data
			}
		}
	}

	if req.Params.ParallelToolCalls != nil {
		attrs[schemas.AttrParallelToolCall] = *req.Params.ParallelToolCalls
	}
	if req.Params.PromptCacheKey != nil {
		attrs[schemas.AttrPromptCacheKey] = *req.Params.PromptCacheKey
	}
	if req.Params.Reasoning != nil {
		if req.Params.Reasoning.Effort != nil {
			attrs[schemas.AttrReasoningEffort] = *req.Params.Reasoning.Effort
		}
		if req.Params.Reasoning.Summary != nil {
			attrs[schemas.AttrReasoningSummary] = *req.Params.Reasoning.Summary
		}
		if req.Params.Reasoning.GenerateSummary != nil {
			attrs[schemas.AttrReasoningGenSummary] = *req.Params.Reasoning.GenerateSummary
		}
	}
	if req.Params.SafetyIdentifier != nil {
		attrs[schemas.AttrSafetyIdentifier] = *req.Params.SafetyIdentifier
	}
	if req.Params.ServiceTier != nil {
		attrs[schemas.AttrServiceTier] = string(*req.Params.ServiceTier)
	}
	if req.Params.Store != nil {
		attrs[schemas.AttrStore] = *req.Params.Store
	}
	if req.Params.Temperature != nil {
		attrs[schemas.AttrTemperature] = *req.Params.Temperature
	}
	if req.Params.Text != nil {
		if req.Params.Text.Verbosity != nil {
			attrs[schemas.AttrTextVerbosity] = *req.Params.Text.Verbosity
		}
		if req.Params.Text.Format != nil {
			attrs[schemas.AttrTextFormatType] = req.Params.Text.Format.Type
		}
	}
	if req.Params.TopLogProbs != nil {
		attrs[schemas.AttrTopLogProbs] = *req.Params.TopLogProbs
	}
	if req.Params.TopP != nil {
		attrs[schemas.AttrTopP] = *req.Params.TopP
	}
	if req.Params.ToolChoice != nil {
		if req.Params.ToolChoice.ResponsesToolChoiceStr != nil && *req.Params.ToolChoice.ResponsesToolChoiceStr != "" {
			attrs[schemas.AttrToolChoiceType] = *req.Params.ToolChoice.ResponsesToolChoiceStr
		}
		if req.Params.ToolChoice.ResponsesToolChoiceStruct != nil && req.Params.ToolChoice.ResponsesToolChoiceStruct.Name != nil {
			attrs[schemas.AttrToolChoiceName] = *req.Params.ToolChoice.ResponsesToolChoiceStruct.Name
		}
	}
	if req.Params.Tools != nil {
		type toolInfo struct {
			Name        string `json:"name"`
			Description string `json:"description,omitempty"`
		}
		tools := make([]toolInfo, 0, len(req.Params.Tools))
		for _, tool := range req.Params.Tools {
			if tool.Name != nil {
				info := toolInfo{Name: *tool.Name}
				if tool.Description != nil {
					info.Description = *tool.Description
				}
				tools = append(tools, info)
			} else {
				tools = append(tools, toolInfo{Name: string(tool.Type)})
			}
		}
		if data, err := schemas.MarshalString(tools); err == nil {
			attrs[schemas.AttrTools] = data
		}
	}
	if req.Params.Truncation != nil {
		attrs[schemas.AttrTruncation] = *req.Params.Truncation
	}
	// ExtraParams
	for k, v := range req.Params.ExtraParams {
		if data, err := schemas.MarshalString(v); err == nil {
			attrs[k] = data
		}
	}
}

// PopulateResponsesResponseAttributes extracts responses API response attributes.
func PopulateResponsesResponseAttributes(resp *schemas.BifrostResponsesResponse, attrs map[string]any) {
	if resp == nil {
		return
	}

	if resp.ID != nil && *resp.ID != "" {
		attrs[schemas.AttrResponseID] = *resp.ID
	}
	if resp.Model != "" {
		attrs[schemas.AttrResponseModel] = resp.Model
	}
	if resp.ServiceTier != nil {
		attrs[schemas.AttrServiceTier] = string(*resp.ServiceTier)
	}

	// Extract output messages (includes reasoning)
	outputMessages := extractResponsesOutputMessages(resp)
	if len(outputMessages) > 0 {
		if data, err := schemas.MarshalString(outputMessages); err == nil {
			attrs[schemas.AttrOutputMessages] = data
		}
	}

	// Finish reason: the Responses API carries a single top-level stop_reason
	// rather than per-choice finish reasons. Emit it under the same
	// finish_reasons key the chat path uses so the tracer derives the singular
	// gen_ai.response.finish_reason from it and refusals stay visible in OTEL.
	if resp.StopReason != nil && *resp.StopReason != "" {
		attrs[schemas.AttrFinishReasons] = []string{*resp.StopReason}
	}

	// Additional response fields
	if resp.Include != nil {
		attrs[schemas.AttrRespInclude] = strings.Join(resp.Include, ",")
	}
	if resp.MaxOutputTokens != nil {
		attrs[schemas.AttrRespMaxOutputTokens] = *resp.MaxOutputTokens
	}
	if resp.MaxToolCalls != nil {
		attrs[schemas.AttrRespMaxToolCalls] = *resp.MaxToolCalls
	}
	if resp.Metadata != nil {
		attrs[schemas.AttrRespMetadata] = formatTraceValue(resp.Metadata)
	}
	if resp.PreviousResponseID != nil {
		attrs[schemas.AttrRespPreviousRespID] = *resp.PreviousResponseID
	}
	if resp.PromptCacheKey != nil {
		attrs[schemas.AttrRespPromptCacheKey] = *resp.PromptCacheKey
	}
	if resp.Reasoning != nil {
		if resp.Reasoning.Summary != nil {
			attrs[schemas.AttrRespReasoningText] = *resp.Reasoning.Summary
		}
		if resp.Reasoning.Effort != nil {
			attrs[schemas.AttrRespReasoningEffort] = *resp.Reasoning.Effort
		}
		if resp.Reasoning.GenerateSummary != nil {
			attrs[schemas.AttrRespReasoningGenSum] = *resp.Reasoning.GenerateSummary
		}
	}
	if resp.SafetyIdentifier != nil {
		attrs[schemas.AttrRespSafetyIdentifier] = *resp.SafetyIdentifier
	}
	if resp.Store != nil {
		attrs[schemas.AttrRespStore] = *resp.Store
	}
	if resp.Temperature != nil {
		attrs[schemas.AttrRespTemperature] = *resp.Temperature
	}
	if resp.Text != nil {
		if resp.Text.Verbosity != nil {
			attrs[schemas.AttrRespTextVerbosity] = *resp.Text.Verbosity
		}
		if resp.Text.Format != nil {
			attrs[schemas.AttrRespTextFormatType] = resp.Text.Format.Type
		}
	}
	if resp.TopLogProbs != nil {
		attrs[schemas.AttrRespTopLogProbs] = *resp.TopLogProbs
	}
	if resp.TopP != nil {
		attrs[schemas.AttrRespTopP] = *resp.TopP
	}
	if resp.ToolChoice != nil {
		if resp.ToolChoice.ResponsesToolChoiceStr != nil {
			attrs[schemas.AttrRespToolChoiceType] = *resp.ToolChoice.ResponsesToolChoiceStr
		}
		if resp.ToolChoice.ResponsesToolChoiceStruct != nil && resp.ToolChoice.ResponsesToolChoiceStruct.Name != nil {
			attrs[schemas.AttrRespToolChoiceName] = *resp.ToolChoice.ResponsesToolChoiceStruct.Name
		}
	}
	if resp.Truncation != nil {
		attrs[schemas.AttrRespTruncation] = *resp.Truncation
	}
	if resp.Tools != nil {
		type toolInfo struct {
			Name        string `json:"name"`
			Description string `json:"description,omitempty"`
		}
		tools := make([]toolInfo, len(resp.Tools))
		for i, tool := range resp.Tools {
			if tool.Name != nil {
				info := toolInfo{Name: *tool.Name}
				if tool.Description != nil {
					info.Description = *tool.Description
				}
				tools[i] = info
			} else {
				tools[i] = toolInfo{Name: string(tool.Type)}
			}
		}
		if data, err := schemas.MarshalString(tools); err == nil {
			attrs[schemas.AttrRespTools] = data
		}
	}

	// Usage
	if resp.Usage != nil {
		attrs[schemas.AttrInputTokens] = resp.Usage.InputTokens
		attrs[schemas.AttrOutputTokens] = resp.Usage.OutputTokens
		attrs[schemas.AttrTotalTokens] = resp.Usage.TotalTokens

		if resp.Usage.Cost != nil {
			attrs[schemas.AttrUsageCost] = resp.Usage.Cost.TotalCost
		}

		if d := resp.Usage.InputTokensDetails; d != nil {
			if d.TextTokens > 0 {
				attrs[schemas.AttrInputTokenDetailsText] = d.TextTokens
			}
			if d.AudioTokens > 0 {
				attrs[schemas.AttrInputTokenDetailsAudio] = d.AudioTokens
			}
			if d.ImageTokens > 0 {
				attrs[schemas.AttrInputTokenDetailsImage] = d.ImageTokens
			}
			if d.CachedReadTokens > 0 {
				attrs[schemas.AttrUsageCacheReadInputTokens] = d.CachedReadTokens
			}
			if d.CachedWriteTokens > 0 {
				attrs[schemas.AttrUsageCacheCreationInputTokens] = d.CachedWriteTokens
			}
			if wd := d.CachedWriteTokenDetails; wd != nil {
				if wd.CachedWriteTokens5m > 0 {
					attrs[schemas.AttrInputTokenDetailsCachedWrite5m] = wd.CachedWriteTokens5m
				}
				if wd.CachedWriteTokens1h > 0 {
					attrs[schemas.AttrInputTokenDetailsCachedWrite1h] = wd.CachedWriteTokens1h
				}
			}
		}

		if d := resp.Usage.OutputTokensDetails; d != nil {
			if d.TextTokens > 0 {
				attrs[schemas.AttrOutputTokenDetailsText] = d.TextTokens
			}
			if d.AudioTokens > 0 {
				attrs[schemas.AttrOutputTokenDetailsAudio] = d.AudioTokens
			}
			if d.ImageTokens != nil && *d.ImageTokens > 0 {
				attrs[schemas.AttrOutputTokenDetailsImage] = *d.ImageTokens
			}
			if d.ReasoningTokens > 0 {
				attrs[schemas.AttrUsageReasoningOutputTokens] = d.ReasoningTokens
			}
			if d.AcceptedPredictionTokens > 0 {
				attrs[schemas.AttrOutputTokenDetailsAccept] = d.AcceptedPredictionTokens
			}
			if d.RejectedPredictionTokens > 0 {
				attrs[schemas.AttrOutputTokenDetailsReject] = d.RejectedPredictionTokens
			}
			if d.CitationTokens != nil && *d.CitationTokens > 0 {
				attrs[schemas.AttrOutputTokenDetailsCite] = *d.CitationTokens
			}
			if d.NumSearchQueries != nil && *d.NumSearchQueries > 0 {
				attrs[schemas.AttrOutputTokenDetailsSearch] = *d.NumSearchQueries
			}
		}
	}
}

// ===============================================
// Batch Operations Request/Response
// ===============================================

// PopulateBatchCreateRequestAttributes extracts batch create request attributes.
func PopulateBatchCreateRequestAttributes(req *schemas.BifrostBatchCreateRequest, attrs map[string]any) {
	if req == nil {
		return
	}

	if req.InputFileID != "" {
		attrs[schemas.AttrBatchInputFileID] = req.InputFileID
	}
	if req.Endpoint != "" {
		attrs[schemas.AttrBatchEndpoint] = string(req.Endpoint)
	}
	if req.CompletionWindow != "" {
		attrs[schemas.AttrBatchCompletionWin] = req.CompletionWindow
	}
	if len(req.Requests) > 0 {
		attrs[schemas.AttrBatchRequestsCount] = len(req.Requests)
	}
	if len(req.Metadata) > 0 {
		attrs[schemas.AttrBatchMetadata] = formatTraceValue(req.Metadata)
	}
	// ExtraParams
	for k, v := range req.ExtraParams {
		attrs[k] = formatTraceValue(v)
	}
}

// PopulateBatchListRequestAttributes extracts batch list request attributes.
func PopulateBatchListRequestAttributes(req *schemas.BifrostBatchListRequest, attrs map[string]any) {
	if req == nil {
		return
	}

	if req.Limit > 0 {
		attrs[schemas.AttrBatchLimit] = req.Limit
	}
	if req.After != nil {
		attrs[schemas.AttrBatchAfter] = *req.After
	}
	if req.BeforeID != nil {
		attrs[schemas.AttrBatchBeforeID] = *req.BeforeID
	}
	if req.AfterID != nil {
		attrs[schemas.AttrBatchAfterID] = *req.AfterID
	}
	if req.PageToken != nil {
		attrs[schemas.AttrBatchPageToken] = *req.PageToken
	}
	if req.PageSize > 0 {
		attrs[schemas.AttrBatchPageSize] = req.PageSize
	}
	// ExtraParams
	for k, v := range req.ExtraParams {
		attrs[k] = formatTraceValue(v)
	}
}

// PopulateBatchRetrieveRequestAttributes extracts batch retrieve request attributes.
func PopulateBatchRetrieveRequestAttributes(req *schemas.BifrostBatchRetrieveRequest, attrs map[string]any) {
	if req == nil {
		return
	}

	if req.BatchID != "" {
		attrs[schemas.AttrBatchID] = req.BatchID
	}
	// ExtraParams
	for k, v := range req.ExtraParams {
		attrs[k] = formatTraceValue(v)
	}
}

// PopulateBatchCancelRequestAttributes extracts batch cancel request attributes.
func PopulateBatchCancelRequestAttributes(req *schemas.BifrostBatchCancelRequest, attrs map[string]any) {
	if req == nil {
		return
	}

	if req.BatchID != "" {
		attrs[schemas.AttrBatchID] = req.BatchID
	}
	// ExtraParams
	for k, v := range req.ExtraParams {
		attrs[k] = formatTraceValue(v)
	}
}

// PopulateBatchResultsRequestAttributes extracts batch results request attributes.
func PopulateBatchResultsRequestAttributes(req *schemas.BifrostBatchResultsRequest, attrs map[string]any) {
	if req == nil {
		return
	}

	if req.BatchID != "" {
		attrs[schemas.AttrBatchID] = req.BatchID
	}
	// ExtraParams
	for k, v := range req.ExtraParams {
		attrs[k] = formatTraceValue(v)
	}
}

// PopulateBatchCreateResponseAttributes extracts batch create response attributes.
func PopulateBatchCreateResponseAttributes(resp *schemas.BifrostBatchCreateResponse, attrs map[string]any) {
	if resp == nil {
		return
	}

	attrs[schemas.AttrBatchID] = resp.ID
	attrs[schemas.AttrBatchStatus] = string(resp.Status)
	if resp.Object != "" {
		attrs[schemas.AttrBatchObject] = resp.Object
	}
	if resp.Endpoint != "" {
		attrs[schemas.AttrBatchEndpoint] = resp.Endpoint
	}
	if resp.InputFileID != "" {
		attrs[schemas.AttrBatchInputFileID] = resp.InputFileID
	}
	if resp.CompletionWindow != "" {
		attrs[schemas.AttrBatchCompletionWin] = resp.CompletionWindow
	}
	if resp.CreatedAt != 0 {
		attrs[schemas.AttrBatchCreatedAt] = resp.CreatedAt
	}
	if resp.ExpiresAt != nil {
		attrs[schemas.AttrBatchExpiresAt] = *resp.ExpiresAt
	}
	if resp.OutputFileID != nil {
		attrs[schemas.AttrBatchOutputFileID] = *resp.OutputFileID
	}
	if resp.ErrorFileID != nil {
		attrs[schemas.AttrBatchErrorFileID] = *resp.ErrorFileID
	}
	attrs[schemas.AttrBatchCountTotal] = resp.RequestCounts.Total
	attrs[schemas.AttrBatchCountCompleted] = resp.RequestCounts.Completed
	attrs[schemas.AttrBatchCountFailed] = resp.RequestCounts.Failed
}

// PopulateBatchListResponseAttributes extracts batch list response attributes.
func PopulateBatchListResponseAttributes(resp *schemas.BifrostBatchListResponse, attrs map[string]any) {
	if resp == nil {
		return
	}

	if resp.Object != "" {
		attrs[schemas.AttrBatchObject] = resp.Object
	}
	attrs[schemas.AttrBatchDataCount] = len(resp.Data)
	attrs[schemas.AttrBatchHasMore] = resp.HasMore
	if resp.FirstID != nil {
		attrs[schemas.AttrBatchFirstID] = *resp.FirstID
	}
	if resp.LastID != nil {
		attrs[schemas.AttrBatchLastID] = *resp.LastID
	}
}

// PopulateBatchRetrieveResponseAttributes extracts batch retrieve response attributes.
func PopulateBatchRetrieveResponseAttributes(resp *schemas.BifrostBatchRetrieveResponse, attrs map[string]any) {
	if resp == nil {
		return
	}

	attrs[schemas.AttrBatchID] = resp.ID
	attrs[schemas.AttrBatchStatus] = string(resp.Status)
	if resp.Object != "" {
		attrs[schemas.AttrBatchObject] = resp.Object
	}
	if resp.Endpoint != "" {
		attrs[schemas.AttrBatchEndpoint] = resp.Endpoint
	}
	if resp.InputFileID != "" {
		attrs[schemas.AttrBatchInputFileID] = resp.InputFileID
	}
	if resp.CompletionWindow != "" {
		attrs[schemas.AttrBatchCompletionWin] = resp.CompletionWindow
	}
	if resp.CreatedAt != 0 {
		attrs[schemas.AttrBatchCreatedAt] = resp.CreatedAt
	}
	if resp.ExpiresAt != nil {
		attrs[schemas.AttrBatchExpiresAt] = *resp.ExpiresAt
	}
	if resp.InProgressAt != nil {
		attrs[schemas.AttrBatchInProgressAt] = *resp.InProgressAt
	}
	if resp.FinalizingAt != nil {
		attrs[schemas.AttrBatchFinalizingAt] = *resp.FinalizingAt
	}
	if resp.CompletedAt != nil {
		attrs[schemas.AttrBatchCompletedAt] = *resp.CompletedAt
	}
	if resp.FailedAt != nil {
		attrs[schemas.AttrBatchFailedAt] = *resp.FailedAt
	}
	if resp.ExpiredAt != nil {
		attrs[schemas.AttrBatchExpiredAt] = *resp.ExpiredAt
	}
	if resp.CancellingAt != nil {
		attrs[schemas.AttrBatchCancellingAt] = *resp.CancellingAt
	}
	if resp.CancelledAt != nil {
		attrs[schemas.AttrBatchCancelledAt] = *resp.CancelledAt
	}
	if resp.OutputFileID != nil {
		attrs[schemas.AttrBatchOutputFileID] = *resp.OutputFileID
	}
	if resp.ErrorFileID != nil {
		attrs[schemas.AttrBatchErrorFileID] = *resp.ErrorFileID
	}
	attrs[schemas.AttrBatchCountTotal] = resp.RequestCounts.Total
	attrs[schemas.AttrBatchCountCompleted] = resp.RequestCounts.Completed
	attrs[schemas.AttrBatchCountFailed] = resp.RequestCounts.Failed
}

// PopulateBatchCancelResponseAttributes extracts batch cancel response attributes.
func PopulateBatchCancelResponseAttributes(resp *schemas.BifrostBatchCancelResponse, attrs map[string]any) {
	if resp == nil {
		return
	}

	attrs[schemas.AttrBatchID] = resp.ID
	attrs[schemas.AttrBatchStatus] = string(resp.Status)
	if resp.Object != "" {
		attrs[schemas.AttrBatchObject] = resp.Object
	}
	if resp.CancellingAt != nil {
		attrs[schemas.AttrBatchCancellingAt] = *resp.CancellingAt
	}
	if resp.CancelledAt != nil {
		attrs[schemas.AttrBatchCancelledAt] = *resp.CancelledAt
	}
	attrs[schemas.AttrBatchCountTotal] = resp.RequestCounts.Total
	attrs[schemas.AttrBatchCountCompleted] = resp.RequestCounts.Completed
	attrs[schemas.AttrBatchCountFailed] = resp.RequestCounts.Failed
}

// PopulateBatchResultsResponseAttributes extracts batch results response attributes.
func PopulateBatchResultsResponseAttributes(resp *schemas.BifrostBatchResultsResponse, attrs map[string]any) {
	if resp == nil {
		return
	}

	attrs[schemas.AttrBatchID] = resp.BatchID
	attrs[schemas.AttrBatchResultsCount] = len(resp.Results)
	attrs[schemas.AttrBatchHasMore] = resp.HasMore
	if resp.NextCursor != nil {
		attrs[schemas.AttrBatchNextCursor] = *resp.NextCursor
	}
}

// ===============================================
// File Operations Request/Response
// ===============================================

// PopulateFileUploadRequestAttributes extracts file upload request attributes.
func PopulateFileUploadRequestAttributes(req *schemas.BifrostFileUploadRequest, attrs map[string]any) {
	if req == nil {
		return
	}

	if req.Filename != "" {
		attrs[schemas.AttrFileFilename] = req.Filename
	}
	if req.Purpose != "" {
		attrs[schemas.AttrFilePurpose] = string(req.Purpose)
	}
	// FileSource is uploaded instead of File when both are set, so its size is the upload's; an
	// unknown source size is not reported rather than reporting File's length.
	if req.FileSource != nil {
		if size := req.FileSource.Size(); size >= 0 {
			attrs[schemas.AttrFileBytes] = int(size)
		}
	} else if len(req.File) > 0 {
		attrs[schemas.AttrFileBytes] = len(req.File)
	}
	// ExtraParams
	for k, v := range req.ExtraParams {
		attrs[k] = formatTraceValue(v)
	}
}

// PopulateFileListRequestAttributes extracts file list request attributes.
func PopulateFileListRequestAttributes(req *schemas.BifrostFileListRequest, attrs map[string]any) {
	if req == nil {
		return
	}

	if req.Purpose != "" {
		attrs[schemas.AttrFilePurpose] = string(req.Purpose)
	}
	if req.Limit > 0 {
		attrs[schemas.AttrFileLimit] = req.Limit
	}
	if req.After != nil {
		attrs[schemas.AttrFileAfter] = *req.After
	}
	if req.Order != nil {
		attrs[schemas.AttrFileOrder] = *req.Order
	}
	// ExtraParams
	for k, v := range req.ExtraParams {
		attrs[k] = formatTraceValue(v)
	}
}

// PopulateFileRetrieveRequestAttributes extracts file retrieve request attributes.
func PopulateFileRetrieveRequestAttributes(req *schemas.BifrostFileRetrieveRequest, attrs map[string]any) {
	if req == nil {
		return
	}

	if req.FileID != "" {
		attrs[schemas.AttrFileID] = req.FileID
	}
	// ExtraParams
	for k, v := range req.ExtraParams {
		attrs[k] = formatTraceValue(v)
	}
}

// PopulateFileDeleteRequestAttributes extracts file delete request attributes.
func PopulateFileDeleteRequestAttributes(req *schemas.BifrostFileDeleteRequest, attrs map[string]any) {
	if req == nil {
		return
	}

	if req.FileID != "" {
		attrs[schemas.AttrFileID] = req.FileID
	}
	// ExtraParams
	for k, v := range req.ExtraParams {
		attrs[k] = formatTraceValue(v)
	}
}

// PopulateFileContentRequestAttributes extracts file content request attributes.
func PopulateFileContentRequestAttributes(req *schemas.BifrostFileContentRequest, attrs map[string]any) {
	if req == nil {
		return
	}

	if req.FileID != "" {
		attrs[schemas.AttrFileID] = req.FileID
	}
	// ExtraParams
	for k, v := range req.ExtraParams {
		attrs[k] = formatTraceValue(v)
	}
}

// PopulateFileUploadResponseAttributes extracts file upload response attributes.
func PopulateFileUploadResponseAttributes(resp *schemas.BifrostFileUploadResponse, attrs map[string]any) {
	if resp == nil {
		return
	}

	attrs[schemas.AttrFileID] = resp.ID
	if resp.Object != "" {
		attrs[schemas.AttrFileObject] = resp.Object
	}
	attrs[schemas.AttrFileBytes] = resp.Bytes
	attrs[schemas.AttrFileCreatedAt] = resp.CreatedAt
	attrs[schemas.AttrFileFilename] = resp.Filename
	attrs[schemas.AttrFilePurpose] = string(resp.Purpose)
	if resp.Status != "" {
		attrs[schemas.AttrFileStatus] = string(resp.Status)
	}
	if resp.StorageBackend != "" {
		attrs[schemas.AttrFileStorageBackend] = string(resp.StorageBackend)
	}
}

// PopulateFileListResponseAttributes extracts file list response attributes.
func PopulateFileListResponseAttributes(resp *schemas.BifrostFileListResponse, attrs map[string]any) {
	if resp == nil {
		return
	}

	if resp.Object != "" {
		attrs[schemas.AttrFileObject] = resp.Object
	}
	attrs[schemas.AttrFileDataCount] = len(resp.Data)
	attrs[schemas.AttrFileHasMore] = resp.HasMore
}

// PopulateFileRetrieveResponseAttributes extracts file retrieve response attributes.
func PopulateFileRetrieveResponseAttributes(resp *schemas.BifrostFileRetrieveResponse, attrs map[string]any) {
	if resp == nil {
		return
	}

	attrs[schemas.AttrFileID] = resp.ID
	if resp.Object != "" {
		attrs[schemas.AttrFileObject] = resp.Object
	}
	attrs[schemas.AttrFileBytes] = resp.Bytes
	attrs[schemas.AttrFileCreatedAt] = resp.CreatedAt
	attrs[schemas.AttrFileFilename] = resp.Filename
	attrs[schemas.AttrFilePurpose] = string(resp.Purpose)
	if resp.Status != "" {
		attrs[schemas.AttrFileStatus] = string(resp.Status)
	}
	if resp.StorageBackend != "" {
		attrs[schemas.AttrFileStorageBackend] = string(resp.StorageBackend)
	}
}

// PopulateFileDeleteResponseAttributes extracts file delete response attributes.
func PopulateFileDeleteResponseAttributes(resp *schemas.BifrostFileDeleteResponse, attrs map[string]any) {
	if resp == nil {
		return
	}

	attrs[schemas.AttrFileID] = resp.ID
	if resp.Object != "" {
		attrs[schemas.AttrFileObject] = resp.Object
	}
	attrs[schemas.AttrFileDeleted] = resp.Deleted
}

// PopulateFileContentResponseAttributes extracts file content response attributes.
func PopulateFileContentResponseAttributes(resp *schemas.BifrostFileContentResponse, attrs map[string]any) {
	if resp == nil {
		return
	}

	attrs[schemas.AttrFileID] = resp.FileID
	if resp.ContentType != "" {
		attrs[schemas.AttrFileContentType] = resp.ContentType
	}
	if len(resp.Content) > 0 {
		attrs[schemas.AttrFileContentBytes] = len(resp.Content)
	}
}

// ===============================================
// Helper functions for extracting messages
// ===============================================

// Aliases kept so existing importers (the Datadog connector reads
// tracing.MessageSummary) compile unchanged after the types moved to
// core/schemas.
type (
	MessageSummary         = schemas.MessageSummary
	ToolCallSummary        = schemas.ToolCallSummary
	ReasoningDetailSummary = schemas.ReasoningDetailSummary
	AudioSummary           = schemas.AudioSummary
)

// ResponsesMessageSummary extends MessageSummary with reasoning
type ResponsesMessageSummary struct {
	Role        string                      `json:"role"`
	Content     string                      `json:"content"`
	Attachments []schemas.AttachmentSummary `json:"attachments,omitempty"`
	Reasoning   string                      `json:"reasoning,omitempty"`
	ToolCalls   []ToolCallSummary           `json:"tool_calls,omitempty"`
	ToolCallID  string                      `json:"tool_call_id,omitempty"`
}

// extractResponsesOutputMessages extracts output messages from a Responses API response.
func extractResponsesOutputMessages(resp *schemas.BifrostResponsesResponse) []ResponsesMessageSummary {
	if resp == nil {
		return nil
	}

	result := make([]ResponsesMessageSummary, 0, len(resp.Output))
	for _, msg := range resp.Output {
		msgType := schemas.ResponsesMessageTypeMessage
		if msg.Type != nil {
			msgType = *msg.Type
		}

		switch msgType {
		case schemas.ResponsesMessageTypeMessage:
			if msg.Role == nil {
				continue
			}
			result = append(result, ResponsesMessageSummary{
				Role:      string(*msg.Role),
				Content:   extractResponsesMessageTextContent(&msg),
				Reasoning: extractResponsesReasoning(msg.ResponsesReasoning),
			})

		case schemas.ResponsesMessageTypeReasoning:
			reasoning := extractResponsesReasoningItem(&msg)
			if reasoning == "" {
				continue
			}
			result = append(result, ResponsesMessageSummary{
				Role:      "assistant",
				Reasoning: reasoning,
			})

		case schemas.ResponsesMessageTypeFunctionCall:
			if msg.ResponsesToolMessage == nil || msg.ResponsesToolMessage.Name == nil {
				continue
			}
			tc := ToolCallSummary{
				Type: "function",
				Name: *msg.ResponsesToolMessage.Name,
			}
			if msg.ID != nil {
				tc.ID = *msg.ID
			}
			if msg.ResponsesToolMessage.Arguments != nil {
				tc.Args = *msg.ResponsesToolMessage.Arguments
			}
			result = append(result, ResponsesMessageSummary{
				Role:      "assistant",
				ToolCalls: []ToolCallSummary{tc},
			})

		case schemas.ResponsesMessageTypeMCPCall:
			if msg.ResponsesToolMessage == nil || msg.ResponsesToolMessage.Name == nil {
				continue
			}
			tc := ToolCallSummary{
				Type: "mcp",
				Name: *msg.ResponsesToolMessage.Name,
			}
			if msg.ID != nil {
				tc.ID = *msg.ID
			}
			if msg.ResponsesToolMessage.Arguments != nil {
				tc.Args = *msg.ResponsesToolMessage.Arguments
			}
			result = append(result, ResponsesMessageSummary{
				Role:      "assistant",
				ToolCalls: []ToolCallSummary{tc},
			})

		case schemas.ResponsesMessageTypeWebSearchCall:
			result = append(result, ResponsesMessageSummary{
				Role:    "assistant",
				Content: "[web_search_call]",
			})

		case schemas.ResponsesMessageTypeComputerCall:
			result = append(result, ResponsesMessageSummary{
				Role:    "assistant",
				Content: "[computer_call]",
			})

		case schemas.ResponsesMessageTypeCustomToolCall,
			schemas.ResponsesMessageTypeLocalShellCall,
			schemas.ResponsesMessageTypeShellCall,
			schemas.ResponsesMessageTypeApplyPatchCall,
			schemas.ResponsesMessageTypeCodeInterpreterCall:
			result = append(result, ResponsesMessageSummary{
				Role:      "assistant",
				ToolCalls: []ToolCallSummary{responsesItemToolCall(&msg, msgType)},
			})

		case schemas.ResponsesMessageTypeFileSearchCall,
			schemas.ResponsesMessageTypeImageGenerationCall,
			schemas.ResponsesMessageTypeVideoReadCall,
			schemas.ResponsesMessageTypeVideoMetadataCall:
			result = append(result, ResponsesMessageSummary{
				Role:    "assistant",
				Content: responsesItemTag(&msg, msgType),
			})

		default:
			continue
		}
	}
	return result
}

// extractResponsesInputMessages extracts input messages from a Responses API request.
func extractResponsesInputMessages(messages []schemas.ResponsesMessage) []ResponsesMessageSummary {
	if len(messages) == 0 {
		return nil
	}
	result := make([]ResponsesMessageSummary, 0, len(messages))
	for _, msg := range messages {
		// Nil Type is treated as "message", consistent with the provider converters.
		msgType := schemas.ResponsesMessageTypeMessage
		if msg.Type != nil {
			msgType = *msg.Type
		}

		switch msgType {
		case schemas.ResponsesMessageTypeMessage:
			role := ""
			if msg.Role != nil {
				role = string(*msg.Role)
			}
			summary := ResponsesMessageSummary{
				Role:        role,
				Content:     extractResponsesMessageTextContent(&msg),
				Attachments: schemas.ExtractResponsesAttachments(msg.Content, schemas.AttachmentOptions{}),
				Reasoning:   extractResponsesReasoning(msg.ResponsesReasoning),
			}
			result = append(result, summary)

		case schemas.ResponsesMessageTypeReasoning:
			reasoning := extractResponsesReasoningItem(&msg)
			if reasoning == "" {
				continue
			}
			result = append(result, ResponsesMessageSummary{
				Role:      "assistant",
				Reasoning: reasoning,
			})

		case schemas.ResponsesMessageTypeFunctionCall:
			if msg.ResponsesToolMessage == nil || msg.ResponsesToolMessage.Name == nil {
				continue
			}
			tc := ToolCallSummary{
				Type: "function",
				Name: *msg.ResponsesToolMessage.Name,
			}
			if msg.ID != nil {
				tc.ID = *msg.ID
			}
			if msg.ResponsesToolMessage.Arguments != nil {
				tc.Args = *msg.ResponsesToolMessage.Arguments
			}
			result = append(result, ResponsesMessageSummary{
				Role:      "assistant",
				ToolCalls: []ToolCallSummary{tc},
			})

		case schemas.ResponsesMessageTypeFunctionCallOutput:
			if msg.ResponsesToolMessage == nil {
				continue
			}
			summary := ResponsesMessageSummary{
				Role:    "tool",
				Content: extractResponsesToolOutputContent(msg.ResponsesToolMessage.Output),
			}
			if msg.ResponsesToolMessage.CallID != nil {
				summary.ToolCallID = *msg.ResponsesToolMessage.CallID
			}
			result = append(result, summary)

		case schemas.ResponsesMessageTypeMCPCall:
			if msg.ResponsesToolMessage == nil {
				continue
			}
			if msg.ResponsesToolMessage.Name != nil {
				// Outbound MCP tool call (assistant side)
				tc := ToolCallSummary{
					Type: "mcp",
					Name: *msg.ResponsesToolMessage.Name,
				}
				if msg.ID != nil {
					tc.ID = *msg.ID
				}
				if msg.ResponsesToolMessage.Arguments != nil {
					tc.Args = *msg.ResponsesToolMessage.Arguments
				}
				result = append(result, ResponsesMessageSummary{
					Role:      "assistant",
					ToolCalls: []ToolCallSummary{tc},
				})
			} else if msg.ResponsesToolMessage.CallID != nil {
				// Inbound MCP tool result (user side)
				result = append(result, ResponsesMessageSummary{
					Role:       "tool",
					ToolCallID: *msg.ResponsesToolMessage.CallID,
					Content:    extractResponsesToolOutputContent(msg.ResponsesToolMessage.Output),
				})
			}

		case schemas.ResponsesMessageTypeMCPApprovalRequest:
			content := "[mcp_approval_request]"
			if msg.ResponsesToolMessage != nil &&
				msg.ResponsesToolMessage.Action != nil &&
				msg.ResponsesToolMessage.Action.ResponsesMCPApprovalRequestAction != nil {
				content = msg.ResponsesToolMessage.Action.ResponsesMCPApprovalRequestAction.Name
			}
			result = append(result, ResponsesMessageSummary{
				Role:    "assistant",
				Content: content,
			})

		case schemas.ResponsesMessageTypeWebSearchCall:
			result = append(result, ResponsesMessageSummary{
				Role:    "assistant",
				Content: "[web_search_call]",
			})

		case schemas.ResponsesMessageTypeComputerCall:
			result = append(result, ResponsesMessageSummary{
				Role:    "assistant",
				Content: "[computer_call]",
			})

		case schemas.ResponsesMessageTypeComputerCallOutput:
			result = append(result, ResponsesMessageSummary{
				Role:    "tool",
				Content: "[computer_call_output]",
			})

		case schemas.ResponsesMessageTypeCustomToolCall,
			schemas.ResponsesMessageTypeLocalShellCall,
			schemas.ResponsesMessageTypeShellCall,
			schemas.ResponsesMessageTypeApplyPatchCall,
			schemas.ResponsesMessageTypeCodeInterpreterCall:
			result = append(result, ResponsesMessageSummary{
				Role:      "assistant",
				ToolCalls: []ToolCallSummary{responsesItemToolCall(&msg, msgType)},
			})

		case schemas.ResponsesMessageTypeFileSearchCall,
			schemas.ResponsesMessageTypeImageGenerationCall,
			schemas.ResponsesMessageTypeVideoReadCall,
			schemas.ResponsesMessageTypeVideoMetadataCall:
			result = append(result, ResponsesMessageSummary{
				Role:    "assistant",
				Content: responsesItemTag(&msg, msgType),
			})

		case schemas.ResponsesMessageTypeVideoReadCallOutput,
			schemas.ResponsesMessageTypeVideoMetadataCallOutput:
			// Tagged, never expanded: a client-run video_read output carries every sampled frame.
			summary := ResponsesMessageSummary{Role: "tool", Content: responsesItemTag(&msg, msgType)}
			if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.CallID != nil {
				summary.ToolCallID = *msg.ResponsesToolMessage.CallID
			}
			result = append(result, summary)

		case schemas.ResponsesMessageTypeLocalShellCallOutput,
			schemas.ResponsesMessageTypeShellCallOutput,
			schemas.ResponsesMessageTypeApplyPatchCallOutput,
			schemas.ResponsesMessageTypeCustomToolCallOutput:
			content := ""
			if msg.ResponsesToolMessage != nil {
				content = extractResponsesToolOutputContent(msg.ResponsesToolMessage.Output)
			}
			summary := ResponsesMessageSummary{
				Role:    "tool",
				Content: content,
			}
			if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.CallID != nil {
				summary.ToolCallID = *msg.ResponsesToolMessage.CallID
			}
			result = append(result, summary)

		default:
			continue
		}
	}
	return result
}

// responsesItemToolCall summarizes a tool call whose model-generated payload does
// not live on `arguments`: `input`, `action` and `code` respectively.
func responsesItemToolCall(msg *schemas.ResponsesMessage, msgType schemas.ResponsesMessageType) ToolCallSummary {
	tc := ToolCallSummary{Type: responsesItemToolType(msgType)}
	if msg.ID != nil {
		tc.ID = *msg.ID
	}
	tm := msg.ResponsesToolMessage
	if tm == nil {
		tc.Name = tc.Type
		return tc
	}
	if tc.ID == "" && tm.CallID != nil {
		tc.ID = *tm.CallID
	}
	if tm.Name != nil {
		tc.Name = *tm.Name
	}
	switch msgType {
	case schemas.ResponsesMessageTypeCustomToolCall:
		if tm.ResponsesCustomToolCall != nil {
			tc.Args = tm.ResponsesCustomToolCall.Input
		}
	case schemas.ResponsesMessageTypeLocalShellCall:
		if tm.Action != nil && tm.Action.ResponsesLocalShellToolCallAction != nil {
			if args, err := schemas.MarshalString(tm.Action.ResponsesLocalShellToolCallAction); err == nil {
				tc.Args = args
			}
		}
	case schemas.ResponsesMessageTypeShellCall:
		if tm.Action != nil && tm.Action.ResponsesShellToolCallAction != nil {
			if args, err := schemas.MarshalString(tm.Action.ResponsesShellToolCallAction); err == nil {
				tc.Args = args
			}
		}
	case schemas.ResponsesMessageTypeApplyPatchCall:
		if tm.ResponsesApplyPatchCall != nil && tm.ResponsesApplyPatchCall.Operation != nil {
			if args, err := schemas.MarshalString(tm.ResponsesApplyPatchCall.Operation); err == nil {
				tc.Args = args
			}
		}
	case schemas.ResponsesMessageTypeCodeInterpreterCall:
		if tm.ResponsesCodeInterpreterToolCall != nil && tm.ResponsesCodeInterpreterToolCall.Code != nil {
			tc.Args = *tm.ResponsesCodeInterpreterToolCall.Code
		}
	}
	// local_shell_call, shell_call, apply_patch_call and code_interpreter_call have no name of their own.
	if tc.Name == "" {
		tc.Name = tc.Type
	}
	return tc
}

// responsesItemToolType maps an item type onto the tool type the summary reports.
func responsesItemToolType(msgType schemas.ResponsesMessageType) string {
	switch msgType {
	case schemas.ResponsesMessageTypeCustomToolCall:
		return "custom"
	case schemas.ResponsesMessageTypeLocalShellCall:
		return "local_shell"
	case schemas.ResponsesMessageTypeShellCall:
		return "shell"
	case schemas.ResponsesMessageTypeApplyPatchCall:
		return "apply_patch"
	case schemas.ResponsesMessageTypeCodeInterpreterCall:
		return "code_interpreter"
	default:
		return string(msgType)
	}
}

// responsesItemTag renders the placeholder for items with no input to record,
// e.g. "[file_search_call] my_tool".
func responsesItemTag(msg *schemas.ResponsesMessage, msgType schemas.ResponsesMessageType) string {
	content := "[" + string(msgType) + "]"
	if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.Name != nil && *msg.ResponsesToolMessage.Name != "" {
		content += " " + *msg.ResponsesToolMessage.Name
	}
	return content
}

// extractResponsesMessageTextContent extracts plain text from a ResponsesMessage's Content field.
func extractResponsesMessageTextContent(msg *schemas.ResponsesMessage) string {
	if msg.Content == nil {
		return ""
	}
	if msg.Content.ContentStr != nil && *msg.Content.ContentStr != "" {
		return *msg.Content.ContentStr
	}
	var sb strings.Builder
	for _, block := range msg.Content.ContentBlocks {
		if block.Text != nil {
			sb.WriteString(*block.Text)
		} else if block.ResponsesOutputMessageContentRefusal != nil && block.ResponsesOutputMessageContentRefusal.Refusal != "" {
			sb.WriteString(block.ResponsesOutputMessageContentRefusal.Refusal)
		}
	}
	return sb.String()
}

// extractResponsesToolOutputContent extracts text from a ResponsesToolMessageOutputStruct,
func extractResponsesToolOutputContent(output *schemas.ResponsesToolMessageOutputStruct) string {
	if output == nil {
		return ""
	}
	if output.ResponsesToolCallOutputStr != nil {
		return *output.ResponsesToolCallOutputStr
	}
	if len(output.ResponsesShellCallOutput) > 0 {
		return schemas.ShellCallOutputText(output.ResponsesShellCallOutput)
	}
	var sb strings.Builder
	for _, block := range output.ResponsesFunctionToolCallOutputBlocks {
		if block.Text != nil {
			sb.WriteString(*block.Text)
		}
	}
	return sb.String()
}

// extractResponsesReasoning concatenates all summary text blocks from a ResponsesReasoning.
func extractResponsesReasoning(r *schemas.ResponsesReasoning) string {
	if r == nil {
		return ""
	}
	var sb strings.Builder
	for _, block := range r.Summary {
		if block.Text != "" {
			sb.WriteString(block.Text)
		}
	}
	return sb.String()
}

// extractResponsesReasoningItem returns a reasoning item's text. Providers that
// return raw thinking (Anthropic, Gemini, Bedrock) carry it in reasoning_text
// content blocks with an empty summary; the summary wins when both are set.
// Several blocks are joined with "\n", as core/schemas/mux.go does, so the
// trace reads like what the client sees. One block is returned without a copy.
func extractResponsesReasoningItem(msg *schemas.ResponsesMessage) string {
	if summary := extractResponsesReasoning(msg.ResponsesReasoning); summary != "" {
		return summary
	}
	if msg.Content == nil {
		return ""
	}
	count, size := 0, 0
	var first string
	for _, block := range msg.Content.ContentBlocks {
		if isReasoningTextBlock(block) {
			if count == 0 {
				first = *block.Text
			}
			count++
			size += len(*block.Text)
		}
	}
	if count <= 1 {
		return first
	}
	var sb strings.Builder
	sb.Grow(size + count - 1)
	for _, block := range msg.Content.ContentBlocks {
		if isReasoningTextBlock(block) {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(*block.Text)
		}
	}
	return sb.String()
}

func isReasoningTextBlock(block schemas.ResponsesMessageContentBlock) bool {
	return block.Type == schemas.ResponsesOutputMessageContentTypeReasoning && block.Text != nil && *block.Text != ""
}

// extractMessageContent concatenates a chat message's text blocks. Kept as a
// thin wrapper because tracer.go uses it for root-span propagation.
func extractMessageContent(content *schemas.ChatMessageContent) string {
	return schemas.ExtractChatContentText(content)
}
