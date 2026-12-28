package cohere

import (
	"fmt"
	"time"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// applyCohereToolChoice sets the tool choice of a converted request and, when the
// caller's choice names tools, narrows the request to them. Cohere's tool_choice
// cannot name a tool, so leaving a tool out is the only way to keep the model from
// calling it. Nil names means no restriction; empty names means the caller allowed
// nothing Cohere can take. When names matches none of the function tools sent to
// Cohere, the choice becomes NONE and the tools stay. When the caller declared tools
// (declared counts them) but none is sent, REQUIRED is left unset, since Cohere takes
// it only beside tools. The narrowed list is a new slice.
func applyCohereToolChoice(req *CohereChatRequest, choice *CohereToolChoice, names map[string]struct{}, declared int) {
	req.ToolChoice = choice
	if declared > 0 && len(req.Tools) == 0 && choice != nil && *choice == ToolChoiceRequired {
		req.ToolChoice = nil
		return
	}
	if names == nil || len(req.Tools) == 0 || (choice != nil && *choice == ToolChoiceNone) {
		return
	}
	kept := make([]CohereChatRequestTool, 0, min(len(names), len(req.Tools)))
	for _, tool := range req.Tools {
		if _, ok := names[tool.Function.Name]; ok {
			kept = append(kept, tool)
		}
	}
	if len(kept) == 0 {
		none := ToolChoiceNone
		req.ToolChoice = &none
		return
	}
	req.Tools = kept
}

// convertChatToolChoiceToCohereToolChoice converts a chat tool choice to Cohere's.
// Cohere only accepts REQUIRED and NONE; leaving tool_choice unset lets the model
// decide, which is what "auto" means.
func convertChatToolChoiceToCohereToolChoice(toolChoice *schemas.ChatToolChoice) *CohereToolChoice {
	if isChatToolChoiceNone(toolChoice) {
		choice := ToolChoiceNone
		return &choice
	}
	if toolChoice.IsForced() {
		choice := ToolChoiceRequired
		return &choice
	}
	return nil
}

// isChatToolChoiceNone reports whether the choice is "none", as a bare string, a
// {"type":"none"} struct, or an allowed_tools struct with mode "none".
func isChatToolChoiceNone(toolChoice *schemas.ChatToolChoice) bool {
	if toolChoice.ChatToolChoiceStr != nil {
		return schemas.ChatToolChoiceType(*toolChoice.ChatToolChoiceStr) == schemas.ChatToolChoiceTypeNone
	}
	if s := toolChoice.ChatToolChoiceStruct; s != nil {
		switch s.Type {
		case schemas.ChatToolChoiceTypeNone:
			return true
		case schemas.ChatToolChoiceTypeAllowedTools:
			return s.AllowedTools != nil && schemas.ChatToolChoiceType(s.AllowedTools.Mode) == schemas.ChatToolChoiceTypeNone
		}
	}
	return false
}

// chatToolChoiceNames returns the function and custom tool names a chat tool choice
// limits the model to, or nil when it names none.
func chatToolChoiceNames(toolChoice *schemas.ChatToolChoice) map[string]struct{} {
	s := toolChoice.ChatToolChoiceStruct
	if s == nil {
		return nil
	}
	switch {
	case s.Type == schemas.ChatToolChoiceTypeFunction && s.Function != nil && s.Function.Name != "":
		return map[string]struct{}{s.Function.Name: {}}
	case s.Type == schemas.ChatToolChoiceTypeCustom && s.Custom != nil && s.Custom.Name != "":
		return map[string]struct{}{s.Custom.Name: {}}
	case s.Type == schemas.ChatToolChoiceTypeAllowedTools && s.AllowedTools != nil:
		names := make(map[string]struct{}, len(s.AllowedTools.Tools))
		for _, tool := range s.AllowedTools.Tools {
			if tool.Function.Name != "" {
				names[tool.Function.Name] = struct{}{}
			} else if tool.Custom != nil && tool.Custom.Name != "" {
				names[tool.Custom.Name] = struct{}{}
			}
		}
		if len(names) == 0 {
			return nil
		}
		return names
	}
	return nil
}

// ToCohereChatCompletionRequest converts a Bifrost request to Cohere v2 format
func ToCohereChatCompletionRequest(bifrostReq *schemas.BifrostChatRequest) (*CohereChatRequest, error) {
	if bifrostReq == nil || bifrostReq.Input == nil {
		return nil, fmt.Errorf("bifrost request is nil")
	}

	messages := bifrostReq.Input
	cohereReq := &CohereChatRequest{
		Model: bifrostReq.Model,
	}

	// Convert messages to Cohere v2 format
	var cohereMessages []CohereMessage

	for _, msg := range messages {
		role := string(msg.Role)
		// Cohere has no support for role "developer", so we treat it as "system"
		if msg.Role == schemas.ChatMessageRoleDeveloper {
			role = string(schemas.ChatMessageRoleSystem)
		}
		cohereMsg := CohereMessage{
			Role: role,
		}

		// Convert content
		content := msg.Content
		if msg.Role == schemas.ChatMessageRoleTool {
			content = schemas.FlattenToolResultMedia(content, nil)
		}
		if content != nil && content.ContentStr != nil {
			cohereMsg.Content = NewStringContent(*content.ContentStr)
		} else if content != nil && content.ContentBlocks != nil {
			var contentBlocks []CohereContentBlock
			for _, block := range content.ContentBlocks {
				if block.Text != nil {
					contentBlocks = append(contentBlocks, CohereContentBlock{
						Type: CohereContentBlockTypeText,
						Text: block.Text,
					})
				} else if block.ImageURLStruct != nil {
					contentBlocks = append(contentBlocks, CohereContentBlock{
						Type: CohereContentBlockTypeImage,
						ImageURL: &CohereImageURL{
							URL: block.ImageURLStruct.URL,
						},
					})
				}
			}
			if len(contentBlocks) > 0 {
				cohereMsg.Content = NewBlocksContent(contentBlocks)
			}
		}

		// Convert tool calls for assistant messages
		if msg.ChatAssistantMessage != nil && msg.ChatAssistantMessage.ToolCalls != nil {
			var toolCalls []CohereToolCall
			for _, toolCall := range msg.ChatAssistantMessage.ToolCalls {
				// Safely extract function name and arguments
				var functionName *string
				var functionArguments string

				if toolCall.Function.Name != nil {
					functionName = toolCall.Function.Name
				} else {
					// Use empty string if Name is nil
					functionName = schemas.Ptr("")
				}

				// Arguments is a string, not a pointer, so it's safe to access directly
				// Default to "{}" if empty to ensure the field is always present.
				if toolCall.Function.Arguments == "" {
					functionArguments = "{}"
				} else {
					functionArguments = toolCall.Function.Arguments
				}

				cohereToolCall := CohereToolCall{
					ID:   toolCall.ID,
					Type: "function",
					Function: &CohereFunction{
						Name:      functionName,
						Arguments: functionArguments,
					},
				}
				toolCalls = append(toolCalls, cohereToolCall)
			}
			cohereMsg.ToolCalls = toolCalls
		}

		// Convert tool messages
		if msg.ChatToolMessage != nil && msg.ChatToolMessage.ToolCallID != nil {
			cohereMsg.ToolCallID = msg.ChatToolMessage.ToolCallID
		}

		cohereMessages = append(cohereMessages, cohereMsg)
	}

	// If only a single system message is present, convert it to a user message (since openai allows it).
	if len(cohereMessages) == 1 && (cohereMessages[0].Role == string(schemas.ChatMessageRoleSystem)) {
		cohereMessages[0].Role = string(schemas.ChatMessageRoleUser)
	}

	cohereReq.Messages = cohereMessages

	// Convert parameters
	if bifrostReq.Params != nil {
		cohereReq.MaxTokens = bifrostReq.Params.MaxCompletionTokens
		cohereReq.Temperature = bifrostReq.Params.Temperature
		cohereReq.P = bifrostReq.Params.TopP
		cohereReq.StopSequences = bifrostReq.Params.Stop
		cohereReq.FrequencyPenalty = bifrostReq.Params.FrequencyPenalty
		cohereReq.PresencePenalty = bifrostReq.Params.PresencePenalty

		// Convert reasoning
		if bifrostReq.Params.Reasoning != nil {
			if bifrostReq.Params.Reasoning.MaxTokens != nil {
				thinking := &CohereThinking{
					Type: ThinkingTypeEnabled,
				}
				if *bifrostReq.Params.Reasoning.MaxTokens == -1 {
					// cohere does not support dynamic reasoning budget like gemini
					// setting it to minimum reasoning budget
					thinking.TokenBudget = schemas.Ptr(anthropic.MinimumReasoningMaxTokens)
				} else {
					thinking.TokenBudget = bifrostReq.Params.Reasoning.MaxTokens
				}
				cohereReq.Thinking = thinking
			} else if bifrostReq.Params.Reasoning.Effort != nil {
				if *bifrostReq.Params.Reasoning.Effort != "none" {
					maxCompletionTokens := providerUtils.GetMaxOutputTokensOrDefault(bifrostReq.Provider, bifrostReq.Model, DefaultCompletionMaxTokens)
					if bifrostReq.Params.MaxCompletionTokens != nil {
						maxCompletionTokens = *bifrostReq.Params.MaxCompletionTokens
					}
					budgetTokens, err := providerUtils.GetBudgetTokensFromReasoningEffort(*bifrostReq.Params.Reasoning.Effort, MinimumReasoningMaxTokens, maxCompletionTokens)
					if err != nil {
						return nil, err
					}
					cohereReq.Thinking = &CohereThinking{
						Type:        ThinkingTypeEnabled,
						TokenBudget: schemas.Ptr(budgetTokens), // Max tokens for reasoning
					}
				} else {
					cohereReq.Thinking = &CohereThinking{
						Type: ThinkingTypeDisabled,
					}
				}
			}
		}

		// Convert response format
		if bifrostReq.Params.ResponseFormat != nil {
			cohereReq.ResponseFormat = convertResponseFormatToCohere(bifrostReq.Params.ResponseFormat)
		}

		// Convert extra params
		if bifrostReq.Params.ExtraParams != nil {
			// Handle thinking parameter
			cohereReq.ExtraParams = bifrostReq.Params.ExtraParams
			if thinkingParam, ok := schemas.SafeExtractFromMap(bifrostReq.Params.ExtraParams, "thinking"); ok {
				if thinkingMap, ok := thinkingParam.(map[string]interface{}); ok {
					thinking := &CohereThinking{}
					if typeStr, ok := schemas.SafeExtractString(thinkingMap["type"]); ok {
						delete(thinkingMap, "type")
						thinking.Type = CohereThinkingType(typeStr)
					}
					if tokenBudget, ok := schemas.SafeExtractIntPointer(thinkingMap["token_budget"]); ok {
						delete(thinkingMap, "token_budget")
						thinking.TokenBudget = tokenBudget
					}
					cohereReq.Thinking = thinking
					cohereReq.ExtraParams["thinking"] = thinkingMap
				}
			}

			// Handle other Cohere-specific extra params
			if safetyMode, ok := schemas.SafeExtractStringPointer(bifrostReq.Params.ExtraParams["safety_mode"]); ok {
				delete(cohereReq.ExtraParams, "safety_mode")
				cohereReq.SafetyMode = safetyMode
			}

			if logProbs, ok := schemas.SafeExtractBoolPointer(bifrostReq.Params.ExtraParams["log_probs"]); ok {
				delete(cohereReq.ExtraParams, "log_probs")
				cohereReq.LogProbs = logProbs
			}

			if strictToolChoice, ok := schemas.SafeExtractBoolPointer(bifrostReq.Params.ExtraParams["strict_tool_choice"]); ok {
				delete(cohereReq.ExtraParams, "strict_tool_choice")
				cohereReq.StrictToolChoice = strictToolChoice
			}
		}

		// Convert tools to Cohere-specific format (without "strict" field)
		if bifrostReq.Params.Tools != nil {
			cohereTools := make([]CohereChatRequestTool, len(bifrostReq.Params.Tools))
			for i, tool := range bifrostReq.Params.Tools {
				cohereTools[i] = CohereChatRequestTool{
					Type: string(tool.Type),
				}
				if tool.Function != nil {
					cohereTools[i].Function = CohereChatRequestFunction{
						Name:        tool.Function.Name,
						Description: tool.Function.Description,
						Parameters:  tool.Function.Parameters, // Convert to map
						// Note: No "strict" field - Cohere doesn't support it
					}
				}
			}
			cohereReq.Tools = cohereTools
		}

		// Convert tool choice
		if toolChoice := bifrostReq.Params.ToolChoice; toolChoice != nil {
			applyCohereToolChoice(cohereReq, convertChatToolChoiceToCohereToolChoice(toolChoice), chatToolChoiceNames(toolChoice), len(bifrostReq.Params.Tools))
		}
	}

	return cohereReq, nil
}

// ToBifrostChatRequest converts a Cohere v2 chat request to Bifrost format
func (req *CohereChatRequest) ToBifrostChatRequest(ctx *schemas.BifrostContext) *schemas.BifrostChatRequest {
	if req == nil {
		return nil
	}

	provider, model := schemas.ParseModelString(req.Model, "")

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: provider,
		Model:    model,
		Params:   &schemas.ChatParameters{},
	}
	// Convert messages
	if req.Messages != nil {
		bifrostMessages := make([]schemas.ChatMessage, len(req.Messages))
		for i, message := range req.Messages {
			bifrostMessages[i] = *message.ToBifrostChatMessage()
		}
		bifrostReq.Input = bifrostMessages
	}
	// Convert parameters
	if req.MaxTokens != nil {
		bifrostReq.Params.MaxCompletionTokens = req.MaxTokens
	}
	if req.Temperature != nil {
		bifrostReq.Params.Temperature = req.Temperature
	}
	if req.P != nil {
		bifrostReq.Params.TopP = req.P
	}
	if req.StopSequences != nil {
		bifrostReq.Params.Stop = req.StopSequences
	}
	if req.FrequencyPenalty != nil {
		bifrostReq.Params.FrequencyPenalty = req.FrequencyPenalty
	}
	if req.PresencePenalty != nil {
		bifrostReq.Params.PresencePenalty = req.PresencePenalty
	}

	// Convert reasoning
	if req.Thinking != nil {
		if req.Thinking.Type == ThinkingTypeDisabled {
			bifrostReq.Params.Reasoning = &schemas.ChatReasoning{
				Effort: schemas.Ptr("none"),
			}
		} else {
			// Enabled is how "think, effort unspecified" is expressed. Effort was previously set
			// to "auto", which is not a value that field accepts ("none" | "minimal" | "low" |
			// "medium" | "high" | "xhigh"), so it reached providers verbatim and they rejected it:
			//   openai:  Invalid value: 'auto'. Supported values are: 'low', 'medium', 'high'...
			//   bedrock: unknown variant `auto`, expected one of `low`, `medium`, `high`...
			// Cohere states no effort, so none is invented here; the budget carries the intent and
			// the downstream model-aware mapping derives an effort where it needs one.
			bifrostReq.Params.Reasoning = &schemas.ChatReasoning{
				Enabled: schemas.Ptr(true),
			}
			if req.Thinking.TokenBudget != nil {
				bifrostReq.Params.Reasoning.MaxTokens = req.Thinking.TokenBudget
			}
		}
	}
	if req.ResponseFormat != nil {
		bifrostReq.Params.ResponseFormat = convertCohereResponseFormatToBifrost(req.ResponseFormat)
	}

	// Convert tools
	if req.Tools != nil {
		bifrostTools := make([]schemas.ChatTool, len(req.Tools))
		for i, tool := range req.Tools {
			bifrostTools[i] = schemas.ChatTool{
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:        tool.Function.Name,
					Description: tool.Function.Description,
					Parameters:  convertInterfaceToToolFunctionParameters(tool.Function.Parameters),
				},
			}
		}
		bifrostReq.Params.Tools = bifrostTools
	}

	// Convert tool choice
	if req.ToolChoice != nil {
		switch *req.ToolChoice {
		case ToolChoiceNone:
			bifrostReq.Params.ToolChoice = &schemas.ChatToolChoice{
				ChatToolChoiceStr: schemas.Ptr(string(schemas.ChatToolChoiceTypeNone)),
			}
		case ToolChoiceRequired:
			bifrostReq.Params.ToolChoice = &schemas.ChatToolChoice{
				ChatToolChoiceStr: schemas.Ptr(string(schemas.ChatToolChoiceTypeRequired)),
			}
		case ToolChoiceAuto:
			bifrostReq.Params.ToolChoice = &schemas.ChatToolChoice{
				ChatToolChoiceStr: schemas.Ptr(string(schemas.ChatToolChoiceTypeAny)),
			}
		}
	}

	// Convert extra params
	extraParams := make(map[string]interface{})
	if req.SafetyMode != nil {
		extraParams["safety_mode"] = *req.SafetyMode
	}
	if req.LogProbs != nil {
		extraParams["log_probs"] = *req.LogProbs
	}
	if req.StrictToolChoice != nil {
		extraParams["strict_tool_choice"] = *req.StrictToolChoice
	}
	if req.Thinking != nil {
		thinkingMap := map[string]interface{}{
			"type": string(req.Thinking.Type),
		}
		if req.Thinking.TokenBudget != nil {
			thinkingMap["token_budget"] = *req.Thinking.TokenBudget
		}
		extraParams["thinking"] = thinkingMap
	}
	if len(extraParams) > 0 {
		bifrostReq.Params.ExtraParams = extraParams
	}

	return bifrostReq
}

