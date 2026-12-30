package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	bifrost "github.com/maximhq/bifrost/core"
	openaiProvider "github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	bfws "github.com/maximhq/bifrost/transports/v2/bifrost-http/websocket"
)

func newRealtimeTurnContext(
	baseCtx *schemas.BifrostContext,
	requestID string,
	sessionID string,
	providerSessionID string,
	source realtimeTurnSource,
	eventType schemas.RealtimeEventType,
	key *schemas.Key,
) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if baseCtx != nil {
		// Realtime post-hook contexts must preserve plugin-private values written in
		// pre-hooks (for example telemetry start timestamps), not just public keys.
		for ctxKey, value := range baseCtx.GetUserValues() {
			if value == nil {
				continue
			}
			// Never inherit a session/transport-level trace ID (store handle or its
			// W3C export). Each realtime turn must mint its own trace in
			// RunRealtimeTurnPreHooks so its log entry is delivered when the turn's
			// trace is completed and flushed. Inheriting a trace whose lifecycle is
			// owned elsewhere strands the entry forever.
			if ctxKey == schemas.BifrostContextKeyTraceID || ctxKey == schemas.BifrostContextKeyExportTraceID {
				continue
			}
			ctx.SetValue(ctxKey, value)
		}
		// A turn is the session's request: it carries the session's grant, not a copy.
		if g := baseCtx.Grant(); g != nil {
			ctx.SetGrant(g)
		}
	}

	ctx.SetValue(schemas.BifrostContextKeyRealtimeConnectionID, sessionID)
	ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.RealtimeRequest)
	if requestID == "" {
		requestID = uuid.NewString()
	}
	ctx.SetValue(schemas.BifrostContextKeyRequestID, requestID)
	resolvedSessionID := strings.TrimSpace(providerSessionID)
	if resolvedSessionID == "" {
		resolvedSessionID = strings.TrimSpace(sessionID)
	}
	if baseCtx != nil {
		if externalSessionID, ok := baseCtx.Value(schemas.BifrostContextKeyParentRequestID).(string); ok && strings.TrimSpace(externalSessionID) != "" {
			resolvedSessionID = strings.TrimSpace(externalSessionID)
		}
	}
	if resolvedSessionID != "" {
		ctx.SetValue(schemas.BifrostContextKeyParentRequestID, resolvedSessionID)
	}
	if strings.TrimSpace(providerSessionID) != "" {
		ctx.SetValue(schemas.BifrostContextKeyRealtimeSessionID, providerSessionID)
		ctx.SetValue(schemas.BifrostContextKeyRealtimeProviderSessionID, providerSessionID)
	}
	if source != "" {
		ctx.SetValue(schemas.BifrostContextKeyRealtimeSource, string(source))
	}
	if eventType != "" {
		ctx.SetValue(schemas.BifrostContextKeyRealtimeEventType, string(eventType))
	}
	if key != nil {
		if strings.TrimSpace(key.ID) != "" {
			ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, key.ID)
		}
		if strings.TrimSpace(key.Name) != "" {
			ctx.SetValue(schemas.BifrostContextKeySelectedKeyName, key.Name)
		}
	}
	return ctx
}

// recordRealtimeProviderInput introduces items on creation and treats completions as updates only.
// A transcript without a pending item is handed to persisted lookup, never to the next turn.
func recordRealtimeProviderInput(config *lib.Config, session *bfws.Session, event *schemas.BifrostRealtimeEvent, raw string) {
	if session == nil || event == nil || event.Type == schemas.RTEventConversationItemRetrieved {
		return
	}
	if event.Type != schemas.RTEventInputAudioTransCompleted && !schemas.IsRealtimeUserInputEvent(event) && !schemas.IsRealtimeToolOutputEvent(event) {
		return
	}
	itemID := realtimeEventItemID(event)
	input := bfws.RealtimeTurnInput{ItemID: itemID, Role: string(schemas.ChatMessageRoleUser), Summary: finalizedRealtimeInputSummary(event), Raw: raw}
	if input.Summary == "" && schemas.IsRealtimeUserInputEvent(event) && realtimeItemHasMissingAudioTranscript(event.Item) {
		input.Summary = realtimeMissingTranscriptText
	}
	if event.Type != schemas.RTEventInputAudioTransCompleted {
		if schemas.IsRealtimeToolOutputEvent(event) {
			input.Role = string(schemas.ChatMessageRoleTool)
			input.Summary = finalizedRealtimeToolOutputSummary(event)
			// Tool results originate from the client; provider events are acknowledgments.
			session.UpdateRealtimeTurnInput(input)
		} else if schemas.IsRealtimeUserInputEvent(event) {
			if event.Type == schemas.RTEventConversationItemDone {
				session.UpdateRealtimeTurnInput(input)
			} else if input.Summary == realtimeMissingTranscriptText {
				session.RecordRealtimeInput(itemID, input.Summary, raw)
			} else {
				session.RecordRealtimeEchoedInput(itemID, input.Summary, raw)
			}
		}
		return
	}
	if itemID == "" {
		// Providers with transcript-only, unkeyed inputs have no item lifecycle to match.
		session.RecordRealtimeInput("", input.Summary, raw)
		return
	}
	transcript := extractRealtimeExtraParamString(event, "transcript")
	input.TranscriptComplete = transcript != ""
	updated, closed := session.UpdateRealtimeTurnInput(input)
	if updated || closed || config == nil {
		return
	}
	for _, plugin := range config.GetLoadedLLMPlugins() {
		if sink, ok := plugin.(interface {
			EnqueueRealtimeTranscript(string, time.Time, string, string, string)
		}); ok {
			sink.EnqueueRealtimeTranscript(session.ID(), session.StartedAt(), itemID, transcript, raw)
		}
	}
}

