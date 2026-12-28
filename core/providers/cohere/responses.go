package cohere

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// CohereResponsesStreamState tracks state during streaming conversion for responses API
type CohereResponsesStreamState struct {
	ContentIndexToOutputIndex     map[int]int                                                   // Maps Cohere content_index to OpenAI output_index
	ToolArgumentBuffers           map[int]string                                                // Maps output_index to accumulated tool argument JSON
	ToolCallNames                 map[int]string                                                // Maps output_index to tool name
	ItemIDs                       map[int]string                                                // Maps output_index to item ID for stable IDs
	ReasoningContentIndices       map[int]bool                                                  // Tracks which content indices are reasoning blocks
	AnnotationIndexToContentIndex map[int]int                                                   // Maps annotation index to content index for citation pairing
	TextBuffers                   map[int]*strings.Builder                                      // Maps output_index to accumulated text content for done events
	CurrentOutputIndex            int                                                           // Current output index counter
	MessageID                     *string                                                       // Message ID from message_start
	Model                         *string                                                       // Model name from message_start
	CreatedAt                     int                                                           // Timestamp for created_at consistency
	HasEmittedCreated             bool                                                          // Whether we've emitted response.created
	HasEmittedInProgress          bool                                                          // Whether we've emitted response.in_progress
	ToolPlanOutputIndex           *int                                                          // Output index for tool plan text item (if created)
	OutputItems                   map[int]*schemas.ResponsesMessage                             // Maps output_index to accumulated output item for response.completed
	AnnotationsByOutputIndex      map[int][]schemas.ResponsesOutputMessageContentTextAnnotation // Maps output_index to citation annotations for done events and response.completed
}

// cohereResponsesStreamStatePool provides a pool for Cohere responses stream state objects.
var cohereResponsesStreamStatePool = sync.Pool{
	New: func() interface{} {
		return &CohereResponsesStreamState{
			ContentIndexToOutputIndex:     make(map[int]int),
			ToolArgumentBuffers:           make(map[int]string),
			ToolCallNames:                 make(map[int]string),
			ItemIDs:                       make(map[int]string),
			ReasoningContentIndices:       make(map[int]bool),
			AnnotationIndexToContentIndex: make(map[int]int),
			TextBuffers:                   make(map[int]*strings.Builder),
			OutputItems:                   make(map[int]*schemas.ResponsesMessage),
			AnnotationsByOutputIndex:      make(map[int][]schemas.ResponsesOutputMessageContentTextAnnotation),
			CurrentOutputIndex:            0,
			CreatedAt:                     int(time.Now().Unix()),
			HasEmittedCreated:             false,
			HasEmittedInProgress:          false,
			ToolPlanOutputIndex:           nil,
		}
	},
}

// acquireCohereResponsesStreamState gets a Cohere responses stream state from the pool.
func acquireCohereResponsesStreamState() *CohereResponsesStreamState {
	state := cohereResponsesStreamStatePool.Get().(*CohereResponsesStreamState)
	// Clear maps (they're already initialized from New or previous flush)
	// Only initialize if nil (shouldn't happen, but defensive)
	if state.ContentIndexToOutputIndex == nil {
		state.ContentIndexToOutputIndex = make(map[int]int)
	} else {
		clear(state.ContentIndexToOutputIndex)
	}
	if state.ToolArgumentBuffers == nil {
		state.ToolArgumentBuffers = make(map[int]string)
	} else {
		clear(state.ToolArgumentBuffers)
	}
	if state.ToolCallNames == nil {
		state.ToolCallNames = make(map[int]string)
	} else {
		clear(state.ToolCallNames)
	}
	if state.ItemIDs == nil {
		state.ItemIDs = make(map[int]string)
	} else {
		clear(state.ItemIDs)
	}
	if state.ReasoningContentIndices == nil {
		state.ReasoningContentIndices = make(map[int]bool)
	} else {
		clear(state.ReasoningContentIndices)
	}
	if state.AnnotationIndexToContentIndex == nil {
		state.AnnotationIndexToContentIndex = make(map[int]int)
	} else {
		clear(state.AnnotationIndexToContentIndex)
	}
	if state.TextBuffers == nil {
		state.TextBuffers = make(map[int]*strings.Builder)
	} else {
		clear(state.TextBuffers)
	}
	if state.OutputItems == nil {
		state.OutputItems = make(map[int]*schemas.ResponsesMessage)
	} else {
		clear(state.OutputItems)
	}
	if state.AnnotationsByOutputIndex == nil {
		state.AnnotationsByOutputIndex = make(map[int][]schemas.ResponsesOutputMessageContentTextAnnotation)
	} else {
		clear(state.AnnotationsByOutputIndex)
	}
	// Reset other fields
	state.CurrentOutputIndex = 0
	state.MessageID = nil
	state.Model = nil
	state.CreatedAt = int(time.Now().Unix())
	state.HasEmittedCreated = false
	state.HasEmittedInProgress = false
	state.ToolPlanOutputIndex = nil
	return state
}

// releaseCohereResponsesStreamState returns a Cohere responses stream state to the pool.
func releaseCohereResponsesStreamState(state *CohereResponsesStreamState) {
	if state != nil {
		state.flush() // Clean before returning to pool
		cohereResponsesStreamStatePool.Put(state)
	}
}

// flush resets the state of the stream state to its initial values
func (state *CohereResponsesStreamState) flush() {
	// Clear maps (reuse if already initialized, otherwise initialize)
	if state.ContentIndexToOutputIndex == nil {
		state.ContentIndexToOutputIndex = make(map[int]int)
	} else {
		clear(state.ContentIndexToOutputIndex)
	}
	if state.ToolArgumentBuffers == nil {
		state.ToolArgumentBuffers = make(map[int]string)
	} else {
		clear(state.ToolArgumentBuffers)
	}
	if state.ToolCallNames == nil {
		state.ToolCallNames = make(map[int]string)
	} else {
		clear(state.ToolCallNames)
	}
	if state.ItemIDs == nil {
		state.ItemIDs = make(map[int]string)
	} else {
		clear(state.ItemIDs)
	}
	if state.ReasoningContentIndices == nil {
		state.ReasoningContentIndices = make(map[int]bool)
	} else {
		clear(state.ReasoningContentIndices)
	}
	if state.AnnotationIndexToContentIndex == nil {
		state.AnnotationIndexToContentIndex = make(map[int]int)
	} else {
		clear(state.AnnotationIndexToContentIndex)
	}
	if state.TextBuffers == nil {
		state.TextBuffers = make(map[int]*strings.Builder)
	} else {
		clear(state.TextBuffers)
	}
	if state.OutputItems == nil {
		state.OutputItems = make(map[int]*schemas.ResponsesMessage)
	} else {
		clear(state.OutputItems)
	}
	if state.AnnotationsByOutputIndex == nil {
		state.AnnotationsByOutputIndex = make(map[int][]schemas.ResponsesOutputMessageContentTextAnnotation)
	} else {
		clear(state.AnnotationsByOutputIndex)
	}
	state.CurrentOutputIndex = 0
	state.MessageID = nil
	state.Model = nil
	state.CreatedAt = int(time.Now().Unix())
	state.HasEmittedCreated = false
	state.HasEmittedInProgress = false
	state.ToolPlanOutputIndex = nil
}

// getOrCreateOutputIndex returns the output index for a given content index, creating a new one if needed
func (state *CohereResponsesStreamState) getOrCreateOutputIndex(contentIndex *int) int {
	if contentIndex == nil {
		// If no content index, create a new output index
		outputIndex := state.CurrentOutputIndex
		state.CurrentOutputIndex++
		return outputIndex
	}

	if outputIndex, exists := state.ContentIndexToOutputIndex[*contentIndex]; exists {
		return outputIndex
	}

	// Create new output index for this content index
	outputIndex := state.CurrentOutputIndex
	state.CurrentOutputIndex++
	state.ContentIndexToOutputIndex[*contentIndex] = outputIndex
	return outputIndex
}

// trackOutputItems records a copy of every emitted output_item.added/done by
// output index so response.completed can carry the full output array. The done
// event for an item overwrites its added shell. Items are stored as copies so
// later bookkeeping never mutates an event already handed to the caller.
func (state *CohereResponsesStreamState) trackOutputItems(events []*schemas.BifrostResponsesStreamResponse) {
	for _, event := range events {
		if event == nil || event.OutputIndex == nil || event.Item == nil {
			continue
		}
		if event.Type != schemas.ResponsesStreamResponseTypeOutputItemAdded &&
			event.Type != schemas.ResponsesStreamResponseTypeOutputItemDone {
			continue
		}
		itemCopy := *event.Item
		state.OutputItems[*event.OutputIndex] = &itemCopy
	}
}

// emitTracked records any output items carried by the batch and returns it as
// a non-terminal converter result.
func (state *CohereResponsesStreamState) emitTracked(responses []*schemas.BifrostResponsesStreamResponse) ([]*schemas.BifrostResponsesStreamResponse, *schemas.BifrostError, bool) {
	state.trackOutputItems(responses)
	return responses, nil, false
}

// annotationsForOutputIndex returns a copy of the citation annotations
// accumulated for an output index, or an empty slice when none streamed.
func (state *CohereResponsesStreamState) annotationsForOutputIndex(outputIndex int) []schemas.ResponsesOutputMessageContentTextAnnotation {
	annotations := make([]schemas.ResponsesOutputMessageContentTextAnnotation, len(state.AnnotationsByOutputIndex[outputIndex]))
	copy(annotations, state.AnnotationsByOutputIndex[outputIndex])
	return annotations
}