// ToBifrostChatResponse converts a Cohere v2 response to Bifrost format
func (response *CohereChatResponse) ToBifrostChatResponse(model string) *schemas.BifrostChatResponse {
	if response == nil {
		return nil
	}

	bifrostResponse := &schemas.BifrostChatResponse{
		ID:     response.ID,
		Model:  model,
		Object: "chat.completion",
		Choices: []schemas.BifrostResponseChoice{
			{
				Index:                       0,
				ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{},
			},
		},
		Created:     int(time.Now().Unix()),
		ExtraFields: schemas.BifrostResponseExtraFields{},
	}

	// Convert messages
	if response.Message != nil {
		bifrostMessage := response.Message.ToBifrostChatMessage()
		bifrostResponse.Choices[0].ChatNonStreamResponseChoice.Message = bifrostMessage
	}

	// Convert finish reason
	if response.FinishReason != nil {
		finishReason := ConvertCohereFinishReasonToBifrost(*response.FinishReason)
		bifrostResponse.Choices[0].FinishReason = schemas.Ptr(finishReason)
	}

	// Convert usage information
	if response.Usage != nil {
		usage := &schemas.BifrostLLMUsage{}

		if response.Usage.Tokens != nil {
			if response.Usage.Tokens.InputTokens != nil {
				usage.PromptTokens = *response.Usage.Tokens.InputTokens
			}
			if response.Usage.Tokens.OutputTokens != nil {
				usage.CompletionTokens = *response.Usage.Tokens.OutputTokens
			}
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		}
		if response.Usage.CachedTokens != nil {
			usage.PromptTokensDetails = &schemas.ChatPromptTokensDetails{
				CachedReadTokens: *response.Usage.CachedTokens,
			}
		}

		bifrostResponse.Usage = usage
	}

	return bifrostResponse
}