func applyRealtimeRawStorageContext(ctx *schemas.BifrostContext, storeRaw bool) {
	if ctx == nil {
		return
	}
	// Realtime turn logging captures raw payloads only for log storage. There is
	// no client-facing raw send-back path for synthetic realtime turn responses.
	sendBackRawRequest := false
	sendBackRawResponse := false
	ctx.SetValue(schemas.BifrostContextKeyShouldStoreRawInLogs, storeRaw)
	ctx.SetValue(schemas.BifrostContextKeyCaptureRawRequest, storeRaw || sendBackRawRequest)
	ctx.SetValue(schemas.BifrostContextKeyCaptureRawResponse, storeRaw || sendBackRawResponse)
	ctx.SetValue(schemas.BifrostContextKeyDropRawRequestFromClient, storeRaw && !sendBackRawRequest)
	ctx.SetValue(schemas.BifrostContextKeyDropRawResponseFromClient, storeRaw && !sendBackRawResponse)
}

// applyRealtimeRawModeContext marks a session on an errors_only provider, so raw
// payloads stay off its successful turns. Turn contexts inherit the mark.
func applyRealtimeRawModeContext(ctx *schemas.BifrostContext, errorsOnly bool) {
	if ctx == nil {
		return
	}
	ctx.SetValue(schemas.BifrostContextKeyCaptureRawErrorsOnly, errorsOnly)
}

func shouldStoreRealtimeRawPayloads(ctx *schemas.BifrostContext) bool {
	if ctx == nil {
		return false
	}
	storeRaw, _ := ctx.Value(schemas.BifrostContextKeyShouldStoreRawInLogs).(bool)
	return storeRaw
}

func applyRealtimeTurnContextValues(ctx *schemas.BifrostContext, values map[any]any) {
	if ctx == nil || len(values) == 0 {
		return
	}
	for ctxKey, value := range values {
		switch ctxKey {
		case schemas.BifrostContextKeyRequestID,
			schemas.BifrostContextKeyParentRequestID,
			schemas.BifrostContextKeyRealtimeSessionID,
			schemas.BifrostContextKeyRealtimeProviderSessionID,
			schemas.BifrostContextKeyRealtimeSource,
			schemas.BifrostContextKeyRealtimeEventType,
			schemas.BifrostContextKeyStreamStartTime,
			schemas.BifrostContextKeyStreamEndIndicator:
			continue
		}
		if value != nil {
			ctx.SetValue(ctxKey, value)
		}
	}
}

func restoreRealtimeTurnTraceContext(ctx *schemas.BifrostContext, traceID string, values map[any]any) {
	if ctx == nil {
		return
	}
	if strings.TrimSpace(traceID) != "" {
		ctx.SetValue(schemas.BifrostContextKeyTraceID, strings.TrimSpace(traceID))
	}
	if tracer, ok := values[schemas.BifrostContextKeyTracer].(schemas.Tracer); ok && tracer != nil {
		ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
	}
}

func setRealtimeTurnStreamContext(ctx *schemas.BifrostContext, startedAt time.Time, isFinal bool) {
	if ctx == nil {
		return
	}
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	ctx.SetValue(schemas.BifrostContextKeyStreamStartTime, startedAt)
	if isFinal {
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	}
}

// sanitizeRealtimeSessionEventForProvider mutates outbound session events before provider
// serialization. It must not persist session state; rejected session.update events should
// not affect later turn logs.
func sanitizeRealtimeSessionEventForProvider(event *schemas.BifrostRealtimeEvent) {
	if event == nil || event.Session == nil {
		return
	}
	switch event.Type {
	case schemas.RTEventSessionUpdate,
		schemas.RTEventSessionCreated,
		schemas.RTEventSessionUpdated:
		if event.Session.ExtraParams != nil {
			openaiProvider.StripNestedModelPrefixes(event.Session.ExtraParams)
		}
	}
}

// updateRealtimeSessionFromEvent updates the session's tracked tool
// definitions and voice whenever a session.update, session.created, or
// session.updated event carries them.
func updateRealtimeSessionFromEvent(session *bfws.Session, event *schemas.BifrostRealtimeEvent) {
	if event == nil || event.Session == nil {
		return
	}
	switch event.Type {
	case schemas.RTEventSessionUpdate,
		schemas.RTEventSessionCreated,
		schemas.RTEventSessionUpdated:
		// Only update if the event explicitly carries tools (even an empty array
		// means "clear tools"). A nil/absent tools field means "not changed".
		if event.Session.Tools != nil {
			session.SetRealtimeSessionTools(event.Session.Tools)
		}
		if voice := event.Session.Voice.GetName(); voice != "" {
			session.SetRealtimeVoice(voice)
			session.SetRealtimeVoiceType(event.Session.Voice.GetType())
		} else if audioRaw, ok := event.Session.ExtraParams["audio"]; ok {
			// New API format nests voice under session.audio.output.voice
			// instead of the legacy top-level session.voice.
			if voice := openaiProvider.ExtractNestedVoice(audioRaw); voice != "" {
				session.SetRealtimeVoice(voice)
				session.SetRealtimeVoiceType(openaiProvider.ExtractNestedVoiceType(audioRaw))
			}
		}
	}
}

// realtimeResponseCreateParams contains response-level content that must be visible
// to turn pre-hooks before a response.create event reaches the provider.
type realtimeResponseCreateParams struct {
	Instructions *string                    `json:"instructions,omitempty"`
	Input        []schemas.ResponsesMessage `json:"input,omitempty"`
	Tools        *[]schemas.ResponsesTool   `json:"tools,omitempty"`
}