// closeToolPlanItem completes an open tool-plan message item, emitting its
// output_text.done, content_part.done, and output_item.done with the
// accumulated text, and returns the extended event slice. No-op when no
// tool-plan item is open.
func (state *CohereResponsesStreamState) closeToolPlanItem(sequenceNumber int, responses []*schemas.BifrostResponsesStreamResponse) []*schemas.BifrostResponsesStreamResponse {
	if state.ToolPlanOutputIndex == nil {
		return responses
	}
	outputIndex := *state.ToolPlanOutputIndex
	itemID := state.ItemIDs[outputIndex]
	accText := ""
	if buf := state.TextBuffers[outputIndex]; buf != nil {
		accText = buf.String()
	}

	// Emit output_text.done with accumulated text
	responses = append(responses, &schemas.BifrostResponsesStreamResponse{
		Type:           schemas.ResponsesStreamResponseTypeOutputTextDone,
		SequenceNumber: sequenceNumber + len(responses),
		OutputIndex:    schemas.Ptr(outputIndex),
		ContentIndex:   schemas.Ptr(0),
		ItemID:         &itemID,
		Text:           &accText,
		LogProbs:       []schemas.ResponsesOutputMessageContentTextLogProb{},
	})

	// Emit content_part.done with accumulated text
	partText := accText
	part := &schemas.ResponsesMessageContentBlock{
		Type: schemas.ResponsesOutputMessageContentTypeText,
		Text: &partText,
		ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
			LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
			Annotations: state.annotationsForOutputIndex(outputIndex),
		},
	}
	responses = append(responses, &schemas.BifrostResponsesStreamResponse{
		Type:           schemas.ResponsesStreamResponseTypeContentPartDone,
		SequenceNumber: sequenceNumber + len(responses),
		OutputIndex:    schemas.Ptr(outputIndex),
		ContentIndex:   schemas.Ptr(0),
		ItemID:         &itemID,
		Part:           part,
	})

	// Emit output_item.done with content blocks
	itemText := accText
	statusCompleted := "completed"
	messageType := schemas.ResponsesMessageTypeMessage
	role := schemas.ResponsesInputMessageRoleAssistant
	doneItem := &schemas.ResponsesMessage{
		Type:   &messageType,
		Role:   &role,
		Status: &statusCompleted,
		Content: &schemas.ResponsesMessageContent{
			ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{
					Type: schemas.ResponsesOutputMessageContentTypeText,
					Text: &itemText,
					ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
						Annotations: state.annotationsForOutputIndex(outputIndex),
						LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
					},
				},
			},
		},
	}
	if itemID != "" {
		doneItem.ID = &itemID
	}
	responses = append(responses, &schemas.BifrostResponsesStreamResponse{
		Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
		SequenceNumber: sequenceNumber + len(responses),
		OutputIndex:    schemas.Ptr(outputIndex),
		ContentIndex:   schemas.Ptr(0),
		Item:           doneItem,
	})
	delete(state.TextBuffers, outputIndex)
	if mapped, ok := state.ContentIndexToOutputIndex[0]; ok && mapped == outputIndex {
		delete(state.ContentIndexToOutputIndex, 0)
	}
	state.ToolPlanOutputIndex = nil // Mark as closed
	return responses
}

// convertCohereContentBlockToBifrost converts CohereContentBlock to schemas.ContentBlock for Responses
func convertCohereContentBlockToBifrost(cohereBlock CohereContentBlock) schemas.ResponsesMessageContentBlock {
	switch cohereBlock.Type {
	case CohereContentBlockTypeText:
		return schemas.ResponsesMessageContentBlock{
			Type: schemas.ResponsesOutputMessageContentTypeText,
			Text: cohereBlock.Text,
			ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
				LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
				Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
			},
		}
	case CohereContentBlockTypeImage:
		// For images, create a text block describing the image (should never happen)
		if cohereBlock.ImageURL == nil {
			// Skip invalid image blocks without ImageURL
			return schemas.ResponsesMessageContentBlock{}
		}
		return schemas.ResponsesMessageContentBlock{
			Type: schemas.ResponsesInputMessageContentBlockTypeImage,
			ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
				ImageURL: &cohereBlock.ImageURL.URL,
			},
		}
	case CohereContentBlockTypeThinking:
		return schemas.ResponsesMessageContentBlock{
			Type: schemas.ResponsesOutputMessageContentTypeReasoning,
			Text: cohereBlock.Thinking,
		}
	default:
		// Fallback to text block
		return schemas.ResponsesMessageContentBlock{
			Type: schemas.ResponsesInputMessageContentBlockTypeText,
			Text: schemas.Ptr(string(cohereBlock.Type)),
			ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
				LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
				Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
			},
		}
	}
}