// ToCohereChatResponse converts a normalized Bifrost response to Cohere's v2
// response shape. This is used by the Cohere-compatible HTTP route when the raw
// provider response is unavailable or when a fallback was served by another
// provider.
func ToCohereChatResponse(bifrostResp *schemas.BifrostChatResponse) *CohereChatResponse {
	if bifrostResp == nil {
		return nil
	}

	finishReason := FinishReasonComplete
	cohereResp := &CohereChatResponse{
		ID:           bifrostResp.ID,
		FinishReason: &finishReason,
		Message: &CohereMessage{
			Role: string(schemas.ChatMessageRoleAssistant),
		},
	}

	if len(bifrostResp.Choices) > 0 {
		choice := bifrostResp.Choices[0]
		if choice.FinishReason != nil {
			converted := ConvertBifrostFinishReasonToCohere(*choice.FinishReason)
			cohereResp.FinishReason = &converted
		}
		if choice.ChatNonStreamResponseChoice != nil && choice.Message != nil {
			cohereResp.Message = toCohereResponseMessage(choice.Message)
		}
	}

	if bifrostResp.Usage != nil {
		inputTokens := bifrostResp.Usage.PromptTokens
		outputTokens := bifrostResp.Usage.CompletionTokens
		// billed_units is omitted: Bifrost keeps only processed token counts, which Cohere bills differently
		cohereResp.Usage = &CohereUsage{
			Tokens: &CohereTokenUsage{
				InputTokens:  &inputTokens,
				OutputTokens: &outputTokens,
			},
		}
		if bifrostResp.Usage.PromptTokensDetails != nil {
			cachedTokens := bifrostResp.Usage.PromptTokensDetails.CachedReadTokens
			cohereResp.Usage.CachedTokens = &cachedTokens
		}
	}

	return cohereResp
}