// realtimeResponseCreateParamsFromEvent extracts guardrail-relevant response.create fields.
func realtimeResponseCreateParamsFromEvent(event *schemas.BifrostRealtimeEvent) realtimeResponseCreateParams {
	if event == nil || event.Type != schemas.RTEventResponseCreate || event.ExtraParams == nil {
		return realtimeResponseCreateParams{}
	}
	responseRaw := event.ExtraParams["response"]
	if len(responseRaw) == 0 || string(responseRaw) == "null" {
		return realtimeResponseCreateParams{}
	}
	var params realtimeResponseCreateParams
	if json.Unmarshal(responseRaw, &params) != nil {
		return realtimeResponseCreateParams{}
	}
	return params
}

// buildRealtimeTurnPreRequest builds the normalized request inspected by turn pre-hooks.
func buildRealtimeTurnPreRequest(provider schemas.ModelProvider, model string, turnInputs []bfws.RealtimeTurnInput, sessionTools json.RawMessage, startEvent *schemas.BifrostRealtimeEvent) *schemas.BifrostRequest {
	responseParams := realtimeResponseCreateParamsFromEvent(startEvent)
	input := make([]schemas.ResponsesMessage, 0, len(turnInputs))
	for _, turnInput := range turnInputs {
		summary := strings.TrimSpace(turnInput.Summary)
		if summary == "" {
			continue
		}
		switch turnInput.Role {
		case string(schemas.ChatMessageRoleTool):
			itemType := schemas.ResponsesMessageTypeFunctionCallOutput
			output := &schemas.ResponsesToolMessageOutputStruct{
				ResponsesToolCallOutputStr: schemas.Ptr(summary),
			}
			input = append(input, schemas.ResponsesMessage{
				Type:                 &itemType,
				ResponsesToolMessage: &schemas.ResponsesToolMessage{Output: output},
			})
		case string(schemas.ChatMessageRoleUser):
			itemType := schemas.ResponsesMessageTypeMessage
			role := schemas.ResponsesInputMessageRoleUser
			input = append(input, schemas.ResponsesMessage{
				Type:    &itemType,
				Role:    &role,
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(summary)},
			})
		}
	}

	input = append(input, responseParams.Input...)

	params := &schemas.ResponsesParameters{Instructions: responseParams.Instructions}
	if responseParams.Tools != nil {
		params.Tools = *responseParams.Tools
	} else if len(sessionTools) > 0 {
		var tools []schemas.ResponsesTool
		if json.Unmarshal(sessionTools, &tools) == nil {
			params.Tools = tools
		}
	}
	if params.Instructions == nil && responseParams.Tools == nil && len(params.Tools) == 0 {
		params = nil
	}

	return &schemas.BifrostRequest{
		RequestType: schemas.RealtimeRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: provider,
			Model:    model,
			Input:    input,
			Params:   params,
		},
	}
}

func buildRealtimeTurnPostResponse(
	rtProvider schemas.RealtimeProvider,
	provider schemas.ModelProvider,
	model string,
	rawRequest string,
	rawResponse []byte,
	contentOverride string,
	latency int64,
	transcriptionSession bool,
	interimUsage *schemas.BifrostLLMUsage,
) *schemas.BifrostResponse {
	output := buildRealtimeTurnOutputMessages(rtProvider, rawResponse, contentOverride)
	resp := &schemas.BifrostResponsesResponse{
		Object: "response",
		Model:  model,
		Output: output,
		ExtraFields: schemas.BifrostResponseExtraFields{
			RequestType:            schemas.RealtimeRequest,
			Provider:               provider,
			OriginalModelRequested: model,
			Latency:                latency,
		},
	}
	if transcriptionSession {
		resp.ExtraFields.PricingRequestType = schemas.TranscriptionRequest
	}
	usage := extractRealtimeTurnUsage(rtProvider, rawResponse)
	if interimUsage != nil {
		// The generations before the one that ended the turn are billed with it.
		interimUsage.AddTokenCounts(usage)
		usage = interimUsage
	}
	if usage != nil {
		resp.Usage = buildRealtimeResponsesUsage(usage)
	}
	if strings.TrimSpace(rawRequest) != "" {
		resp.ExtraFields.RawRequest = rawRequest
	}
	if len(rawResponse) > 0 {
		resp.ExtraFields.RawResponse = string(rawResponse)
	}

	return &schemas.BifrostResponse{ResponsesResponse: resp}
}