func (chunk *CohereStreamEvent) ToBifrostResponsesStream(sequenceNumber int, state *CohereResponsesStreamState) ([]*schemas.BifrostResponsesStreamResponse, *schemas.BifrostError, bool) {
	switch chunk.Type {
	case StreamEventMessageStart:
		// Message start - emit response.created and response.in_progress (OpenAI-style lifecycle)
		if chunk.ID != nil {
			state.MessageID = chunk.ID
			// Use the state's CreatedAt for consistency
			if state.CreatedAt == 0 {
				state.CreatedAt = int(time.Now().Unix())
			}

			var responses []*schemas.BifrostResponsesStreamResponse

			// Emit response.created
			if !state.HasEmittedCreated {
				response := &schemas.BifrostResponsesResponse{
					ID:        state.MessageID,
					CreatedAt: state.CreatedAt,
				}
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeCreated,
					SequenceNumber: sequenceNumber,
					Response:       response,
				})
				state.HasEmittedCreated = true
			}

			// Emit response.in_progress
			if !state.HasEmittedInProgress {
				response := &schemas.BifrostResponsesResponse{
					ID:        state.MessageID,
					CreatedAt: state.CreatedAt, // Use same timestamp
				}
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeInProgress,
					SequenceNumber: sequenceNumber + len(responses),
					Response:       response,
				})
				state.HasEmittedInProgress = true
			}

			if len(responses) > 0 {
				return responses, nil, false
			}
		}
	case StreamEventContentStart:
		// Content block start - emit output_item.added (OpenAI-style)
		// First, close tool plan message item if it's still open
		var responses []*schemas.BifrostResponsesStreamResponse
		responses = state.closeToolPlanItem(sequenceNumber, responses)

		if chunk.Delta != nil && chunk.Index != nil && chunk.Delta.Message != nil && chunk.Delta.Message.Content != nil && chunk.Delta.Message.Content.CohereStreamContentObject != nil {
			outputIndex := state.getOrCreateOutputIndex(chunk.Index)

			switch chunk.Delta.Message.Content.CohereStreamContentObject.Type {
			case CohereContentBlockTypeText:
				// Text block - emit output_item.added with type "message"
				messageType := schemas.ResponsesMessageTypeMessage
				role := schemas.ResponsesInputMessageRoleAssistant

				// Generate stable ID for text item
				var itemID string
				if state.MessageID == nil {
					itemID = fmt.Sprintf("item_%d", outputIndex)
				} else {
					itemID = fmt.Sprintf("msg_%s_item_%d", *state.MessageID, outputIndex)
				}
				state.ItemIDs[outputIndex] = itemID

				item := &schemas.ResponsesMessage{
					ID:   &itemID,
					Type: &messageType,
					Role: &role,
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{}, // Empty blocks slice for mutation support
					},
				}

				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Item:           item,
				})

				// Emit content_part.added with empty output_text part
				emptyText := ""
				part := &schemas.ResponsesMessageContentBlock{
					Type: schemas.ResponsesOutputMessageContentTypeText,
					Text: &emptyText,
					ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
						LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
						Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
					},
				}
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeContentPartAdded,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					ItemID:         &itemID,
					Part:           part,
				})
				return state.emitTracked(responses)
			case CohereContentBlockTypeThinking:
				// Thinking/reasoning content - emit as reasoning item
				messageType := schemas.ResponsesMessageTypeReasoning
				role := schemas.ResponsesInputMessageRoleAssistant

				// Generate stable ID for reasoning item
				itemID := "rs_" + schemas.GetRandomString(50)
				state.ItemIDs[outputIndex] = itemID

				item := &schemas.ResponsesMessage{
					ID:   &itemID,
					Type: &messageType,
					Role: &role,
					ResponsesReasoning: &schemas.ResponsesReasoning{
						Summary: []schemas.ResponsesReasoningSummary{},
					},
				}

				// Track that this content index is a reasoning block
				if chunk.Index != nil {
					state.ReasoningContentIndices[*chunk.Index] = true
				}

				// Emit output_item.added
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Item:           item,
				})

				// Emit content_part.added with empty reasoning_text part
				emptyText := ""
				part := &schemas.ResponsesMessageContentBlock{
					Type: schemas.ResponsesOutputMessageContentTypeReasoning,
					Text: &emptyText,
				}
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeContentPartAdded,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					ItemID:         &itemID,
					Part:           part,
				})

				return state.emitTracked(responses)
			}
		}
		if len(responses) > 0 {
			return state.emitTracked(responses)
		}
	case StreamEventContentDelta:
		if chunk.Index != nil && chunk.Delta != nil {
			outputIndex := state.getOrCreateOutputIndex(chunk.Index)

			// Handle text content delta
			if chunk.Delta.Message != nil && chunk.Delta.Message.Content != nil && chunk.Delta.Message.Content.CohereStreamContentObject != nil && chunk.Delta.Message.Content.CohereStreamContentObject.Text != nil && *chunk.Delta.Message.Content.CohereStreamContentObject.Text != "" {
				// Accumulate text for done events
				if state.TextBuffers[outputIndex] == nil {
					state.TextBuffers[outputIndex] = &strings.Builder{}
				}
				state.TextBuffers[outputIndex].WriteString(*chunk.Delta.Message.Content.CohereStreamContentObject.Text)

				// Emit output_text.delta (not reasoning_summary_text.delta for regular text)
				itemID := state.ItemIDs[outputIndex]
				response := &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeOutputTextDelta,
					SequenceNumber: sequenceNumber,
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Delta:          chunk.Delta.Message.Content.CohereStreamContentObject.Text,
					LogProbs:       []schemas.ResponsesOutputMessageContentTextLogProb{},
				}
				if itemID != "" {
					response.ItemID = &itemID
				}
				return []*schemas.BifrostResponsesStreamResponse{response}, nil, false
			}

			// Handle thinking content delta
			if chunk.Delta.Message != nil && chunk.Delta.Message.Content != nil && chunk.Delta.Message.Content.CohereStreamContentObject != nil && chunk.Delta.Message.Content.CohereStreamContentObject.Thinking != nil && *chunk.Delta.Message.Content.CohereStreamContentObject.Thinking != "" {
				// Accumulate thinking text so the terminal events can carry it
				if state.TextBuffers[outputIndex] == nil {
					state.TextBuffers[outputIndex] = &strings.Builder{}
				}
				state.TextBuffers[outputIndex].WriteString(*chunk.Delta.Message.Content.CohereStreamContentObject.Thinking)

				// Emit reasoning_summary_text.delta for thinking content.
				// Cohere thinking has a single summary part per item, so the
				// summary index is always 0 (the field is required by the
				// OpenAI event shape).
				itemID := state.ItemIDs[outputIndex]
				response := &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta,
					SequenceNumber: sequenceNumber,
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					SummaryIndex:   schemas.Ptr(0),
					Delta:          chunk.Delta.Message.Content.CohereStreamContentObject.Thinking,
				}
				if itemID != "" {
					response.ItemID = &itemID
				}
				return []*schemas.BifrostResponsesStreamResponse{response}, nil, false
			}
		}
		return nil, nil, false
	case StreamEventContentEnd:
		// Content block is complete - emit output_text.done, content_part.done, and output_item.done (OpenAI-style)
		if chunk.Index != nil {
			outputIndex := state.getOrCreateOutputIndex(chunk.Index)
			itemID := state.ItemIDs[outputIndex]
			var responses []*schemas.BifrostResponsesStreamResponse
			isReasoning := state.ReasoningContentIndices[*chunk.Index]

			// Grab accumulated text up front
			accText := ""
			if buf := state.TextBuffers[outputIndex]; buf != nil {
				accText = buf.String()
			}

			// Check if this content index is a reasoning block
			if isReasoning {
				// Emit reasoning_summary_text.done with the accumulated thinking text
				reasoningDoneText := accText
				reasoningDoneResponse := &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeReasoningSummaryTextDone,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					SummaryIndex:   schemas.Ptr(0),
					Text:           &reasoningDoneText,
				}
				if itemID != "" {
					reasoningDoneResponse.ItemID = &itemID
				}
				responses = append(responses, reasoningDoneResponse)

				// Emit content_part.done for reasoning with the accumulated text
				partText := accText
				part := &schemas.ResponsesMessageContentBlock{
					Type: schemas.ResponsesOutputMessageContentTypeReasoning,
					Text: &partText,
				}
				partDoneResponse := &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeContentPartDone,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Part:           part,
				}
				if itemID != "" {
					partDoneResponse.ItemID = &itemID
				}
				responses = append(responses, partDoneResponse)

				// Clear the reasoning content index tracking and text buffer
				delete(state.ReasoningContentIndices, *chunk.Index)
				delete(state.TextBuffers, outputIndex)
			} else {
				// Regular text block - emit output_text.done with accumulated text
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeOutputTextDone,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					ItemID:         &itemID,
					Text:           &accText,
					LogProbs:       []schemas.ResponsesOutputMessageContentTextLogProb{},
				})

				// Emit content_part.done with accumulated text and any
				// citation annotations that already streamed for this item
				partText := accText
				part := &schemas.ResponsesMessageContentBlock{
					Type: schemas.ResponsesOutputMessageContentTypeText,
					Text: &partText,
					ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
						LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
						Annotations: state.annotationsForOutputIndex(outputIndex),
					},
				}
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeContentPartDone,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					ItemID:         &itemID,
					Part:           part,
				})
				delete(state.TextBuffers, outputIndex)
			}

			// Emit output_item.done for all content blocks (text, reasoning, etc.)
			statusCompleted := "completed"
			var doneItem *schemas.ResponsesMessage
			if isReasoning {
				messageType := schemas.ResponsesMessageTypeReasoning
				role := schemas.ResponsesInputMessageRoleAssistant
				doneItem = &schemas.ResponsesMessage{
					Type:   &messageType,
					Role:   &role,
					Status: &statusCompleted,
					ResponsesReasoning: &schemas.ResponsesReasoning{
						Summary: []schemas.ResponsesReasoningSummary{},
					},
				}
				// Carry the accumulated thinking text as a reasoning content
				// block, the same shape the non-streaming converter produces
				// (and the request converter can replay).
				if accText != "" {
					reasoningText := accText
					doneItem.Content = &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{
							{
								Type: schemas.ResponsesOutputMessageContentTypeReasoning,
								Text: &reasoningText,
							},
						},
					}
				}
			} else {
				contentBlocks := []schemas.ResponsesMessageContentBlock{}
				if accText != "" {
					itemText := accText
					contentBlocks = []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesOutputMessageContentTypeText,
							Text: &itemText,
							ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
								Annotations: state.annotationsForOutputIndex(outputIndex),
								LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
							},
						},
					}
				}
				messageType := schemas.ResponsesMessageTypeMessage
				role := schemas.ResponsesInputMessageRoleAssistant
				doneItem = &schemas.ResponsesMessage{
					Type:   &messageType,
					Role:   &role,
					Status: &statusCompleted,
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: contentBlocks,
					},
				}
			}
			if itemID != "" {
				doneItem.ID = &itemID
			}
			responses = append(responses, &schemas.BifrostResponsesStreamResponse{
				Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
				SequenceNumber: sequenceNumber + len(responses),
				OutputIndex:    schemas.Ptr(outputIndex),
				ContentIndex:   chunk.Index,
				Item:           doneItem,
			})
			return state.emitTracked(responses)
		}
	case StreamEventToolPlanDelta:
		if chunk.Delta != nil && chunk.Delta.Message != nil && chunk.Delta.Message.ToolPlan != nil && *chunk.Delta.Message.ToolPlan != "" {
			// Tool plan delta - treat as normal text (Option A)
			outputIndex := 0
			var responses []*schemas.BifrostResponsesStreamResponse

			if state.ToolPlanOutputIndex != nil {
				outputIndex = *state.ToolPlanOutputIndex
			} else {
				// Create message item first if it doesn't exist. Allocate the
				// index through the counter so a later content block cannot
				// reuse it and overwrite the tool-plan item in the completed
				// output array.
				outputIndex = state.CurrentOutputIndex
				state.CurrentOutputIndex++
				state.ToolPlanOutputIndex = &outputIndex
				state.ContentIndexToOutputIndex[0] = outputIndex

				// Generate stable ID for text item
				// Generate stable ID for text item
				var itemID string
				if state.MessageID == nil {
					itemID = fmt.Sprintf("item_%d", outputIndex)
				} else {
					itemID = fmt.Sprintf("msg_%s_item_%d", *state.MessageID, outputIndex)
				}
				state.ItemIDs[outputIndex] = itemID

				messageType := schemas.ResponsesMessageTypeMessage
				role := schemas.ResponsesInputMessageRoleAssistant

				item := &schemas.ResponsesMessage{
					ID:   &itemID,
					Type: &messageType,
					Role: &role,
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{},
					},
				}

				// Emit output_item.added for text message
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: sequenceNumber,
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   schemas.Ptr(0),
					Item:           item,
				})

				// Emit content_part.added with empty output_text part
				emptyText := ""
				part := &schemas.ResponsesMessageContentBlock{
					Type: schemas.ResponsesOutputMessageContentTypeText,
					Text: &emptyText,
					ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
						LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
						Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
					},
				}
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeContentPartAdded,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   schemas.Ptr(0),
					ItemID:         &itemID,
					Part:           part,
				})
			}

			// Accumulate tool plan text for done events
			if state.TextBuffers[outputIndex] == nil {
				state.TextBuffers[outputIndex] = &strings.Builder{}
			}
			state.TextBuffers[outputIndex].WriteString(*chunk.Delta.Message.ToolPlan)

			// Emit output_text.delta (not reasoning_summary_text.delta)
			itemID := state.ItemIDs[outputIndex]
			response := &schemas.BifrostResponsesStreamResponse{
				Type:           schemas.ResponsesStreamResponseTypeOutputTextDelta,
				SequenceNumber: sequenceNumber + len(responses),
				OutputIndex:    schemas.Ptr(outputIndex),
				ContentIndex:   schemas.Ptr(0), // Tool plan is typically at index 0
				Delta:          chunk.Delta.Message.ToolPlan,
				LogProbs:       []schemas.ResponsesOutputMessageContentTextLogProb{},
			}
			if itemID != "" {
				response.ItemID = &itemID
			}
			responses = append(responses, response)
			return responses, nil, false
		}
		return nil, nil, false
	case StreamEventToolCallStart:
		// First, close tool plan message item if it's still open
		var responses []*schemas.BifrostResponsesStreamResponse
		responses = state.closeToolPlanItem(sequenceNumber, responses)

		if chunk.Index != nil && chunk.Delta != nil && chunk.Delta.Message != nil && chunk.Delta.Message.ToolCalls != nil && chunk.Delta.Message.ToolCalls.CohereToolCallObject != nil {
			// Tool call start - emit output_item.added with type "function_call" and status "in_progress"
			toolCall := chunk.Delta.Message.ToolCalls.CohereToolCallObject
			if toolCall.Function != nil && toolCall.Function.Name != nil {
				// Always use a new output index for tool calls to avoid collision with text items
				// Use output_index 1 (or next available) to avoid collision with text at index 0
				outputIndex := state.CurrentOutputIndex
				if outputIndex == 0 {
					outputIndex = 1 // Skip 0 if it's used for text
				}
				state.CurrentOutputIndex = outputIndex + 1
				// Optionally map the content index if provided
				if chunk.Index != nil {
					state.ContentIndexToOutputIndex[*chunk.Index] = outputIndex
				}

				statusInProgress := "in_progress"
				itemID := ""
				if toolCall.ID != nil {
					itemID = *toolCall.ID
					state.ItemIDs[outputIndex] = itemID
				}
				if toolCall.Function.Name != nil {
					state.ToolCallNames[outputIndex] = *toolCall.Function.Name
				}

				item := &schemas.ResponsesMessage{
					ID:     toolCall.ID,
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
					Status: &statusInProgress,
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID:    toolCall.ID,
						Name:      toolCall.Function.Name,
						Arguments: schemas.Ptr(""), // Arguments will be filled by deltas
					},
				}

				// Initialize argument buffer for this tool call
				state.ToolArgumentBuffers[outputIndex] = ""

				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					Item:           item,
				})
				return state.emitTracked(responses)
			}
		}
		if len(responses) > 0 {
			return state.emitTracked(responses)
		}
		return nil, nil, false
	case StreamEventToolCallDelta:
		if chunk.Index != nil && chunk.Delta != nil && chunk.Delta.Message != nil && chunk.Delta.Message.ToolCalls != nil && chunk.Delta.Message.ToolCalls.CohereToolCallObject != nil {
			// Tool call delta - handle function arguments streaming
			toolCall := chunk.Delta.Message.ToolCalls.CohereToolCallObject
			if toolCall.Function != nil {
				outputIndex := state.getOrCreateOutputIndex(chunk.Index)

				// Accumulate tool arguments in buffer
				if _, exists := state.ToolArgumentBuffers[outputIndex]; !exists {
					state.ToolArgumentBuffers[outputIndex] = ""
				}
				state.ToolArgumentBuffers[outputIndex] += toolCall.Function.Arguments

				// Emit function_call_arguments.delta
				itemID := state.ItemIDs[outputIndex]
				response := &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta,
					SequenceNumber: sequenceNumber,
					ContentIndex:   chunk.Index,
					OutputIndex:    schemas.Ptr(outputIndex),
					Delta:          schemas.Ptr(toolCall.Function.Arguments),
				}
				if itemID != "" {
					response.ItemID = &itemID
				}
				return []*schemas.BifrostResponsesStreamResponse{response}, nil, false
			}
		}
		return nil, nil, false
	case StreamEventToolCallEnd:
		if chunk.Index != nil {
			// Tool call end - emit function_call_arguments.done then output_item.done
			outputIndex := state.getOrCreateOutputIndex(chunk.Index)
			var responses []*schemas.BifrostResponsesStreamResponse
			argsValue := ""

			// Emit function_call_arguments.done with full accumulated JSON
			if accumulatedArgs, hasArgs := state.ToolArgumentBuffers[outputIndex]; hasArgs && accumulatedArgs != "" {
				argsValue = accumulatedArgs
				itemID := state.ItemIDs[outputIndex]
				response := &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone,
					SequenceNumber: sequenceNumber,
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Arguments:      &argsValue,
				}
				if itemID != "" {
					response.ItemID = &itemID
				}
				responses = append(responses, response)
				// Clear the buffer
				delete(state.ToolArgumentBuffers, outputIndex)
			}

			// Emit output_item.done for the function call
			statusCompleted := "completed"
			itemID := state.ItemIDs[outputIndex]
			callName, hasName := state.ToolCallNames[outputIndex]
			var callNamePtr *string
			if hasName && callName != "" {
				callNamePtr = &callName
			}
			doneItem := &schemas.ResponsesMessage{
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				Status: &statusCompleted,
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    &itemID,
					Name:      callNamePtr,
					Arguments: &argsValue,
				},
			}
			if itemID != "" {
				doneItem.ID = &itemID
			}
			responses = append(responses, &schemas.BifrostResponsesStreamResponse{
				Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
				SequenceNumber: sequenceNumber + len(responses),
				OutputIndex:    schemas.Ptr(outputIndex),
				ContentIndex:   chunk.Index,
				Item:           doneItem,
			})

			return state.emitTracked(responses)
		}
		return nil, nil, false
	case StreamEventCitationStart:
		if chunk.Index != nil && chunk.Delta != nil && chunk.Delta.Message != nil && chunk.Delta.Message.Citations != nil {
			// Citation start - create annotation for the citation
			citation := chunk.Delta.Message.Citations.CohereStreamCitationObject

			// Map Cohere citation to ResponsesOutputMessageContentTextAnnotation
			annotation := &schemas.ResponsesOutputMessageContentTextAnnotation{
				Type:       "file_citation", // Default to file_citation
				StartIndex: schemas.Ptr(citation.Start),
				EndIndex:   schemas.Ptr(citation.End),
			}

			// Set annotation type and metadata
			if len(citation.Sources) > 0 {
				source := citation.Sources[0]

				if source.ID != nil {
					annotation.FileID = source.ID
				}

				if source.Document != nil {
					doc := []byte(*source.Document)
					if t := providerUtils.GetJSONField(doc, "title"); t.Exists() && t.Type == gjson.String {
						title := t.String()
						annotation.Title = &title
					}
					if id := providerUtils.GetJSONField(doc, "id"); id.Exists() && id.Type == gjson.String && annotation.FileID == nil {
						idStr := id.String()
						annotation.FileID = &idStr
					}
					if s := providerUtils.GetJSONField(doc, "snippet"); s.Exists() && s.Type == gjson.String {
						snippet := s.String()
						annotation.Text = &snippet
					}
					if u := providerUtils.GetJSONField(doc, "url"); u.Exists() && u.Type == gjson.String {
						url := u.String()
						annotation.URL = &url
					}
				}
			}

			// Use output_index based on content index for citations (they're part of the text item)
			outputIndex := 0
			if citation.ContentIndex >= 0 {
				contentIndexPtr := &citation.ContentIndex
				outputIndex = state.getOrCreateOutputIndex(contentIndexPtr)
			}

			// Record mapping from annotation index to content index for citation pairing
			if chunk.Index != nil && citation.ContentIndex >= 0 {
				state.AnnotationIndexToContentIndex[*chunk.Index] = citation.ContentIndex
			}

			// Record the annotation so the text item's done events and the
			// final snapshot can carry it
			state.AnnotationsByOutputIndex[outputIndex] = append(state.AnnotationsByOutputIndex[outputIndex], *annotation)

			annotationResponse := &schemas.BifrostResponsesStreamResponse{
				Type:            schemas.ResponsesStreamResponseTypeOutputTextAnnotationAdded,
				SequenceNumber:  sequenceNumber,
				ContentIndex:    schemas.Ptr(citation.ContentIndex),
				Annotation:      annotation,
				OutputIndex:     schemas.Ptr(outputIndex),
				AnnotationIndex: chunk.Index,
			}
			if itemID := state.ItemIDs[outputIndex]; itemID != "" {
				annotationResponse.ItemID = &itemID
			}
			return []*schemas.BifrostResponsesStreamResponse{annotationResponse}, nil, false
		}
		return nil, nil, false
	case StreamEventCitationEnd:
		if chunk.Index != nil {
			// Citation end - indicate annotation is complete
			// Look up the original content index from state using the annotation index
			contentIndex, exists := state.AnnotationIndexToContentIndex[*chunk.Index]
			if !exists {
				// Fallback: if mapping not found, use annotation index (shouldn't happen in normal flow)
				contentIndex = *chunk.Index
			}

			// Derive outputIndex from the content index
			contentIndexPtr := &contentIndex
			outputIndex := state.getOrCreateOutputIndex(contentIndexPtr)

			annotationDoneResponse := &schemas.BifrostResponsesStreamResponse{
				Type:            schemas.ResponsesStreamResponseTypeOutputTextAnnotationDone,
				SequenceNumber:  sequenceNumber,
				ContentIndex:    &contentIndex,
				OutputIndex:     schemas.Ptr(outputIndex),
				AnnotationIndex: chunk.Index,
			}
			if itemID := state.ItemIDs[outputIndex]; itemID != "" {
				annotationDoneResponse.ItemID = &itemID
			}
			return []*schemas.BifrostResponsesStreamResponse{annotationDoneResponse}, nil, false
		}
		return nil, nil, false
	case StreamEventMessageEnd:
		// Message end - emit response.completed (OpenAI-style)
		// Close the tool-plan item first, in case a tool plan streamed without
		// any subsequent content block or tool call.
		var responses []*schemas.BifrostResponsesStreamResponse
		responses = state.closeToolPlanItem(sequenceNumber, responses)
		state.trackOutputItems(responses)

		response := &schemas.BifrostResponsesResponse{
			CreatedAt: state.CreatedAt,
		}
		if state.MessageID != nil {
			response.ID = state.MessageID
		}
		if state.Model != nil {
			response.Model = *state.Model
		}

		if chunk.Delta != nil {
			if chunk.Delta.FinishReason != nil {
				response.StopReason = schemas.Ptr(ConvertCohereFinishReasonToBifrost(*chunk.Delta.FinishReason))
			}
			if chunk.Delta.Usage != nil {
				usage := &schemas.ResponsesResponseUsage{}

				if chunk.Delta.Usage.Tokens != nil {
					if chunk.Delta.Usage.Tokens.InputTokens != nil {
						usage.InputTokens = *chunk.Delta.Usage.Tokens.InputTokens
					}
					if chunk.Delta.Usage.Tokens.OutputTokens != nil {
						usage.OutputTokens = *chunk.Delta.Usage.Tokens.OutputTokens
					}
					usage.TotalTokens = usage.InputTokens + usage.OutputTokens
				}

				if chunk.Delta.Usage.CachedTokens != nil {
					usage.InputTokensDetails = &schemas.ResponsesResponseInputTokens{
						CachedReadTokens: *chunk.Delta.Usage.CachedTokens,
					}
				}
				response.Usage = usage
			}
		}

		// Fold citation annotations that streamed after their text item had
		// already completed into the tracked item, so the final snapshot keeps
		// them. The accumulated list replaces the block's annotations, which
		// keeps this idempotent when the done event already carried them.
		// Items are cloned before mutation so events already handed to the
		// caller are never touched.
		for outputIndex, annotations := range state.AnnotationsByOutputIndex {
			if len(annotations) == 0 {
				continue
			}
			item, exists := state.OutputItems[outputIndex]
			if !exists || item.Content == nil {
				continue
			}
			blockIndex := -1
			for i, block := range item.Content.ContentBlocks {
				if block.Type == schemas.ResponsesOutputMessageContentTypeText {
					blockIndex = i
					break
				}
			}
			if blockIndex == -1 {
				continue
			}
			itemCopy := *item
			contentCopy := *item.Content
			blocksCopy := make([]schemas.ResponsesMessageContentBlock, len(contentCopy.ContentBlocks))
			copy(blocksCopy, contentCopy.ContentBlocks)
			blockCopy := blocksCopy[blockIndex]
			textMeta := schemas.ResponsesOutputMessageContentText{}
			if blockCopy.ResponsesOutputMessageContentText != nil {
				textMeta = *blockCopy.ResponsesOutputMessageContentText
			}
			textMeta.Annotations = state.annotationsForOutputIndex(outputIndex)
			blockCopy.ResponsesOutputMessageContentText = &textMeta
			blocksCopy[blockIndex] = blockCopy
			contentCopy.ContentBlocks = blocksCopy
			itemCopy.Content = &contentCopy
			state.OutputItems[outputIndex] = &itemCopy
		}

		// Populate the Output array from accumulated items for
		// response.completed, sorted by output index, mirroring the Anthropic
		// stream ingress. The bound covers tool-plan items, which take output
		// index 0 without advancing the counter.
		if len(state.OutputItems) > 0 {
			maxOutputIndex := state.CurrentOutputIndex
			for outputIndex := range state.OutputItems {
				if outputIndex >= maxOutputIndex {
					maxOutputIndex = outputIndex + 1
				}
			}
			response.Output = make([]schemas.ResponsesMessage, 0, len(state.OutputItems))
			for i := 0; i < maxOutputIndex; i++ {
				if item, exists := state.OutputItems[i]; exists {
					response.Output = append(response.Output, *item)
				}
			}
		}

		responses = append(responses, &schemas.BifrostResponsesStreamResponse{
			Type:           schemas.ResponsesStreamResponseTypeCompleted,
			SequenceNumber: sequenceNumber + len(responses),
			Response:       response,
		})
		return responses, nil, true
	case StreamEventDebug:
		return nil, nil, false
	}
	return nil, nil, false
}