func toCohereResponseMessage(message *schemas.ChatMessage) *CohereMessage {
	cohereMessage := &CohereMessage{Role: string(schemas.ChatMessageRoleAssistant)}
	contentBlocks := make([]CohereContentBlock, 0)

	if message.ChatAssistantMessage != nil {
		reasoningAdded := false
		for _, detail := range message.ChatAssistantMessage.ReasoningDetails {
			if detail.Type == schemas.BifrostReasoningDetailsTypeText && detail.Text != nil {
				contentBlocks = append(contentBlocks, CohereContentBlock{
					Type:     CohereContentBlockTypeThinking,
					Thinking: detail.Text,
				})
				reasoningAdded = true
			}
		}
		if !reasoningAdded && message.ChatAssistantMessage.Reasoning != nil {
			contentBlocks = append(contentBlocks, CohereContentBlock{
				Type:     CohereContentBlockTypeThinking,
				Thinking: message.ChatAssistantMessage.Reasoning,
			})
		}
	}

	if message.Content != nil {
		if message.Content.ContentStr != nil {
			contentBlocks = append(contentBlocks, CohereContentBlock{
				Type: CohereContentBlockTypeText,
				Text: message.Content.ContentStr,
			})
		} else {
			for _, block := range message.Content.ContentBlocks {
				switch {
				case block.Text != nil:
					contentBlocks = append(contentBlocks, CohereContentBlock{
						Type: CohereContentBlockTypeText,
						Text: block.Text,
					})
				case block.Refusal != nil:
					contentBlocks = append(contentBlocks, CohereContentBlock{
						Type: CohereContentBlockTypeText,
						Text: block.Refusal,
					})
				}
			}
		}
	}
	if len(contentBlocks) == 0 && message.ChatAssistantMessage != nil && message.ChatAssistantMessage.Refusal != nil {
		contentBlocks = append(contentBlocks, CohereContentBlock{
			Type: CohereContentBlockTypeText,
			Text: message.ChatAssistantMessage.Refusal,
		})
	}
	if len(contentBlocks) > 0 {
		cohereMessage.Content = NewBlocksContent(contentBlocks)
	}

	if message.ChatAssistantMessage != nil {
		for _, toolCall := range message.ChatAssistantMessage.ToolCalls {
			toolCallID := toolCall.ID
			if toolCallID == nil {
				toolCallID = schemas.Ptr("")
			}
			cohereMessage.ToolCalls = append(cohereMessage.ToolCalls, CohereToolCall{
				ID:   toolCallID,
				Type: string(schemas.ChatToolTypeFunction),
				Function: &CohereFunction{
					Name:      toolCall.Function.Name,
					Arguments: toolCall.Function.Arguments,
				},
			})
		}
	}

	return cohereMessage
}