func buildRealtimeTurnOutputMessages(rtProvider schemas.RealtimeProvider, rawResponse []byte, contentOverride string) []schemas.ResponsesMessage {
	outputs := make([]schemas.ResponsesMessage, 0)
	seenFunctionCalls := make(map[string]struct{})
	if outputMessage := extractRealtimeTurnOutputMessage(rtProvider, rawResponse, contentOverride); outputMessage != nil {
		outputs = append(outputs, buildRealtimeResponsesMessagesFromChat(outputMessage, contentOverride)...)
		for _, output := range outputs {
			if output.Type == nil || *output.Type != schemas.ResponsesMessageTypeFunctionCall {
				continue
			}
			seenFunctionCalls[realtimeResponsesFunctionCallKey(output)] = struct{}{}
		}
	}

	var parsed realtimeResponseDoneEnvelope
	if len(rawResponse) > 0 && schemas.Unmarshal(rawResponse, &parsed) == nil {
		for _, item := range parsed.Response.Output {
			switch item.Type {
			case "message":
				if realtimeOutputsContainMessage(outputs) {
					continue
				}
				content := strings.TrimSpace(contentOverride)
				if content == "" {
					content = extractRealtimeResponseDoneContentText(item.Content)
				}
				itemType := schemas.ResponsesMessageTypeMessage
				role := schemas.ResponsesInputMessageRoleAssistant
				msg := schemas.ResponsesMessage{
					Type:   &itemType,
					Role:   &role,
					Status: schemas.Ptr("completed"),
				}
				if strings.TrimSpace(item.ID) != "" {
					msg.ID = schemas.Ptr(strings.TrimSpace(item.ID))
				}
				if content != "" {
					msg.Content = &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(content)}
				}
				outputs = append(outputs, msg)
			case "function_call":
				itemType := schemas.ResponsesMessageTypeFunctionCall
				msg := schemas.ResponsesMessage{
					Type:   &itemType,
					Status: schemas.Ptr("completed"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						Name:      schemas.Ptr(strings.TrimSpace(item.Name)),
						Arguments: schemas.Ptr(item.Arguments),
					},
				}
				if strings.TrimSpace(item.ID) != "" {
					msg.ID = schemas.Ptr(strings.TrimSpace(item.ID))
				}
				if strings.TrimSpace(item.CallID) != "" {
					msg.CallID = schemas.Ptr(strings.TrimSpace(item.CallID))
				}
				key := realtimeResponsesFunctionCallKey(msg)
				if _, exists := seenFunctionCalls[key]; exists {
					continue
				}
				seenFunctionCalls[key] = struct{}{}
				outputs = append(outputs, msg)
			}
		}
	}

	if len(outputs) == 0 && strings.TrimSpace(contentOverride) != "" {
		itemType := schemas.ResponsesMessageTypeMessage
		role := schemas.ResponsesInputMessageRoleAssistant
		outputs = append(outputs, schemas.ResponsesMessage{
			Type:    &itemType,
			Role:    &role,
			Status:  schemas.Ptr("completed"),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(strings.TrimSpace(contentOverride))},
		})
	}

	return outputs
}

func realtimeOutputsContainMessage(outputs []schemas.ResponsesMessage) bool {
	for _, output := range outputs {
		if output.Type != nil && *output.Type == schemas.ResponsesMessageTypeMessage {
			return true
		}
	}
	return false
}

func realtimeResponsesFunctionCallKey(message schemas.ResponsesMessage) string {
	if message.CallID != nil && strings.TrimSpace(*message.CallID) != "" {
		return "call_id:" + strings.TrimSpace(*message.CallID)
	}
	if message.ID != nil && strings.TrimSpace(*message.ID) != "" {
		return "id:" + strings.TrimSpace(*message.ID)
	}

	var parts []string
	if message.ResponsesToolMessage != nil {
		if message.ResponsesToolMessage.Name != nil {
			parts = append(parts, strings.TrimSpace(*message.ResponsesToolMessage.Name))
		}
		if message.ResponsesToolMessage.Arguments != nil {
			parts = append(parts, strings.TrimSpace(*message.ResponsesToolMessage.Arguments))
		}
	}
	return strings.Join(parts, "\x00")
}

func buildRealtimeResponsesMessagesFromChat(message *schemas.ChatMessage, contentOverride string) []schemas.ResponsesMessage {
	if message == nil {
		return nil
	}

	outputs := make([]schemas.ResponsesMessage, 0, 1)
	content := strings.TrimSpace(contentOverride)
	if content == "" && message.Content != nil && message.Content.ContentStr != nil {
		content = strings.TrimSpace(*message.Content.ContentStr)
	}
	if content != "" {
		itemType := schemas.ResponsesMessageTypeMessage
		role := schemas.ResponsesInputMessageRoleAssistant
		outputs = append(outputs, schemas.ResponsesMessage{
			Type:    &itemType,
			Role:    &role,
			Status:  schemas.Ptr("completed"),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(content)},
		})
	}

	if message.ChatAssistantMessage == nil {
		return outputs
	}

	for _, toolCall := range message.ChatAssistantMessage.ToolCalls {
		itemType := schemas.ResponsesMessageTypeFunctionCall
		msg := schemas.ResponsesMessage{
			Type:   &itemType,
			Status: schemas.Ptr("completed"),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				Arguments: schemas.Ptr(toolCall.Function.Arguments),
			},
		}
		if toolCall.Function.Name != nil {
			msg.ResponsesToolMessage.Name = schemas.Ptr(strings.TrimSpace(*toolCall.Function.Name))
		}
		if toolCall.ID != nil {
			msg.CallID = schemas.Ptr(strings.TrimSpace(*toolCall.ID))
			msg.ID = schemas.Ptr(strings.TrimSpace(*toolCall.ID))
		}
		outputs = append(outputs, msg)
	}

	return outputs
}

func extractRealtimeResponseDoneContentText(content []realtimeResponseDoneContent) string {
	for _, block := range content {
		switch {
		case strings.TrimSpace(block.Text) != "":
			return strings.TrimSpace(block.Text)
		case strings.TrimSpace(block.Transcript) != "":
			return strings.TrimSpace(block.Transcript)
		case strings.TrimSpace(block.Refusal) != "":
			return strings.TrimSpace(block.Refusal)
		}
	}
	return ""
}

