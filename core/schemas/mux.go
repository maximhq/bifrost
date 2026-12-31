package schemas

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// =============================================================================
// BIDIRECTIONAL CONVERSION METHODS
// =============================================================================
//
// This section contains methods for converting between Chat Completions API
// and Responses API formats. These methods are attached to the structs themselves
// for easy conversion in both directions.
//
// Key Features:
// 1. Bidirectional: Convert to and from both formats
// 2. Data preservation: All relevant data is preserved during conversion
// 3. Aggregation/Spreading: Handle tool messages properly for each format
// 4. Validation: Ensure data integrity during conversion
//
// =============================================================================

// =============================================================================
// TOOL CONVERSION METHODS
// =============================================================================

// ToResponsesTool converts a ChatTool to ResponsesTool format
func (ct *ChatTool) ToResponsesTool() *ResponsesTool {
	if ct == nil {
		return &ResponsesTool{}
	}

	rt := &ResponsesTool{
		Type: ResponsesToolType(ct.Type),
	}

	// Convert function tools
	if ct.Type == ChatToolTypeFunction && ct.Function != nil {
		rt.Name = &ct.Function.Name
		rt.Description = ct.Function.Description

		// Create ResponsesToolFunction if needed
		if ct.Function.Parameters != nil || ct.Function.Strict != nil {
			rt.ResponsesToolFunction = &ResponsesToolFunction{
				Parameters: ct.Function.Parameters,
				Strict:     ct.Function.Strict,
			}
		}
	}

	// Convert custom tools
	if ct.Type == ChatToolTypeCustom && ct.Custom != nil {
		if ct.Custom.Name != "" {
			rt.Name = &ct.Custom.Name
		}
		rt.Description = ct.Custom.Description
		if ct.Custom.Format != nil {
			rt.ResponsesToolCustom = &ResponsesToolCustom{
				Format: &ResponsesToolCustomFormat{
					Type: ct.Custom.Format.Type,
				},
			}
			if ct.Custom.Format.Grammar != nil {
				rt.ResponsesToolCustom.Format.Definition = &ct.Custom.Format.Grammar.Definition
				rt.ResponsesToolCustom.Format.Syntax = &ct.Custom.Format.Grammar.Syntax
			}
		}
	}

	return rt
}

// ToChatTool converts a ResponsesTool to ChatTool format
func (rt *ResponsesTool) ToChatTool() *ChatTool {
	if rt == nil {
		return &ChatTool{}
	}

	ct := &ChatTool{
		Type: ChatToolType(rt.Type),
	}

	// Convert function tools
	if rt.Type == ResponsesToolTypeFunction {
		ct.Function = &ChatToolFunction{}

		if rt.Name != nil {
			ct.Function.Name = *rt.Name
		}
		if rt.Description != nil {
			ct.Function.Description = rt.Description
		}
		if rt.ResponsesToolFunction != nil {
			ct.Function.Parameters = rt.ResponsesToolFunction.Parameters
			ct.Function.Strict = rt.ResponsesToolFunction.Strict
		}
	}

	// Convert custom tools
	if rt.Type == ResponsesToolTypeCustom {
		ct.Custom = &ChatToolCustom{Description: rt.Description}
		if rt.Name != nil {
			ct.Custom.Name = *rt.Name
		}
	}
	if rt.Type == ResponsesToolTypeCustom && rt.ResponsesToolCustom != nil {
		if rt.ResponsesToolCustom.Format != nil {
			ct.Custom.Format = &ChatToolCustomFormat{
				Type: rt.ResponsesToolCustom.Format.Type,
			}
			if rt.ResponsesToolCustom.Format.Definition != nil && rt.ResponsesToolCustom.Format.Syntax != nil {
				ct.Custom.Format.Grammar = &ChatToolCustomGrammarFormat{
					Definition: *rt.ResponsesToolCustom.Format.Definition,
					Syntax:     *rt.ResponsesToolCustom.Format.Syntax,
				}
			}
		}
	}

	return ct
}

// ToChatAssistantMessageToolCall converts a ResponsesToolMessage to ChatAssistantMessageToolCall format.
// This is useful for executing Responses API tool calls using the Chat API tool executor.
//
// Returns:
//   - *ChatAssistantMessageToolCall: The converted tool call in Chat API format
//
// Example:
//
//	responsesToolMsg := &ResponsesToolMessage{
//	    CallID:    Ptr("call-123"),
//	    Name:      Ptr("calculate"),
//	    Arguments: Ptr("{\"x\": 10, \"y\": 20}"),
//	}
//	chatToolCall := responsesToolMsg.ToChatAssistantMessageToolCall()
func (rtm *ResponsesToolMessage) ToChatAssistantMessageToolCall() *ChatAssistantMessageToolCall {
	if rtm == nil {
		return nil
	}

	toolCall := &ChatAssistantMessageToolCall{
		ID:   rtm.CallID,
		Type: Ptr("function"),
		Function: ChatAssistantMessageToolCallFunction{
			Name:      rtm.Name,
			Arguments: "{}", // Default to empty JSON object for valid JSON unmarshaling
		},
	}

	// Extract arguments string
	if rtm.Arguments != nil {
		toolCall.Function.Arguments = *rtm.Arguments
	}

	return toolCall
}

// responsesInputBlockType maps a chat content block type onto its Responses input
func responsesInputBlockType(t ChatContentBlockType) ResponsesMessageContentBlockType {
	switch t {
	case ChatContentBlockTypeText:
		return ResponsesInputMessageContentBlockTypeText
	case ChatContentBlockTypeImage:
		return ResponsesInputMessageContentBlockTypeImage
	case ChatContentBlockTypeFile:
		return ResponsesInputMessageContentBlockTypeFile
	case ChatContentBlockTypeInputAudio:
		return ResponsesInputMessageContentBlockTypeAudio
	}
	return ResponsesMessageContentBlockType(t)
}

// ToResponsesToolMessage converts a ChatToolMessage (tool execution result) to ResponsesToolMessage format.
// This creates a function_call_output message suitable for the Responses API.
//
// Returns:
//   - *ResponsesMessage: A ResponsesMessage with type=function_call_output containing the tool result
//
// Example:
//
//	chatToolMsg := &ChatMessage{
//	    Role: ChatMessageRoleTool,
//	    ChatToolMessage: &ChatToolMessage{
//	        ToolCallID: Ptr("call-123"),
//	    },
//	    Content: &ChatMessageContent{
//	        ContentStr: Ptr("Result: 30"),
//	    },
//	}
//	responsesMsg := chatToolMsg.ToResponsesToolMessage()
func (cm *ChatMessage) ToResponsesToolMessage() *ResponsesMessage {
	if cm == nil || cm.ChatToolMessage == nil {
		return nil
	}

	msgType := ResponsesMessageTypeFunctionCallOutput

	respMsg := &ResponsesMessage{
		Type: &msgType,
		ResponsesToolMessage: &ResponsesToolMessage{
			CallID: cm.ChatToolMessage.ToolCallID,
		},
	}
	// A failed tool result is marked the way ToResponsesMessages marks it.
	if cm.ChatToolMessage.IsError != nil && *cm.ChatToolMessage.IsError {
		respMsg.Status = Ptr("incomplete")
	}

	// Extract output from content
	if cm.Content != nil {
		if cm.Content.ContentStr != nil {
			output := *cm.Content.ContentStr
			respMsg.ResponsesToolMessage.Output = &ResponsesToolMessageOutputStruct{
				ResponsesToolCallOutputStr: &output,
			}
		} else if len(cm.Content.ContentBlocks) > 0 {
			// For structured content blocks, convert to ResponsesMessageContentBlock
			respBlocks := make([]ResponsesMessageContentBlock, len(cm.Content.ContentBlocks))
			for i, block := range cm.Content.ContentBlocks {
				respBlocks[i] = ResponsesMessageContentBlock{
					Type:         responsesInputBlockType(block.Type),
					Text:         block.Text,
					CacheControl: block.CacheControl,
					GuardContent: block.GuardContent,
				}

				// Map image
				if block.ImageURLStruct != nil {
					respBlocks[i].ResponsesInputMessageContentBlockImage = &ResponsesInputMessageContentBlockImage{
						ImageURL: &block.ImageURLStruct.URL,
						Detail:   block.ImageURLStruct.Detail,
					}
				}

				// Map file
				if block.File != nil {
					respBlocks[i].Citations = block.Citations
					respBlocks[i].FileID = block.File.FileID
					respBlocks[i].ResponsesInputMessageContentBlockFile = &ResponsesInputMessageContentBlockFile{
						FileData:    block.File.FileData,
						FileContent: block.File.FileContent,
						FileURL:     block.File.FileURL,
						Filename:    block.File.Filename,
						FileType:    block.File.FileType,
					}
				}

				// Map audio
				if block.InputAudio != nil {
					format := ""
					if block.InputAudio.Format != nil {
						format = *block.InputAudio.Format
					}
					respBlocks[i].Audio = &ResponsesInputMessageContentBlockAudio{
						Data:   block.InputAudio.Data,
						Format: format,
					}
				}
			}
			respMsg.ResponsesToolMessage.Output = &ResponsesToolMessageOutputStruct{
				ResponsesFunctionToolCallOutputBlocks: respBlocks,
			}
		}
	}

	return respMsg
}

// =============================================================================
// TOOL CHOICE CONVERSION METHODS
// =============================================================================

// ToResponsesToolChoice converts a ChatToolChoice to ResponsesToolChoice format
func (ctc *ChatToolChoice) ToResponsesToolChoice() *ResponsesToolChoice {
	if ctc == nil {
		return &ResponsesToolChoice{}
	}

	rtc := &ResponsesToolChoice{}

	// Handle string choice (e.g., "none", "auto", "required")
	if ctc.ChatToolChoiceStr != nil {
		rtc.ResponsesToolChoiceStr = ctc.ChatToolChoiceStr
		return rtc
	}

	// Handle structured choice
	if ctc.ChatToolChoiceStruct != nil {
		rtc.ResponsesToolChoiceStruct = &ResponsesToolChoiceStruct{
			Type: ResponsesToolChoiceType(ctc.ChatToolChoiceStruct.Type),
		}

		switch ctc.ChatToolChoiceStruct.Type {
		case ChatToolChoiceTypeNone, ChatToolChoiceTypeAny, ChatToolChoiceTypeRequired:
			// These map to mode field
			modeStr := string(ctc.ChatToolChoiceStruct.Type)
			rtc.ResponsesToolChoiceStruct.Mode = &modeStr

		case ChatToolChoiceTypeFunction:
			// Map function choice
			if ctc.ChatToolChoiceStruct.Function != nil && ctc.ChatToolChoiceStruct.Function.Name != "" {
				rtc.ResponsesToolChoiceStruct.Name = &ctc.ChatToolChoiceStruct.Function.Name
			}

		case ChatToolChoiceTypeAllowedTools:
			// Map allowed tools
			if ctc.ChatToolChoiceStruct.AllowedTools != nil && len(ctc.ChatToolChoiceStruct.AllowedTools.Tools) > 0 {
				tools := make([]ResponsesToolChoiceAllowedToolDef, len(ctc.ChatToolChoiceStruct.AllowedTools.Tools))
				for i, tool := range ctc.ChatToolChoiceStruct.AllowedTools.Tools {
					tools[i] = ResponsesToolChoiceAllowedToolDef{
						Type: tool.Type,
					}
					name := tool.Function.Name
					if tool.Type == string(ChatToolChoiceTypeCustom) && tool.Custom != nil {
						name = tool.Custom.Name
					}
					if name != "" {
						tools[i].Name = &name
					}
				}
				rtc.ResponsesToolChoiceStruct.Tools = tools
			}
			// Copy the mode (e.g., "auto", "required")
			if ctc.ChatToolChoiceStruct.AllowedTools != nil && ctc.ChatToolChoiceStruct.AllowedTools.Mode != "" {
				mode := ctc.ChatToolChoiceStruct.AllowedTools.Mode
				rtc.ResponsesToolChoiceStruct.Mode = &mode
			}

		case ChatToolChoiceTypeCustom:
			// Map custom choice
			if ctc.ChatToolChoiceStruct.Custom != nil && ctc.ChatToolChoiceStruct.Custom.Name != "" {
				rtc.ResponsesToolChoiceStruct.Name = &ctc.ChatToolChoiceStruct.Custom.Name
			}
		}
	}

	return rtc
}

// ToChatToolChoice converts a ResponsesToolChoice to ChatToolChoice format
func (tc *ResponsesToolChoice) ToChatToolChoice() *ChatToolChoice {
	if tc == nil {
		return &ChatToolChoice{}
	}

	ctc := &ChatToolChoice{}

	// Handle string choice
	if tc.ResponsesToolChoiceStr != nil {
		ctc.ChatToolChoiceStr = tc.ResponsesToolChoiceStr
		return ctc
	}

	// Handle structured choice
	if tc.ResponsesToolChoiceStruct != nil {
		ctc.ChatToolChoiceStruct = &ChatToolChoiceStruct{
			Type: ChatToolChoiceType(tc.ResponsesToolChoiceStruct.Type),
		}

		// Handle mode-based choices (none, auto, required)
		if tc.ResponsesToolChoiceStruct.Mode != nil {
			switch *tc.ResponsesToolChoiceStruct.Mode {
			case "none":
				ctc.ChatToolChoiceStruct.Type = ChatToolChoiceTypeNone
			case "auto":
				ctc.ChatToolChoiceStruct.Type = ChatToolChoiceTypeAny
			case "required":
				ctc.ChatToolChoiceStruct.Type = ChatToolChoiceTypeRequired
			}
		}

		// Handle function choice
		if tc.ResponsesToolChoiceStruct.Type == ResponsesToolChoiceTypeFunction && tc.ResponsesToolChoiceStruct.Name != nil {
			ctc.ChatToolChoiceStruct.Function = &ChatToolChoiceFunction{
				Name: *tc.ResponsesToolChoiceStruct.Name,
			}
		}

		// Handle custom choice
		if tc.ResponsesToolChoiceStruct.Type == ResponsesToolChoiceTypeCustom && tc.ResponsesToolChoiceStruct.Name != nil {
			ctc.ChatToolChoiceStruct.Custom = &ChatToolChoiceCustom{
				Name: *tc.ResponsesToolChoiceStruct.Name,
			}
		}

		// Handle allowed tools
		if len(tc.ResponsesToolChoiceStruct.Tools) > 0 {
			ctc.ChatToolChoiceStruct.Type = ChatToolChoiceTypeAllowedTools
			tools := make([]ChatToolChoiceAllowedToolsTool, len(tc.ResponsesToolChoiceStruct.Tools))
			for i, tool := range tc.ResponsesToolChoiceStruct.Tools {
				tools[i] = ChatToolChoiceAllowedToolsTool{
					Type: tool.Type,
				}
				if tool.Name != nil {
					if tool.Type == string(ChatToolChoiceTypeCustom) {
						tools[i].Custom = &ChatToolChoiceCustom{Name: *tool.Name}
					} else {
						tools[i].Function = ChatToolChoiceFunction{Name: *tool.Name}
					}
				}
			}
			// Copy the mode if present, otherwise default to "auto"
			mode := "auto"
			if tc.ResponsesToolChoiceStruct.Mode != nil && *tc.ResponsesToolChoiceStruct.Mode != "" {
				mode = *tc.ResponsesToolChoiceStruct.Mode
			}
			ctc.ChatToolChoiceStruct.AllowedTools = &ChatToolChoiceAllowedTools{
				Mode:  mode,
				Tools: tools,
			}
		}

		return ctc
	}

	return nil
}

// =============================================================================
// MESSAGE CONVERSION METHODS
// =============================================================================