func (chunk *CohereStreamEvent) ToBifrostChatCompletionStream() (*schemas.BifrostChatResponse, *schemas.BifrostError, bool) {
	switch chunk.Type {
	case StreamEventMessageStart:
		if chunk.Delta != nil && chunk.Delta.Message != nil && chunk.Delta.Message.Role != nil {
			// Create streaming response for this delta
			streamResponse := &schemas.BifrostChatResponse{
				Object: "chat.completion.chunk",
				Choices: []schemas.BifrostResponseChoice{
					{
						Index: 0,
						ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
							Delta: &schemas.ChatStreamResponseChoiceDelta{
								Role: chunk.Delta.Message.Role,
							},
						},
					},
				},
			}

			return streamResponse, nil, false
		}

	case StreamEventContentDelta:
		if chunk.Delta != nil &&
			chunk.Delta.Message != nil &&
			chunk.Delta.Message.Content != nil &&
			chunk.Delta.Message.Content.CohereStreamContentObject != nil {
			if chunk.Delta.Message.Content.CohereStreamContentObject.Text != nil {
				// Try to cast content to CohereStreamContent
				streamResponse := &schemas.BifrostChatResponse{
					Object: "chat.completion.chunk",
					Choices: []schemas.BifrostResponseChoice{
						{
							Index: 0,
							ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
								Delta: &schemas.ChatStreamResponseChoiceDelta{
									Content: chunk.Delta.Message.Content.CohereStreamContentObject.Text,
								},
							},
						},
					},
				}

				return streamResponse, nil, false
			} else if chunk.Delta.Message.Content.CohereStreamContentObject.Thinking != nil {
				thinkingText := *chunk.Delta.Message.Content.CohereStreamContentObject.Thinking
				streamResponse := &schemas.BifrostChatResponse{
					Object: "chat.completion.chunk",
					Choices: []schemas.BifrostResponseChoice{
						{
							Index: 0,
							ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
								Delta: &schemas.ChatStreamResponseChoiceDelta{
									Reasoning: schemas.Ptr(thinkingText),
									ReasoningDetails: []schemas.ChatReasoningDetails{
										{
											Index: 0,
											Type:  schemas.BifrostReasoningDetailsTypeText,
											Text:  schemas.Ptr(thinkingText),
										},
									},
								},
							},
						},
					},
				}

				return streamResponse, nil, false
			}
		}

	case StreamEventToolPlanDelta:
		if chunk.Delta != nil && chunk.Delta.Message != nil && chunk.Delta.Message.ToolPlan != nil {
			streamResponse := &schemas.BifrostChatResponse{
				Object: "chat.completion.chunk",
				Choices: []schemas.BifrostResponseChoice{
					{
						Index: 0,
						ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
							Delta: &schemas.ChatStreamResponseChoiceDelta{
								Reasoning: chunk.Delta.Message.ToolPlan,
							},
						},
					},
				},
			}

			return streamResponse, nil, false
		}

	case StreamEventContentStart:
		// Content start event - just continue, actual content comes in content-delta
		return nil, nil, false

	case StreamEventToolCallStart, StreamEventToolCallDelta:
		if chunk.Delta != nil && chunk.Delta.Message != nil && chunk.Delta.Message.ToolCalls != nil && chunk.Delta.Message.ToolCalls.CohereToolCallObject != nil {
			// Handle single tool call object (tool-call-start/delta events)
			cohereToolCall := chunk.Delta.Message.ToolCalls.CohereToolCallObject
			toolCall := schemas.ChatAssistantMessageToolCall{}

			if chunk.Index != nil {
				toolCall.Index = uint16(*chunk.Index)
			}

			if cohereToolCall.ID != nil {
				toolCall.ID = cohereToolCall.ID
			}

			if cohereToolCall.Function != nil {
				if cohereToolCall.Function.Name != nil {
					toolCall.Function.Name = cohereToolCall.Function.Name
				}
				toolCall.Function.Arguments = cohereToolCall.Function.Arguments
			}

			streamResponse := &schemas.BifrostChatResponse{
				Object: "chat.completion.chunk",
				Choices: []schemas.BifrostResponseChoice{
					{
						Index: 0,
						ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
							Delta: &schemas.ChatStreamResponseChoiceDelta{
								ToolCalls: []schemas.ChatAssistantMessageToolCall{toolCall},
							},
						},
					},
				},
			}

			return streamResponse, nil, false
		}

	case StreamEventToolCallEnd:
		return nil, nil, false

	case StreamEventContentEnd:
		return nil, nil, false

	case StreamEventMessageEnd:
		if chunk.Delta != nil {
			var finishReason string
			usage := &schemas.BifrostLLMUsage{}
			// Set finish reason
			if chunk.Delta.FinishReason != nil {
				finishReason = ConvertCohereFinishReasonToBifrost(*chunk.Delta.FinishReason)
			}

			// Set usage information
			if chunk.Delta.Usage != nil {
				if chunk.Delta.Usage.Tokens != nil {
					if chunk.Delta.Usage.Tokens.InputTokens != nil {
						usage.PromptTokens = *chunk.Delta.Usage.Tokens.InputTokens
					}
					if chunk.Delta.Usage.Tokens.OutputTokens != nil {
						usage.CompletionTokens = *chunk.Delta.Usage.Tokens.OutputTokens
					}
					usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
				}
				if chunk.Delta.Usage.CachedTokens != nil {
					usage.PromptTokensDetails = &schemas.ChatPromptTokensDetails{
						CachedReadTokens: *chunk.Delta.Usage.CachedTokens,
					}
				}
			}

			streamResponse := &schemas.BifrostChatResponse{
				Object: "chat.completion.chunk",
				Choices: []schemas.BifrostResponseChoice{
					{
						Index:        0,
						FinishReason: &finishReason,
						ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
							Delta: &schemas.ChatStreamResponseChoiceDelta{},
						},
					},
				},
				Usage: usage,
			}

			return streamResponse, nil, true
		}
		return nil, nil, false
	}

	return nil, nil, false
}