// ConvertResponsesTextFormatToCohere converts Bifrost Responses Text.Format to Cohere's typed format
// Responses format: Text.Format with type "json_schema", "json_object", or "text"
// Cohere format: { type: "json_object", json_schema: {...} }
func convertResponsesTextFormatToCohere(textFormat *schemas.ResponsesTextConfigFormat) (*CohereResponseFormat, error) {
	if textFormat == nil {
		return nil, nil
	}

	cohereFormat := &CohereResponseFormat{}

	// Convert type
	switch textFormat.Type {
	case "text":
		cohereFormat.Type = ResponseFormatTypeText
	case "json_object":
		cohereFormat.Type = ResponseFormatTypeJSONObject
	case "json_schema":
		cohereFormat.Type = ResponseFormatTypeJSONObject

		// If schema is provided, extract it
		if textFormat.JSONSchema != nil {
			composite, acceptAll, err := textFormat.JSONSchema.CompositeSchema()
			if err != nil {
				return nil, err
			}
			switch {
			case composite != nil:
				// Composite object schema takes precedence over the decomposed fields
				var schemaInterface interface{} = composite
				cohereFormat.JSONSchema = &schemaInterface
			case acceptAll:
				// Boolean schema `true` accepts any value: json_object mode with
				// no schema is exactly "any JSON object", the widest representable form
			default:
				// Build schema map from the decomposed typed fields
				schema := make(map[string]interface{})
				if textFormat.JSONSchema.Type != nil {
					schema["type"] = *textFormat.JSONSchema.Type
				}
				if textFormat.JSONSchema.Properties != nil {
					schema["properties"] = *textFormat.JSONSchema.Properties
				}
				if len(textFormat.JSONSchema.Required) > 0 {
					schema["required"] = textFormat.JSONSchema.Required
				}
				if textFormat.JSONSchema.AdditionalProperties != nil {
					schema["additionalProperties"] = *textFormat.JSONSchema.AdditionalProperties
				}

				var schemaInterface interface{} = schema
				cohereFormat.JSONSchema = &schemaInterface
			}
		}
	default:
		cohereFormat.Type = ResponseFormatTypeJSONObject
	}

	return cohereFormat, nil
}