// ToResponsesMessages converts a ChatMessage to one or more ResponsesMessages
// This handles the expansion of assistant messages with tool calls into separate function_call messages
func (cm *ChatMessage) ToResponsesMessages() []ResponsesMessage {
	if cm == nil {
		return []ResponsesMessage{}
	}

	var messages []ResponsesMessage

	// Emit reasoning first so chat->responses->anthropic preserves reasoning content
	// (Anthropic signatures, OpenAI encrypted/summary entries) for clients to echo back; see symmetric ToChatMessages buffering.
	if cm.Role == ChatMessageRoleAssistant && cm.ChatAssistantMessage != nil {
		am := cm.ChatAssistantMessage
		if len(am.ReasoningDetails) > 0 {
			var contentBlocks []ResponsesMessageContentBlock
			var encryptedContent *string
			// Non-nil: the Responses schema requires summary to be an array, and a nil
			// slice marshals to null, which upstreams reject for the whole input item.
			summaries := []ResponsesReasoningSummary{}
			// OpenAI pairs an item id with its encrypted token, so the id must come from the encrypted detail whose
			// token is emitted below (the last one carrying data). If that detail has no id, mint a fresh one rather
			// than borrow a neighbour's: an id the token was never issued with is rejected upstream. With no token
			// to pair, the first recorded id is kept.
			var emittedToken *ChatReasoningDetails
			for i := range am.ReasoningDetails {
				if d := &am.ReasoningDetails[i]; d.Type == BifrostReasoningDetailsTypeEncrypted && d.Data != nil {
					emittedToken = d
				}
			}
			reasoningID := ""
			if emittedToken != nil {
				if emittedToken.ID != nil {
					reasoningID = *emittedToken.ID
				}
			} else {
				for _, d := range am.ReasoningDetails {
					if d.ID != nil && *d.ID != "" {
						reasoningID = *d.ID
						break
					}
				}
			}
			if reasoningID == "" {
				reasoningID = "rs_" + GetRandomString(50)
			}
			for _, d := range am.ReasoningDetails {
				switch d.Type {
				case BifrostReasoningDetailsTypeText:
					// A signed detail stays even with no text: Claude's thinking with display
					// "omitted" is empty text and its signature, which the next turn replays.
					signed := d.Signature != nil && *d.Signature != ""
					if (d.Text != nil && *d.Text != "") || signed {
						text := d.Text
						if text == nil {
							text = new("")
						}
						contentBlocks = append(contentBlocks, ResponsesMessageContentBlock{
							Type:      ResponsesOutputMessageContentTypeReasoning,
							Text:      text,
							Signature: d.Signature,
						})
					}
				case BifrostReasoningDetailsTypeSummary:
					if d.Summary != nil {
						summaries = append(summaries, ResponsesReasoningSummary{
							Type: ResponsesReasoningContentBlockTypeSummaryText,
							Text: *d.Summary,
						})
					}
				case BifrostReasoningDetailsTypeEncrypted:
					if d.Data != nil {
						encryptedContent = d.Data
					}
				}
			}
			if len(contentBlocks) > 0 || len(summaries) > 0 || encryptedContent != nil {
				reasoningType := ResponsesMessageTypeReasoning
				reasoningRole := ResponsesInputMessageRoleAssistant
				rm := ResponsesMessage{
					ID:   new(reasoningID),
					Type: &reasoningType,
					Role: &reasoningRole,
				}
				if len(contentBlocks) > 0 {
					rm.Content = &ResponsesMessageContent{ContentBlocks: contentBlocks}
				}
				if len(summaries) > 0 || encryptedContent != nil {
					rm.ResponsesReasoning = &ResponsesReasoning{
						Summary:          summaries,
						EncryptedContent: encryptedContent,
					}
				}
				messages = append(messages, rm)
			}
		} else if am.Reasoning != nil && *am.Reasoning != "" {
			// Fallback for providers that surface plain reasoning text only (e.g. DeepSeek).
			reasoningType := ResponsesMessageTypeReasoning
			reasoningRole := ResponsesInputMessageRoleAssistant
			reasoningText := *am.Reasoning
			messages = append(messages, ResponsesMessage{
				ID:   new("rs_" + GetRandomString(50)),
				Type: &reasoningType,
				Role: &reasoningRole,
				Content: &ResponsesMessageContent{
					ContentBlocks: []ResponsesMessageContentBlock{
						{
							Type: ResponsesOutputMessageContentTypeReasoning,
							Text: &reasoningText,
						},
					},
				},
			})
		}
	}

	// Check if this is an assistant message with multiple tool calls that need expansion
	if cm.ChatAssistantMessage != nil && cm.ChatAssistantMessage.ToolCalls != nil && len(cm.ChatAssistantMessage.ToolCalls) > 0 {
		// Text sent alongside the calls becomes its own message item ahead of them.
		if cm.Content != nil && ((cm.Content.ContentStr != nil && *cm.Content.ContentStr != "") || len(cm.Content.ContentBlocks) > 0) {
			textOnly := ChatMessage{Role: cm.Role, Content: cm.Content}
			if len(cm.Annotations) != 0 {
				textOnly.ChatAssistantMessage = &ChatAssistantMessage{Annotations: cm.Annotations}
			}
			messages = append(messages, textOnly.ToResponsesMessages()...)
		}
		// Expand multiple tool calls into separate function_call items
		for _, tc := range cm.ChatAssistantMessage.ToolCalls {
			messageType := ResponsesMessageTypeFunctionCall

			var callID *string
			if tc.ID != nil && *tc.ID != "" {
				callID = tc.ID
			}

			if tc.Custom != nil {
				messages = append(messages, ResponsesMessage{
					ID:     Ptr("ctc_" + GetRandomString(50)),
					Type:   Ptr(ResponsesMessageTypeCustomToolCall),
					Role:   Ptr(ResponsesInputMessageRoleAssistant),
					Status: Ptr("completed"),
					ResponsesToolMessage: &ResponsesToolMessage{
						CallID:                  callID,
						Name:                    tc.Custom.Name,
						ResponsesCustomToolCall: &ResponsesCustomToolCall{Input: tc.Custom.Input},
					},
				})
				continue
			}

			var namePtr *string
			if tc.Function.Name != nil && *tc.Function.Name != "" {
				namePtr = tc.Function.Name
			}

			// Create a copy of the arguments string to avoid range loop variable capture
			var argumentsPtr *string
			if tc.Function.Arguments != "" {
				argumentsPtr = Ptr(tc.Function.Arguments)
			}

			rm := ResponsesMessage{
				ID:     Ptr("fc_" + GetRandomString(50)),
				Type:   &messageType,
				Role:   Ptr(ResponsesInputMessageRoleAssistant),
				Status: Ptr("completed"),
				ResponsesToolMessage: &ResponsesToolMessage{
					CallID:    callID,
					Name:      namePtr,
					Arguments: argumentsPtr,
				},
			}

			messages = append(messages, rm)
		}
		return messages
	}

	// Regular message conversion
	messageType := ResponsesMessageTypeMessage
	role := ResponsesInputMessageRoleUser

	// Determine message type and role
	switch cm.Role {
	case ChatMessageRoleAssistant:
		role = ResponsesInputMessageRoleAssistant
		// Check for refusal
		if cm.ChatAssistantMessage != nil && cm.ChatAssistantMessage.Refusal != nil {
			messageType = ResponsesMessageTypeRefusal
		}
	case ChatMessageRoleUser:
		role = ResponsesInputMessageRoleUser
	case ChatMessageRoleSystem:
		role = ResponsesInputMessageRoleSystem
	case ChatMessageRoleTool:
		messageType = ResponsesMessageTypeFunctionCallOutput
		role = "" // tool call output messages don't include a role field
	case ChatMessageRoleDeveloper:
		role = ResponsesInputMessageRoleDeveloper
	}

	rm := ResponsesMessage{
		Type: &messageType,
	}

	if role != "" {
		rm.Role = &role
	}

	if role == ResponsesInputMessageRoleAssistant && messageType != ResponsesMessageTypeFunctionCallOutput {
		rm.ID = Ptr("msg_" + GetRandomString(50))
	}

	// Handle refusal content specifically - use content blocks with ResponsesOutputMessageContentRefusal
	if messageType == ResponsesMessageTypeRefusal && cm.ChatAssistantMessage != nil && cm.ChatAssistantMessage.Refusal != nil {
		refusalBlock := ResponsesMessageContentBlock{
			Type: ResponsesOutputMessageContentTypeRefusal,
			ResponsesOutputMessageContentRefusal: &ResponsesOutputMessageContentRefusal{
				Refusal: *cm.ChatAssistantMessage.Refusal,
			},
		}
		rm.Content = &ResponsesMessageContent{
			ContentBlocks: []ResponsesMessageContentBlock{refusalBlock},
		}
	} else if cm.Content != nil && cm.Content.ContentStr != nil {
		// Convert regular string content (if input message then ContentStr, else ContentBlocks)
		// Skip setting content for function_call_output - content should only be in output field
		if messageType == ResponsesMessageTypeFunctionCallOutput {
			// Don't set content for function_call_output - it will be set in ResponsesToolMessage.Output
		} else if cm.Role == ChatMessageRoleAssistant {
			annotations := []ResponsesOutputMessageContentTextAnnotation{}
			if cm.ChatAssistantMessage != nil {
				for i := range cm.Annotations {
					a := &cm.Annotations[i]
					if a.Type == "url_citation" {
						c := &a.URLCitation
						annotations = append(annotations, ResponsesOutputMessageContentTextAnnotation{
							Type: a.Type, URL: c.URL, Title: &c.Title, Text: c.Text,
							StartIndex: &c.StartIndex, EndIndex: &c.EndIndex,
						})
					}
				}
			}
			rm.Content = &ResponsesMessageContent{
				ContentBlocks: []ResponsesMessageContentBlock{
					{
						Type: ResponsesOutputMessageContentTypeText,
						Text: cm.Content.ContentStr,
						ResponsesOutputMessageContentText: &ResponsesOutputMessageContentText{
							LogProbs:    []ResponsesOutputMessageContentTextLogProb{},
							Annotations: annotations,
						},
					},
				},
			}

			rm.Status = Ptr("completed")
		} else {
			rm.Content = &ResponsesMessageContent{
				ContentStr: cm.Content.ContentStr,
			}
		}
	} else if cm.Content != nil && cm.Content.ContentBlocks != nil {
		// Convert content blocks
		// Skip setting content blocks for function_call_output
		if messageType == ResponsesMessageTypeFunctionCallOutput {
			// Don't set content for function_call_output - it will be set in ResponsesToolMessage.Output
		} else {
			responseBlocks := make([]ResponsesMessageContentBlock, 0, len(cm.Content.ContentBlocks))
			for _, block := range cm.Content.ContentBlocks {
				// Responses blocks have no cachePoint equivalent; a standalone marker would serialize as an empty-type block.
				if block.Type == "" && block.CachePoint != nil {
					continue
				}
				blockType := ResponsesMessageContentBlockType(block.Type)

				switch block.Type {
				case ChatContentBlockTypeText:
					if cm.Role == ChatMessageRoleAssistant {
						blockType = ResponsesOutputMessageContentTypeText
					} else {
						blockType = ResponsesInputMessageContentBlockTypeText
					}
				case ChatContentBlockTypeImage:
					blockType = ResponsesInputMessageContentBlockTypeImage
				case ChatContentBlockTypeFile:
					blockType = ResponsesInputMessageContentBlockTypeFile
				case ChatContentBlockTypeInputAudio:
					blockType = ResponsesInputMessageContentBlockTypeAudio
				}

				responseBlocks = append(responseBlocks, ResponsesMessageContentBlock{
					Type:                  blockType,
					Text:                  block.Text,
					GuardContent:          block.GuardContent,
					PromptCacheBreakpoint: block.PromptCacheBreakpoint, // egress decides whether the target takes it
				})
				rb := &responseBlocks[len(responseBlocks)-1]
				if blockType == ResponsesOutputMessageContentTypeText {
					rb.ResponsesOutputMessageContentText = &ResponsesOutputMessageContentText{
						LogProbs:    []ResponsesOutputMessageContentTextLogProb{},
						Annotations: []ResponsesOutputMessageContentTextAnnotation{},
					}
				}

				// Convert specific block types
				if block.ImageURLStruct != nil {
					rb.ResponsesInputMessageContentBlockImage = &ResponsesInputMessageContentBlockImage{
						ImageURL: &block.ImageURLStruct.URL,
						Detail:   block.ImageURLStruct.Detail,
					}
				}
				if block.File != nil {
					rb.Citations = block.Citations
					rb.ResponsesInputMessageContentBlockFile = &ResponsesInputMessageContentBlockFile{
						FileData:    block.File.FileData,
						FileContent: block.File.FileContent,
						FileURL:     block.File.FileURL,
						Filename:    block.File.Filename,
						FileType:    block.File.FileType,
					}
					rb.FileID = block.File.FileID
				}
				if block.InputAudio != nil {
					format := ""
					if block.InputAudio.Format != nil {
						format = *block.InputAudio.Format
					}
					rb.Audio = &ResponsesInputMessageContentBlockAudio{
						Data:   block.InputAudio.Data,
						Format: format,
					}
				}
			}
			rm.Content = &ResponsesMessageContent{
				ContentBlocks: responseBlocks,
			}
			if cm.Role == ChatMessageRoleAssistant {
				rm.Status = new("completed")
			}
		}
	}

	// Handle tool messages
	if cm.ChatToolMessage != nil {
		rm.ResponsesToolMessage = &ResponsesToolMessage{}
		if cm.ChatToolMessage.ToolCallID != nil {
			rm.ResponsesToolMessage.CallID = cm.ChatToolMessage.ToolCallID
		}

		// The chat surface marks a failed tool result with a bool and carries no
		// error text, so there is nothing to put in ResponsesToolMessage.Error.
		// Status "incomplete" is the equivalent signal on this surface, and is
		// what the Anthropic Responses converter already reads back as is_error
		// (providers/anthropic/responses.go).
		if cm.ChatToolMessage.IsError != nil && *cm.ChatToolMessage.IsError {
			rm.Status = Ptr("incomplete")
		}

		// If tool output content exists, add it to function_call_output
		// For function_call_output, get content from cm.Content since rm.Content is not set
		if messageType == ResponsesMessageTypeFunctionCallOutput && cm.Content != nil {
			// Prefer ContentStr if present
			if cm.Content.ContentStr != nil {
				rm.ResponsesToolMessage.Output = &ResponsesToolMessageOutputStruct{
					ResponsesToolCallOutputStr: cm.Content.ContentStr,
				}
			} else if len(cm.Content.ContentBlocks) > 0 {
				// For structured content blocks, convert to ResponsesMessageContentBlock
				respBlocks := make([]ResponsesMessageContentBlock, len(cm.Content.ContentBlocks))
				for i, block := range cm.Content.ContentBlocks {
					respBlocks[i] = ResponsesMessageContentBlock{
						Type:         responsesInputBlockType(block.Type),
						Text:         block.Text,
						CacheControl: block.CacheControl,
						GuardContent: block.GuardContent,
					}

					// Map image
					if block.ImageURLStruct != nil {
						respBlocks[i].ResponsesInputMessageContentBlockImage = &ResponsesInputMessageContentBlockImage{
							ImageURL: &block.ImageURLStruct.URL,
							Detail:   block.ImageURLStruct.Detail,
						}
					}

					// Map file
					if block.File != nil {
						respBlocks[i].Citations = block.Citations
						respBlocks[i].FileID = block.File.FileID
						respBlocks[i].ResponsesInputMessageContentBlockFile = &ResponsesInputMessageContentBlockFile{
							FileData:    block.File.FileData,
							FileContent: block.File.FileContent,
							FileURL:     block.File.FileURL,
							Filename:    block.File.Filename,
							FileType:    block.File.FileType,
						}
					}

					// Map audio
					if block.InputAudio != nil {
						format := ""
						if block.InputAudio.Format != nil {
							format = *block.InputAudio.Format
						}
						respBlocks[i].Audio = &ResponsesInputMessageContentBlockAudio{
							Data:   block.InputAudio.Data,
							Format: format,
						}
					}
				}
				rm.ResponsesToolMessage.Output = &ResponsesToolMessageOutputStruct{
					ResponsesFunctionToolCallOutputBlocks: respBlocks,
				}
			}
		}
	}

	messages = append(messages, rm)
	return messages
}

// ToChatMessages converts a slice of ResponsesMessages back to ChatMessages
// This handles the aggregation of function_call messages back into assistant messages with tool calls
// responsesBlocksWithoutToolChanges returns blocks with the Anthropic mid-conversation
// tool_addition / tool_removal entries removed. It returns the input slice unchanged when
// there is nothing to drop.
func responsesBlocksWithoutToolChanges(blocks []ResponsesMessageContentBlock) []ResponsesMessageContentBlock {
	drop := false
	for _, block := range blocks {
		if block.Type == ResponsesInputMessageContentBlockTypeToolAddition || block.Type == ResponsesInputMessageContentBlockTypeToolRemoval {
			drop = true
			break
		}
	}
	if !drop {
		return blocks
	}
	kept := make([]ResponsesMessageContentBlock, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == ResponsesInputMessageContentBlockTypeToolAddition || block.Type == ResponsesInputMessageContentBlockTypeToolRemoval {
			continue
		}
		kept = append(kept, block)
	}
	return kept
}

