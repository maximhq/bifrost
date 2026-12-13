package databricks

import (
	"encoding/base64"
	"slices"
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
)

const (
	// skipThoughtSignatureValidator is Google's placeholder signature for a Gemini function call no Gemini model signed.
	skipThoughtSignatureValidator = "skip_thought_signature_validator"
	// signatureDetailIDPrefix prefixes the tool call id on the reasoning_details entry holding its signature, as the Gemini provider does.
	signatureDetailIDPrefix = "tool_call_"
)

// liftThoughtSignatures moves each tool call's thoughtSignature into the two carriers the Gemini provider uses: the ID as
// "<id>_ts_<base64url signature>", and a reasoning.encrypted reasoning_details entry with id "tool_call_<id>".
func liftThoughtSignatures(response *schemas.BifrostChatResponse) {
	for i := range response.Choices {
		choice := &response.Choices[i]
		if choice.ChatNonStreamResponseChoice != nil && choice.Message != nil && choice.Message.ChatAssistantMessage != nil {
			message := choice.Message.ChatAssistantMessage
			message.ReasoningDetails = liftToolCallSignatures(message.ToolCalls, message.ReasoningDetails, false)
		}
		if choice.ChatStreamResponseChoice != nil && choice.Delta != nil {
			choice.Delta.ReasoningDetails = liftToolCallSignatures(choice.Delta.ToolCalls, choice.Delta.ReasoningDetails, true)
		}
	}
}