// ToCohereResponsesRequest converts a BifrostRequest (Responses structure) to CohereChatRequest
func ToCohereResponsesRequest(bifrostReq *schemas.BifrostResponsesRequest) (*CohereChatRequest, error) {
	if bifrostReq == nil {
		return nil, nil
	}
	bifrostReq = bifrostReq.HoistPerMessageEffort()

	cohereReq := &CohereChatRequest{
		Model: bifrostReq.Model,
	}

	// Map basic parameters
	if bifrostReq.Params != nil {
		if bifrostReq.Params.MaxOutputTokens != nil {
			cohereReq.MaxTokens = bifrostReq.Params.MaxOutputTokens
		}
		if bifrostReq.Params.Temperature != nil {
			cohereReq.Temperature = bifrostReq.Params.Temperature
		}
		if bifrostReq.Params.TopP != nil {
			cohereReq.P = bifrostReq.Params.TopP
		}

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
			} else {
				if bifrostReq.Params.Reasoning.Effort != nil && *bifrostReq.Params.Reasoning.Effort != "none" {
					maxOutputTokens := providerUtils.GetMaxOutputTokensOrDefault(bifrostReq.Provider, bifrostReq.Model, DefaultCompletionMaxTokens)
					if bifrostReq.Params.MaxOutputTokens != nil {
						maxOutputTokens = *bifrostReq.Params.MaxOutputTokens
					}
					budgetTokens, err := providerUtils.GetBudgetTokensFromReasoningEffort(*bifrostReq.Params.Reasoning.Effort, MinimumReasoningMaxTokens, maxOutputTokens)
					if err != nil {
						return nil, err
					}
					cohereReq.Thinking = &CohereThinking{
						Type:        ThinkingTypeEnabled,
						TokenBudget: schemas.Ptr(budgetTokens),
					}
				} else {
					cohereReq.Thinking = &CohereThinking{
						Type: ThinkingTypeDisabled,
					}
				}
			}
		}

		if bifrostReq.Params.Text != nil && bifrostReq.Params.Text.Format != nil {
			responseFormat, err := convertResponsesTextFormatToCohere(bifrostReq.Params.Text.Format)
			if err != nil {
				return nil, err
			}
			cohereReq.ResponseFormat = responseFormat
		}
		if bifrostReq.Params.ExtraParams != nil {
			cohereReq.ExtraParams = bifrostReq.Params.ExtraParams
			if topK, ok := schemas.SafeExtractIntPointer(bifrostReq.Params.ExtraParams["top_k"]); ok {
				delete(cohereReq.ExtraParams, "top_k")
				cohereReq.K = topK
			}
			if stop, ok := schemas.SafeExtractStringSlice(bifrostReq.Params.ExtraParams["stop"]); ok {
				delete(cohereReq.ExtraParams, "stop")
				cohereReq.StopSequences = stop
			}
			if frequencyPenalty, ok := schemas.SafeExtractFloat64Pointer(bifrostReq.Params.ExtraParams["frequency_penalty"]); ok {
				delete(cohereReq.ExtraParams, "frequency_penalty")
				cohereReq.FrequencyPenalty = frequencyPenalty
			}
			if presencePenalty, ok := schemas.SafeExtractFloat64Pointer(bifrostReq.Params.ExtraParams["presence_penalty"]); ok {
				delete(cohereReq.ExtraParams, "presence_penalty")
				cohereReq.PresencePenalty = presencePenalty
			}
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
					bifrostReq.Params.ExtraParams["thinking"] = thinkingMap
				}
			}
		}
	}

	// Convert tools
	if bifrostReq.Params != nil && bifrostReq.Params.Tools != nil {
		var cohereTools []CohereChatRequestTool
		for _, tool := range bifrostReq.Params.Tools {
			if tool.ResponsesToolFunction != nil && tool.Name != nil {
				cohereTool := CohereChatRequestTool{
					Type: "function",
					Function: CohereChatRequestFunction{
						Name:        *tool.Name,
						Description: tool.Description,
						Parameters:  tool.ResponsesToolFunction.Parameters,
					},
				}
				cohereTools = append(cohereTools, cohereTool)
			}
		}

		if len(cohereTools) > 0 {
			cohereReq.Tools = cohereTools
		}
	}

	// Convert tool choice
	if bifrostReq.Params != nil && bifrostReq.Params.ToolChoice != nil {
		toolChoice := *bifrostReq.Params.ToolChoice
		applyCohereToolChoice(cohereReq, convertBifrostToolChoiceToCohereToolChoice(toolChoice), responsesToolChoiceNames(toolChoice), len(bifrostReq.Params.Tools))
	}

	// Process ResponsesInput (which contains the Responses items)
	if bifrostReq.Input != nil {
		cohereReq.Messages = ConvertBifrostMessagesToCohereMessages(bifrostReq.Input, bifrostReq.Params)
	}

	return cohereReq, nil
}