// labelsSignature reports whether token is a reasoning-token label carrying signature, as
// an item's encrypted_content may carry its content block's signature too.
func labelsSignature(token, signature string) bool {
	label, ok := ParseReasoningToken(token)
	return ok && signature != "" && label.Kind == ReasoningTokenKindSignature && label.Payload == signature
}

// claudeSignatureLabelled reports whether token is a labelled Claude thinking signature.
func claudeSignatureLabelled(token *string) bool {
	if token == nil {
		return false
	}
	kind, _, ok := ClaudeReasoningToken(*token)
	return ok && kind == ReasoningTokenKindSignature
}

// claudeThinkingDetail returns a Claude thinking item as Chat carries it, one reasoning.text
// detail whose signature is native, when the item's only signature is the Claude label in its
// encrypted_content: Bifrost's own items, and what clients rebuild from them. The text is the
// item's reasoning_text blocks, or its summary when it has none, each joined by a blank line.
func claudeThinkingDetail(rm *ResponsesMessage) (text, signature string, ok bool) {
	if rm.ResponsesReasoning == nil || rm.ResponsesReasoning.EncryptedContent == nil {
		return "", "", false
	}
	kind, signature, ok := ClaudeReasoningToken(*rm.ResponsesReasoning.EncryptedContent)
	if !ok || kind != ReasoningTokenKindSignature || signature == "" {
		return "", "", false
	}
	count := 0
	if rm.Content != nil {
		for _, block := range rm.Content.ContentBlocks {
			if block.Type != ResponsesOutputMessageContentTypeReasoning || block.Text == nil {
				continue
			}
			if block.Signature != nil && *block.Signature != "" {
				return "", "", false
			}
			if count > 0 {
				text += "\n\n"
			}
			text += *block.Text
			count++
		}
	}
	if count == 0 {
		for i, summary := range rm.ResponsesReasoning.Summary {
			if i > 0 {
				text += "\n\n"
			}
			text += summary.Text
		}
	}
	return text, signature, true
}

// chatConvertibleRolelessItem reports whether ToChatMessages has a chat rendering for a
// Responses item that arrives without a role.
func chatConvertibleRolelessItem(t ResponsesMessageType) bool {
	switch t {
	case ResponsesMessageTypeMessage, ResponsesMessageTypeFunctionCall,
		ResponsesMessageTypeFunctionCallOutput, ResponsesMessageTypeReasoning,
		ResponsesMessageTypeRefusal, ResponsesMessageTypeCustomToolCall,
		ResponsesMessageTypeCustomToolCallOutput:
		return true
	}
	return false
}

func ToChatMessages(rms []ResponsesMessage, sources *[]int) []ChatMessage {
	if len(rms) == 0 {
		return []ChatMessage{}
	}

	var chatMessages []ChatMessage
	var currentToolCalls []ChatAssistantMessageToolCall
	var pendingReasoning strings.Builder
	var pendingReasoningDetails []ChatReasoningDetails

	// attachPendingReasoning carries the buffered reasoning onto the next assistant turn so multi-turn flows via the Responses→Chat fallback don't 400 on DeepSeek thinking mode.
	attachPendingReasoning := func(msg *ChatAssistantMessage) {
		if pendingReasoning.Len() == 0 && len(pendingReasoningDetails) == 0 {
			return
		}
		if msg.Reasoning == nil && pendingReasoning.Len() > 0 {
			text := pendingReasoning.String()
			msg.Reasoning = &text
		}
		if len(pendingReasoningDetails) > 0 {
			msg.ReasoningDetails = append(msg.ReasoningDetails, pendingReasoningDetails...)
		}
		pendingReasoning.Reset()
		pendingReasoningDetails = nil
	}

	// textTurn is the index of an assistant text turn that the calls right after it belong to, or -1.
	textTurn := -1
	flushToolCalls := func() {
		if len(currentToolCalls) == 0 {
			return
		}
		// Copy to avoid shared slice header issues
		toolCallsCopy := append([]ChatAssistantMessageToolCall(nil), currentToolCalls...)
		currentToolCalls = nil
		if textTurn >= 0 && textTurn == len(chatMessages)-1 {
			assistant := chatMessages[textTurn].ChatAssistantMessage
			if assistant == nil {
				assistant = &ChatAssistantMessage{}
				chatMessages[textTurn].ChatAssistantMessage = assistant
			}
			assistant.ToolCalls = toolCallsCopy
			attachPendingReasoning(assistant)
			textTurn = -1
			return
		}
		assistant := &ChatAssistantMessage{ToolCalls: toolCallsCopy}
		attachPendingReasoning(assistant)
		chatMessages = append(chatMessages, ChatMessage{
			Role:                 ChatMessageRoleAssistant,
			ChatAssistantMessage: assistant,
		})
		if sources != nil {
			*sources = append(*sources, -1)
		}
		textTurn = -1
	}

	for idx, rm := range rms {
		// Chat Completions has no mid-conversation effort item; emitting it would produce a
		// roleless, contentless chat message.
		if rm.Type != nil && *rm.Type == ResponsesMessageTypeConfigurationUpdate {
			continue
		}
		// Typed items Chat Completions has no equivalent for (mcp_call, mcp_list_tools,
		// web_search_call, advisor_call, item_reference, ...) carry no role, and a roleless
		// chat message is rejected with a 400 by every OpenAI-compatible upstream, so they
		// are dropped. For an mcp_call standing for an Anthropic mcp_tool_result this drops
		// the tool output too, on purpose: a function-call rendering would need a matching
		// assistant tool_calls entry, which an orphan result does not have.
		if rm.Role == nil && rm.Type != nil && !chatConvertibleRolelessItem(*rm.Type) {
			continue
		}
		if rm.Type != nil && *rm.Type == ResponsesMessageTypeReasoning {
			// Buffer reasoning so it attaches to the next assistant message.
			if text, signature, ok := claudeThinkingDetail(&rm); ok {
				if pendingReasoning.Len() > 0 {
					pendingReasoning.WriteByte('\n')
				}
				pendingReasoning.WriteString(text)
				pendingReasoningDetails = append(pendingReasoningDetails, ChatReasoningDetails{
					ID:        rm.ID,
					Index:     len(pendingReasoningDetails),
					Type:      BifrostReasoningDetailsTypeText,
					Text:      new(text),
					Signature: new(signature),
				})
				continue
			}
			// Otherwise each block, summary and token goes out once: a signature on a content
			// block and labelled in encrypted_content too is the same token.
			contentText, contentSignature := false, ""
			if rm.Content != nil {
				for _, block := range rm.Content.ContentBlocks {
					if block.Type == ResponsesOutputMessageContentTypeReasoning && block.Text != nil {
						contentText = true
						if block.Signature != nil && contentSignature == "" {
							contentSignature = *block.Signature
						}
						if pendingReasoning.Len() > 0 {
							pendingReasoning.WriteByte('\n')
						}
						pendingReasoning.WriteString(*block.Text)
						pendingReasoningDetails = append(pendingReasoningDetails, ChatReasoningDetails{
							ID:        rm.ID,
							Index:     len(pendingReasoningDetails),
							Type:      BifrostReasoningDetailsTypeText,
							Text:      block.Text,
							Signature: block.Signature,
						})
					}
				}
			}
			if rm.ResponsesReasoning != nil {
				// Only a Claude item's summary repeats its text; elsewhere it is a field of its own.
				if !contentText || !claudeSignatureLabelled(rm.ResponsesReasoning.EncryptedContent) {
					for _, summary := range rm.ResponsesReasoning.Summary {
						summaryText := summary.Text
						pendingReasoningDetails = append(pendingReasoningDetails, ChatReasoningDetails{
							ID:      rm.ID,
							Index:   len(pendingReasoningDetails),
							Type:    BifrostReasoningDetailsTypeSummary,
							Summary: &summaryText,
						})
					}
				}
				if enc := rm.ResponsesReasoning.EncryptedContent; enc != nil && !labelsSignature(*enc, contentSignature) {
					pendingReasoningDetails = append(pendingReasoningDetails, ChatReasoningDetails{
						ID:    rm.ID,
						Index: len(pendingReasoningDetails),
						Type:  BifrostReasoningDetailsTypeEncrypted,
						Data:  rm.ResponsesReasoning.EncryptedContent,
					})
				}
			}
			continue
		}

		// Handle function_call messages - collect them for aggregation
		if rm.Type != nil && *rm.Type == ResponsesMessageTypeFunctionCall {
			if rm.ResponsesToolMessage != nil {
				tc := ChatAssistantMessageToolCall{
					Type: Ptr("function"),
				}

				if rm.ResponsesToolMessage.CallID != nil {
					tc.ID = rm.ResponsesToolMessage.CallID
				}

				tc.Function = ChatAssistantMessageToolCallFunction{}
				if rm.ResponsesToolMessage.Name != nil {
					tc.Function.Name = rm.ResponsesToolMessage.Name
				}
				if rm.ResponsesToolMessage.Arguments != nil {
					tc.Function.Arguments = *rm.ResponsesToolMessage.Arguments
				}

				currentToolCalls = append(currentToolCalls, tc)
			}
			continue
		}
		if rm.Type != nil && *rm.Type == ResponsesMessageTypeCustomToolCall {
			if rm.ResponsesToolMessage != nil {
				tc := ChatAssistantMessageToolCall{
					Type:   Ptr(string(ChatToolTypeCustom)),
					ID:     rm.ResponsesToolMessage.CallID,
					Custom: &ChatAssistantMessageToolCallCustom{Name: rm.ResponsesToolMessage.Name},
				}
				if rm.ResponsesToolMessage.ResponsesCustomToolCall != nil {
					tc.Custom.Input = rm.ResponsesToolMessage.ResponsesCustomToolCall.Input
				}
				currentToolCalls = append(currentToolCalls, tc)
			}
			continue
		}

		// If we have collected tool calls, create an assistant message with them
		flushToolCalls()

		// Convert regular message
		cm := ChatMessage{}

		// Set role
		if rm.Role != nil {
			switch *rm.Role {
			case ResponsesInputMessageRoleAssistant:
				cm.Role = ChatMessageRoleAssistant
			case ResponsesInputMessageRoleUser:
				cm.Role = ChatMessageRoleUser
			case ResponsesInputMessageRoleSystem:
				cm.Role = ChatMessageRoleSystem
			case ResponsesInputMessageRoleDeveloper:
				cm.Role = ChatMessageRoleDeveloper
			}
		}

		// Handle special message types
		if rm.Type != nil {
			switch *rm.Type {
			case ResponsesMessageTypeFunctionCallOutput, ResponsesMessageTypeCustomToolCallOutput:
				cm.Role = ChatMessageRoleTool
				if rm.ResponsesToolMessage != nil && rm.ResponsesToolMessage.CallID != nil {
					cm.ChatToolMessage = &ChatToolMessage{
						ToolCallID: rm.ResponsesToolMessage.CallID,
					}

					// Both spellings the Responses surface uses for a failed tool
					// result collapse to the chat surface's single bool. Mirrors
					// the same pair the Anthropic Responses converter treats as
					// is_error (providers/anthropic/responses.go).
					if rm.ResponsesToolMessage.Error.IsError() ||
						(rm.Status != nil && *rm.Status == "incomplete") {
						cm.ChatToolMessage.IsError = Ptr(true)
					}

					// Extract content from ResponsesFunctionToolCallOutput if present
					// This is needed because OpenAI Responses API uses an "output" field
					// which is stored in ResponsesFunctionToolCallOutput
					if rm.ResponsesToolMessage.Output != nil {
						if rm.Content == nil {
							rm.Content = &ResponsesMessageContent{}
						}
						// If Content is not already set, extract from ResponsesFunctionToolCallOutput
						if rm.Content.ContentStr == nil && rm.Content.ContentBlocks == nil {
							if rm.ResponsesToolMessage.Output.ResponsesToolCallOutputStr != nil {
								rm.Content.ContentStr = rm.ResponsesToolMessage.Output.ResponsesToolCallOutputStr
							} else if rm.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks != nil {
								rm.Content.ContentBlocks = rm.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks
							}
						}
					}
				}
			case ResponsesMessageTypeRefusal:
				cm.ChatAssistantMessage = &ChatAssistantMessage{}
				// Extract refusal from content blocks or ContentStr
				if rm.Content != nil {
					if rm.Content.ContentBlocks != nil {
						// Look for refusal content block
						for _, block := range rm.Content.ContentBlocks {
							if block.Type == ResponsesOutputMessageContentTypeRefusal && block.ResponsesOutputMessageContentRefusal != nil {
								refusalText := block.ResponsesOutputMessageContentRefusal.Refusal
								cm.ChatAssistantMessage.Refusal = &refusalText
								break
							}
						}
					} else if rm.Content.ContentStr != nil {
						// Fallback to ContentStr for backward compatibility
						cm.ChatAssistantMessage.Refusal = rm.Content.ContentStr
					}
				}
			}
		}

		// Convert content (skip for refusal messages since refusal is already extracted)
		if rm.Content != nil && (rm.Type == nil || *rm.Type != ResponsesMessageTypeRefusal) {
			if rm.Content.ContentStr != nil ||
				(len(rm.Content.ContentBlocks) == 1 &&
					(rm.Content.ContentBlocks[0].Type == ResponsesInputMessageContentBlockTypeText || rm.Content.ContentBlocks[0].Type == ResponsesOutputMessageContentTypeText)) {
				if rm.Content.ContentStr != nil {
					cm.Content = &ChatMessageContent{
						ContentStr: rm.Content.ContentStr,
					}
				} else {
					cm.Content = &ChatMessageContent{
						ContentStr: rm.Content.ContentBlocks[0].Text,
					}
				}
			} else if rm.Content.ContentBlocks != nil {
				// Chat has no tool_addition / tool_removal content part, so the blocks are dropped
				// here rather than forwarded as an unknown type the OpenAI-shaped wire rejects. A
				// message left with nothing to say is skipped entirely.
				contentBlocks := responsesBlocksWithoutToolChanges(rm.Content.ContentBlocks)
				if len(contentBlocks) == 0 && len(rm.Content.ContentBlocks) > 0 {
					continue
				}
				chatBlocks := make([]ChatContentBlock, len(contentBlocks))
				for i, block := range contentBlocks {
					// Map ResponsesMessageContentBlockType to ChatContentBlockType
					var chatBlockType ChatContentBlockType
					switch block.Type {
					case ResponsesInputMessageContentBlockTypeText:
						chatBlockType = ChatContentBlockTypeText // "input_text" -> "text"
					case ResponsesOutputMessageContentTypeText:
						// Replayed assistant text. The single-part short-circuit above
						// already treats this as plain text; without the case here a
						// multi-part assistant turn falls through to the default and
						// carries the Responses-only "output_text" spelling onto the
						// chat surface, which has no such content part.
						chatBlockType = ChatContentBlockTypeText // "output_text" -> "text"
					case ResponsesInputMessageContentBlockTypeImage:
						chatBlockType = ChatContentBlockTypeImage // "input_image" -> "image_url"
					case ResponsesInputMessageContentBlockTypeFile:
						chatBlockType = ChatContentBlockTypeFile // "input_file" -> "file"
					case ResponsesInputMessageContentBlockTypeAudio:
						chatBlockType = ChatContentBlockTypeInputAudio // "input_audio" -> "input_audio" (same)
					default:
						// For unknown types, fall back to direct conversion
						chatBlockType = ChatContentBlockType(block.Type)
					}

					chatBlocks[i] = ChatContentBlock{
						Type:         chatBlockType,
						Text:         block.Text,
						GuardContent: block.GuardContent,
					}

					// Convert specific block types
					if block.ResponsesInputMessageContentBlockImage != nil {
						chatBlocks[i].ImageURLStruct = &ChatInputImage{
							Detail: block.ResponsesInputMessageContentBlockImage.Detail,
						}
						if block.ResponsesInputMessageContentBlockImage.ImageURL != nil {
							chatBlocks[i].ImageURLStruct.URL = *block.ResponsesInputMessageContentBlockImage.ImageURL
						}
					}
					if block.ResponsesInputMessageContentBlockFile != nil {
						chatBlocks[i].Citations = block.Citations
						chatBlocks[i].File = &ChatInputFile{
							FileData:    block.ResponsesInputMessageContentBlockFile.FileData,
							FileContent: block.ResponsesInputMessageContentBlockFile.FileContent,
							FileURL:     block.ResponsesInputMessageContentBlockFile.FileURL,
							Filename:    block.ResponsesInputMessageContentBlockFile.Filename,
							FileType:    block.ResponsesInputMessageContentBlockFile.FileType,
							FileID:      block.FileID,
						}
					}
					// Either input_audio shape: the nested object, or a flat audio_url data URL.
					// A file_id-only block has no bytes to inline and keeps no InputAudio.
					if data, format, ok := block.InlineAudio(); ok {
						chatBlocks[i].InputAudio = &ChatInputAudio{
							Data: data,
						}
						if format != "" {
							chatBlocks[i].InputAudio.Format = &format
						}
					}
				}
				cm.Content = &ChatMessageContent{
					ContentBlocks: chatBlocks,
				}
			}
		}

		// Attach any buffered reasoning to assistant turns (regardless of
		// whether they also carry tool calls or just text content).
		if cm.Role == ChatMessageRoleAssistant && (pendingReasoning.Len() > 0 || len(pendingReasoningDetails) > 0) {
			if cm.ChatAssistantMessage == nil {
				cm.ChatAssistantMessage = &ChatAssistantMessage{}
			}
			attachPendingReasoning(cm.ChatAssistantMessage)
		}

		// A role:"tool" message carries a tool's result, so unlike an assistant
		// message it has no meaning without content -- OpenAI's Chat Completions API
		// requires the field. A function_call_output can legitimately carry no body
		// though: Anthropic marks `content` optional on a tool_result block, so a void
		// tool, an errored tool with no body, and an explicit empty content array all
		// arrive here with nothing to convert. Left alone, ChatMessageContent's
		// omitempty then drops the key entirely and the tool message goes out as
		// {"role":"tool","tool_call_id":"..."}.
		//
		// Backfilled here, after the content conversion above, rather than at any one
		// ingress: this is the layer that owns the chat wire contract, so it covers
		// every producer of an empty tool output at once. Seeding the empty string
		// further upstream would also rewrite the Bedrock Converse wire from
		// `"content":[]` to `"content":[{"text":""}]`, and an empty text block is a
		// shape Anthropic rejects.
		if cm.Role == ChatMessageRoleTool &&
			(cm.Content == nil || (cm.Content.ContentStr == nil && len(cm.Content.ContentBlocks) == 0)) {
			cm.Content = &ChatMessageContent{ContentStr: Ptr("")}
		}

		chatMessages = append(chatMessages, cm)
		if sources != nil {
			*sources = append(*sources, idx)
		}
		textTurn = -1
		if cm.Role == ChatMessageRoleAssistant && (cm.ChatAssistantMessage == nil || cm.ChatAssistantMessage.Refusal == nil) {
			textTurn = len(chatMessages) - 1
		}
	}

	// Handle any remaining tool calls at the end
	flushToolCalls()

	return chatMessages
}

