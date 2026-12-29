package bedrock

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// ToBedrockChatCompletionRequest converts a Bifrost request to Bedrock Converse API format
func ToBedrockChatCompletionRequest(ctx *schemas.BifrostContext, bifrostReq *schemas.BifrostChatRequest) (*BedrockConverseRequest, error) {
	if bifrostReq == nil {
		return nil, fmt.Errorf("bifrost request is nil")
	}

	if bifrostReq.Input == nil {
		return nil, fmt.Errorf("only chat completion requests are supported for Bedrock Converse API")
	}

	bedrockReq := &BedrockConverseRequest{
		ModelID: bifrostReq.Model,
	}

	// capModel is the canonical model used for capability gating (resolves aliases).
	capModel := schemas.ResolveCanonicalModel(ctx, bifrostReq.Model)
	caps := schemas.ResolveModelCaps(bifrostReq.Provider, capModel)

	input := providerUtils.ChatBreakpointsAsCacheControl(bifrostReq.Input, bifrostReq.Params, BedrockMaxCachePoints)
	if schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) &&
		!caps.SupportsAssistantPrefill(ctx.Value(schemas.BifrostContextKeySupportsAssistantPrefill) != false) {
		trimmed := len(input)
		for trimmed > 0 && input[trimmed-1].Role == schemas.ChatMessageRoleAssistant {
			trimmed--
		}
		input = input[:trimmed]
	}

	// Convert messages and system messages
	messages, systemMessages, err := convertMessages(ctx, capModel, input)
	if err != nil {
		return nil, fmt.Errorf("failed to convert messages: %w", err)
	}
	bedrockReq.Messages = messages
	if len(systemMessages) > 0 {
		bedrockReq.System = systemMessages
	}

	// Trim trailing whitespace from the last assistant message text blocks
	// (only for Anthropic models which use text-based prefill)
	lastMsgIndex := len(bedrockReq.Messages) - 1
	if schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) && lastMsgIndex >= 0 && bedrockReq.Messages[lastMsgIndex].Role == BedrockMessageRoleAssistant {
		blocks := bedrockReq.Messages[lastMsgIndex].Content
		for j := len(blocks) - 1; j >= 0; j-- {
			if blocks[j].Text != nil {
				bedrockReq.Messages[lastMsgIndex].Content[j].Text = schemas.Ptr(strings.TrimRight(*blocks[j].Text, " \n\r\t"))
				break
			}
		}
	}

	// Convert parameters and configurations
	if err := convertChatParameters(ctx, bifrostReq, bedrockReq, caps); err != nil {
		return nil, fmt.Errorf("failed to convert chat parameters: %w", err)
	}

	// Ensure tool config is present when needed
	hadConfig := bedrockReq.ToolConfig != nil
	ensureChatToolConfigForConversation(ctx, bifrostReq, bedrockReq)
	applyConverseToolControls(ctx, bedrockReq, !hadConfig, bifrostReq.Params, nil)

	if !caps.SupportsConverseToolResultImages(schemas.BedrockModelSupportsToolResultImages(capModel)) {
		hoistToolResultImages(bedrockReq)
	}

	if bifrostReq.Params != nil {
		// The typed field is what Go SDK callers set; ExtraParams carries the same marker from
		// HTTP ingress. The typed field wins when both are present.
		cc := bifrostReq.Params.CacheControl
		if cc == nil || cc.Type != schemas.CacheControlTypeEphemeral {
			cc = bedrockTopLevelCacheControl(bifrostReq.Params.ExtraParams)
		}
		if err := applyBedrockAutomaticCachePoint(bedrockReq, cc); err != nil {
			return nil, err
		}
	}

	if !caps.SupportsCachePoint(schemas.BedrockModelSupportsCachePoints(capModel)) {
		stripCachePointsFromBedrockRequest(bedrockReq)
	} else {
		if !caps.SupportsExtendedCacheTTL(schemas.BedrockModelSupportsExtendedCacheTTL(capModel)) {
			downgradeExtendedCacheTTLInBedrockRequest(bedrockReq)
		}
		if schemas.IsNovaModelFamily(ctx, bifrostReq.Model) {
			stripNonTextCachePoints(bedrockReq)
		}
		// See the same call in ToBedrockResponsesRequest: exceeding the cap is a hard rejection,
		// so trim the earliest markers rather than let the request fail.
		clampBedrockCachePoints(bedrockReq)
	}
	if bifrostReq.Params != nil && bifrostReq.Params.Reasoning != nil {
		applyBedrockThinkingBlockBinding(bedrockReq.AdditionalModelRequestFields, bifrostReq.Params.Reasoning.BlockBinding)
	}
	applyBedrockDropBlockRetry(ctx, bedrockReq, bifrostReq.Model)

	return bedrockReq, nil
}