func buildRealtimeResponsesUsage(usage *schemas.BifrostLLMUsage) *schemas.ResponsesResponseUsage {
	if usage == nil {
		return nil
	}
	result := &schemas.ResponsesResponseUsage{
		InputTokens:  usage.PromptTokens,
		OutputTokens: usage.CompletionTokens,
		TotalTokens:  usage.TotalTokens,
		AudioSeconds: usage.AudioSeconds,
	}
	if usage.PromptTokensDetails != nil {
		result.InputTokensDetails = &schemas.ResponsesResponseInputTokens{
			TextTokens:        usage.PromptTokensDetails.TextTokens,
			AudioTokens:       usage.PromptTokensDetails.AudioTokens,
			ImageTokens:       usage.PromptTokensDetails.ImageTokens,
			CachedReadTokens:  usage.PromptTokensDetails.CachedReadTokens,
			CachedWriteTokens: usage.PromptTokensDetails.CachedWriteTokens,
		}
	}
	if usage.CompletionTokensDetails != nil {
		result.OutputTokensDetails = &schemas.ResponsesResponseOutputTokens{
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
	result.ToolUsage = usage.ToolUsage.DeepCopy()
	return result
}

func newRealtimeTurnErrorEventPayload(bifrostErr *schemas.BifrostError) []byte {
	if bifrostErr == nil {
		return []byte(`{"type":"error","error":{"type":"server_error","message":"internal server error"}}`)
	}

	errorType, errorCode, errorMessage, errorParam := mapRealtimeWireErrorFields(bifrostErr)
	payload := schemas.BifrostRealtimeEvent{
		Type: schemas.RTEventError,
		Error: &schemas.RealtimeError{
			Type:    errorType,
			Code:    errorCode,
			Message: errorMessage,
			Param:   errorParam,
		},
	}
	if data, err := schemas.Marshal(payload); err == nil {
		return data
	}
	return []byte(`{"type":"error","error":{"type":"server_error","message":"internal server error"}}`)
}

// isBudgetOrBillingError returns true if the lowercased value indicates a budget or billing exhaustion error.
// Quota/rate-limit patterns (quota_exceeded, quota exceeded, etc.) are already covered by bifrost.IsRateLimitErrorMessage.
func isBudgetOrBillingError(lower string) bool {
	return strings.Contains(lower, "budget_exceeded") ||
		strings.Contains(lower, "budget exceeded") ||
		strings.Contains(lower, "insufficient_quota") ||
		strings.Contains(lower, "hard limit reached") ||
		strings.Contains(lower, "billing hard limit")
}

func mapRealtimeWireErrorFields(bifrostErr *schemas.BifrostError) (string, string, string, string) {
	errorType := "server_error"
	errorCode := "server_error"
	errorMessage := "internal server error"
	errorParam := ""

	if bifrostErr == nil {
		return errorType, errorCode, errorMessage, errorParam
	}

	var values []string
	if bifrostErr.Type != nil {
		values = append(values, strings.TrimSpace(*bifrostErr.Type))
	}
	if bifrostErr.Error != nil {
		if bifrostErr.Error.Type != nil {
			values = append(values, strings.TrimSpace(*bifrostErr.Error.Type))
		}
		if bifrostErr.Error.Code != nil {
			values = append(values, strings.TrimSpace(*bifrostErr.Error.Code))
		}
		if strings.TrimSpace(bifrostErr.Error.Message) != "" {
			errorMessage = strings.TrimSpace(bifrostErr.Error.Message)
			values = append(values, errorMessage)
		}
		if bifrostErr.Error.Param != nil {
			errorParam = strings.TrimSpace(fmt.Sprint(bifrostErr.Error.Param))
		}
	}

	for _, value := range values {
		lower := strings.ToLower(value)
		switch {
		case lower == "":
			continue
		case strings.Contains(lower, "invalid_request_error"):
			return "invalid_request_error", "invalid_request_error", errorMessage, errorParam
		case strings.Contains(lower, "unsupported_operation"):
			// A provider configured not to serve the operation refuses the caller, not itself.
			return "invalid_request_error", "unsupported_operation", errorMessage, errorParam
		case isBudgetOrBillingError(lower):
			return "insufficient_quota", "insufficient_quota", errorMessage, errorParam
		case bifrost.IsRateLimitErrorMessage(lower):
			return "rate_limit_exceeded", "rate_limit_exceeded", errorMessage, errorParam
		}
	}

	return errorType, errorCode, errorMessage, errorParam
}

func startRealtimeTurnHooks(
	client *bifrost.Bifrost,
	baseCtx *schemas.BifrostContext,
	session *bfws.Session,
	rtProvider schemas.RealtimeProvider,
	provider schemas.ModelProvider,
	model string,
	key *schemas.Key,
	startEvent *schemas.BifrostRealtimeEvent,
) *schemas.BifrostError {
	if client == nil || session == nil {
		return &schemas.BifrostError{
			Type:       schemas.Ptr("server_error"),
			StatusCode: schemas.Ptr(500),
			Error: &schemas.ErrorField{
				Type:    schemas.Ptr("server_error"),
				Message: "realtime turn pipeline is unavailable",
			},
		}
	}
	if !session.TryBeginRealtimeTurnHooks() {
		return &schemas.BifrostError{
			Type:       schemas.Ptr("invalid_request_error"),
			StatusCode: schemas.Ptr(400),
			Error: &schemas.ErrorField{
				Type:    schemas.Ptr("invalid_request_error"),
				Message: "Conversation already has an active response in progress.",
			},
		}
	}
	committed := false
	defer func() {
		if !committed {
			session.AbortRealtimeTurnHooks()
		}
	}()

	startedAt := time.Now()
	startEventType := schemas.RealtimeEventType("")
	if startEvent != nil {
		startEventType = startEvent.Type
	}
	storeRaw := shouldStoreRealtimeRawPayloads(baseCtx)
	turnCtx := newRealtimeTurnContext(baseCtx, "", session.ID(), session.ProviderSessionID(), realtimeTurnSourceEI, startEventType, key)
	applyRealtimeRawStorageContext(turnCtx, storeRaw)
	if voice := session.RealtimeVoice(); voice != "" {
		turnCtx.SetValue(schemas.BifrostContextKeyRealtimeVoice, voice)
	}
	setRealtimeTurnStreamContext(turnCtx, startedAt, false)
	req := buildRealtimeTurnPreRequest(provider, model, session.PeekRealtimeTurnInputs(), session.RealtimeSessionTools(), startEvent)
	hooks, bifrostErr := client.RunRealtimeTurnPreHooks(turnCtx, req)
	if bifrostErr != nil {
		// RunRealtimeTurnPreHooks already executed post-hooks and flushed the trace
		// for this turn-start failure. Clear buffered turn state so transport-close
		// fallback finalization does not emit the same error a second time.
		session.ConsumeRealtimeTurnInputs()
		session.ConsumeRealtimeOutputText()
		session.ConsumeRealtimeInterimUsage()
		return bifrostErr
	}

	requestID, _ := turnCtx.Value(schemas.BifrostContextKeyRequestID).(string)
	traceID, _ := turnCtx.Value(schemas.BifrostContextKeyTraceID).(string)
	session.SetRealtimeTurnHooks(&bfws.RealtimeTurnPluginState{
		PostHookRunner: hooks.PostHookRunner,
		Cleanup:        hooks.Cleanup,
		RequestID:      requestID,
		StartedAt:      startedAt,
		PreHookValues:  turnCtx.GetUserValues(),
		TraceID:        traceID,
		RawStore:       storeRaw,
	})
	committed = true
	return nil
}

func finalizeRealtimeTurnHooks(
	client *bifrost.Bifrost,
	baseCtx *schemas.BifrostContext,
	session *bfws.Session,
	rtProvider schemas.RealtimeProvider,
	provider schemas.ModelProvider,
	model string,
	key *schemas.Key,
	rawResponse []byte,
	contentOverride string,
	terminalEventType schemas.RealtimeEventType,
	transcriptionSession bool,
) *schemas.BifrostError {
	if client == nil || session == nil {
		return nil
	}

	turnInputs := session.ConsumeRealtimeTurnInputs()
	rawRequest := combineRealtimeInputRaw(turnInputs)
	interimUsage := session.ConsumeRealtimeInterimUsage()

	if activeHooks := session.ConsumeRealtimeTurnHooks(); activeHooks != nil {
		defer func() {
			if activeHooks.Cleanup != nil {
				activeHooks.Cleanup()
			}
		}()
		postResponse := buildRealtimeTurnPostResponse(
			rtProvider,
			provider,
			model,
			rawRequest,
			rawResponse,
			contentOverride,
			time.Since(activeHooks.StartedAt).Milliseconds(),
			transcriptionSession,
			interimUsage,
		)
		if surface, _ := baseCtx.Value(schemas.BifrostContextKeyRealtimePricingSurface).(schemas.PricingSurface); surface == schemas.PricingSurfaceVoiceLive {
			applyVoiceLivePricing(postResponse, session.RealtimeVoiceType(), model)
		}
		postCtx := newRealtimeTurnContext(baseCtx, activeHooks.RequestID, session.ID(), session.ProviderSessionID(), realtimeTurnSourceLM, terminalEventType, key)
		applyRealtimeTurnContextValues(postCtx, activeHooks.PreHookValues)
		restoreRealtimeTurnTraceContext(postCtx, activeHooks.TraceID, activeHooks.PreHookValues)
		applyRealtimeRawStorageContext(postCtx, activeHooks.RawStore)
		setRealtimeTurnStreamContext(postCtx, activeHooks.StartedAt, true)
		_, bifrostErr := activeHooks.PostHookRunner(postCtx, postResponse, nil)
		completeRealtimeTurnTrace(postCtx)
		return bifrostErr
	}

	startedAt := time.Now()
	storeRaw := shouldStoreRealtimeRawPayloads(baseCtx)
	runPreHooks := func(skipLimits bool) (*schemas.BifrostContext, *bifrost.RealtimeTurnHooks, *schemas.BifrostError) {
		preCtx := newRealtimeTurnContext(baseCtx, "", session.ID(), session.ProviderSessionID(), realtimeTurnSourceEI, "", key)
		applyRealtimeRawStorageContext(preCtx, storeRaw)
		setRealtimeTurnStreamContext(preCtx, startedAt, false)
		if skipLimits {
			preCtx.SetValue(schemas.BifrostContextKeySkipBudgetAndRateLimits, true)
		}
		preReq := buildRealtimeTurnPreRequest(provider, model, turnInputs, session.RealtimeSessionTools(), nil)
		hooks, bifrostErr := client.RunRealtimeTurnPreHooks(preCtx, preReq)
		return preCtx, hooks, bifrostErr
	}
	preCtx, hooks, refusal := runPreHooks(false)
	if refusal != nil {
		// The provider already produced this response, so one over a budget or rate limit is still
		// charged: the turn runs again without the limit checks, and the refusal is what the caller
		// gets. Any other refusal, such as a plugin's own, cannot be passed by skipping limits.
		if refusal.ExtraFields.ErrorType != schemas.ErrorTypePolicyBudgetExceeded && refusal.ExtraFields.ErrorType != schemas.ErrorTypePolicyRateLimited {
			return refusal
		}
		var chargeErr *schemas.BifrostError
		if preCtx, hooks, chargeErr = runPreHooks(true); chargeErr != nil {
			return refusal
		}
	}
	preHookValues := preCtx.GetUserValues()
	if hooks.Cleanup != nil {
		defer hooks.Cleanup()
	}

	requestID, _ := preCtx.Value(schemas.BifrostContextKeyRequestID).(string)
	traceID, _ := preCtx.Value(schemas.BifrostContextKeyTraceID).(string)
	postResponse := buildRealtimeTurnPostResponse(
		rtProvider,
		provider,
		model,
		rawRequest,
		rawResponse,
		contentOverride,
		time.Since(startedAt).Milliseconds(),
		transcriptionSession,
		interimUsage,
	)
	if surface, _ := baseCtx.Value(schemas.BifrostContextKeyRealtimePricingSurface).(schemas.PricingSurface); surface == schemas.PricingSurfaceVoiceLive {
		applyVoiceLivePricing(postResponse, session.RealtimeVoiceType(), model)
	}
	postCtx := newRealtimeTurnContext(baseCtx, requestID, session.ID(), session.ProviderSessionID(), realtimeTurnSourceLM, terminalEventType, key)
	applyRealtimeTurnContextValues(postCtx, preHookValues)
	restoreRealtimeTurnTraceContext(postCtx, traceID, preHookValues)
	applyRealtimeRawStorageContext(postCtx, storeRaw)
	setRealtimeTurnStreamContext(postCtx, startedAt, true)
	_, bifrostErr := hooks.PostHookRunner(postCtx, postResponse, nil)
	completeRealtimeTurnTrace(postCtx)
	if refusal != nil {
		return refusal
	}
	return bifrostErr
}

func finalizeRealtimeTurnHooksWithError(
	client *bifrost.Bifrost,
	baseCtx *schemas.BifrostContext,
	session *bfws.Session,
	provider schemas.ModelProvider,
	model string,
	key *schemas.Key,
	eventType schemas.RealtimeEventType,
	rawResponse []byte,
	bifrostErr *schemas.BifrostError,
) *schemas.BifrostError {
	if session == nil || bifrostErr == nil {
		return nil
	}
	// A rejected cancel did not fail a response. In particular, response.create
	// may already have installed hooks while this earlier command's error arrives.
	if bifrostErr.Error != nil && bifrostErr.Error.Code != nil && *bifrostErr.Error.Code == "response_cancel_not_active" {
		return nil
	}

	turnInputs := session.ConsumeRealtimeTurnInputs()
	rawRequest := combineRealtimeInputRaw(turnInputs)
	session.ConsumeRealtimeOutputText()
	session.ConsumeRealtimeInterimUsage()

	if activeHooks := session.ConsumeRealtimeTurnHooks(); activeHooks != nil {
		defer func() {
			if activeHooks.Cleanup != nil {
				activeHooks.Cleanup()
			}
		}()
		postErr := buildRealtimeTurnPostError(
			provider,
			model,
			rawRequest,
			rawResponse,
			bifrostErr,
		)
		postCtx := newRealtimeTurnContext(baseCtx, activeHooks.RequestID, session.ID(), session.ProviderSessionID(), realtimeTurnSourceLM, eventType, key)
		applyRealtimeTurnContextValues(postCtx, activeHooks.PreHookValues)
		restoreRealtimeTurnTraceContext(postCtx, activeHooks.TraceID, activeHooks.PreHookValues)
		applyRealtimeRawStorageContext(postCtx, activeHooks.RawStore)
		setRealtimeTurnStreamContext(postCtx, activeHooks.StartedAt, true)
		_, hookErr := activeHooks.PostHookRunner(postCtx, nil, postErr)
		completeRealtimeTurnTrace(postCtx)
		// Propagating the supplied provider failure is not a new hook rejection.
		// A distinct error still preserves the post-hook policy contract.
		if hookErr == postErr {
			return nil
		}
		return hookErr
	}

	if len(turnInputs) == 0 {
		return nil
	}

	if client == nil {
		return nil
	}

	startedAt := time.Now()
	storeRaw := shouldStoreRealtimeRawPayloads(baseCtx)
	preCtx := newRealtimeTurnContext(baseCtx, "", session.ID(), session.ProviderSessionID(), realtimeTurnSourceEI, "", key)
	applyRealtimeRawStorageContext(preCtx, storeRaw)
	setRealtimeTurnStreamContext(preCtx, startedAt, false)
	preReq := buildRealtimeTurnPreRequest(provider, model, turnInputs, session.RealtimeSessionTools(), nil)
	hooks, hookPreErr := client.RunRealtimeTurnPreHooks(preCtx, preReq)
	if hookPreErr != nil {
		return hookPreErr
	}
	preHookValues := preCtx.GetUserValues()
	if hooks.Cleanup != nil {
		defer hooks.Cleanup()
	}

	requestID, _ := preCtx.Value(schemas.BifrostContextKeyRequestID).(string)
	traceID, _ := preCtx.Value(schemas.BifrostContextKeyTraceID).(string)
	postErr := buildRealtimeTurnPostError(
		provider,
		model,
		rawRequest,
		rawResponse,
		bifrostErr,
	)
	postCtx := newRealtimeTurnContext(baseCtx, requestID, session.ID(), session.ProviderSessionID(), realtimeTurnSourceLM, eventType, key)
	applyRealtimeTurnContextValues(postCtx, preHookValues)
	restoreRealtimeTurnTraceContext(postCtx, traceID, preHookValues)
	applyRealtimeRawStorageContext(postCtx, storeRaw)
	setRealtimeTurnStreamContext(postCtx, startedAt, true)
	_, hookErr := hooks.PostHookRunner(postCtx, nil, postErr)
	completeRealtimeTurnTrace(postCtx)
	if hookErr == postErr {
		return nil
	}
	return hookErr
}

func buildRealtimeTurnPostError(
	provider schemas.ModelProvider,
	model string,
	rawRequest string,
	rawResponse []byte,
	bifrostErr *schemas.BifrostError,
) *schemas.BifrostError {
	if bifrostErr == nil {
		return nil
	}

	copied := *bifrostErr
	copied.ExtraFields = bifrostErr.ExtraFields
	if bifrostErr.Error != nil {
		errorCopy := *bifrostErr.Error
		copied.Error = &errorCopy
	}
	copied.ExtraFields.RequestType = schemas.RealtimeRequest
	if copied.ExtraFields.Provider == "" {
		copied.ExtraFields.Provider = provider
	}
	if strings.TrimSpace(copied.ExtraFields.OriginalModelRequested) == "" {
		copied.ExtraFields.OriginalModelRequested = model
	}
	if strings.TrimSpace(rawRequest) != "" && copied.ExtraFields.RawRequest == nil {
		copied.ExtraFields.RawRequest = rawRequest
	}
	if len(rawResponse) > 0 && copied.ExtraFields.RawResponse == nil {
		copied.ExtraFields.RawResponse = json.RawMessage(append([]byte(nil), rawResponse...))
	}
	return &copied
}

func newBifrostErrorFromRealtimeError(
	provider schemas.ModelProvider,
	model string,
	rawResponse []byte,
	realtimeErr *schemas.RealtimeError,
) *schemas.BifrostError {
	if realtimeErr == nil {
		return nil
	}

	statusCode := 500
	values := []string{
		strings.TrimSpace(realtimeErr.Type),
		strings.TrimSpace(realtimeErr.Code),
		strings.TrimSpace(realtimeErr.Message),
	}
	for _, value := range values {
		lower := strings.ToLower(value)
		switch {
		case lower == "":
			continue
		case strings.Contains(lower, "invalid_request_error"):
			statusCode = 400
		case isBudgetOrBillingError(lower), bifrost.IsRateLimitErrorMessage(lower):
			statusCode = 429
		}
	}

	errType := strings.TrimSpace(realtimeErr.Type)
	if errType == "" {
		errType = "server_error"
	}
	errCode := strings.TrimSpace(realtimeErr.Code)
	if errCode == "" {
		errCode = errType
	}
	message := strings.TrimSpace(realtimeErr.Message)
	if message == "" {
		message = "realtime turn failed"
	}

	bifrostErr := &schemas.BifrostError{
		IsBifrostError: true,
		StatusCode:     schemas.Ptr(statusCode),
		Type:           schemas.Ptr(errType),
		Error: &schemas.ErrorField{
			Type:    schemas.Ptr(errType),
			Code:    schemas.Ptr(errCode),
			Message: message,
		},
		ExtraFields: schemas.BifrostErrorExtraFields{
			Provider:               provider,
			OriginalModelRequested: model,
			RequestType:            schemas.RealtimeRequest,
		},
	}
	if strings.TrimSpace(realtimeErr.Param) != "" {
		bifrostErr.Error.Param = realtimeErr.Param
	}
	if len(rawResponse) > 0 {
		bifrostErr.ExtraFields.RawResponse = json.RawMessage(append([]byte(nil), rawResponse...))
	}
	return bifrostErr
}

func completeRealtimeTurnTrace(ctx *schemas.BifrostContext) {
	if ctx == nil {
		return
	}
	traceID, _ := ctx.Value(schemas.BifrostContextKeyTraceID).(string)
	if strings.TrimSpace(traceID) == "" {
		return
	}
	tracer, _ := ctx.Value(schemas.BifrostContextKeyTracer).(schemas.Tracer)
	if tracer == nil {
		return
	}
	tracer.CompleteAndFlushTrace(strings.TrimSpace(traceID))
}

func finalizeRealtimeTurnHooksOnTransportError(
	client *bifrost.Bifrost,
	baseCtx *schemas.BifrostContext,
	session *bfws.Session,
	provider schemas.ModelProvider,
	model string,
	key *schemas.Key,
	status int,
	code string,
	message string,
) *schemas.BifrostError {
	return finalizeRealtimeTurnHooksWithError(
		client,
		baseCtx,
		session,
		provider,
		model,
		key,
		schemas.RTEventError,
		nil,
		newRealtimeWireBifrostError(status, code, message),
	)
}

// applyVoiceLivePricing marks an Azure Voice Live turn for the model's _voice_live rates and records
// which audio Azure Speech handled. A realtime model hears and speaks audio natively unless the voice
// is an Azure voice; any other model hears through Azure speech to text and speaks through Azure
// text to speech. Custom speech input is not detected and is priced as standard speech.
func applyVoiceLivePricing(resp *schemas.BifrostResponse, voiceType, model string) {
	if resp == nil || resp.ResponsesResponse == nil {
		return
	}
	r := resp.ResponsesResponse
	r.ExtraFields.PricingSurface = schemas.PricingSurfaceVoiceLive
	if r.Usage == nil {
		return
	}
	nativeAudio := strings.Contains(strings.ToLower(model), "realtime")
	if d := r.Usage.InputTokensDetails; d != nil && !nativeAudio {
		d.StandardSpeechAudioTokens = d.AudioTokens
	}
	if d := r.Usage.OutputTokensDetails; d != nil {
		switch {
		case voiceType == "azure-custom" || voiceType == "azure-personal":
			d.CustomSpeechAudioTokens = d.AudioTokens
		case voiceType == "azure-standard" || !nativeAudio:
			d.StandardSpeechAudioTokens = d.AudioTokens
		}
	}
}