func (cu *BifrostLLMUsage) ToResponsesResponseUsage() *ResponsesResponseUsage {
	if cu == nil {
		return nil
	}

	usage := &ResponsesResponseUsage{
		Estimation:     cu.Estimation,
		InputTokens:    cu.PromptTokens,
		OutputTokens:   cu.CompletionTokens,
		TotalTokens:    cu.TotalTokens,
		Cost:           cu.Cost,
		CostInUsdTicks: cu.CostInUsdTicks,

		InputTokensExplicitZero:  cu.PromptTokensExplicitZero,
		OutputTokensExplicitZero: cu.CompletionTokensExplicitZero,
	}

	if cu.PromptTokensDetails != nil {
		usage.InputTokensDetails = &ResponsesResponseInputTokens{
			TextTokens:              cu.PromptTokensDetails.TextTokens,
			AudioTokens:             cu.PromptTokensDetails.AudioTokens,
			ImageTokens:             cu.PromptTokensDetails.ImageTokens,
			CachedReadTokens:        cu.PromptTokensDetails.CachedReadTokens,
			CachedWriteTokens:       cu.PromptTokensDetails.CachedWriteTokens,
			CachedWriteTokenDetails: cu.PromptTokensDetails.CachedWriteTokenDetails,

			StandardSpeechAudioTokens: cu.PromptTokensDetails.StandardSpeechAudioTokens,
			CustomSpeechAudioTokens:   cu.PromptTokensDetails.CustomSpeechAudioTokens,
		}
	}
	if cu.CompletionTokensDetails != nil {
		usage.OutputTokensDetails = &ResponsesResponseOutputTokens{
			TextTokens:               cu.CompletionTokensDetails.TextTokens,
			AcceptedPredictionTokens: cu.CompletionTokensDetails.AcceptedPredictionTokens,
			AudioTokens:              cu.CompletionTokensDetails.AudioTokens,
			ReasoningTokens:          cu.CompletionTokensDetails.ReasoningTokens,
			RejectedPredictionTokens: cu.CompletionTokensDetails.RejectedPredictionTokens,
			CitationTokens:           cu.CompletionTokensDetails.CitationTokens,
			NumSearchQueries:         cu.CompletionTokensDetails.NumSearchQueries,

			StandardSpeechAudioTokens: cu.CompletionTokensDetails.StandardSpeechAudioTokens,
			CustomSpeechAudioTokens:   cu.CompletionTokensDetails.CustomSpeechAudioTokens,
		}
	}
	usage.ToolUsage = cu.ToolUsage.DeepCopy()
	usage.Iterations = slices.Clone(cu.Iterations)
	usage.Avatar = cu.Avatar.DeepCopy()

	return usage
}

func (ru *ResponsesResponseUsage) ToBifrostLLMUsage() *BifrostLLMUsage {
	if ru == nil {
		return nil
	}

	usage := &BifrostLLMUsage{
		Estimation:       ru.Estimation,
		PromptTokens:     ru.InputTokens,
		CompletionTokens: ru.OutputTokens,
		TotalTokens:      ru.TotalTokens,
		Cost:             ru.Cost,
		CostInUsdTicks:   ru.CostInUsdTicks,

		PromptTokensExplicitZero:     ru.InputTokensExplicitZero,
		CompletionTokensExplicitZero: ru.OutputTokensExplicitZero,
	}

	if ru.InputTokensDetails != nil {
		usage.PromptTokensDetails = &ChatPromptTokensDetails{
			TextTokens:              ru.InputTokensDetails.TextTokens,
			AudioTokens:             ru.InputTokensDetails.AudioTokens,
			ImageTokens:             ru.InputTokensDetails.ImageTokens,
			CachedReadTokens:        ru.InputTokensDetails.CachedReadTokens,
			CachedWriteTokens:       ru.InputTokensDetails.CachedWriteTokens,
			CachedWriteTokenDetails: ru.InputTokensDetails.CachedWriteTokenDetails,

			StandardSpeechAudioTokens: ru.InputTokensDetails.StandardSpeechAudioTokens,
			CustomSpeechAudioTokens:   ru.InputTokensDetails.CustomSpeechAudioTokens,
		}
	}
	if ru.OutputTokensDetails != nil {
		usage.CompletionTokensDetails = &ChatCompletionTokensDetails{
			TextTokens:               ru.OutputTokensDetails.TextTokens,
			AcceptedPredictionTokens: ru.OutputTokensDetails.AcceptedPredictionTokens,
			AudioTokens:              ru.OutputTokensDetails.AudioTokens,
			ImageTokens:              ru.OutputTokensDetails.ImageTokens,
			ReasoningTokens:          ru.OutputTokensDetails.ReasoningTokens,
			RejectedPredictionTokens: ru.OutputTokensDetails.RejectedPredictionTokens,
			CitationTokens:           ru.OutputTokensDetails.CitationTokens,
			NumSearchQueries:         ru.OutputTokensDetails.NumSearchQueries,

			StandardSpeechAudioTokens: ru.OutputTokensDetails.StandardSpeechAudioTokens,
			CustomSpeechAudioTokens:   ru.OutputTokensDetails.CustomSpeechAudioTokens,
		}
	}
	usage.ToolUsage = ru.ToolUsage.DeepCopy()
	usage.Iterations = slices.Clone(ru.Iterations) // advisor passes are priced from these, so they survive the round trip
	usage.Avatar = ru.Avatar.DeepCopy()

	return usage
}

// NormalizedUsage folds whichever family's usage a settled response carries into
// the canonical BifrostLLMUsage shape, so the logging plugin and the tracer read
// token counts from one place and cannot disagree.
//
// Streaming requests do not reach here: they settle through the accumulator and
// carry usage on the accumulated result instead.
//
// The returned value may alias the response's own usage; callers that retain it
// past the request should DeepCopy.
func (r *BifrostResponse) NormalizedUsage() *BifrostLLMUsage {
	if r == nil {
		return nil
	}
	switch {
	case r.TextCompletionResponse != nil && r.TextCompletionResponse.Usage != nil:
		return r.TextCompletionResponse.Usage
	case r.ChatResponse != nil && r.ChatResponse.Usage != nil:
		return r.ChatResponse.Usage
	case r.ResponsesResponse != nil && r.ResponsesResponse.Usage != nil:
		return r.ResponsesResponse.Usage.ToBifrostLLMUsage()
	case r.CompactionResponse != nil && r.CompactionResponse.Usage != nil:
		return r.CompactionResponse.Usage.ToBifrostLLMUsage()
	case r.EmbeddingResponse != nil && r.EmbeddingResponse.Usage != nil:
		return r.EmbeddingResponse.Usage
	case r.RerankResponse != nil && r.RerankResponse.Usage != nil:
		return r.RerankResponse.Usage
	case r.DecisionResponse != nil && r.DecisionResponse.Usage != nil:
		return r.DecisionResponse.Usage
	case r.TranscriptionResponse != nil && r.TranscriptionResponse.Usage != nil:
		u := r.TranscriptionResponse.Usage
		out := &BifrostLLMUsage{}
		if u.InputTokens != nil {
			out.PromptTokens = *u.InputTokens
		}
		if u.OutputTokens != nil {
			out.CompletionTokens = *u.OutputTokens
		}
		if u.TotalTokens != nil {
			out.TotalTokens = *u.TotalTokens
		}
		// Derive on zero as well as nil: some providers report total_tokens: 0
		// alongside real counts. Matches the speech branch below.
		if out.TotalTokens == 0 {
			out.TotalTokens = out.PromptTokens + out.CompletionTokens
		}
		if d := u.InputTokenDetails; d != nil {
			out.PromptTokensDetails = &ChatPromptTokensDetails{
				TextTokens:  d.TextTokens,
				AudioTokens: d.AudioTokens,
			}
		}
		return out
	case r.SpeechResponse != nil && r.SpeechResponse.Usage != nil:
		u := r.SpeechResponse.Usage
		out := &BifrostLLMUsage{
			PromptTokens:     u.InputTokens,
			CompletionTokens: u.OutputTokens,
			TotalTokens:      u.TotalTokens,
		}
		if out.TotalTokens == 0 {
			out.TotalTokens = out.PromptTokens + out.CompletionTokens
		}
		return out
	case r.ImageGenerationResponse != nil && r.ImageGenerationResponse.Usage != nil:
		u := r.ImageGenerationResponse.Usage
		out := &BifrostLLMUsage{
			PromptTokens:     u.InputTokens,
			CompletionTokens: u.OutputTokens,
		}
		if u.TotalTokens > 0 {
			out.TotalTokens = u.TotalTokens
		} else {
			out.TotalTokens = out.PromptTokens + out.CompletionTokens
		}
		return out
	case r.PassthroughResponse != nil && r.PassthroughResponse.PassthroughUsage != nil:
		return r.PassthroughResponse.PassthroughUsage.LLMUsage
	}
	return nil
}

// =============================================================================
// REQUEST CONVERSION METHODS
// =============================================================================

// ToResponsesRequest converts a BifrostChatRequest to BifrostResponsesRequest format
func (cr *BifrostChatRequest) ToResponsesRequest() *BifrostResponsesRequest {
	if cr == nil {
		return &BifrostResponsesRequest{}
	}

	brr := &BifrostResponsesRequest{
		Provider:  cr.Provider,
		Model:     cr.Model,
		Fallbacks: cr.Fallbacks, // Copy fallbacks as-is
	}

	// Convert Input messages using existing ChatMessage.ToResponsesMessages()
	var allResponsesMessages []ResponsesMessage
	var customCallIDs map[string]struct{}
	for _, chatMsg := range cr.Input {
		msg := &chatMsg
		if chatMsg.Role == ChatMessageRoleTool {
			// A function_call_output carries only the media every Responses provider reads.
			msg = ToolResultForResponses(msg)
		}
		responsesMessages := msg.ToResponsesMessages()
		for i := range responsesMessages {
			item := &responsesMessages[i]
			if item.Type == nil || item.ResponsesToolMessage == nil || item.CallID == nil {
				continue
			}
			switch *item.Type {
			case ResponsesMessageTypeCustomToolCall:
				if customCallIDs == nil {
					customCallIDs = make(map[string]struct{})
				}
				customCallIDs[*item.CallID] = struct{}{}
			case ResponsesMessageTypeFunctionCallOutput:
				// OpenAI pairs a custom_tool_call only with a custom_tool_call_output.
				if _, ok := customCallIDs[*item.CallID]; ok {
					item.Type = Ptr(ResponsesMessageTypeCustomToolCallOutput)
				}
			}
		}
		allResponsesMessages = append(allResponsesMessages, responsesMessages...)
	}
	brr.Input = allResponsesMessages

	// Convert Parameters
	if cr.Params != nil {
		brr.Params = &ResponsesParameters{
			// Map common fields
			ParallelToolCalls:    cr.Params.ParallelToolCalls,
			PromptCacheKey:       cr.Params.PromptCacheKey,
			PromptCacheRetention: cr.Params.PromptCacheRetention,
			PromptCacheOptions:   cr.Params.PromptCacheOptions,
			SafetyIdentifier:     cr.Params.SafetyIdentifier,
			ServiceTier:          cr.Params.ServiceTier,
			Store:                cr.Params.Store,
			Temperature:          cr.Params.Temperature,
			TopLogProbs:          cr.Params.TopLogProbs,
			TopP:                 cr.Params.TopP,
			User:                 cr.Params.User,
			ExtraParams:          cr.Params.ExtraParams,

			// Map specific fields
			MaxOutputTokens: cr.Params.MaxCompletionTokens, // max_completion_tokens -> max_output_tokens
			Metadata:        cr.Params.Metadata,
		}

		if cr.Params.LogProbs != nil && *cr.Params.LogProbs {
			brr.Params.Include = []string{ResponsesIncludeOutputTextLogProbs}
		}

		// Convert StreamOptions
		if cr.Params.StreamOptions != nil {
			brr.Params.StreamOptions = &ResponsesStreamOptions{
				IncludeObfuscation: cr.Params.StreamOptions.IncludeObfuscation,
			}
		}

		// Convert Tools using existing ChatTool.ToResponsesTool()
		if len(cr.Params.Tools) > 0 {
			responsesTools := make([]ResponsesTool, 0, len(cr.Params.Tools))
			for _, chatTool := range cr.Params.Tools {
				responsesTool := chatTool.ToResponsesTool()
				responsesTools = append(responsesTools, *responsesTool)
			}
			brr.Params.Tools = responsesTools
		}

		// Convert ToolChoice using existing ChatToolChoice.ToResponsesToolChoice()
		if cr.Params.ToolChoice != nil {
			responsesToolChoice := cr.Params.ToolChoice.ToResponsesToolChoice()
			brr.Params.ToolChoice = responsesToolChoice
		}

		// Handle Reasoning from reasoning_effort
		if cr.Params.Reasoning != nil && (cr.Params.Reasoning.Enabled != nil || cr.Params.Reasoning.Effort != nil || cr.Params.Reasoning.MaxTokens != nil || cr.Params.Reasoning.Type != nil || cr.Params.Reasoning.Mode != nil || cr.Params.Reasoning.Summary != nil || cr.Params.Reasoning.BlockBinding != nil) {
			brr.Params.Reasoning = &ResponsesParametersReasoning{
				Effort:       cr.Params.Reasoning.Effort,
				MaxTokens:    cr.Params.Reasoning.MaxTokens,
				Type:         cr.Params.Reasoning.Type,
				Mode:         cr.Params.Reasoning.Mode,
				Summary:      cr.Params.Reasoning.Summary,
				BlockBinding: cr.Params.Reasoning.BlockBinding,
			}
		}

		if format := ResponsesTextConfigFormatFromChatResponseFormat(cr.Params.ResponseFormat); format != nil {
			if brr.Params.Text == nil {
				brr.Params.Text = &ResponsesTextConfig{}
			}
			brr.Params.Text.Format = format
		}

		// Handle Verbosity
		if cr.Params.Verbosity != nil {
			if brr.Params.Text == nil {
				brr.Params.Text = &ResponsesTextConfig{}
			}
			brr.Params.Text.Verbosity = cr.Params.Verbosity
		}
	}

	brr.RawRequestBody = cr.RawRequestBody

	return brr
}