// ToBifrostChatResponse converts a Bedrock Converse API response to Bifrost format
func (response *BedrockConverseResponse) ToBifrostChatResponse(ctx context.Context, model string) (*schemas.BifrostChatResponse, error) {
	if response == nil {
		return nil, fmt.Errorf("bedrock response is nil")
	}

	// Convert content blocks and tool calls
	var contentStr *string
	var contentBlocks []schemas.ChatContentBlock
	var toolCalls []schemas.ChatAssistantMessageToolCall
	var reasoningDetails []schemas.ChatReasoningDetails
	var reasoningText string
	var usedStructuredOutputTool bool

	if response.Output != nil && response.Output.Message != nil {
		for _, contentBlock := range response.Output.Message.Content {
			// Handle text content
			if contentBlock.Text != nil && *contentBlock.Text != "" {
				chatContentBlock := schemas.ChatContentBlock{
					Type: schemas.ChatContentBlockTypeText,
					Text: contentBlock.Text,
				}
				contentBlocks = append(contentBlocks, chatContentBlock)
			}
			if contentBlock.CitationsContent != nil {
				for _, part := range contentBlock.CitationsContent.Content {
					if part.Text != nil && *part.Text != "" {
						contentBlocks = append(contentBlocks, schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeText, Text: part.Text})
					}
				}
			}

			if contentBlock.ToolUse != nil {
				// Check if this is the structured output tool
				if structuredOutputToolName, ok := ctx.Value(schemas.BifrostContextKeyStructuredOutputToolName).(string); ok && contentBlock.ToolUse.Name == structuredOutputToolName {
					// This is structured output - set contentStr and skip adding to toolCalls
					if contentBlock.ToolUse.Input != nil {
						jsonStr := string(contentBlock.ToolUse.Input)
						contentStr = &jsonStr
						usedStructuredOutputTool = true
					}
					continue // Skip adding to toolCalls
				}

				// Regular tool call processing
				var arguments string
				if contentBlock.ToolUse.Input != nil {
					arguments = string(contentBlock.ToolUse.Input)
				} else {
					arguments = "{}"
				}

				toolUseID := contentBlock.ToolUse.ToolUseID
				toolUseName := bedrockRestoreToolName(ctx, contentBlock.ToolUse.Name)

				toolCalls = append(toolCalls, schemas.ChatAssistantMessageToolCall{
					Index: uint16(len(toolCalls)),
					Type:  schemas.Ptr("function"),
					ID:    &toolUseID,
					Function: schemas.ChatAssistantMessageToolCallFunction{
						Name:      &toolUseName,
						Arguments: arguments,
					},
				})
			}

			// Handle reasoning content
			if contentBlock.ReasoningContent != nil {
				switch {
				case contentBlock.ReasoningContent.ReasoningText != nil:
					reasoningDetails = append(reasoningDetails, schemas.ChatReasoningDetails{
						Index:     len(reasoningDetails),
						Type:      schemas.BifrostReasoningDetailsTypeText,
						Text:      contentBlock.ReasoningContent.ReasoningText.Text,
						Signature: contentBlock.ReasoningContent.ReasoningText.Signature,
					})
					if contentBlock.ReasoningContent.ReasoningText.Text != nil {
						reasoningText += *contentBlock.ReasoningContent.ReasoningText.Text + "\n"
					}
				case contentBlock.ReasoningContent.RedactedContent != nil:
					// Opaque blob: no prose to surface, only the replay token.
					reasoningDetails = append(reasoningDetails, schemas.ChatReasoningDetails{
						Index: len(reasoningDetails),
						Type:  schemas.BifrostReasoningDetailsTypeEncrypted,
						Data:  new(converseRedactedThinkingToken(model, *contentBlock.ReasoningContent.RedactedContent)),
					})
				}
			}

			// Handle document content
			if contentBlock.Document != nil {
				fileBlock := schemas.ChatContentBlock{
					Type: schemas.ChatContentBlockTypeFile,
					File: &schemas.ChatInputFile{},
				}

				// Set filename from document name
				if contentBlock.Document.Name != "" {
					fileBlock.File.Filename = &contentBlock.Document.Name
				}

				// Set file type based on format
				if contentBlock.Document.Format != "" {
					var fileType string
					switch contentBlock.Document.Format {
					case "pdf":
						fileType = "application/pdf"
					case "txt":
						fileType = "text/plain"
					case "md":
						fileType = "text/markdown"
					case "html":
						fileType = "text/html"
					case "csv":
						fileType = "text/csv"
					case "doc":
						fileType = "application/msword"
					case "docx":
						fileType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
					case "xls":
						fileType = "application/vnd.ms-excel"
					case "xlsx":
						fileType = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
					default:
						fileType = "application/pdf"
					}
					fileBlock.File.FileType = &fileType
				}

				// Convert document source data
				if contentBlock.Document.Source != nil {
					if contentBlock.Document.Source.Bytes != nil {
						fileBlock.File.FileData = contentBlock.Document.Source.Bytes
					} else if contentBlock.Document.Source.Text != nil {
						fileBlock.File.FileData = contentBlock.Document.Source.Text
					}
				}

				contentBlocks = append(contentBlocks, fileBlock)
			}
		}
	}

	// When the synthetic structured-output tool answered, its JSON is the content.
	// Prose beside it (plain or cited) would replace that JSON in the fold below,
	// so it is dropped, as the streaming path drops it.
	if usedStructuredOutputTool && len(contentBlocks) > 0 {
		kept := contentBlocks[:0]
		for _, block := range contentBlocks {
			if block.Type != schemas.ChatContentBlockTypeText {
				kept = append(kept, block)
			}
		}
		contentBlocks = kept
		if len(contentBlocks) == 0 {
			contentBlocks = nil
		}
	}

	// choices[].message.content is a string on the chat completions surface, so
	// every text block has to fold into one. Converse splits assistant prose into
	// sibling text blocks whenever a server-side tool interrupts the turn, and
	// leaving those as an array breaks clients that type the field as a string.
	//
	// The all-text guard is load-bearing here: unlike the Anthropic converter,
	// this one also emits file blocks for document content, which have no string
	// representation and must keep the array shape.
	//
	// The join is empty on purpose: the streaming path forwards each text delta
	// straight through without inserting a separator, so anything else would make
	// a streamed response and a non-streamed response of the same turn disagree.
	if len(contentBlocks) > 0 {
		allText := true
		for _, block := range contentBlocks {
			if block.Type != schemas.ChatContentBlockTypeText || block.Text == nil {
				allText = false
				break
			}
		}
		if allText {
			var joined strings.Builder
			for _, block := range contentBlocks {
				joined.WriteString(*block.Text)
			}
			contentStr = schemas.Ptr(joined.String())
			contentBlocks = nil
		}
	}

	// A turn with no text and no tool calls (empty content, empty text blocks,
	// reasoning only, blocks this converter does not surface, or no output at
	// all) still needs a string content: "" rather than null. A tool-call-only
	// turn keeps null, which is what OpenAI-shaped clients expect beside
	// tool_calls.
	if contentStr == nil && len(contentBlocks) == 0 && len(toolCalls) == 0 {
		contentStr = schemas.Ptr("")
	}

	// Create the message content
	messageContent := schemas.ChatMessageContent{
		ContentStr:    contentStr,
		ContentBlocks: contentBlocks,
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
		if reasoningText != "" {
			assistantMessage.Reasoning = new(reasoningText)
		}
	}

	// Converse folds stop_sequence into "stop"; the matched string only rides in additionalModelResponseFields.
	var stopSequence *string
	if bedrockStopReasonIsLossy(response.StopReason) {
		stopSequence = bedrockMatchedStopSequence(response.AdditionalModelResponseFields)
	}

	// Create the response choice
	choices := []schemas.BifrostResponseChoice{
		{
			Index:        0,
			StopSequence: stopSequence,
			ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
				Message: &schemas.ChatMessage{
					Role:                 schemas.ChatMessageRoleAssistant,
					Content:              &messageContent,
					ChatAssistantMessage: assistantMessage,
				},
				StopString: stopSequence,
			},
			FinishReason: func() *string {
				mapped := bedrockFinishReasonOrDefault(convertBedrockStopReason(response.StopReason), len(toolCalls) > 0)
				if usedStructuredOutputTool && len(toolCalls) == 0 &&
					mapped == string(schemas.BifrostFinishReasonToolCalls) {
					mapped = string(schemas.BifrostFinishReasonStop)
				}
				return &mapped
			}(),
		},
	}
	var usage *schemas.BifrostLLMUsage
	if response.Usage != nil {
		// Convert usage information
		usage = &schemas.BifrostLLMUsage{
			PromptTokens:     response.Usage.InputTokens,
			CompletionTokens: response.Usage.OutputTokens,
			TotalTokens:      response.Usage.TotalTokens,
		}
		// Handle cached tokens if present
		if response.Usage.CacheReadInputTokens > 0 {
			if usage.PromptTokensDetails == nil {
				usage.PromptTokensDetails = &schemas.ChatPromptTokensDetails{}
			}
			usage.PromptTokensDetails.CachedReadTokens = response.Usage.CacheReadInputTokens
			usage.PromptTokens = usage.PromptTokens + response.Usage.CacheReadInputTokens
		}
		if response.Usage.CacheWriteInputTokens > 0 {
			if usage.PromptTokensDetails == nil {
				usage.PromptTokensDetails = &schemas.ChatPromptTokensDetails{}
			}
			usage.PromptTokensDetails.CachedWriteTokens = response.Usage.CacheWriteInputTokens
			if response.Usage.CacheDetails != nil {
				if usage.PromptTokensDetails.CachedWriteTokenDetails == nil {
					usage.PromptTokensDetails.CachedWriteTokenDetails = &schemas.ChatCachedWriteTokenDetails{}
				}
				for _, cacheDetail := range *response.Usage.CacheDetails {
					if cacheDetail.TTL == BedrockCacheWriteTTL5m {
						usage.PromptTokensDetails.CachedWriteTokenDetails.CachedWriteTokens5m = cacheDetail.InputTokens
					}
					if cacheDetail.TTL == BedrockCacheWriteTTL1h {
						usage.PromptTokensDetails.CachedWriteTokenDetails.CachedWriteTokens1h = cacheDetail.InputTokens
					}
				}
			}
			usage.PromptTokens = usage.PromptTokens + response.Usage.CacheWriteInputTokens
		}
	}

	// Create the final Bifrost response
	bifrostResponse := &schemas.BifrostChatResponse{
		ID:          uuid.New().String(),
		Model:       model,
		Object:      "chat.completion",
		Choices:     choices,
		Usage:       usage,
		Created:     int(time.Now().Unix()),
		ExtraFields: schemas.BifrostResponseExtraFields{},
	}

	if response.ServiceTier != nil && response.ServiceTier.Type != "" {
		tier := mapBedrockServiceTierToBifrost(response.ServiceTier.Type)
		bifrostResponse.ServiceTier = &tier
	}

	return bifrostResponse, nil
}