// ToBifrostResponsesResponse converts CohereChatResponse to BifrostResponse (Responses structure)
func (response *CohereChatResponse) ToBifrostResponsesResponse() *schemas.BifrostResponsesResponse {
	if response == nil {
		return nil
	}

	bifrostResp := &schemas.BifrostResponsesResponse{
		ID:        schemas.Ptr(response.ID),
		CreatedAt: int(time.Now().Unix()), // Set current timestamp
	}

	if response.FinishReason != nil {
		bifrostResp.StopReason = schemas.Ptr(ConvertCohereFinishReasonToBifrost(*response.FinishReason))
	}

	// Convert usage information
	if response.Usage != nil {
		usage := &schemas.ResponsesResponseUsage{}

		if response.Usage.Tokens != nil {
			if response.Usage.Tokens.InputTokens != nil {
				usage.InputTokens = *response.Usage.Tokens.InputTokens
			}
			if response.Usage.Tokens.OutputTokens != nil {
				usage.OutputTokens = *response.Usage.Tokens.OutputTokens
			}
			usage.TotalTokens = usage.InputTokens + usage.OutputTokens
		}

		if response.Usage.CachedTokens != nil {
			usage.InputTokensDetails = &schemas.ResponsesResponseInputTokens{
				CachedReadTokens: *response.Usage.CachedTokens,
			}
		}

		bifrostResp.Usage = usage
	}

	// Convert output message to Responses format
	if response.Message != nil {
		outputMessages := ConvertCohereMessagesToBifrostMessages([]CohereMessage{*response.Message}, true)
		bifrostResp.Output = outputMessages
	}

	return bifrostResp
}

// ConvertBifrostMessagesToCohereMessages converts an array of Bifrost ResponsesMessage to Cohere message format
// This is the main conversion method from Bifrost to Cohere - handles all message types and returns messages
func ConvertBifrostMessagesToCohereMessages(bifrostMessages []schemas.ResponsesMessage, params *schemas.ResponsesParameters) []CohereMessage {
	// If only a single system / developer message is present, convert it to a user message.
	// Cohere requires a user message to be present in the conversation.
	if len(bifrostMessages) == 1 && bifrostMessages[0].Role != nil && (*bifrostMessages[0].Role == schemas.ResponsesInputMessageRoleSystem || *bifrostMessages[0].Role == schemas.ResponsesInputMessageRoleDeveloper) {
		msg := bifrostMessages[0]
		msg.Role = schemas.Ptr(schemas.ResponsesInputMessageRoleUser)
		if cohereMsg := convertBifrostMessageToCohereMessage(&msg); cohereMsg != nil {
			return []CohereMessage{*cohereMsg}
		}
	}

	var cohereMessages []CohereMessage
	var systemContent []string
	var pendingReasoningContentBlocks []CohereContentBlock
	var currentAssistantMessage *CohereMessage

	// flushAssistant emits the assistant turn being assembled, with any pending
	// thinking placed ahead of its other content (Cohere rejects thinking that
	// follows a text block).
	flushAssistant := func() {
		if currentAssistantMessage == nil {
			return
		}
		if len(pendingReasoningContentBlocks) > 0 {
			prependCohereThinking(currentAssistantMessage, pendingReasoningContentBlocks)
			pendingReasoningContentBlocks = nil
		}
		cohereMessages = append(cohereMessages, *currentAssistantMessage)
		currentAssistantMessage = nil
	}

	for _, msg := range bifrostMessages {
		// Handle nil Type with default
		msgType := schemas.ResponsesMessageTypeMessage
		if msg.Type != nil {
			msgType = *msg.Type
		}

		switch msgType {
		case schemas.ResponsesMessageTypeMessage:
			// Handle nil Role with default
			role := "user"
			if msg.Role != nil {
				role = string(*msg.Role)
			}

			// Cohere has no support for role "developer", so we treat it as "system"
			if role == "system" || role == "developer" {
				// Collect system messages separately for Cohere
				systemMsgs := convertBifrostMessageToCohereSystemContent(&msg)
				systemContent = append(systemContent, systemMsgs...)
			} else {
				// Convert regular message
				cohereMsg := convertBifrostMessageToCohereMessage(&msg)
				if cohereMsg != nil {
					if role == "assistant" {
						// Text after a finished assistant turn starts a new one; text after
						// pending reasoning joins it.
						if currentAssistantMessage != nil && cohereMessageHasNonThinkingContent(currentAssistantMessage) {
							flushAssistant()
						}
						if len(pendingReasoningContentBlocks) > 0 {
							prependCohereThinking(cohereMsg, pendingReasoningContentBlocks)
							pendingReasoningContentBlocks = nil
						}
						// Store assistant message for potential reasoning blocks and tool calls
						currentAssistantMessage = cohereMsg
					} else {
						flushAssistant()
						cohereMessages = append(cohereMessages, *cohereMsg)
					}
				}
			}

		case schemas.ResponsesMessageTypeReasoning:
			// Handle reasoning as thinking content blocks
			reasoningBlocks := convertBifrostReasoningToCohereThinking(&msg)
			if len(reasoningBlocks) > 0 {
				// Cohere requires thinking blocks to precede every other block in a
				// message, so reasoning that follows an assistant turn which already
				// carries text or tool calls opens a new assistant turn instead of
				// trailing it.
				if currentAssistantMessage != nil && cohereMessageHasNonThinkingContent(currentAssistantMessage) {
					flushAssistant()
				}
				if currentAssistantMessage == nil {
					currentAssistantMessage = &CohereMessage{
						Role: "assistant",
					}
				}
				pendingReasoningContentBlocks = append(pendingReasoningContentBlocks, reasoningBlocks...)
			}

		case schemas.ResponsesMessageTypeFunctionCall:
			// Cohere returns a reasoning/tool turn as ONE assistant message (thinking
			// and any text in content, the calls in tool_calls), which ingress splits
			// into reasoning, message and function_call items; fold them back so the
			// replayed turn has the shape Cohere produced.
			assistantMsg := convertBifrostFunctionCallToCohereMessage(&msg)
			if assistantMsg != nil {
				if currentAssistantMessage == nil {
					currentAssistantMessage = assistantMsg
				} else {
					currentAssistantMessage.ToolCalls = append(currentAssistantMessage.ToolCalls, assistantMsg.ToolCalls...)
				}
			}

		case schemas.ResponsesMessageTypeFunctionCallOutput:
			// Handle function call outputs
			toolMsg := convertBifrostFunctionCallOutputToCohereMessage(&msg)
			if toolMsg != nil {
				flushAssistant()
				cohereMessages = append(cohereMessages, *toolMsg)
			}
		}
	}

	// Flush the assistant turn still being assembled
	flushAssistant()

	// Prepend system messages if any
	if len(systemContent) > 0 {
		// Instructions lead the system prompt, ahead of any system/developer input (OpenAI semantics)
		if params != nil && params.Instructions != nil && *params.Instructions != "" {
			systemContent = append([]string{*params.Instructions}, systemContent...)
		}
		systemMsg := CohereMessage{
			Role:    "system",
			Content: NewStringContent(strings.Join(systemContent, "\n")),
		}
		cohereMessages = append([]CohereMessage{systemMsg}, cohereMessages...)
	} else if params != nil && params.Instructions != nil {
		// if no system messages, check if instructions are present
		systemMsg := CohereMessage{
			Role:    "system",
			Content: NewStringContent(*params.Instructions),
		}
		cohereMessages = append([]CohereMessage{systemMsg}, cohereMessages...)
	}

	return cohereMessages
}

// ConvertCohereMessagesToBifrostMessages converts an array of Cohere messages to Bifrost ResponsesMessage format
// This is the main conversion method from Cohere to Bifrost - handles all message types and content blocks
func ConvertCohereMessagesToBifrostMessages(cohereMessages []CohereMessage, isOutputMessage bool) []schemas.ResponsesMessage {
	var bifrostMessages []schemas.ResponsesMessage

	for _, msg := range cohereMessages {
		convertedMessages := convertSingleCohereMessageToBifrostMessages(&msg, isOutputMessage)
		bifrostMessages = append(bifrostMessages, convertedMessages...)
	}

	return bifrostMessages
}

// convertBifrostToolChoiceToCohereToolChoice converts a Responses tool choice
// to Cohere's. Cohere only accepts REQUIRED and NONE; leaving tool_choice unset
// lets the model decide, which is what "auto" means. Both the string form and
// the struct form (for example {"type":"function","name":"get_weather"}) are
// handled, matching the chat converter. A struct pinning a server tool leaves
// tool_choice unset: that tool is not sent to Cohere, and REQUIRED would force one of
// the others.
func convertBifrostToolChoiceToCohereToolChoice(toolChoice schemas.ResponsesToolChoice) *CohereToolChoice {
	if isResponsesToolChoiceNone(toolChoice) {
		choice := ToolChoiceNone
		return &choice
	}
	if toolChoice.IsForced() && !pinsResponsesServerTool(toolChoice) {
		choice := ToolChoiceRequired
		return &choice
	}
	return nil
}

// isResponsesToolChoiceNone reports whether the choice is "none", as a bare
// string, a {"type":"none"} struct, or an allowed_tools or mode-only struct with
// mode "none".
func isResponsesToolChoiceNone(toolChoice schemas.ResponsesToolChoice) bool {
	if toolChoice.ResponsesToolChoiceStr != nil {
		return schemas.ResponsesToolChoiceType(*toolChoice.ResponsesToolChoiceStr) == schemas.ResponsesToolChoiceTypeNone
	}
	if s := toolChoice.ResponsesToolChoiceStruct; s != nil {
		switch s.Type {
		case schemas.ResponsesToolChoiceTypeNone:
			return true
		case schemas.ResponsesToolChoiceTypeAllowedTools, "":
			return s.Mode != nil && schemas.ResponsesToolChoiceType(*s.Mode) == schemas.ResponsesToolChoiceTypeNone
		}
	}
	return false
}