// ToChatRequest converts a BifrostResponsesRequest to BifrostChatRequest format
func (brr *BifrostResponsesRequest) ToChatRequest() *BifrostChatRequest {
	if brr == nil {
		return &BifrostChatRequest{}
	}
	brr = brr.HoistPerMessageEffort()

	bcr := &BifrostChatRequest{
		Provider:  brr.Provider,
		Model:     brr.Model,
		Fallbacks: brr.Fallbacks, // Copy fallbacks as-is
	}

	// Convert Input messages using existing ToChatMessages()
	bcr.Input = ToChatMessages(brr.Input, nil)

	// The Responses API carries its system prompt in the top-level `instructions` field rather than
	// as a message, and the Chat API has no equivalent - so without this it was dropped outright and
	// the request still succeeded, just ignoring the instruction. OpenAI defines `instructions` as
	// context inserted at the FRONT, so it leads even when Input already opens with a system turn.
	if brr.Params != nil && brr.Params.Instructions != nil && *brr.Params.Instructions != "" {
		bcr.Input = append([]ChatMessage{{
			Role:    ChatMessageRoleSystem,
			Content: &ChatMessageContent{ContentStr: brr.Params.Instructions},
		}}, bcr.Input...)
	}

	normalizeDeveloperRoleForChatFallback(bcr.Input)

	// Convert Parameters
	if brr.Params != nil {
		bcr.Params = &ChatParameters{
			// Map common fields
			ParallelToolCalls:    brr.Params.ParallelToolCalls,
			PromptCacheKey:       brr.Params.PromptCacheKey,
			PromptCacheRetention: brr.Params.PromptCacheRetention,
			PromptCacheOptions:   brr.Params.PromptCacheOptions,
			SafetyIdentifier:     brr.Params.SafetyIdentifier,
			ServiceTier:          brr.Params.ServiceTier,
			Store:                brr.Params.Store,
			Temperature:          brr.Params.Temperature,
			TopLogProbs:          brr.Params.TopLogProbs,
			TopP:                 brr.Params.TopP,
			ExtraParams:          brr.Params.ExtraParams,

			// Map specific fields
			MaxCompletionTokens: brr.Params.MaxOutputTokens, // max_output_tokens -> max_completion_tokens
			Metadata:            brr.Params.Metadata,
		}

		// Convert StreamOptions
		if brr.Params.StreamOptions != nil {
			bcr.Params.StreamOptions = &ChatStreamOptions{
				IncludeObfuscation: brr.Params.StreamOptions.IncludeObfuscation,
				IncludeUsage:       Ptr(true), // Default for Chat API
			}
		}

		// Responses -> Chat fallback only supports function tools in a valid chat shape.
		bcr.Params.Tools = sanitizeResponsesToolsForChatFallback(brr.Params.Tools)

		// Convert ToolChoice using existing ResponsesToolChoice.ToChatToolChoice()
		if brr.Params.ToolChoice != nil {
			chatToolChoice := brr.Params.ToolChoice.ToChatToolChoice()
			bcr.Params.ToolChoice = sanitizeChatToolChoiceForFallback(chatToolChoice, bcr.Params.Tools)
		}

		// Handle Reasoning from Reasoning
		if brr.Params.Reasoning != nil {
			bcr.Params.Reasoning = &ChatReasoning{
				Effort:       brr.Params.Reasoning.Effort,
				MaxTokens:    brr.Params.Reasoning.MaxTokens,
				Type:         brr.Params.Reasoning.Type,
				Mode:         brr.Params.Reasoning.Mode,
				Summary:      brr.Params.Reasoning.Summary,
				BlockBinding: brr.Params.Reasoning.BlockBinding,
			}
		}

		if rf := ChatResponseFormatFromResponsesFormat(brr.Params.Text.GetFormat()); rf != nil {
			bcr.Params.ResponseFormat = rf
		}

		// Handle Verbosity from Text config
		if brr.Params.Text != nil && brr.Params.Text.Verbosity != nil {
			bcr.Params.Verbosity = brr.Params.Text.Verbosity
		}
	}

	bcr.RawRequestBody = brr.RawRequestBody

	return bcr
}

func sanitizeResponsesToolsForChatFallback(tools []ResponsesTool) []ChatTool {
	if len(tools) == 0 {
		return nil
	}

	chatTools := make([]ChatTool, 0, len(tools))
	for _, responsesTool := range tools {
		if responsesTool.Type != ResponsesToolTypeFunction {
			continue
		}
		if responsesTool.Name == nil || strings.TrimSpace(*responsesTool.Name) == "" {
			continue
		}

		chatTool := responsesTool.ToChatTool()
		if chatTool == nil || chatTool.Function == nil || strings.TrimSpace(chatTool.Function.Name) == "" {
			continue
		}

		chatTool.Type = ChatToolTypeFunction
		chatTool.Custom = nil
		chatTools = append(chatTools, *chatTool)
	}

	if len(chatTools) == 0 {
		return nil
	}

	return chatTools
}

func normalizeDeveloperRoleForChatFallback(messages []ChatMessage) {
	for i := range messages {
		if messages[i].Role == ChatMessageRoleDeveloper {
			messages[i].Role = ChatMessageRoleSystem
		}
	}
}

func sanitizeChatToolChoiceForFallback(toolChoice *ChatToolChoice, tools []ChatTool) *ChatToolChoice {
	if toolChoice == nil {
		return nil
	}
	if len(tools) == 0 {
		return nil
	}

	validToolNames := make(map[string]struct{}, len(tools))
	for _, tool := range tools {
		if tool.Function != nil && strings.TrimSpace(tool.Function.Name) != "" {
			validToolNames[tool.Function.Name] = struct{}{}
		}
	}

	if toolChoice.ChatToolChoiceStruct != nil {
		switch toolChoice.ChatToolChoiceStruct.Type {
		case ChatToolChoiceTypeFunction:
			if toolChoice.ChatToolChoiceStruct.Function == nil {
				return nil
			}
			if _, ok := validToolNames[toolChoice.ChatToolChoiceStruct.Function.Name]; !ok {
				return nil
			}
		case ChatToolChoiceTypeAllowedTools, ChatToolChoiceTypeCustom:
			return nil
		}
	}

	return toolChoice
}

// =============================================================================
// RESPONSE CONVERSION METHODS
// =============================================================================

func responsesStatusFromChatFinishReason(finishReason string) (status string, incompleteDetails *ResponsesResponseIncompleteDetails, mapped bool) {
	switch finishReason {
	case string(BifrostFinishReasonLength):
		return "incomplete", &ResponsesResponseIncompleteDetails{Reason: ResponsesResponseIncompleteReasonMaxOutputTokens}, true
	case "content_filter", "guardrail_intervened":
		return "incomplete", &ResponsesResponseIncompleteDetails{Reason: ResponsesResponseIncompleteReasonContentFilter}, true
	case string(BifrostFinishReasonStop), string(BifrostFinishReasonToolCalls):
		return "completed", nil, true
	default:
		return "", nil, false
	}
}

// ResponsesStatusFromFinishReason maps a Bifrost finish reason to the Responses-API
// status and incomplete_details. mapped is false for reasons with no Responses
// equivalent, which should leave Status unset.
func ResponsesStatusFromFinishReason(finishReason string) (status string, incompleteDetails *ResponsesResponseIncompleteDetails, mapped bool) {
	return responsesStatusFromChatFinishReason(finishReason)
}

// MarkTruncatedOutputItem sets status "incomplete" on the last output item -- the one
// being generated when the turn was cut short -- matching OpenAI's truncated-turn shape.
func MarkTruncatedOutputItem(output []ResponsesMessage) {
	if len(output) == 0 {
		return
	}
	output[len(output)-1].Status = Ptr(ResponsesResponseStatusIncomplete)
}

func responsesStopReasonFromChatFinishReason(finishReason *string) *string {
	if finishReason == nil || *finishReason == "" {
		return nil
	}
	if _, _, mapped := responsesStatusFromChatFinishReason(*finishReason); !mapped {
		return nil
	}
	return Ptr(*finishReason)
}

func responsesTerminalFromChatFinishReason(finishReason *string) (eventType ResponsesStreamResponseType, status string, incompleteDetails *ResponsesResponseIncompleteDetails) {
	// Unknown/empty finish reasons preserve prior behavior: treat as completed.
	eventType = ResponsesStreamResponseTypeCompleted
	status = "completed"

	if finishReason == nil || *finishReason == "" {
		return eventType, status, nil
	}

	mappedStatus, mappedIncompleteDetails, mapped := responsesStatusFromChatFinishReason(*finishReason)
	if !mapped {
		return eventType, status, nil
	}

	if mappedStatus == "incomplete" {
		eventType = ResponsesStreamResponseTypeIncomplete
	}

	return eventType, mappedStatus, mappedIncompleteDetails
}

// chatFinishReasonFromResponses derives a Chat finish_reason from a Responses terminal state.
// Returns nil for non-terminal or unrecognized states so finish_reason stays unset.
func chatFinishReasonFromResponses(status *string, incompleteDetails *ResponsesResponseIncompleteDetails, stopReason *string, output []ResponsesMessage) *string {
	if status != nil && (*status == ResponsesResponseStatusInProgress || *status == ResponsesResponseStatusQueued) {
		return nil
	}

	if stopReason != nil && *stopReason != "" {
		if _, _, mapped := responsesStatusFromChatFinishReason(*stopReason); mapped {
			return Ptr(*stopReason)
		}
	}

	if incompleteDetails != nil {
		switch incompleteDetails.Reason {
		case ResponsesResponseIncompleteReasonMaxOutputTokens:
			return Ptr(string(BifrostFinishReasonLength))
		case ResponsesResponseIncompleteReasonContentFilter:
			return Ptr("content_filter")
		}
	}

	if status != nil && *status == ResponsesResponseStatusCompleted {
		for _, item := range output {
			if item.Type != nil && (*item.Type == ResponsesMessageTypeFunctionCall || *item.Type == ResponsesMessageTypeCustomToolCall) {
				return Ptr(string(BifrostFinishReasonToolCalls))
			}
		}
		return Ptr(string(BifrostFinishReasonStop))
	}

	return nil
}

// ToBifrostResponsesResponse converts the BifrostChatResponse to BifrostResponsesResponse format
// This converts Chat-style fields (Choices) to Responses API format
func (cr *BifrostChatResponse) ToBifrostResponsesResponse() *BifrostResponsesResponse {
	if cr == nil {
		return nil
	}

	// Create new BifrostResponsesResponse from Chat fields
	responsesResp := &BifrostResponsesResponse{
		ID:            Ptr(cr.ID),
		Object:        "response",
		CreatedAt:     cr.Created,
		Model:         cr.Model,
		ServiceTier:   cr.ServiceTier,
		Speed:         cr.Speed,
		InferenceGeo:  cr.InferenceGeo,
		Citations:     cr.Citations,
		SearchResults: cr.SearchResults,
		Videos:        cr.Videos,
	}

	// Convert Choices to Output messages
	var outputMessages []ResponsesMessage
	for _, choice := range cr.Choices {
		if choice.ChatNonStreamResponseChoice != nil && choice.ChatNonStreamResponseChoice.Message != nil {
			// Convert ChatMessage to ResponsesMessages
			responsesMessages := choice.ChatNonStreamResponseChoice.Message.ToResponsesMessages()
			outputMessages = append(outputMessages, responsesMessages...)
		}
	}

	if len(outputMessages) > 0 {
		responsesResp.Output = outputMessages
	}

	// Convert Usage if needed
	if cr.Usage != nil {
		responsesResp.Usage = cr.Usage.ToResponsesResponseUsage()
	}

	// Map finish reason to Responses status.
	hasCompletedFinishReason := false
	for _, choice := range cr.Choices {
		if choice.FinishReason == nil || *choice.FinishReason == "" {
			continue
		}
		status, incompleteDetails, mapped := responsesStatusFromChatFinishReason(*choice.FinishReason)
		if !mapped {
			continue
		}
		if status == "incomplete" {
			responsesResp.Status = Ptr(status)
			responsesResp.IncompleteDetails = incompleteDetails
			responsesResp.StopReason = responsesStopReasonFromChatFinishReason(choice.FinishReason)
			responsesResp.StopSequence, responsesResp.StopDetails = choice.StopSequence, choice.StopDetails
			hasCompletedFinishReason = false
			break
		}
		if responsesResp.StopReason == nil {
			responsesResp.StopReason = responsesStopReasonFromChatFinishReason(choice.FinishReason)
			responsesResp.StopSequence, responsesResp.StopDetails = choice.StopSequence, choice.StopDetails
		}
		hasCompletedFinishReason = true
	}
	if responsesResp.Status == nil && hasCompletedFinishReason {
		responsesResp.Status = Ptr("completed")
	}

	// Copy other relevant fields
	responsesResp.ExtraFields = cr.ExtraFields
	responsesResp.ExtraFields.RequestType = ResponsesRequest

	return responsesResp
}

// ResponsesIncludeOutputTextLogProbs is the Responses include entry that returns token logprobs.
const ResponsesIncludeOutputTextLogProbs = "message.output_text.logprobs"

// chatLogProbsFromResponsesMessage collects one output message's output_text token logprobs.
func chatLogProbsFromResponsesMessage(msg *ResponsesMessage) *BifrostLogProbs {
	if msg.Type == nil || *msg.Type != ResponsesMessageTypeMessage || msg.Content == nil {
		return nil
	}
	var content []ContentLogProb
	for _, block := range msg.Content.ContentBlocks {
		if block.ResponsesOutputMessageContentText == nil {
			continue
		}
		for _, lp := range block.ResponsesOutputMessageContentText.LogProbs {
			content = append(content, ContentLogProb(lp))
		}
	}
	if len(content) == 0 {
		return nil
	}
	return &BifrostLogProbs{Content: content}
}

// chatLogProbsFromTextLogProbs converts one output_text block's logprobs; empty yields nil.
func chatLogProbsFromTextLogProbs(logprobs []ResponsesOutputMessageContentTextLogProb) *BifrostLogProbs {
	if len(logprobs) == 0 {
		return nil
	}
	content := make([]ContentLogProb, len(logprobs))
	for i, lp := range logprobs {
		content[i] = ContentLogProb(lp)
	}
	return &BifrostLogProbs{Content: content}
}

// ToBifrostChatResponse converts a BifrostResponsesResponse to BifrostChatResponse format
// This converts Responses API format to Chat-style fields (Choices)
func (responsesResp *BifrostResponsesResponse) ToBifrostChatResponse() *BifrostChatResponse {
	if responsesResp == nil {
		return nil
	}

	// Create new BifrostChatResponse from Responses fields
	chatResp := &BifrostChatResponse{
		Created:       responsesResp.CreatedAt,
		Object:        "chat.completion",
		Model:         responsesResp.Model,
		ServiceTier:   responsesResp.ServiceTier,
		Speed:         responsesResp.Speed,
		InferenceGeo:  responsesResp.InferenceGeo,
		Citations:     responsesResp.Citations,
		SearchResults: responsesResp.SearchResults,
		Videos:        responsesResp.Videos,
	}

	if responsesResp.ID != nil {
		chatResp.ID = *responsesResp.ID
	}

	// Create Choices from ResponsesResponse
	if len(responsesResp.Output) > 0 {
		// Convert ResponsesMessages back to ChatMessages
		var sources []int
		chatMessages := ToChatMessages(responsesResp.Output, &sources)

		finishReason := chatFinishReasonFromResponses(responsesResp.Status, responsesResp.IncompleteDetails, responsesResp.StopReason, responsesResp.Output)

		// Create choices from chat messages
		choices := make([]BifrostResponseChoice, 0, len(chatMessages))
		for i, chatMsg := range chatMessages {
			choice := BifrostResponseChoice{
				Index:        i,
				FinishReason: finishReason,
				StopSequence: responsesResp.StopSequence,
				StopDetails:  responsesResp.StopDetails,
				ChatNonStreamResponseChoice: &ChatNonStreamResponseChoice{
					Message:    &chatMsg,
					StopString: responsesResp.StopSequence,
				},
			}
			if src := sources[i]; src >= 0 {
				choice.LogProbs = chatLogProbsFromResponsesMessage(&responsesResp.Output[src])
			}
			choices = append(choices, choice)
		}

		chatResp.Choices = choices
	}

	// Convert Usage if needed
	if responsesResp.Usage != nil {
		// Map Responses usage to Chat usage
		chatResp.Usage = responsesResp.Usage.ToBifrostLLMUsage()
		chatResp.Usage.ToolUsage = chatResp.Usage.ToolUsage.withoutZeroImageGen()
	}

	// Copy other relevant fields
	chatResp.ExtraFields = responsesResp.ExtraFields
	chatResp.ExtraFields.RequestType = ChatCompletionRequest
	chatResp.ExtraFields.Provider = responsesResp.ExtraFields.Provider

	return chatResp
}