// BedrockStreamState tracks per-stream tool call index state.
type BedrockStreamState struct {
	nextToolCallIndex         int
	contentBlockToToolCallIdx map[int]int
	ctx                       context.Context
	model                     string // decides how a redactedContent block is carried (converseLabelsReasoningTokens)
	reasoningDetailIdxByBlock map[int]int
	nextReasoningDetailIdx    int
}

// reasoningDetailIndex returns the reasoning_details index for a content block: the same
// for every fragment of one block (text, then signature) and distinct between blocks, in the
// order they arrive. Stream accumulators merge fragments by this index, so blocks sharing
// one would merge into a single detail. Mirrors AnthropicStreamState.reasoningDetailIndex.
func (state *BedrockStreamState) reasoningDetailIndex(blockIndex int) int {
	if idx, ok := state.reasoningDetailIdxByBlock[blockIndex]; ok {
		return idx
	}
	if state.reasoningDetailIdxByBlock == nil {
		state.reasoningDetailIdxByBlock = make(map[int]int, 4)
	}
	idx := state.nextReasoningDetailIdx
	state.reasoningDetailIdxByBlock[blockIndex] = idx
	state.nextReasoningDetailIdx++
	return idx
}

// NewBedrockStreamState returns initialised stream state for one streaming response.
func NewBedrockStreamState() *BedrockStreamState {
	return &BedrockStreamState{
		contentBlockToToolCallIdx: make(map[int]int),
	}
}