// pinsResponsesServerTool reports whether the choice is a struct pinning a tool other
// than a function or custom one, such as {"type":"web_search_preview"}.
func pinsResponsesServerTool(toolChoice schemas.ResponsesToolChoice) bool {
	if toolChoice.ResponsesToolChoiceStr != nil || toolChoice.ResponsesToolChoiceStruct == nil {
		return false
	}
	switch toolChoice.ResponsesToolChoiceStruct.Type {
	case "", schemas.ResponsesToolChoiceTypeNone, schemas.ResponsesToolChoiceTypeAuto,
		schemas.ResponsesToolChoiceTypeAny, schemas.ResponsesToolChoiceTypeRequired,
		schemas.ResponsesToolChoiceTypeFunction, schemas.ResponsesToolChoiceTypeCustom,
		schemas.ResponsesToolChoiceTypeAllowedTools:
		return false
	}
	return true
}

// responsesToolChoiceNames returns the function and custom tool names a Responses tool
// choice limits the model to, or nil when it sets no limit. Server tool entries of an
// allowed_tools list carry no name, since those tools are not sent to Cohere; a list
// that holds them and names no function or custom tool returns an empty, non-nil set,
// so the function tools it leaves out stay uncallable.
func responsesToolChoiceNames(toolChoice schemas.ResponsesToolChoice) map[string]struct{} {
	s := toolChoice.ResponsesToolChoiceStruct
	if s == nil {
		return nil
	}
	switch s.Type {
	case schemas.ResponsesToolChoiceTypeFunction, schemas.ResponsesToolChoiceTypeCustom:
		if s.Name != nil && *s.Name != "" {
			return map[string]struct{}{*s.Name: {}}
		}
	case schemas.ResponsesToolChoiceTypeAllowedTools:
		names := make(map[string]struct{}, len(s.Tools))
		allowsServerTool := false
		for _, tool := range s.Tools {
			switch tool.Type {
			case "", string(schemas.ResponsesToolTypeFunction), string(schemas.ResponsesToolTypeCustom):
				if tool.Name != nil && *tool.Name != "" {
					names[*tool.Name] = struct{}{}
				}
			default:
				allowsServerTool = true
			}
		}
		if len(names) == 0 && !allowsServerTool {
			return nil
		}
		return names
	}
	return nil
}

// Helper functions for converting individual Cohere message types

// convertBifrostMessageToCohereSystemContent converts a Bifrost system message to Cohere system content
func convertBifrostMessageToCohereSystemContent(msg *schemas.ResponsesMessage) []string {
	var systemContent []string

	if msg.Content != nil {
		if msg.Content.ContentStr != nil {
			systemContent = append(systemContent, *msg.Content.ContentStr)
		} else if msg.Content.ContentBlocks != nil {
			for _, block := range msg.Content.ContentBlocks {
				if block.Text != nil {
					systemContent = append(systemContent, *block.Text)
				}
			}
		}
	}

	return systemContent
}

// cohereMessageHasNonThinkingContent reports whether msg carries anything other than thinking blocks.
func cohereMessageHasNonThinkingContent(msg *CohereMessage) bool {
	if len(msg.ToolCalls) > 0 {
		return true
	}
	if msg.Content == nil {
		return false
	}
	if msg.Content.StringContent != nil {
		return true
	}
	for _, block := range msg.Content.BlocksContent {
		if block.Type != CohereContentBlockTypeThinking {
			return true
		}
	}
	return false
}

// prependCohereThinking places thinking ahead of msg's existing content, the
// only order Cohere accepts within one message.
func prependCohereThinking(msg *CohereMessage, thinking []CohereContentBlock) {
	blocks := make([]CohereContentBlock, 0, len(thinking)+1)
	blocks = append(blocks, thinking...)
	if msg.Content != nil {
		if msg.Content.StringContent != nil {
			blocks = append(blocks, CohereContentBlock{Type: CohereContentBlockTypeText, Text: msg.Content.StringContent})
		} else {
			blocks = append(blocks, msg.Content.BlocksContent...)
		}
	}
	msg.Content = NewBlocksContent(blocks)
}

// convertBifrostMessageToCohereMessage converts a regular Bifrost message to Cohere message
func convertBifrostMessageToCohereMessage(msg *schemas.ResponsesMessage) *CohereMessage {
	role := "user"
	if msg.Role != nil {
		role = string(*msg.Role)
	}

	cohereMsg := CohereMessage{
		Role: role,
	}

	// Convert content - only if Content is not nil
	if msg.Content != nil {
		if msg.Content.ContentStr != nil {
			cohereMsg.Content = NewStringContent(*msg.Content.ContentStr)
		} else if msg.Content.ContentBlocks != nil {
			contentBlocks := convertResponsesMessageContentBlocksToCohere(msg.Content.ContentBlocks)
			cohereMsg.Content = NewBlocksContent(contentBlocks)
		}
	}

	return &cohereMsg
}

// convertBifrostReasoningToCohereThinking converts a Bifrost reasoning message to Cohere thinking blocks
func convertBifrostReasoningToCohereThinking(msg *schemas.ResponsesMessage) []CohereContentBlock {
	var thinkingBlocks []CohereContentBlock

	// Track whether the content blocks actually yielded reasoning rather than
	// branching on Content being non-nil. A non-nil but EMPTY ContentBlocks -- or
	// one carrying only non-reasoning blocks -- must fall through to
	// ResponsesReasoning instead of shadowing it, otherwise the replayed
	// reasoning is dropped with no error and no warning.
	emittedFromContentBlocks := false
	if msg.Content != nil {
		for _, block := range msg.Content.ContentBlocks {
			if block.Type == schemas.ResponsesOutputMessageContentTypeReasoning && block.Text != nil {
				thinkingBlocks = append(thinkingBlocks, CohereContentBlock{
					Type:     CohereContentBlockTypeThinking,
					Thinking: block.Text,
				})
				emittedFromContentBlocks = true
			}
		}
	}
	if msg.ResponsesReasoning == nil {
		return thinkingBlocks
	}

	// Not `emittedFromContentBlocks || ...`: the content blocks and the encrypted
	// token are independent facts, and a message can carry both. This file's own
	// ingress path produces exactly that shape - restoring EncryptedContent
	// leaves the visible reasoning blocks in place - so returning early here
	// dropped the token on the next turn, which is the turn it exists for.
	//
	// Only the SUMMARY is skipped when the content blocks already spoke, since
	// those two carry the same visible text and emitting both would duplicate it.

	// len(Summary), not Summary != nil. Every construction site of
	// schemas.ResponsesReasoning in this codebase sets an empty-but-non-nil
	// slice, and the field has no omitempty so that state survives a JSON round
	// trip -- so the nil check was true for essentially every real message, the
	// loop ran zero times, and the encrypted branch below was unreachable.
	if !emittedFromContentBlocks {
		for _, reasoningContent := range msg.ResponsesReasoning.Summary {
			text := reasoningContent.Text
			thinkingBlocks = append(thinkingBlocks, CohereContentBlock{
				Type:     CohereContentBlockTypeThinking,
				Thinking: &text,
			})
		}
	}

	// Emitted IN ADDITION to any summary, not instead of it: the visible summary
	// and the encrypted replay token are independent facts, and the next turn
	// needs whichever the upstream will accept. Cohere has no encrypted-reasoning
	// field, so it travels as a marked thinking block -- imperfect, but strictly
	// better than silently losing it.
	if enc := msg.ResponsesReasoning.EncryptedContent; enc != nil && *enc != "" {
		encryptedText := formatEncryptedReasoning(*enc)
		thinkingBlocks = append(thinkingBlocks, CohereContentBlock{
			Type:     CohereContentBlockTypeThinking,
			Thinking: &encryptedText,
		})
	}

	return thinkingBlocks
}

// Cohere has no encrypted-reasoning field, so the replay token travels as a
// marked thinking block. The marker is a transport detail of THIS provider
// pairing: both ends of it live here, and neither end is meaningful without the
// other. Egress-only was the original bug - the token was written out and never
// read back, so it reached clients as visible reasoning prose and was replayed
// as if the model had thought the marker itself.
const (
	encryptedReasoningPrefix = "[ENCRYPTED_REASONING: "
	encryptedReasoningSuffix = "]"
)

func formatEncryptedReasoning(enc string) string {
	return encryptedReasoningPrefix + enc + encryptedReasoningSuffix
}

// parseEncryptedReasoning recovers a replay token from a thinking block, and
// reports whether the block was a marker at all.
//
// Deliberately exact: only a block that is ENTIRELY the marker counts. A model
// that merely mentions the phrase mid-sentence is writing prose, and treating
// that as a replay token would both swallow real reasoning text and hand the
// provider a token it never issued.
func parseEncryptedReasoning(thinking string) (string, bool) {
	if !strings.HasPrefix(thinking, encryptedReasoningPrefix) ||
		!strings.HasSuffix(thinking, encryptedReasoningSuffix) {
		return "", false
	}
	enc := thinking[len(encryptedReasoningPrefix) : len(thinking)-len(encryptedReasoningSuffix)]
	if enc == "" {
		return "", false
	}
	return enc, true
}