// liftToolCallSignatures returns details with an entry appended for each signed tool call. A streamed entry takes index
// 1 + the tool call's index: index 0 is the reasoning-text entry, and stream accumulators merge entries by index.
func liftToolCallSignatures(toolCalls []schemas.ChatAssistantMessageToolCall, details []schemas.ChatReasoningDetails, streamed bool) []schemas.ChatReasoningDetails {
	for i := range toolCalls {
		toolCall := &toolCalls[i]
		if toolCall.ThoughtSignature == nil {
			continue
		}
		signature := *toolCall.ThoughtSignature
		toolCall.ThoughtSignature = nil
		if toolCall.ID == nil {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(signature)
		if err != nil || len(raw) == 0 {
			continue
		}
		index := len(details)
		if streamed {
			index = 1 + int(toolCall.Index)
		}
		details = append(details, schemas.ChatReasoningDetails{
			ID:        new(signatureDetailIDPrefix + *toolCall.ID),
			Index:     index,
			Type:      schemas.BifrostReasoningDetailsTypeEncrypted,
			Signature: new(signature),
		})
		// An id holding the separator, or ending in "_ts", would split in the wrong place, so only reasoning_details carries it.
		if !strings.Contains(*toolCall.ID, providerUtils.ThoughtSignatureSeparator) &&
			!strings.HasSuffix(*toolCall.ID, providerUtils.ThoughtSignatureSeparator[:len(providerUtils.ThoughtSignatureSeparator)-1]) {
			toolCall.ID = new(*toolCall.ID + providerUtils.ThoughtSignatureSeparator + base64.RawURLEncoding.EncodeToString(raw))
		}
	}
	return details
}

// withThoughtSignatures returns a copy of request in Databricks' wire shape: a Gemini tool call's
// signature moves from the reasoning_details entry recorded for its exact ID, or else from its "_ts_"
// ID, into thoughtSignature; the unsigned first call of a current-turn Gemini 3 step gets Google's
// placeholder; and no other tool call carries thoughtSignature. An ID is split only when it is not
// the function name and the part after "_ts_" decodes as a signature.
func withThoughtSignatures(ctx *schemas.BifrostContext, request *schemas.BifrostChatRequest) *schemas.BifrostChatRequest {
	if request == nil || !slices.ContainsFunc(request.Input, hasToolCalls) {
		return request
	}
	gemini := schemas.IsGeminiModelFamily(ctx, request.Model)
	if !gemini && !slices.ContainsFunc(request.Input, carriesThoughtSignature) {
		return request
	}
	// Gemini 3 rejects an unsigned function call only after the last user message.
	placeholderFrom := len(request.Input)
	if gemini && schemas.IsGemini3PlusModel(schemas.ResolveCanonicalModel(ctx, request.Model)) {
		placeholderFrom = 0
		for i := len(request.Input) - 1; i >= 0; i-- {
			if request.Input[i].Role == schemas.ChatMessageRoleUser {
				placeholderFrom = i + 1
				break
			}
		}
	}

	messages := slices.Clone(request.Input)
	// splitIDs maps each signed tool call id that was split to its bare id, so its tool result follows it.
	var splitIDs map[string]string
	for i := range messages {
		message := &messages[i]
		if message.ChatToolMessage != nil && message.ChatToolMessage.ToolCallID != nil {
			if base, ok := splitIDs[*message.ChatToolMessage.ToolCallID]; ok {
				toolMessage := *message.ChatToolMessage
				toolMessage.ToolCallID = new(base)
				message.ChatToolMessage = &toolMessage
			}
		}
		if message.ChatAssistantMessage == nil || len(message.ChatAssistantMessage.ToolCalls) == 0 {
			continue
		}
		assistant := *message.ChatAssistantMessage
		assistant.ToolCalls = slices.Clone(assistant.ToolCalls)
		for j := range assistant.ToolCalls {
			toolCall := &assistant.ToolCalls[j]
			toolCall.ThoughtSignature = nil
			if !gemini || toolCall.ID == nil {
				continue
			}
			// A reasoning_details entry recorded for this exact id signs it without touching the id.
			for _, detail := range assistant.ReasoningDetails {
				if detail.Type == schemas.BifrostReasoningDetailsTypeEncrypted && detail.ID != nil && detail.Signature != nil && *detail.Signature != "" {
					if id, ok := strings.CutPrefix(*detail.ID, signatureDetailIDPrefix); ok && id == *toolCall.ID {
						toolCall.ThoughtSignature = new(*detail.Signature)
						break
					}
				}
			}
			if toolCall.ThoughtSignature != nil {
				continue
			}
			base, encoded, found := strings.Cut(*toolCall.ID, providerUtils.ThoughtSignatureSeparator)
			// An id that is the function name is unsigned, even when the name holds the separator.
			if !found || (toolCall.Function.Name != nil && *toolCall.ID == *toolCall.Function.Name) {
				continue
			}
			// A suffix that is not a signature leaves the id as it is.
			raw, err := base64.RawURLEncoding.DecodeString(encoded)
			if err != nil || len(raw) == 0 {
				continue
			}
			if splitIDs == nil {
				splitIDs = make(map[string]string)
			}
			splitIDs[*toolCall.ID] = base
			toolCall.ID = new(base)
			signature := base64.StdEncoding.EncodeToString(raw)
			// The placeholder travels as its literal text, never base64-encoded.
			if string(raw) == skipThoughtSignatureValidator {
				signature = skipThoughtSignatureValidator
			}
			toolCall.ThoughtSignature = new(signature)
		}
		// Gemini 3 checks the first call of each step, so the placeholder goes there whenever that call is unsigned.
		if i >= placeholderFrom && assistant.ToolCalls[0].ThoughtSignature == nil {
			assistant.ToolCalls[0].ThoughtSignature = new(skipThoughtSignatureValidator)
		}
		message.ChatAssistantMessage = &assistant
	}
	requestCopy := *request
	requestCopy.Input = messages
	return &requestCopy
}

func hasToolCalls(message schemas.ChatMessage) bool {
	return message.ChatAssistantMessage != nil && len(message.ChatAssistantMessage.ToolCalls) > 0
}

func carriesThoughtSignature(message schemas.ChatMessage) bool {
	return message.ChatAssistantMessage != nil && slices.ContainsFunc(message.ChatAssistantMessage.ToolCalls, func(toolCall schemas.ChatAssistantMessageToolCall) bool {
		return toolCall.ThoughtSignature != nil
	})
}