// NewBedrockStreamStateWithContext returns stream state that can restore aliased tool names.
func NewBedrockStreamStateWithContext(ctx context.Context) *BedrockStreamState {
	state := NewBedrockStreamState()
	state.ctx = ctx
	return state
}

func (chunk *BedrockStreamEvent) ToBifrostChatCompletionStream(state *BedrockStreamState) (*schemas.BifrostChatResponse, *schemas.BifrostError, bool) {
	if state == nil {
		state = NewBedrockStreamState()
	} else if state.contentBlockToToolCallIdx == nil {
		state.contentBlockToToolCallIdx = make(map[int]int)
	}

	// event with metrics/usage is the last and with stop reason is the second last
	switch {
	case chunk.Role != nil:
		// Send empty response to signal start
		streamResponse := &schemas.BifrostChatResponse{
			Object: "chat.completion.chunk",
			Choices: []schemas.BifrostResponseChoice{
				{
					Index: 0,
					ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
						Delta: &schemas.ChatStreamResponseChoiceDelta{
							Role: chunk.Role,
						},
					},
				},
			},
		}

		return streamResponse, nil, false

	case chunk.Start != nil && chunk.Start.ToolUse != nil:
		toolUseStart := chunk.Start.ToolUse

		toolCallIdx := 0
		if chunk.ContentBlockIndex != nil {
			toolCallIdx = state.nextToolCallIndex
			state.contentBlockToToolCallIdx[*chunk.ContentBlockIndex] = toolCallIdx
			state.nextToolCallIndex++
		}

		// Create tool call structure for start event
		var toolCall schemas.ChatAssistantMessageToolCall
		toolCall.Index = uint16(toolCallIdx)
		toolCall.ID = schemas.Ptr(toolUseStart.ToolUseID)
		toolCall.Type = schemas.Ptr("function")
		toolCall.Function.Name = schemas.Ptr(bedrockRestoreToolName(state.ctx, toolUseStart.Name))
		toolCall.Function.Arguments = "" // Start with empty arguments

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

	case chunk.Delta != nil:
		switch {
		case chunk.Delta.Text != nil:
			// Handle text delta
			text := *chunk.Delta.Text
			if text != "" {
				streamResponse := &schemas.BifrostChatResponse{
					Object: "chat.completion.chunk",
					Choices: []schemas.BifrostResponseChoice{
						{
							Index: 0,
							ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
								Delta: &schemas.ChatStreamResponseChoiceDelta{
									Content: &text,
								},
							},
						},
					},
				}

				return streamResponse, nil, false
			}

		case chunk.Delta.ToolUse != nil:
			// Handle tool use delta
			toolUseDelta := chunk.Delta.ToolUse

			toolCallIdx := 0
			if chunk.ContentBlockIndex != nil {
				toolCallIdx = state.contentBlockToToolCallIdx[*chunk.ContentBlockIndex]
			}

			// Create tool call structure
			var toolCall schemas.ChatAssistantMessageToolCall
			toolCall.Index = uint16(toolCallIdx)
			toolCall.Type = schemas.Ptr("function")

			// For streaming, we need to accumulate tool use data
			// This is a simplified approach - in practice, you'd need to track tool calls across chunks
			toolCall.Function.Arguments = toolUseDelta.Input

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

		case chunk.Delta.ReasoningContent != nil:
			// Handle reasoning content delta
			reasoningContentDelta := chunk.Delta.ReasoningContent

			// Only construct and return a response when the delta carries something
			if (reasoningContentDelta.Text == nil || *reasoningContentDelta.Text == "") &&
				reasoningContentDelta.Signature == nil && reasoningContentDelta.RedactedContent == nil {
				return nil, nil, false
			}

			blockIndex := 0
			if chunk.ContentBlockIndex != nil {
				blockIndex = *chunk.ContentBlockIndex
			}
			detailIndex := state.reasoningDetailIndex(blockIndex)

			var streamResponse *schemas.BifrostChatResponse
			if reasoningContentDelta.Text != nil && *reasoningContentDelta.Text != "" {
				streamResponse = &schemas.BifrostChatResponse{
					Object: "chat.completion.chunk",
					Choices: []schemas.BifrostResponseChoice{
						{
							Index: 0,
							ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
								Delta: &schemas.ChatStreamResponseChoiceDelta{
									Reasoning: reasoningContentDelta.Text,
									ReasoningDetails: []schemas.ChatReasoningDetails{
										{
											Index: detailIndex,
											Type:  schemas.BifrostReasoningDetailsTypeText,
											Text:  reasoningContentDelta.Text,
										},
									},
								},
							},
						},
					},
				}
			} else if reasoningContentDelta.Signature != nil {
				streamResponse = &schemas.BifrostChatResponse{
					Object: "chat.completion.chunk",
					Choices: []schemas.BifrostResponseChoice{
						{
							Index: 0,
							ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
								Delta: &schemas.ChatStreamResponseChoiceDelta{
									ReasoningDetails: []schemas.ChatReasoningDetails{
										{
											Index:     detailIndex,
											Type:      schemas.BifrostReasoningDetailsTypeText,
											Signature: reasoningContentDelta.Signature,
										},
									},
								},
							},
						},
					},
				}
			} else if reasoningContentDelta.RedactedContent != nil {
				// Arrives whole in a single delta, so no accumulation is needed.
				streamResponse = &schemas.BifrostChatResponse{
					Object: "chat.completion.chunk",
					Choices: []schemas.BifrostResponseChoice{
						{
							Index: 0,
							ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
								Delta: &schemas.ChatStreamResponseChoiceDelta{
									ReasoningDetails: []schemas.ChatReasoningDetails{
										{
											Index: detailIndex,
											Type:  schemas.BifrostReasoningDetailsTypeEncrypted,
											Data:  new(converseRedactedThinkingToken(state.model, *reasoningContentDelta.RedactedContent)),
										},
									},
								},
							},
						},
					},
				}
			}

			return streamResponse, nil, false
		}
	}

	return nil, nil, false
}