func (cm *CohereMessage) ToBifrostChatMessage() *schemas.ChatMessage {
	if cm == nil {
		return nil
	}

	var content *string
	var contentBlocks []schemas.ChatContentBlock
	var toolCalls []schemas.ChatAssistantMessageToolCall
	var reasoningDetails []schemas.ChatReasoningDetails
	var reasoningText string

	// Convert message content
	if cm.Content != nil {
		if cm.Content.IsString() ||
			(cm.Content.IsBlocks() &&
				len(cm.Content.GetBlocks()) == 1 &&
				cm.Content.GetBlocks()[0].Type == CohereContentBlockTypeText) {
			if cm.Content.IsString() {
				content = cm.Content.GetString()
			} else {
				content = cm.Content.GetBlocks()[0].Text
			}
		} else if cm.Content.IsBlocks() {
			for _, block := range cm.Content.GetBlocks() {
				if block.Type == CohereContentBlockTypeText && block.Text != nil {
					contentBlocks = append(contentBlocks, schemas.ChatContentBlock{
						Type: schemas.ChatContentBlockTypeText,
						Text: block.Text,
					})
				} else if block.Type == CohereContentBlockTypeImage && block.ImageURL != nil {
					contentBlocks = append(contentBlocks, schemas.ChatContentBlock{
						Type: schemas.ChatContentBlockTypeImage,
						ImageURLStruct: &schemas.ChatInputImage{
							URL: block.ImageURL.URL,
						},
					})
				} else if block.Type == CohereContentBlockTypeThinking && block.Thinking != nil {
					reasoningDetails = append(reasoningDetails, schemas.ChatReasoningDetails{
						Index: len(reasoningDetails),
						Type:  schemas.BifrostReasoningDetailsTypeText,
						Text:  block.Thinking,
					})
					if len(reasoningText) > 0 {
						reasoningText += "\n"
					}
					reasoningText += *block.Thinking
				}
			}
		}
	}

	if len(contentBlocks) == 1 && contentBlocks[0].Type == schemas.ChatContentBlockTypeText {
		content = contentBlocks[0].Text
		contentBlocks = nil
	}

	// Create the message content
	messageContent := &schemas.ChatMessageContent{
		ContentStr:    content,
		ContentBlocks: contentBlocks,
	}

	// Convert tool calls
	if cm.ToolCalls != nil {
		for _, toolCall := range cm.ToolCalls {
			// Check if Function is nil to avoid nil pointer dereference
			if toolCall.Function == nil {
				// Skip this tool call if Function is nil
				continue
			}

			// Safely extract function name and arguments
			var functionName *string
			var functionArguments string

			if toolCall.Function.Name != nil {
				functionName = toolCall.Function.Name
			} else {
				// Use empty string if Name is nil
				functionName = schemas.Ptr("")
			}

			// Arguments is a string, not a pointer, so it's safe to access directly
			functionArguments = toolCall.Function.Arguments

			bifrostToolCall := schemas.ChatAssistantMessageToolCall{
				Index: uint16(len(toolCalls)),
				ID:    toolCall.ID,
				Function: schemas.ChatAssistantMessageToolCallFunction{
					Name:      functionName,
					Arguments: functionArguments,
				},
			}
			toolCalls = append(toolCalls, bifrostToolCall)
		}
	}

	// Create assistant message if we have tool calls
	var assistantMessage *schemas.ChatAssistantMessage
	if len(toolCalls) > 0 {
		assistantMessage = &schemas.ChatAssistantMessage{
			ToolCalls: toolCalls,
		}
	}

	if len(reasoningDetails) > 0 {
		if assistantMessage == nil {
			assistantMessage = &schemas.ChatAssistantMessage{}
		}
		assistantMessage.ReasoningDetails = reasoningDetails
		assistantMessage.Reasoning = schemas.Ptr(reasoningText)
	}

	bifrostMessage := &schemas.ChatMessage{
		Role:                 schemas.ChatMessageRole(cm.Role),
		Content:              messageContent,
		ChatAssistantMessage: assistantMessage,
	}

	if cm.Role == "tool" {
		bifrostMessage.ChatToolMessage = &schemas.ChatToolMessage{
			ToolCallID: cm.ToolCallID,
		}
	}
	return bifrostMessage
}