// convertBifrostFunctionCallToCohereMessage converts a Bifrost function call to Cohere message
func convertBifrostFunctionCallToCohereMessage(msg *schemas.ResponsesMessage) *CohereMessage {
	assistantMsg := CohereMessage{
		Role: "assistant",
	}

	// Extract function call details
	var cohereToolCalls []CohereToolCall
	toolCall := CohereToolCall{
		Type:     "function",
		Function: &CohereFunction{},
	}

	if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.CallID != nil {
		toolCall.ID = msg.CallID
	}

	// Get function details from AssistantMessage
	if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.Arguments != nil {
		toolCall.Function.Arguments = *msg.ResponsesToolMessage.Arguments
	}

	// Get name from ToolMessage if available
	if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.Name != nil {
		toolCall.Function.Name = msg.ResponsesToolMessage.Name
	}

	cohereToolCalls = append(cohereToolCalls, toolCall)

	if len(cohereToolCalls) > 0 {
		assistantMsg.ToolCalls = cohereToolCalls
	}

	return &assistantMsg
}

// convertBifrostFunctionCallOutputToCohereMessage converts a Bifrost function call output to Cohere message
func convertBifrostFunctionCallOutputToCohereMessage(msg *schemas.ResponsesMessage) *CohereMessage {
	if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.CallID != nil {
		toolMsg := CohereMessage{
			Role: "tool",
		}

		// Extract content from ResponsesFunctionToolCallOutput if Content is not set
		// This is needed for OpenAI Responses API which uses an "output" field
		content := msg.Content
		if content == nil && msg.ResponsesToolMessage.Output != nil {
			content = &schemas.ResponsesMessageContent{}
			if msg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr != nil {
				content.ContentStr = msg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr
			} else if msg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks != nil {
				// Cohere tool messages take text only; media becomes a placeholder.
				content.ContentBlocks, _ = schemas.FlattenResponsesToolResultMedia(msg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks)
			}
		}

		// Convert content - only if Content is not nil
		if content != nil {
			if content.ContentStr != nil {
				toolMsg.Content = NewStringContent(*content.ContentStr)
			} else if content.ContentBlocks != nil {
				contentBlocks := convertResponsesMessageContentBlocksToCohere(content.ContentBlocks)
				toolMsg.Content = NewBlocksContent(contentBlocks)
			}
		}

		toolMsg.ToolCallID = msg.ResponsesToolMessage.CallID

		return &toolMsg
	}
	return nil
}

// convertSingleCohereMessageToBifrostMessages converts a single Cohere message to Bifrost messages
func convertSingleCohereMessageToBifrostMessages(cohereMsg *CohereMessage, isOutputMessage bool) []schemas.ResponsesMessage {
	var outputMessages []schemas.ResponsesMessage
	var reasoningContentBlocks []schemas.ResponsesMessageContentBlock
	// Replay token recovered from a marked thinking block, if this message carried one.
	var encryptedReasoning string

	// Handle text content first
	if cohereMsg.Content != nil {
		var content schemas.ResponsesMessageContent
		var contentBlocks []schemas.ResponsesMessageContentBlock

		if cohereMsg.Content.StringContent != nil {
			// Determine content block type based on message role and output flag
			blockType := schemas.ResponsesInputMessageContentBlockTypeText
			if isOutputMessage || cohereMsg.Role == "assistant" {
				blockType = schemas.ResponsesOutputMessageContentTypeText
			}

			contentBlocks = append(contentBlocks, schemas.ResponsesMessageContentBlock{
				Type: blockType,
				Text: cohereMsg.Content.StringContent,
			})
		} else if cohereMsg.Content.BlocksContent != nil {
			// Convert content blocks and separate reasoning blocks
			for _, block := range cohereMsg.Content.BlocksContent {
				if block.Type == CohereContentBlockTypeThinking {
					// A marker block is the encrypted replay token this
					// provider smuggles through the thinking channel, not
					// something the model thought. It goes back to
					// EncryptedContent, where the next turn's egress looks for
					// it, and is kept out of the visible reasoning text.
					if block.Thinking != nil {
						if enc, ok := parseEncryptedReasoning(*block.Thinking); ok {
							encryptedReasoning = enc
							continue
						}
					}
					// Collect reasoning blocks to create a single reasoning message
					reasoningContentBlocks = append(reasoningContentBlocks, schemas.ResponsesMessageContentBlock{
						Type: schemas.ResponsesOutputMessageContentTypeReasoning,
						Text: block.Thinking,
					})
				} else {
					converted := convertCohereContentBlockToBifrost(block)
					if converted.Type != "" {
						contentBlocks = append(contentBlocks, converted)
					}
				}
			}
		}

		content.ContentBlocks = contentBlocks

		// Create message output if we have content blocks
		if len(contentBlocks) > 0 {
			var role schemas.ResponsesMessageRoleType
			switch cohereMsg.Role {
			case "user":
				role = schemas.ResponsesInputMessageRoleUser
			case "assistant":
				role = schemas.ResponsesInputMessageRoleAssistant
			case "system":
				role = schemas.ResponsesInputMessageRoleSystem
			default:
				role = schemas.ResponsesInputMessageRoleUser
			}

			outputMsg := schemas.ResponsesMessage{
				Role:    &role,
				Content: &content,
				Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			}

			if isOutputMessage {
				outputMsg.ID = schemas.Ptr("msg_" + fmt.Sprintf("%d", time.Now().UnixNano()))
				outputMsg.Status = schemas.Ptr("completed")
			}

			outputMessages = append(outputMessages, outputMsg)
		}
	}

	// Handle reasoning blocks - prepend reasoning message if we collected any.
	//
	// The encrypted token counts on its own: a turn whose only reasoning was the
	// replay marker has no visible blocks left after it is extracted, and
	// gating solely on the block count would drop the token entirely - the very
	// bug this restores.
	if len(reasoningContentBlocks) > 0 || encryptedReasoning != "" {
		reasoning := &schemas.ResponsesReasoning{
			Summary: []schemas.ResponsesReasoningSummary{},
		}
		if encryptedReasoning != "" {
			reasoning.EncryptedContent = new(encryptedReasoning)
		}
		reasoningMessage := schemas.ResponsesMessage{
			ID:                 new("rs_" + fmt.Sprintf("%d", time.Now().UnixNano())),
			Type:               new(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: reasoning,
			Content: &schemas.ResponsesMessageContent{
				ContentBlocks: reasoningContentBlocks,
			},
		}
		// Prepend the reasoning message to the start of the messages list
		outputMessages = append([]schemas.ResponsesMessage{reasoningMessage}, outputMessages...)
	}

	// Handle tool calls
	if cohereMsg.ToolCalls != nil {
		for _, toolCall := range cohereMsg.ToolCalls {
			// Check if Function is nil to avoid nil pointer dereference
			if toolCall.Function == nil {
				// Skip this tool call if Function is nil
				continue
			}

			// Safely extract function name and arguments
			var functionName *string
			var functionArguments *string

			if toolCall.Function.Name != nil {
				functionName = toolCall.Function.Name
			} else {
				// Use empty string if Name is nil
				functionName = schemas.Ptr("")
			}

			// Arguments is a string, not a pointer, so it's safe to access directly
			functionArguments = schemas.Ptr(toolCall.Function.Arguments)

			toolCallMsg := schemas.ResponsesMessage{
				ID:     toolCall.ID,
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				Status: schemas.Ptr("completed"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					Name:      functionName,
					CallID:    toolCall.ID,
					Arguments: functionArguments,
				},
			}

			if isOutputMessage {
				role := schemas.ResponsesInputMessageRoleAssistant
				toolCallMsg.Role = &role
			}

			outputMessages = append(outputMessages, toolCallMsg)
		}
	}

	return outputMessages
}

// convertBifrostContentBlocksToCohere converts Bifrost content blocks to Cohere format
func convertResponsesMessageContentBlocksToCohere(blocks []schemas.ResponsesMessageContentBlock) []CohereContentBlock {
	var cohereBlocks []CohereContentBlock

	for _, block := range blocks {
		switch block.Type {
		case schemas.ResponsesInputMessageContentBlockTypeText, schemas.ResponsesOutputMessageContentTypeText:
			// Handle both input_text (user messages) and output_text (assistant messages)
			if block.Text != nil {
				cohereBlocks = append(cohereBlocks, CohereContentBlock{
					Type: CohereContentBlockTypeText,
					Text: block.Text,
				})
			}
		case schemas.ResponsesInputMessageContentBlockTypeImage:
			if block.ResponsesInputMessageContentBlockImage != nil && block.ResponsesInputMessageContentBlockImage.ImageURL != nil && *block.ResponsesInputMessageContentBlockImage.ImageURL != "" {
				cohereBlocks = append(cohereBlocks, CohereContentBlock{
					Type: CohereContentBlockTypeImage,
					ImageURL: &CohereImageURL{
						URL: *block.ResponsesInputMessageContentBlockImage.ImageURL,
					},
				})
			}
		case schemas.ResponsesOutputMessageContentTypeReasoning:
			if block.Text != nil {
				cohereBlocks = append(cohereBlocks, CohereContentBlock{
					Type:     CohereContentBlockTypeThinking,
					Thinking: block.Text,
				})
			}
		case schemas.ResponsesOutputMessageContentTypeFallback:
			// Anthropic-only server-side fallback boundary marker. Unlike compaction it
			// carries no user content (only from/to model names), so drop it rather than
			// rendering it as text.
			continue
		case schemas.ResponsesOutputMessageContentTypeCompaction:
			// Convert compaction to text block for Cohere (compaction is Anthropic-specific)
			if block.ResponsesOutputMessageContentCompaction != nil {
				if summary := strings.TrimSpace(block.ResponsesOutputMessageContentCompaction.Summary); summary != "" {
					cohereBlocks = append(cohereBlocks, CohereContentBlock{
						Type: CohereContentBlockTypeText,
						Text: schemas.Ptr(summary),
					})
				}
			}
		}
	}

	return cohereBlocks
}