// ChatToResponsesStreamState tracks state during Chat-to-Responses streaming conversion
type ChatToResponsesStreamState struct {
	ToolArgumentBuffers   map[string]string   // Maps tool call ID to accumulated argument JSON
	ItemIDs               map[string]string   // Maps tool call ID to item ID
	ToolCallNames         map[string]string   // Maps tool call ID to tool name
	ToolCallIndexToID     map[uint16]string   // Maps tool call index to tool call ID (for lookups when ID is missing)
	MessageID             *string             // Message ID from first chunk
	Model                 *string             // Model name
	CreatedAt             int                 // Timestamp for created_at consistency
	HasEmittedCreated     bool                // Whether we've emitted response.created
	HasEmittedInProgress  bool                // Whether we've emitted response.in_progress
	TextItemAdded         bool                // Whether text item has been added
	TextItemClosed        bool                // Whether text item has been closed
	TextItemHasContent    bool                // Whether text item has received any content deltas
	TextBuffer            strings.Builder     // Accumulated text deltas for output_text.done/content_part.done
	TextOutputIndex       int                 // Output index assigned to the text/message item
	ReasoningItemAdded    bool                // Whether the reasoning item has been opened
	ReasoningItemClosed   bool                // Whether the reasoning item has been closed
	ReasoningOutputIndex  int                 // Output index assigned to the reasoning item
	ReasoningBuffer       strings.Builder     // Accumulated reasoning deltas for reasoning output_item.done
	CurrentOutputIndex    int                 // Current output index counter
	ToolCallOutputIndices map[string]int      // Maps tool call ID to output index
	SequenceNumber        int                 // Monotonic sequence number across all chunks
	ServiceTier           *BifrostServiceTier // Served tier from the latest chunk that carried one
	Speed                 *string             // Served speed from the latest chunk that carried one
	InferenceGeo          *string             // Served inference geo from the latest chunk that carried one
	// Search metadata can arrive on a frame that yields no Responses event.
	citations            []string
	searchResults        []SearchResult
	seenSearchURLs       map[string]struct{}
	seenCitations        map[string]struct{}
	emittedCitations     int
	emittedSearchResults int
}

// chatToResponsesStreamStatePool provides a pool for ChatToResponsesStreamState objects.
var chatToResponsesStreamStatePool = sync.Pool{
	New: func() interface{} {
		return &ChatToResponsesStreamState{
			ToolArgumentBuffers:   make(map[string]string),
			ItemIDs:               make(map[string]string),
			ToolCallNames:         make(map[string]string),
			ToolCallIndexToID:     make(map[uint16]string),
			CreatedAt:             int(time.Now().Unix()),
			CurrentOutputIndex:    0,
			ToolCallOutputIndices: make(map[string]int),
			SequenceNumber:        0,
			HasEmittedCreated:     false,
			HasEmittedInProgress:  false,
			TextItemAdded:         false,
			TextItemClosed:        false,
			TextItemHasContent:    false,
			TextBuffer:            strings.Builder{},
		}
	},
}

// AcquireChatToResponsesStreamState gets a ChatToResponsesStreamState from the pool.
func AcquireChatToResponsesStreamState() *ChatToResponsesStreamState {
	state := chatToResponsesStreamStatePool.Get().(*ChatToResponsesStreamState)
	// Clear maps (they're already initialized from New or previous flush)
	// Only initialize if nil (shouldn't happen, but defensive)
	if state.ToolArgumentBuffers == nil {
		state.ToolArgumentBuffers = make(map[string]string)
	} else {
		clear(state.ToolArgumentBuffers)
	}
	if state.ItemIDs == nil {
		state.ItemIDs = make(map[string]string)
	} else {
		clear(state.ItemIDs)
	}
	if state.ToolCallNames == nil {
		state.ToolCallNames = make(map[string]string)
	} else {
		clear(state.ToolCallNames)
	}
	if state.ToolCallIndexToID == nil {
		state.ToolCallIndexToID = make(map[uint16]string)
	} else {
		clear(state.ToolCallIndexToID)
	}
	if state.ToolCallOutputIndices == nil {
		state.ToolCallOutputIndices = make(map[string]int)
	} else {
		clear(state.ToolCallOutputIndices)
	}
	// Reset other fields
	state.CurrentOutputIndex = 0
	state.MessageID = nil
	state.Model = nil
	state.CreatedAt = int(time.Now().Unix())
	state.HasEmittedCreated = false
	state.HasEmittedInProgress = false
	state.TextItemAdded = false
	state.TextItemClosed = false
	state.TextItemHasContent = false
	state.TextBuffer = strings.Builder{}
	state.TextOutputIndex = 0
	state.ReasoningItemAdded = false
	state.ReasoningItemClosed = false
	state.ReasoningOutputIndex = 0
	state.ReasoningBuffer = strings.Builder{}
	state.SequenceNumber = 0
	state.ServiceTier = nil
	state.Speed = nil
	state.InferenceGeo = nil
	return state
}

// ReleaseChatToResponsesStreamState returns a ChatToResponsesStreamState to the pool.
func ReleaseChatToResponsesStreamState(state *ChatToResponsesStreamState) {
	if state != nil {
		// Clear maps before returning to pool
		if state.ToolArgumentBuffers != nil {
			clear(state.ToolArgumentBuffers)
		}
		if state.ItemIDs != nil {
			clear(state.ItemIDs)
		}
		if state.ToolCallNames != nil {
			clear(state.ToolCallNames)
		}
		if state.ToolCallIndexToID != nil {
			clear(state.ToolCallIndexToID)
		}
		if state.ToolCallOutputIndices != nil {
			clear(state.ToolCallOutputIndices)
		}
		// Reset other fields
		state.CurrentOutputIndex = 0
		state.MessageID = nil
		state.Model = nil
		state.CreatedAt = int(time.Now().Unix())
		state.HasEmittedCreated = false
		state.HasEmittedInProgress = false
		state.TextItemAdded = false
		state.TextItemClosed = false
		state.TextItemHasContent = false
		state.TextBuffer = strings.Builder{}
		state.TextOutputIndex = 0
		state.ReasoningItemAdded = false
		state.ReasoningItemClosed = false
		state.ReasoningOutputIndex = 0
		state.ReasoningBuffer = strings.Builder{}
		state.SequenceNumber = 0
		state.ServiceTier = nil
		state.Speed = nil
		state.InferenceGeo = nil
		state.citations = nil
		state.searchResults = nil
		state.seenSearchURLs = nil
		state.seenCitations = nil
		state.emittedCitations = 0
		state.emittedSearchResults = 0
		chatToResponsesStreamStatePool.Put(state)
	}
}

// ToBifrostResponsesStreamResponse converts the BifrostChatResponse from Chat streaming format to Responses streaming format
// This converts Chat stream chunks (Choices with Deltas) to BifrostResponsesStreamResponse format
// Returns a slice of responses to support cases where a single event produces multiple responses
func (cr *BifrostChatResponse) ToBifrostResponsesStreamResponse(state *ChatToResponsesStreamState) []*BifrostResponsesStreamResponse {
	if cr == nil || state == nil {
		return nil
	}

	// OpenAI sends the served tier on every chunk and Anthropic-shaped upstreams on
	// only some, so remember the latest one seen for the terminal response, including
	// from a chunk that carries no choices.
	if cr.ServiceTier != nil {
		state.ServiceTier = cr.ServiceTier
	}
	if cr.Speed != nil {
		state.Speed = cr.Speed
	}
	if cr.InferenceGeo != nil {
		state.InferenceGeo = cr.InferenceGeo
	}

	for _, url := range cr.Citations {
		if _, seen := state.seenCitations[url]; seen {
			continue
		}
		if state.seenCitations == nil {
			state.seenCitations = make(map[string]struct{}, len(cr.Citations))
		}
		state.seenCitations[url] = struct{}{}
		state.citations = append(state.citations, url)
	}
	// Full-mode streams can repeat the same source with refreshed metadata.
	// Preserve the first result for each URL, in order. URL-less entries have no shared identity.
	for _, result := range cr.SearchResults {
		if result.URL != "" {
			if _, seen := state.seenSearchURLs[result.URL]; seen {
				continue
			}
			if state.seenSearchURLs == nil {
				state.seenSearchURLs = make(map[string]struct{}, len(cr.SearchResults))
			}
			state.seenSearchURLs[result.URL] = struct{}{}
		}
		state.searchResults = append(state.searchResults, result)
	}

	// If no choices to convert, return early
	if len(cr.Choices) == 0 {
		return nil
	}

	// Convert first streaming choice to BifrostResponsesStreamResponse
	// Note: Chat API typically has one choice per chunk in streaming
	choice := cr.Choices[0]
	var delta *ChatStreamResponseChoiceDelta
	if choice.ChatStreamResponseChoice != nil {
		delta = choice.ChatStreamResponseChoice.Delta
	}
	if delta == nil {
		if choice.FinishReason == nil {
			return nil
		}
		// Some OpenAI-compatible upstreams send their terminal chunk as
		// {"delta":null,"finish_reason":"stop"} (or omit "delta" entirely).
		// Fall through with an empty delta so the finish_reason handling below
		// still runs and emits the Completed/Incomplete event with usage/stop_reason.
		delta = &ChatStreamResponseChoiceDelta{}
	}

	var responses []*BifrostResponsesStreamResponse

	// Store message ID and model from first chunk
	if state.MessageID == nil && cr.ID != "" {
		state.MessageID = &cr.ID
	}
	if state.Model == nil && cr.Model != "" {
		state.Model = &cr.Model
	}

	// Emit lifecycle events on first chunk with role
	if delta.Role != nil && !state.HasEmittedCreated {
		// Emit response.created
		response := &BifrostResponsesResponse{
			ID:        state.MessageID,
			CreatedAt: state.CreatedAt,
		}
		responses = append(responses, &BifrostResponsesStreamResponse{
			Type:           ResponsesStreamResponseTypeCreated,
			SequenceNumber: state.SequenceNumber,
			Response:       response,
			ExtraFields:    cr.ExtraFields,
		})
		state.SequenceNumber++
		state.HasEmittedCreated = true

		// Emit response.in_progress
		response = &BifrostResponsesResponse{
			ID:        state.MessageID,
			CreatedAt: state.CreatedAt,
		}
		responses = append(responses, &BifrostResponsesStreamResponse{
			Type:           ResponsesStreamResponseTypeInProgress,
			SequenceNumber: state.SequenceNumber,
			Response:       response,
			ExtraFields:    cr.ExtraFields,
		})
		state.SequenceNumber++
		state.HasEmittedInProgress = true
	}

	// Handle different types of streaming content
	hasContent := delta.Content != nil && *delta.Content != ""
	hasReasoning := delta.Reasoning != nil && *delta.Reasoning != ""

	// closeReasoningItem brackets the reasoning block with an output_item.done so the
	// reverse converters emit a content_block_stop. Called before the text/tool blocks
	// open and at finish, so reasoning is fully closed before any other block starts —
	// a delta for an unclosed/overlapping block makes strict clients drop the stream.
	closeReasoningItem := func() {
		if !state.ReasoningItemAdded || state.ReasoningItemClosed {
			return
		}
		itemID := state.ItemIDs["reasoning"]
		reasoningText := state.ReasoningBuffer.String()
		reasoningType := ResponsesMessageTypeReasoning
		role := ResponsesInputMessageRoleAssistant
		doneItem := &ResponsesMessage{
			Type: &reasoningType,
			Role: &role,
			Content: &ResponsesMessageContent{
				ContentBlocks: []ResponsesMessageContentBlock{
					{Type: ResponsesOutputMessageContentTypeReasoning, Text: &reasoningText},
				},
			},
		}
		if itemID != "" {
			doneItem.ID = &itemID
		}
		responses = append(responses, &BifrostResponsesStreamResponse{
			Type:           ResponsesStreamResponseTypeOutputItemDone,
			SequenceNumber: state.SequenceNumber,
			OutputIndex:    Ptr(state.ReasoningOutputIndex),
			Item:           doneItem,
			ExtraFields:    cr.ExtraFields,
		})
		state.SequenceNumber++
		state.ReasoningItemClosed = true
	}

	// Reasoning streams before any text. Open a dedicated reasoning item so a proper
	// content_block_start (type=thinking) precedes every thinking delta; a bare delta
	// at an index no start opened makes strict clients (Claude Code) drop the stream.
	// Skip once closed: a reasoning chunk resuming after text/tool would emit a delta past its stop.
	if hasReasoning && !state.ReasoningItemClosed {
		if !state.ReasoningItemAdded {
			outputIndex := state.CurrentOutputIndex
			state.CurrentOutputIndex++
			var itemID string
			if state.MessageID == nil {
				itemID = fmt.Sprintf("item_%d_reasoning", outputIndex)
			} else {
				itemID = fmt.Sprintf("msg_%s_reasoning", *state.MessageID)
			}
			state.ItemIDs["reasoning"] = itemID
			state.ReasoningOutputIndex = outputIndex

			reasoningType := ResponsesMessageTypeReasoning
			role := ResponsesInputMessageRoleAssistant
			item := &ResponsesMessage{
				ID:   &itemID,
				Type: &reasoningType,
				Role: &role,
				Content: &ResponsesMessageContent{
					ContentBlocks: []ResponsesMessageContentBlock{},
				},
			}
			responses = append(responses, &BifrostResponsesStreamResponse{
				Type:           ResponsesStreamResponseTypeOutputItemAdded,
				SequenceNumber: state.SequenceNumber,
				OutputIndex:    Ptr(outputIndex),
				Item:           item,
				ExtraFields:    cr.ExtraFields,
			})
			state.SequenceNumber++
			state.ReasoningItemAdded = true
		}

		state.ReasoningBuffer.WriteString(*delta.Reasoning)
		itemID := state.ItemIDs["reasoning"]
		reasoningDelta := &BifrostResponsesStreamResponse{
			Type:           ResponsesStreamResponseTypeReasoningSummaryTextDelta,
			SequenceNumber: state.SequenceNumber,
			OutputIndex:    Ptr(state.ReasoningOutputIndex),
			Delta:          delta.Reasoning,
			ExtraFields:    cr.ExtraFields,
		}
		if itemID != "" {
			reasoningDelta.ItemID = &itemID
		}
		responses = append(responses, reasoningDelta)
		state.SequenceNumber++
	}

	// Text content delta. Reasoning (if any) is closed first so blocks never overlap.
	// Content that arrives after a tool call closed the text item is dropped: that item
	// already sent output_item.done, so another delta on it is a malformed stream.
	if hasContent && !state.TextItemClosed {
		closeReasoningItem()

		if !state.TextItemAdded {
			outputIndex := state.CurrentOutputIndex
			state.CurrentOutputIndex++
			state.TextOutputIndex = outputIndex
			// Generate stable ID for text item
			var itemID string
			if state.MessageID == nil {
				itemID = fmt.Sprintf("item_%d", outputIndex)
			} else {
				itemID = fmt.Sprintf("msg_%s_item_%d", *state.MessageID, outputIndex)
			}
			state.ItemIDs["text"] = itemID

			messageType := ResponsesMessageTypeMessage
			role := ResponsesInputMessageRoleAssistant

			item := &ResponsesMessage{
				ID:   &itemID,
				Type: &messageType,
				Role: &role,
				Content: &ResponsesMessageContent{
					ContentBlocks: []ResponsesMessageContentBlock{},
				},
			}

			responses = append(responses, &BifrostResponsesStreamResponse{
				Type:           ResponsesStreamResponseTypeOutputItemAdded,
				SequenceNumber: state.SequenceNumber,
				OutputIndex:    Ptr(outputIndex),
				ContentIndex:   Ptr(0),
				Item:           item,
				ExtraFields:    cr.ExtraFields,
			})
			state.SequenceNumber++
			state.TextItemAdded = true

			// Emit content_part.added with empty output_text part
			emptyText := ""
			part := &ResponsesMessageContentBlock{
				Type: ResponsesOutputMessageContentTypeText,
				Text: &emptyText,
				ResponsesOutputMessageContentText: &ResponsesOutputMessageContentText{
					LogProbs:    []ResponsesOutputMessageContentTextLogProb{},
					Annotations: []ResponsesOutputMessageContentTextAnnotation{},
				},
			}
			responses = append(responses, &BifrostResponsesStreamResponse{
				Type:           ResponsesStreamResponseTypeContentPartAdded,
				SequenceNumber: state.SequenceNumber,
				OutputIndex:    Ptr(outputIndex),
				ContentIndex:   Ptr(0),
				ItemID:         &itemID,
				Part:           part,
				ExtraFields:    cr.ExtraFields,
			})
			state.SequenceNumber++
		}

		itemID := state.ItemIDs["text"]
		contentDelta := *delta.Content
		state.TextBuffer.WriteString(contentDelta)

		response := &BifrostResponsesStreamResponse{
			Type:           ResponsesStreamResponseTypeOutputTextDelta,
			SequenceNumber: state.SequenceNumber,
			OutputIndex:    Ptr(state.TextOutputIndex),
			ContentIndex:   Ptr(0),
			Delta:          &contentDelta,
			LogProbs:       []ResponsesOutputMessageContentTextLogProb{},
			ExtraFields:    cr.ExtraFields,
		}
		if itemID != "" {
			response.ItemID = &itemID
		}
		responses = append(responses, response)
		state.SequenceNumber++
		state.TextItemHasContent = true
	}

	if len(delta.ToolCalls) > 0 {
		// Tool call delta - handle function call arguments
		toolCall := delta.ToolCalls[0] // Take first tool call
		contentIndex := 1              // Tool calls use content_index:1

		// Determine tool call ID: use ID if present, otherwise look up by index
		var toolCallID string
		if toolCall.ID != nil && *toolCall.ID != "" {
			toolCallID = *toolCall.ID
		} else {
			// Look up ID by index for subsequent chunks that don't include the ID
			if id, exists := state.ToolCallIndexToID[toolCall.Index]; exists {
				toolCallID = id
			} else {
				// No ID and no mapping found - skip this chunk
				// This can happen if the stream is malformed or out of order
				return responses
			}
		}

		// Check if this is a new tool call (only when ID is present)
		if toolCall.ID != nil && *toolCall.ID != "" {
			if _, exists := state.ToolCallOutputIndices[toolCallID]; !exists {
				// Close reasoning item so its thinking block is bracketed before the tool block.
				closeReasoningItem()
				// Close text item if still open and has content
				if state.TextItemAdded && !state.TextItemClosed && state.TextItemHasContent {
					outputIndex := state.TextOutputIndex
					itemID := state.ItemIDs["text"]

					finalText := state.TextBuffer.String()
					responses = append(responses, &BifrostResponsesStreamResponse{
						Type:           ResponsesStreamResponseTypeOutputTextDone,
						SequenceNumber: state.SequenceNumber,
						OutputIndex:    Ptr(outputIndex),
						ContentIndex:   Ptr(0),
						ItemID:         &itemID,
						Text:           &finalText,
						LogProbs:       []ResponsesOutputMessageContentTextLogProb{},
						ExtraFields:    cr.ExtraFields,
					})
					state.SequenceNumber++

					// Emit content_part.done
					part := &ResponsesMessageContentBlock{
						Type: ResponsesOutputMessageContentTypeText,
						Text: &finalText,
						ResponsesOutputMessageContentText: &ResponsesOutputMessageContentText{
							LogProbs:    []ResponsesOutputMessageContentTextLogProb{},
							Annotations: []ResponsesOutputMessageContentTextAnnotation{},
						},
					}
					responses = append(responses, &BifrostResponsesStreamResponse{
						Type:           ResponsesStreamResponseTypeContentPartDone,
						SequenceNumber: state.SequenceNumber,
						OutputIndex:    Ptr(outputIndex),
						ContentIndex:   Ptr(0),
						ItemID:         &itemID,
						Part:           part,
						ExtraFields:    cr.ExtraFields,
					})
					state.SequenceNumber++

					// Emit output_item.done
					statusCompleted := "completed"
					messageType := ResponsesMessageTypeMessage
					role := ResponsesInputMessageRoleAssistant
					textType := ResponsesOutputMessageContentTypeText
					doneItem := &ResponsesMessage{
						Type:   &messageType,
						Role:   &role,
						Status: &statusCompleted,
						Content: &ResponsesMessageContent{
							ContentBlocks: []ResponsesMessageContentBlock{
								{
									Type: textType,
									Text: &finalText,
									ResponsesOutputMessageContentText: &ResponsesOutputMessageContentText{
										LogProbs:    []ResponsesOutputMessageContentTextLogProb{},
										Annotations: []ResponsesOutputMessageContentTextAnnotation{},
									},
								},
							},
						},
					}
					if itemID != "" {
						doneItem.ID = &itemID
					}
					responses = append(responses, &BifrostResponsesStreamResponse{
						Type:           ResponsesStreamResponseTypeOutputItemDone,
						SequenceNumber: state.SequenceNumber,
						OutputIndex:    Ptr(outputIndex),
						ContentIndex:   Ptr(0),
						Item:           doneItem,
						ExtraFields:    cr.ExtraFields,
					})
					state.SequenceNumber++
					state.TextItemClosed = true
				}

				// Assign new output index for tool call
				outputIndex := state.CurrentOutputIndex
				if outputIndex == 0 {
					outputIndex = 1 // Skip 0 if text is using it
				}
				state.CurrentOutputIndex = outputIndex + 1
				state.ToolCallOutputIndices[toolCallID] = outputIndex

				// Store tool call info and index mapping
				state.ItemIDs[toolCallID] = toolCallID
				state.ToolCallIndexToID[toolCall.Index] = toolCallID
				if toolCall.Function.Name != nil {
					state.ToolCallNames[toolCallID] = *toolCall.Function.Name
				}

				// Initialize argument buffer
				state.ToolArgumentBuffers[toolCallID] = ""

				// Emit output_item.added for function call
				statusInProgress := "in_progress"
				item := &ResponsesMessage{
					ID:     &toolCallID,
					Type:   Ptr(ResponsesMessageTypeFunctionCall),
					Status: &statusInProgress,
					ResponsesToolMessage: &ResponsesToolMessage{
						CallID:    &toolCallID,
						Name:      toolCall.Function.Name,
						Arguments: Ptr(""), // Arguments will be filled by deltas
					},
				}

				responses = append(responses, &BifrostResponsesStreamResponse{
					Type:           ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: state.SequenceNumber,
					OutputIndex:    Ptr(outputIndex),
					ContentIndex:   Ptr(contentIndex),
					Item:           item,
					ExtraFields:    cr.ExtraFields,
				})
				state.SequenceNumber++
			}
		}

		// Accumulate and emit function call arguments delta
		// This works for both chunks with ID and chunks without ID (using looked-up ID)
		if toolCall.Function.Arguments != "" {
			outputIndex := state.ToolCallOutputIndices[toolCallID]
			state.ToolArgumentBuffers[toolCallID] += toolCall.Function.Arguments

			itemID := state.ItemIDs[toolCallID]
			response := &BifrostResponsesStreamResponse{
				Type:           ResponsesStreamResponseTypeFunctionCallArgumentsDelta,
				SequenceNumber: state.SequenceNumber,
				OutputIndex:    Ptr(outputIndex),
				ContentIndex:   Ptr(contentIndex),
				Delta:          &toolCall.Function.Arguments,
				ExtraFields:    cr.ExtraFields,
			}
			if itemID != "" {
				response.ItemID = &itemID
			}
			responses = append(responses, response)
			state.SequenceNumber++
		}
	}

	if delta.Refusal != nil && *delta.Refusal != "" {
		// Refusal delta
		response := &BifrostResponsesStreamResponse{
			Type:           ResponsesStreamResponseTypeRefusalDelta,
			SequenceNumber: state.SequenceNumber,
			OutputIndex:    Ptr(0),
			Refusal:        delta.Refusal,
			ExtraFields:    cr.ExtraFields,
		}
		responses = append(responses, response)
		state.SequenceNumber++
	}

	// Check if this is a completion chunk with finish_reason
	if choice.FinishReason != nil {
		terminalEventType, terminalStatus, terminalIncompleteDetails := responsesTerminalFromChatFinishReason(choice.FinishReason)

		// Close reasoning item if the stream ends while it is still open (reasoning-only
		// or reasoning cut short), so the thinking block is bracketed by a content_block_stop.
		closeReasoningItem()

		// Close text item if still open (regardless of whether it has content, to support reasoning-only responses)
		if state.TextItemAdded && !state.TextItemClosed {
			outputIndex := state.TextOutputIndex
			itemID := state.ItemIDs["text"]

			finalText := state.TextBuffer.String()
			responses = append(responses, &BifrostResponsesStreamResponse{
				Type:           ResponsesStreamResponseTypeOutputTextDone,
				SequenceNumber: state.SequenceNumber,
				OutputIndex:    Ptr(outputIndex),
				ContentIndex:   Ptr(0),
				ItemID:         &itemID,
				Text:           &finalText,
				LogProbs:       []ResponsesOutputMessageContentTextLogProb{},
				ExtraFields:    cr.ExtraFields,
			})
			state.SequenceNumber++

			// Emit content_part.done
			part := &ResponsesMessageContentBlock{
				Type: ResponsesOutputMessageContentTypeText,
				Text: &finalText,
				ResponsesOutputMessageContentText: &ResponsesOutputMessageContentText{
					LogProbs:    []ResponsesOutputMessageContentTextLogProb{},
					Annotations: []ResponsesOutputMessageContentTextAnnotation{},
				},
			}
			responses = append(responses, &BifrostResponsesStreamResponse{
				Type:           ResponsesStreamResponseTypeContentPartDone,
				SequenceNumber: state.SequenceNumber,
				OutputIndex:    Ptr(outputIndex),
				ContentIndex:   Ptr(0),
				ItemID:         &itemID,
				Part:           part,
				ExtraFields:    cr.ExtraFields,
			})
			state.SequenceNumber++

			// Emit output_item.done
			statusFinal := terminalStatus
			messageType := ResponsesMessageTypeMessage
			role := ResponsesInputMessageRoleAssistant
			textType := ResponsesOutputMessageContentTypeText
			doneItem := &ResponsesMessage{
				Type:   &messageType,
				Role:   &role,
				Status: &statusFinal,
				Content: &ResponsesMessageContent{
					ContentBlocks: []ResponsesMessageContentBlock{
						{
							Type: textType,
							Text: &finalText,
							ResponsesOutputMessageContentText: &ResponsesOutputMessageContentText{
								LogProbs:    []ResponsesOutputMessageContentTextLogProb{},
								Annotations: []ResponsesOutputMessageContentTextAnnotation{},
							},
						},
					},
				},
			}
			if itemID != "" {
				doneItem.ID = &itemID
			}
			responses = append(responses, &BifrostResponsesStreamResponse{
				Type:           ResponsesStreamResponseTypeOutputItemDone,
				SequenceNumber: state.SequenceNumber,
				OutputIndex:    Ptr(outputIndex),
				ContentIndex:   Ptr(0),
				Item:           doneItem,
				ExtraFields:    cr.ExtraFields,
			})
			state.SequenceNumber++
			state.TextItemClosed = true
		}

		// Close any open tool call items and emit function_call_arguments.done
		for toolCallID, args := range state.ToolArgumentBuffers {
			if args != "" {
				outputIndex := state.ToolCallOutputIndices[toolCallID]
				itemID := state.ItemIDs[toolCallID]
				contentIndex := 1 // Tool calls use content_index:1
				argsCopy := args
				// Emit function_call_arguments.done with full arguments (no item field, just item_id and arguments)
				response := &BifrostResponsesStreamResponse{
					Type:           ResponsesStreamResponseTypeFunctionCallArgumentsDone,
					SequenceNumber: state.SequenceNumber,
					OutputIndex:    Ptr(outputIndex),
					ContentIndex:   Ptr(contentIndex),
					Arguments:      &argsCopy,
					ExtraFields:    cr.ExtraFields,
				}
				if itemID != "" {
					response.ItemID = &itemID
				}
				responses = append(responses, response)
				state.SequenceNumber++

				// Emit output_item.done for function call
				statusFinal := terminalStatus
				messageType := ResponsesMessageTypeFunctionCall
				callName, hasName := state.ToolCallNames[toolCallID]
				var callNamePtr *string
				if hasName && callName != "" {
					callNamePtr = &callName
				}
				argsValue := args
				outputItemDone := &ResponsesMessage{
					Type:   &messageType,
					Status: &statusFinal,
					ResponsesToolMessage: &ResponsesToolMessage{
						CallID:    &toolCallID,
						Name:      callNamePtr,
						Arguments: &argsValue,
					},
				}
				if itemID != "" {
					outputItemDone.ID = &itemID
				}
				responses = append(responses, &BifrostResponsesStreamResponse{
					Type:           ResponsesStreamResponseTypeOutputItemDone,
					SequenceNumber: state.SequenceNumber,
					OutputIndex:    Ptr(outputIndex),
					ContentIndex:   Ptr(contentIndex),
					Item:           outputItemDone,
					ExtraFields:    cr.ExtraFields,
				})
				state.SequenceNumber++
			}
		}

		// Emit terminal response event.
		var usage *ResponsesResponseUsage
		if cr.Usage != nil {
			usage = cr.Usage.ToResponsesResponseUsage()
		}

		responseStatus := terminalStatus

		response := &BifrostResponsesResponse{
			ID:                state.MessageID,
			CreatedAt:         state.CreatedAt,
			Usage:             usage,
			Status:            &responseStatus,
			StopReason:        responsesStopReasonFromChatFinishReason(choice.FinishReason),
			StopSequence:      choice.StopSequence,
			StopDetails:       choice.StopDetails,
			IncompleteDetails: terminalIncompleteDetails,
			ServiceTier:       state.ServiceTier,
			Speed:             state.Speed,
			InferenceGeo:      state.InferenceGeo,
			Citations:         state.citations,
			SearchResults:     state.searchResults,
		}

		if state.Model != nil {
			response.Model = *state.Model
		}
		var allOutput []ResponsesMessage

		// Reasoning first (output index 0), mirroring the non-streaming converter's ordering.
		if state.ReasoningItemAdded {
			reasoningType := ResponsesMessageTypeReasoning
			role := ResponsesInputMessageRoleAssistant
			reasoningText := state.ReasoningBuffer.String()
			itemID := state.ItemIDs["reasoning"]
			rMsg := ResponsesMessage{
				Type: &reasoningType,
				Role: &role,
				Content: &ResponsesMessageContent{
					ContentBlocks: []ResponsesMessageContentBlock{
						{Type: ResponsesOutputMessageContentTypeReasoning, Text: &reasoningText},
					},
				},
			}
			if itemID != "" {
				rMsg.ID = &itemID
			}
			allOutput = append(allOutput, rMsg)
		}

		if state.TextItemAdded {
			statusFinal := terminalStatus
			messageType := ResponsesMessageTypeMessage
			role := ResponsesInputMessageRoleAssistant
			textType := ResponsesOutputMessageContentTypeText
			finalText := state.TextBuffer.String()
			itemID := state.ItemIDs["text"]

			msg := ResponsesMessage{
				Type:   &messageType,
				Role:   &role,
				Status: &statusFinal,
				Content: &ResponsesMessageContent{
					ContentBlocks: []ResponsesMessageContentBlock{
						{
							Type: textType,
							Text: &finalText,
							ResponsesOutputMessageContentText: &ResponsesOutputMessageContentText{
								LogProbs:    []ResponsesOutputMessageContentTextLogProb{},
								Annotations: []ResponsesOutputMessageContentTextAnnotation{},
							},
						},
					},
				},
			}
			if itemID != "" {
				msg.ID = &itemID
			}
			allOutput = append(allOutput, msg)
		}

		// Collect tool call IDs sorted by outputIndex for deterministic order
		type toolCallEntry struct {
			toolCallID  string
			outputIndex int
		}
		var toolCallEntries []toolCallEntry
		for toolCallID, outputIndex := range state.ToolCallOutputIndices {
			toolCallEntries = append(toolCallEntries, toolCallEntry{toolCallID: toolCallID, outputIndex: outputIndex})
		}
		sort.Slice(toolCallEntries, func(i, j int) bool {
			return toolCallEntries[i].outputIndex < toolCallEntries[j].outputIndex
		})

		for _, entry := range toolCallEntries {
			toolCallID := entry.toolCallID
			statusFinal := terminalStatus
			messageType := ResponsesMessageTypeFunctionCall
			callName, hasName := state.ToolCallNames[toolCallID]
			var callNamePtr *string
			if hasName && callName != "" {
				callNamePtr = &callName
			}
			args := state.ToolArgumentBuffers[toolCallID]
			fcMsg := ResponsesMessage{
				Type:   &messageType,
				Status: &statusFinal,
				ResponsesToolMessage: &ResponsesToolMessage{
					CallID:    &toolCallID,
					Name:      callNamePtr,
					Arguments: &args,
				},
			}
			itemID := state.ItemIDs[toolCallID]
			if itemID != "" {
				fcMsg.ID = &itemID
			}
			allOutput = append(allOutput, fcMsg)
		}

		if len(allOutput) > 0 {
			response.Output = allOutput
		}

		responses = append(responses, &BifrostResponsesStreamResponse{
			Type:           terminalEventType,
			SequenceNumber: state.SequenceNumber,
			Response:       response,
			ExtraFields:    cr.ExtraFields,
		})
		state.SequenceNumber++
	}

	// Emit each source once as it becomes available and keep the complete set on the terminal response.
	if len(responses) > 0 {
		first := responses[0]
		first.Citations = slices.Clone(state.citations[state.emittedCitations:])
		first.SearchResults = slices.Clone(state.searchResults[state.emittedSearchResults:])
		for i := range first.SearchResults {
			r := &first.SearchResults[i]
			r.Date = clonePtr(r.Date)
			r.LastUpdated = clonePtr(r.LastUpdated)
			r.Snippet = clonePtr(r.Snippet)
			r.Source = clonePtr(r.Source)
		}
		state.emittedCitations = len(state.citations)
		state.emittedSearchResults = len(state.searchResults)
	}
	for _, resp := range responses {
		resp.ExtraFields.RequestType = ResponsesStreamRequest
		resp.Videos = cr.Videos
	}

	return responses
}

// chatToolCallIndex maps a Responses output index to a chat tool call index, the way the
// function call events do: a leading reasoning item takes output index 0.
func chatToolCallIndex(outputIndex *int) uint16 {
	if outputIndex != nil && *outputIndex > 0 {
		return uint16(*outputIndex - 1)
	}
	return 0
}

// ToBifrostChatResponse converts a BifrostResponsesStreamResponse chunk to a BifrostChatResponse (chat.completion.chunk).
func (rsr *BifrostResponsesStreamResponse) ToBifrostChatResponse() *BifrostChatResponse {
	if rsr == nil {
		return nil
	}

	extraFields := rsr.ExtraFields
	extraFields.RequestType = ChatCompletionStreamRequest

	resp := &BifrostChatResponse{
		Object:        "chat.completion.chunk",
		ExtraFields:   extraFields,
		SearchResults: rsr.SearchResults,
		Videos:        rsr.Videos,
		Citations:     rsr.Citations,
	}

	if rsr.Response != nil {
		if rsr.Response.ID != nil {
			resp.ID = *rsr.Response.ID
		}
		resp.Created = rsr.Response.CreatedAt
		resp.Model = rsr.Response.Model
		resp.ServiceTier = rsr.Response.ServiceTier
		resp.Speed = rsr.Response.Speed
		resp.InferenceGeo = rsr.Response.InferenceGeo
	}

	switch rsr.Type {
	case ResponsesStreamResponseTypeOutputTextDelta:
		resp.Choices = []BifrostResponseChoice{
			{
				Index:    0,
				LogProbs: chatLogProbsFromTextLogProbs(rsr.LogProbs),
				ChatStreamResponseChoice: &ChatStreamResponseChoice{
					Delta: &ChatStreamResponseChoiceDelta{
						Content: rsr.Delta,
					},
				},
			},
		}
		return resp

	case ResponsesStreamResponseTypeReasoningSummaryTextDelta:
		resp.Choices = []BifrostResponseChoice{
			{
				Index: 0,
				ChatStreamResponseChoice: &ChatStreamResponseChoice{
					Delta: &ChatStreamResponseChoiceDelta{
						Reasoning: rsr.Delta,
					},
				},
			},
		}
		return resp

	case ResponsesStreamResponseTypeRefusalDelta:
		resp.Choices = []BifrostResponseChoice{
			{
				Index: 0,
				ChatStreamResponseChoice: &ChatStreamResponseChoice{
					Delta: &ChatStreamResponseChoiceDelta{
						Refusal: rsr.Refusal,
					},
				},
			},
		}
		return resp

	case ResponsesStreamResponseTypeOutputItemAdded:
		if rsr.Item == nil || rsr.Item.Type == nil {
			resp.Choices = []BifrostResponseChoice{
				{
					Index: 0,
					ChatStreamResponseChoice: &ChatStreamResponseChoice{
						Delta: &ChatStreamResponseChoiceDelta{},
					},
				},
			}
			return resp
		}

		switch *rsr.Item.Type {
		case ResponsesMessageTypeFunctionCall:
			if rsr.Item.ResponsesToolMessage == nil {
				resp.Choices = []BifrostResponseChoice{
					{
						Index: 0,
						ChatStreamResponseChoice: &ChatStreamResponseChoice{
							Delta: &ChatStreamResponseChoiceDelta{},
						},
					},
				}
				return resp
			}
			funcType := "function"
			idx := chatToolCallIndex(rsr.OutputIndex)
			resp.Choices = []BifrostResponseChoice{
				{
					Index: 0,
					ChatStreamResponseChoice: &ChatStreamResponseChoice{
						Delta: &ChatStreamResponseChoiceDelta{
							ToolCalls: []ChatAssistantMessageToolCall{
								{
									Index: idx,
									Type:  &funcType,
									ID:    rsr.Item.ResponsesToolMessage.CallID,
									Function: ChatAssistantMessageToolCallFunction{
										Name: rsr.Item.ResponsesToolMessage.Name,
									},
								},
							},
						},
					},
				},
			}
			return resp

		case ResponsesMessageTypeCustomToolCall:
			if rsr.Item.ResponsesToolMessage == nil {
				resp.Choices = []BifrostResponseChoice{{Index: 0, ChatStreamResponseChoice: &ChatStreamResponseChoice{Delta: &ChatStreamResponseChoiceDelta{}}}}
				return resp
			}
			resp.Choices = []BifrostResponseChoice{{
				Index: 0,
				ChatStreamResponseChoice: &ChatStreamResponseChoice{Delta: &ChatStreamResponseChoiceDelta{
					ToolCalls: []ChatAssistantMessageToolCall{{
						Index:  chatToolCallIndex(rsr.OutputIndex),
						Type:   Ptr(string(ChatToolTypeCustom)),
						ID:     rsr.Item.ResponsesToolMessage.CallID,
						Custom: &ChatAssistantMessageToolCallCustom{Name: rsr.Item.ResponsesToolMessage.Name},
					}},
				}},
			}}
			return resp

		case ResponsesMessageTypeMessage:
			role := "assistant"
			resp.Choices = []BifrostResponseChoice{
				{
					Index: 0,
					ChatStreamResponseChoice: &ChatStreamResponseChoice{
						Delta: &ChatStreamResponseChoiceDelta{
							Role: &role,
						},
					},
				},
			}
			return resp

		default:
			// reasoning, file_search_call, web_search_call, etc. — no chat equivalent,
			// actual content arrives via separate delta events.
			resp.Choices = []BifrostResponseChoice{
				{
					Index: 0,
					ChatStreamResponseChoice: &ChatStreamResponseChoice{
						Delta: &ChatStreamResponseChoiceDelta{},
					},
				},
			}
			return resp
		}

	case ResponsesStreamResponseTypeFunctionCallArgumentsDelta:
		if rsr.Delta == nil {
			resp.Choices = []BifrostResponseChoice{
				{
					Index: 0,
					ChatStreamResponseChoice: &ChatStreamResponseChoice{
						Delta: &ChatStreamResponseChoiceDelta{},
					},
				},
			}
			return resp
		}
		idx := chatToolCallIndex(rsr.OutputIndex)

		resp.Choices = []BifrostResponseChoice{
			{
				Index: 0,
				ChatStreamResponseChoice: &ChatStreamResponseChoice{
					Delta: &ChatStreamResponseChoiceDelta{
						ToolCalls: []ChatAssistantMessageToolCall{
							{
								Index: idx,
								Function: ChatAssistantMessageToolCallFunction{
									Arguments: *rsr.Delta,
								},
							},
						},
					},
				},
			},
		}
		return resp

	case ResponsesStreamResponseTypeCustomToolCallInputDelta:
		delta := &ChatStreamResponseChoiceDelta{}
		if rsr.Delta != nil {
			delta.ToolCalls = []ChatAssistantMessageToolCall{{
				Index:  chatToolCallIndex(rsr.OutputIndex),
				Custom: &ChatAssistantMessageToolCallCustom{Input: *rsr.Delta},
			}}
		}
		resp.Choices = []BifrostResponseChoice{{Index: 0, ChatStreamResponseChoice: &ChatStreamResponseChoice{Delta: delta}}}
		return resp

	case ResponsesStreamResponseTypeCompleted, ResponsesStreamResponseTypeIncomplete:
		status := ResponsesResponseStatusCompleted
		fallback := string(BifrostFinishReasonStop)
		if rsr.Type == ResponsesStreamResponseTypeIncomplete {
			status = ResponsesResponseStatusIncomplete
			fallback = string(BifrostFinishReasonLength)
		}

		var (
			incompleteDetails *ResponsesResponseIncompleteDetails
			stopReason        *string
			stopSequence      *string
			stopDetails       *ResponsesStopDetails
			output            []ResponsesMessage
		)
		if rsr.Response != nil {
			incompleteDetails = rsr.Response.IncompleteDetails
			stopReason = rsr.Response.StopReason
			stopSequence, stopDetails = rsr.Response.StopSequence, rsr.Response.StopDetails
			output = rsr.Response.Output
			if rsr.Response.Usage != nil {
				resp.Usage = rsr.Response.Usage.ToBifrostLLMUsage()
				resp.Usage.ToolUsage = resp.Usage.ToolUsage.withoutZeroImageGen()
			}
		}

		finishReason := chatFinishReasonFromResponses(&status, incompleteDetails, stopReason, output)
		if finishReason == nil {
			finishReason = &fallback
		}

		resp.Choices = []BifrostResponseChoice{
			{
				Index:        0,
				FinishReason: finishReason,
				StopSequence: stopSequence,
				StopDetails:  stopDetails,
				ChatStreamResponseChoice: &ChatStreamResponseChoice{
					Delta: &ChatStreamResponseChoiceDelta{},
				},
			},
		}
		return resp

	default:
		// Lifecycle events (created, in_progress, content_part.added/done, output_text.done,
		// output_item.done, function_call_arguments.done, etc.) → empty chat chunk with no content.
		resp.Choices = []BifrostResponseChoice{
			{
				Index: 0,
				ChatStreamResponseChoice: &ChatStreamResponseChoice{
					Delta: &ChatStreamResponseChoiceDelta{},
				},
			},
		}
		return resp
	}
}

// =============================================================================
// RESPONSE CONVERSION METHODS
// =============================================================================

// ToBifrostTextCompletionResponse converts a BifrostChatResponse to a BifrostTextCompletionResponse
func (cr *BifrostChatResponse) ToBifrostTextCompletionResponse() *BifrostTextCompletionResponse {
	if cr == nil {
		return nil
	}

	if len(cr.Choices) == 0 {
		return &BifrostTextCompletionResponse{
			ID:                cr.ID,
			Model:             cr.Model,
			Created:           cr.Created,
			Object:            "text_completion",
			SystemFingerprint: cr.SystemFingerprint,
			Usage:             cr.Usage,
			ExtraFields: BifrostResponseExtraFields{
				RequestType:             TextCompletionRequest,
				ChunkIndex:              cr.ExtraFields.ChunkIndex,
				Provider:                cr.ExtraFields.Provider,
				OriginalModelRequested:  cr.ExtraFields.OriginalModelRequested,
				Latency:                 cr.ExtraFields.Latency,
				RawResponse:             cr.ExtraFields.RawResponse,
				RawResponseFormat:       cr.ExtraFields.RawResponseFormat,
				CacheDebug:              cr.ExtraFields.CacheDebug,
				GuardrailDebug:          cr.ExtraFields.GuardrailDebug,
				ProviderResponseHeaders: cr.ExtraFields.ProviderResponseHeaders,
			},
		}
	}

	choice := cr.Choices[0]

	// Handle streaming response choice
	if choice.ChatStreamResponseChoice != nil && choice.ChatStreamResponseChoice.Delta != nil {
		return &BifrostTextCompletionResponse{
			ID:                cr.ID,
			Model:             cr.Model,
			Created:           cr.Created,
			Object:            "text_completion",
			SystemFingerprint: cr.SystemFingerprint,
			Choices: []BifrostResponseChoice{
				{
					Index: 0,
					TextCompletionResponseChoice: &TextCompletionResponseChoice{
						Text: choice.ChatStreamResponseChoice.Delta.Content,
					},
					FinishReason: choice.FinishReason,
					LogProbs:     choice.LogProbs,
				},
			},
			Usage: cr.Usage,
			ExtraFields: BifrostResponseExtraFields{
				RequestType:             TextCompletionRequest,
				ChunkIndex:              cr.ExtraFields.ChunkIndex,
				Provider:                cr.ExtraFields.Provider,
				OriginalModelRequested:  cr.ExtraFields.OriginalModelRequested,
				Latency:                 cr.ExtraFields.Latency,
				RawResponse:             cr.ExtraFields.RawResponse,
				RawResponseFormat:       cr.ExtraFields.RawResponseFormat,
				CacheDebug:              cr.ExtraFields.CacheDebug,
				GuardrailDebug:          cr.ExtraFields.GuardrailDebug,
				ProviderResponseHeaders: cr.ExtraFields.ProviderResponseHeaders,
			},
		}
	}

	// Handle non-streaming response choice
	if choice.ChatNonStreamResponseChoice != nil {
		msg := choice.ChatNonStreamResponseChoice.Message
		var textContent *string
		if msg != nil && msg.Content != nil {
			if msg.Content.ContentStr != nil {
				textContent = msg.Content.ContentStr
			} else if len(msg.Content.ContentBlocks) > 0 {
				var sb strings.Builder
				for _, block := range msg.Content.ContentBlocks {
					if block.Text != nil {
						sb.WriteString(*block.Text)
					}
				}
				if sb.Len() > 0 {
					s := sb.String()
					textContent = &s
				}
			}
		}
		return &BifrostTextCompletionResponse{
			ID:                cr.ID,
			Model:             cr.Model,
			Created:           cr.Created,
			Object:            "text_completion",
			SystemFingerprint: cr.SystemFingerprint,
			Choices: []BifrostResponseChoice{
				{
					Index: 0,
					TextCompletionResponseChoice: &TextCompletionResponseChoice{
						Text: textContent,
					},
					FinishReason: choice.FinishReason,
					LogProbs:     choice.LogProbs,
				},
			},
			Usage: cr.Usage,
			ExtraFields: BifrostResponseExtraFields{
				RequestType:             TextCompletionRequest,
				ChunkIndex:              cr.ExtraFields.ChunkIndex,
				Provider:                cr.ExtraFields.Provider,
				OriginalModelRequested:  cr.ExtraFields.OriginalModelRequested,
				Latency:                 cr.ExtraFields.Latency,
				RawResponse:             cr.ExtraFields.RawResponse,
				RawResponseFormat:       cr.ExtraFields.RawResponseFormat,
				CacheDebug:              cr.ExtraFields.CacheDebug,
				GuardrailDebug:          cr.ExtraFields.GuardrailDebug,
				ProviderResponseHeaders: cr.ExtraFields.ProviderResponseHeaders,
			},
		}
	}

	// Fallback case - return basic response structure
	return &BifrostTextCompletionResponse{
		ID:                cr.ID,
		Model:             cr.Model,
		Created:           cr.Created,
		Object:            "text_completion",
		SystemFingerprint: cr.SystemFingerprint,
		Usage:             cr.Usage,
		ExtraFields: BifrostResponseExtraFields{
			RequestType:             TextCompletionRequest,
			ChunkIndex:              cr.ExtraFields.ChunkIndex,
			Provider:                cr.ExtraFields.Provider,
			OriginalModelRequested:  cr.ExtraFields.OriginalModelRequested,
			Latency:                 cr.ExtraFields.Latency,
			RawResponse:             cr.ExtraFields.RawResponse,
			RawResponseFormat:       cr.ExtraFields.RawResponseFormat,
			CacheDebug:              cr.ExtraFields.CacheDebug,
			GuardrailDebug:          cr.ExtraFields.GuardrailDebug,
			ProviderResponseHeaders: cr.ExtraFields.ProviderResponseHeaders,
		},
	}
}
