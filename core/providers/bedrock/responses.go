package bedrock

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// BedrockResponsesStreamState tracks state during streaming conversion for responses API
type BedrockResponsesStreamState struct {
	ContentIndexToOutputIndex map[int]int                                                    // Maps Bedrock contentBlockIndex to OpenAI output_index
	ToolArgumentBuffers       map[int]string                                                 // Maps output_index to accumulated tool argument JSON
	ItemIDs                   map[int]string                                                 // Maps output_index to item ID for stable IDs
	ToolCallIDs               map[int]string                                                 // Maps output_index to tool call ID (callID)
	ToolCallNames             map[int]string                                                 // Maps output_index to tool call name
	ReasoningContentIndices   map[int]bool                                                   // Tracks which content indices are reasoning blocks
	CodeInterpreterIndices    map[int]bool                                                   // Tracks which output indices are nova_code_interpreter calls
	NovaGroundingIndices      map[int]bool                                                   // Tracks which output indices are nova_grounding (web_search_call) blocks
	NovaGroundingCitations    map[int][]schemas.ResponsesWebSearchToolCallActionSearchSource // Collected citation sources per nova_grounding output index
	CompletedOutputIndices    map[int]bool                                                   // Tracks which output indices have been completed
	AnnotationIndices         map[int]int                                                    // Maps output_index to next annotation index for sequential citation numbering
	TextAnnotations           map[int][]schemas.ResponsesOutputMessageContentTextAnnotation  // Allocated only for cited streams; owned and cleared with this pooled state
	TextBuffers               map[int]*strings.Builder                                       // Maps output_index to accumulated text content for done events
	ReasoningTextBuffers      map[int]*strings.Builder                                       // Maps output_index to accumulated reasoning text for reasoning done events
	ReasoningSignatures       map[int]string                                                 // Maps output_index to the reasoning block's replay token (signature or redacted blob)
	OutputItems               map[int]*schemas.ResponsesMessage                              // Maps output_index to the completed output item, for response.completed's Output array
	CurrentOutputIndex        int                                                            // Current output index counter
	MessageID                 *string                                                        // Message ID (generated)
	Model                     *string                                                        // Model name
	StopReason                *string                                                        // Stop reason for the message
	NativeStopReason          string                                                         // Converse stopReason when it does not survive the Bifrost mapping
	ModelResponseFields       json.RawMessage                                                // messageStop additionalModelResponseFields, verbatim
	CreatedAt                 int                                                            // Timestamp for created_at consistency
	HasEmittedCreated         bool                                                           // Whether we've emitted response.created
	HasEmittedInProgress      bool                                                           // Whether we've emitted response.in_progress
	UsedStructuredOutputTool  bool                                                           // True when the SO tool block was intercepted and converted to text content
	Ctx                       context.Context                                                // Request context for restoring aliased tool names
}

// bedrockResponsesStreamStatePool provides a pool for Bedrock responses stream state objects.
var bedrockResponsesStreamStatePool = sync.Pool{
	New: func() interface{} {
		return &BedrockResponsesStreamState{
			ContentIndexToOutputIndex: make(map[int]int),
			ToolArgumentBuffers:       make(map[int]string),
			ItemIDs:                   make(map[int]string),
			ToolCallIDs:               make(map[int]string),
			ToolCallNames:             make(map[int]string),
			ReasoningContentIndices:   make(map[int]bool),
			CodeInterpreterIndices:    make(map[int]bool),
			NovaGroundingIndices:      make(map[int]bool),
			NovaGroundingCitations:    make(map[int][]schemas.ResponsesWebSearchToolCallActionSearchSource),
			CompletedOutputIndices:    make(map[int]bool),
			AnnotationIndices:         make(map[int]int),
			TextBuffers:               make(map[int]*strings.Builder),
			ReasoningTextBuffers:      make(map[int]*strings.Builder),
			ReasoningSignatures:       make(map[int]string),
			OutputItems:               make(map[int]*schemas.ResponsesMessage),
			CurrentOutputIndex:        0,
			CreatedAt:                 int(time.Now().Unix()),
			HasEmittedCreated:         false,
			HasEmittedInProgress:      false,
		}
	},
}

// acquireBedrockResponsesStreamState gets a Bedrock responses stream state from the pool.
func acquireBedrockResponsesStreamState() *BedrockResponsesStreamState {
	state := bedrockResponsesStreamStatePool.Get().(*BedrockResponsesStreamState)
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
	if state.ItemIDs == nil {
		state.ItemIDs = make(map[int]string)
	} else {
		clear(state.ItemIDs)
	}
	if state.ToolCallIDs == nil {
		state.ToolCallIDs = make(map[int]string)
	} else {
		clear(state.ToolCallIDs)
	}
	if state.ToolCallNames == nil {
		state.ToolCallNames = make(map[int]string)
	} else {
		clear(state.ToolCallNames)
	}
	if state.ReasoningContentIndices == nil {
		state.ReasoningContentIndices = make(map[int]bool)
	} else {
		clear(state.ReasoningContentIndices)
	}
	if state.CodeInterpreterIndices == nil {
		state.CodeInterpreterIndices = make(map[int]bool)
	} else {
		clear(state.CodeInterpreterIndices)
	}
	if state.NovaGroundingIndices == nil {
		state.NovaGroundingIndices = make(map[int]bool)
	} else {
		clear(state.NovaGroundingIndices)
	}
	if state.NovaGroundingCitations == nil {
		state.NovaGroundingCitations = make(map[int][]schemas.ResponsesWebSearchToolCallActionSearchSource)
	} else {
		clear(state.NovaGroundingCitations)
	}
	if state.CompletedOutputIndices == nil {
		state.CompletedOutputIndices = make(map[int]bool)
	} else {
		clear(state.CompletedOutputIndices)
	}
	if state.AnnotationIndices == nil {
		state.AnnotationIndices = make(map[int]int)
	} else {
		clear(state.AnnotationIndices)
	}
	if state.TextBuffers == nil {
		state.TextBuffers = make(map[int]*strings.Builder)
	} else {
		clear(state.TextBuffers)
	}
	if state.ReasoningTextBuffers == nil {
		state.ReasoningTextBuffers = make(map[int]*strings.Builder)
	} else {
		clear(state.ReasoningTextBuffers)
	}
	if state.ReasoningSignatures == nil {
		state.ReasoningSignatures = make(map[int]string)
	} else {
		clear(state.ReasoningSignatures)
	}
	if state.OutputItems == nil {
		state.OutputItems = make(map[int]*schemas.ResponsesMessage)
	} else {
		clear(state.OutputItems)
	}
	clear(state.TextAnnotations)
	// Reset other fields
	state.CurrentOutputIndex = 0
	state.MessageID = nil
	state.Model = nil
	state.StopReason = nil
	state.NativeStopReason = ""
	state.ModelResponseFields = nil
	state.CreatedAt = int(time.Now().Unix())
	state.HasEmittedCreated = false
	state.HasEmittedInProgress = false
	state.UsedStructuredOutputTool = false
	state.Ctx = nil
	return state
}

// NewBedrockResponsesStreamState returns a freshly initialised stream state for use in tests.
func NewBedrockResponsesStreamState() *BedrockResponsesStreamState {
	return acquireBedrockResponsesStreamState()
}

// releaseBedrockResponsesStreamState returns a Bedrock responses stream state to the pool.
func releaseBedrockResponsesStreamState(state *BedrockResponsesStreamState) {
	if state != nil {
		state.flush() // Clean before returning to pool
		bedrockResponsesStreamStatePool.Put(state)
	}
}

func (state *BedrockResponsesStreamState) flush() {
	clear(state.TextAnnotations)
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
	if state.ItemIDs == nil {
		state.ItemIDs = make(map[int]string)
	} else {
		clear(state.ItemIDs)
	}
	if state.ToolCallIDs == nil {
		state.ToolCallIDs = make(map[int]string)
	} else {
		clear(state.ToolCallIDs)
	}
	if state.ToolCallNames == nil {
		state.ToolCallNames = make(map[int]string)
	} else {
		clear(state.ToolCallNames)
	}
	if state.ReasoningContentIndices == nil {
		state.ReasoningContentIndices = make(map[int]bool)
	} else {
		clear(state.ReasoningContentIndices)
	}
	if state.CodeInterpreterIndices == nil {
		state.CodeInterpreterIndices = make(map[int]bool)
	} else {
		clear(state.CodeInterpreterIndices)
	}
	if state.NovaGroundingIndices == nil {
		state.NovaGroundingIndices = make(map[int]bool)
	} else {
		clear(state.NovaGroundingIndices)
	}
	if state.NovaGroundingCitations == nil {
		state.NovaGroundingCitations = make(map[int][]schemas.ResponsesWebSearchToolCallActionSearchSource)
	} else {
		clear(state.NovaGroundingCitations)
	}
	if state.CompletedOutputIndices == nil {
		state.CompletedOutputIndices = make(map[int]bool)
	} else {
		clear(state.CompletedOutputIndices)
	}
	if state.AnnotationIndices == nil {
		state.AnnotationIndices = make(map[int]int)
	} else {
		clear(state.AnnotationIndices)
	}
	if state.TextBuffers == nil {
		state.TextBuffers = make(map[int]*strings.Builder)
	} else {
		clear(state.TextBuffers)
	}
	if state.ReasoningTextBuffers == nil {
		state.ReasoningTextBuffers = make(map[int]*strings.Builder)
	} else {
		clear(state.ReasoningTextBuffers)
	}
	if state.ReasoningSignatures == nil {
		state.ReasoningSignatures = make(map[int]string)
	} else {
		clear(state.ReasoningSignatures)
	}
	if state.OutputItems == nil {
		state.OutputItems = make(map[int]*schemas.ResponsesMessage)
	} else {
		clear(state.OutputItems)
	}
	state.CurrentOutputIndex = 0
	state.MessageID = nil
	state.Model = nil
	state.StopReason = nil
	state.NativeStopReason = ""
	state.ModelResponseFields = nil
	state.CreatedAt = int(time.Now().Unix())
	state.HasEmittedCreated = false
	state.HasEmittedInProgress = false
	state.UsedStructuredOutputTool = false
}

// Each Bedrock reasoning block becomes its own reasoning item, so it holds a single
// summary block. summary_index is required on every reasoning_summary_* event.
const bedrockReasoningSummaryIndex = 0

// accumulateBedrockReasoningText buffers a reasoning delta so the terminal events can
// carry the summary text in full instead of an empty string.
func accumulateBedrockReasoningText(state *BedrockResponsesStreamState, outputIndex int, text string) {
	if state == nil || text == "" {
		return
	}
	if state.ReasoningTextBuffers == nil {
		state.ReasoningTextBuffers = make(map[int]*strings.Builder)
	}
	if state.ReasoningTextBuffers[outputIndex] == nil {
		state.ReasoningTextBuffers[outputIndex] = &strings.Builder{}
	}
	state.ReasoningTextBuffers[outputIndex].WriteString(text)
}

// recordBedrockReasoningSignature stores a reasoning block's replay token so the item that
// closes the block can carry it, whichever close path gets there first.
func recordBedrockReasoningSignature(state *BedrockResponsesStreamState, outputIndex int, delta *BedrockReasoningContentText) {
	if state == nil || delta == nil {
		return
	}
	if state.ReasoningSignatures == nil {
		state.ReasoningSignatures = make(map[int]string)
	}
	if delta.Signature != nil && *delta.Signature != "" {
		state.ReasoningSignatures[outputIndex] = *delta.Signature
	} else if delta.RedactedContent != nil && *delta.RedactedContent != "" {
		state.ReasoningSignatures[outputIndex] = *delta.RedactedContent
	}
}

// sortedReasoningContentIndices appends the stream's reasoning content indices to dst in the order
// the blocks arrived, so blocks still open close in that order; ranging over the map closed two
// of them in random order. Callers pass a small stack buffer, so a turn allocates nothing here.
func sortedReasoningContentIndices(dst []int, indices map[int]bool) []int {
	for idx := range indices {
		dst = append(dst, idx)
	}
	slices.Sort(dst)
	return dst
}

// takeBedrockReasoningSummary builds the completed reasoning item's summary and replay
// token from what the block accumulated, clearing both.
//
// The two travel together on purpose: replay signs the FIRST summary entry with
// encrypted_content, so summary text emitted without its signature reaches Converse as an
// unsigned reasoning block -- which Bedrock rejects. A block with no text keeps the empty
// summary, leaving the signature-only replay shape untouched.
func takeBedrockReasoningSummary(state *BedrockResponsesStreamState, outputIndex int) ([]schemas.ResponsesReasoningSummary, *string) {
	summary := []schemas.ResponsesReasoningSummary{}
	if state == nil {
		return summary, nil
	}
	var signature *string
	if sig, ok := state.ReasoningSignatures[outputIndex]; ok && sig != "" {
		sigCopy := sig
		signature = &sigCopy
		delete(state.ReasoningSignatures, outputIndex)
	}
	return summary, signature
}

// takeBedrockReasoningText returns the reasoning text accumulated for an output index and
// clears it, so a block closed by one of several close paths cannot be emitted twice.
func takeBedrockReasoningText(state *BedrockResponsesStreamState, outputIndex int) string {
	if state == nil {
		return ""
	}
	buf := state.ReasoningTextBuffers[outputIndex]
	if buf == nil {
		return ""
	}
	text := buf.String()
	delete(state.ReasoningTextBuffers, outputIndex)
	return text
}

// ToBifrostResponsesStream converts a Bedrock stream event to a Bifrost Responses Stream response
// Returns a slice of responses to support cases where a single event produces multiple responses
// recordBedrockOutputItems captures every output_item.done in a batch of emitted
// events onto the state, keyed by output index, so FinalizeBedrockStream can rebuild
// response.completed's Output array.
//
// Recording has to happen as items close, not at finalize time: an item closed
// mid-stream (on contentBlockStop) is marked in CompletedOutputIndices and skipped by
// the finalize loops, and its TextBuffers entry is deleted, so its content is
// unrecoverable afterwards. Scanning the emitted batch keeps this to two call sites
// instead of one at each of the nine output_item.done emitters, which is also why a
// new emitter cannot silently forget to register itself.
//
// The item is copied so a later mutation of the emitted event cannot reach into the
// terminal response.
func recordBedrockOutputItems(state *BedrockResponsesStreamState, responses []*schemas.BifrostResponsesStreamResponse) {
	if state == nil {
		return
	}
	for _, response := range responses {
		// Responses indices are item-local; Converse keeps the native block index on BedrockContentBlockIndex.
		if response != nil && response.ContentIndex != nil && *response.ContentIndex != 0 {
			response.ContentIndex = schemas.Ptr(0)
		}
		if response == nil || response.Type != schemas.ResponsesStreamResponseTypeOutputItemDone {
			continue
		}
		if response.Item == nil || response.OutputIndex == nil {
			continue
		}
		if bedrockItemHasAnnotations(response.Item) {
			item := schemas.DeepCopyResponsesMessage(*response.Item)
			state.OutputItems[*response.OutputIndex] = &item
			continue
		}
		item := *response.Item
		state.OutputItems[*response.OutputIndex] = &item
	}
}

// bedrockItemHasAnnotations reports whether a completed item carries citations, the only
// part of a text item that later events and post-hooks could otherwise share.
func bedrockItemHasAnnotations(item *schemas.ResponsesMessage) bool {
	if item.Content == nil {
		return false
	}
	for i := range item.Content.ContentBlocks {
		if text := item.Content.ContentBlocks[i].ResponsesOutputMessageContentText; text != nil && len(text.Annotations) > 0 {
			return true
		}
	}
	return false
}

// ToBifrostResponsesStream converts one Bedrock Converse stream event into Responses
// stream events, recording any completed output items on the state as it goes.
func (chunk *BedrockStreamEvent) ToBifrostResponsesStream(sequenceNumber int, state *BedrockResponsesStreamState) ([]*schemas.BifrostResponsesStreamResponse, *schemas.BifrostError, bool) {
	responses, bifrostErr, done := chunk.toBifrostResponsesStream(sequenceNumber, state)
	recordBedrockOutputItems(state, responses)
	return responses, bifrostErr, done
}

func (chunk *BedrockStreamEvent) toBifrostResponsesStream(sequenceNumber int, state *BedrockResponsesStreamState) ([]*schemas.BifrostResponsesStreamResponse, *schemas.BifrostError, bool) {
	switch {
	case chunk.Role != nil:
		// Message start - emit response.created and response.in_progress (OpenAI-style lifecycle)
		var responses []*schemas.BifrostResponsesStreamResponse

		// Generate message ID if not already set
		if state.MessageID == nil {
			messageID := fmt.Sprintf("msg_%d", state.CreatedAt)
			state.MessageID = &messageID
		}

		// Emit response.created
		if !state.HasEmittedCreated {
			response := &schemas.BifrostResponsesResponse{
				ID:        state.MessageID,
				CreatedAt: state.CreatedAt,
			}
			if state.Model != nil {
				response.Model = *state.Model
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
			if state.Model != nil {
				response.Model = *state.Model
			}
			responses = append(responses, &schemas.BifrostResponsesStreamResponse{
				Type:           schemas.ResponsesStreamResponseTypeInProgress,
				SequenceNumber: sequenceNumber + len(responses),
				Response:       response,
			})
			state.HasEmittedInProgress = true
		}

		// Don't pre-create any items here - let each content block create its own item when it first appears

		if len(responses) > 0 {
			return responses, nil, false
		}

	case chunk.Start != nil:
		// Handle content block start (text content or tool use)
		contentBlockIndex := 0
		if chunk.ContentBlockIndex != nil {
			contentBlockIndex = *chunk.ContentBlockIndex
		}

		// Check if this is a tool use start
		if chunk.Start.ToolUse != nil {
			var responses []*schemas.BifrostResponsesStreamResponse

			// Close any open reasoning blocks first (Anthropic sends content_block_stop before starting new blocks)
			for _, prevContentIndex := range sortedReasoningContentIndices(make([]int, 0, 8), state.ReasoningContentIndices) {
				prevOutputIndex, prevExists := state.ContentIndexToOutputIndex[prevContentIndex]
				if !prevExists {
					continue
				}

				// Skip already completed output indices
				if state.CompletedOutputIndices[prevOutputIndex] {
					continue
				}

				itemID := state.ItemIDs[prevOutputIndex]

				// For reasoning items, content_index is always 0
				reasoningContentIndex := 0

				// Emit reasoning_summary_text.done with the text accumulated for this block
				reasoningText := takeBedrockReasoningText(state, prevOutputIndex)
				reasoningDoneResponse := &schemas.BifrostResponsesStreamResponse{
					Type:                     schemas.ResponsesStreamResponseTypeReasoningSummaryTextDone,
					SequenceNumber:           sequenceNumber + len(responses),
					OutputIndex:              schemas.Ptr(prevOutputIndex),
					ContentIndex:             &reasoningContentIndex,
					BedrockContentBlockIndex: schemas.Ptr(prevContentIndex),
					SummaryIndex:             schemas.Ptr(bedrockReasoningSummaryIndex),
					Text:                     &reasoningText,
				}
				if itemID != "" {
					reasoningDoneResponse.ItemID = &itemID
				}
				responses = append(responses, reasoningDoneResponse)

				// Emit content_part.done for reasoning
				part := &schemas.ResponsesMessageContentBlock{
					Type: schemas.ResponsesOutputMessageContentTypeReasoning,
					Text: &reasoningText,
				}
				partDoneResponse := &schemas.BifrostResponsesStreamResponse{
					Type:                     schemas.ResponsesStreamResponseTypeContentPartDone,
					SequenceNumber:           sequenceNumber + len(responses),
					OutputIndex:              schemas.Ptr(prevOutputIndex),
					ContentIndex:             &reasoningContentIndex,
					BedrockContentBlockIndex: schemas.Ptr(prevContentIndex),
					Part:                     part,
				}
				if itemID != "" {
					partDoneResponse.ItemID = &itemID
				}
				responses = append(responses, partDoneResponse)

				// Emit output_item.done for reasoning
				statusCompleted := "completed"
				messageType := schemas.ResponsesMessageTypeReasoning
				role := schemas.ResponsesInputMessageRoleAssistant
				reasoningSummary, reasoningReplayToken := takeBedrockReasoningSummary(state, prevOutputIndex)
				if reasoningText != "" {
					reasoningSummary = append(reasoningSummary, schemas.ResponsesReasoningSummary{
						Type: schemas.ResponsesReasoningContentBlockTypeSummaryText,
						Text: reasoningText,
					})
				}
				doneItem := &schemas.ResponsesMessage{
					Type:   &messageType,
					Role:   &role,
					Status: &statusCompleted,
					ResponsesReasoning: &schemas.ResponsesReasoning{
						Summary:          reasoningSummary,
						EncryptedContent: reasoningReplayToken,
					},
				}
				if itemID != "" {
					doneItem.ID = &itemID
				}
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:                     schemas.ResponsesStreamResponseTypeOutputItemDone,
					SequenceNumber:           sequenceNumber + len(responses),
					OutputIndex:              schemas.Ptr(prevOutputIndex),
					ContentIndex:             &reasoningContentIndex,
					BedrockContentBlockIndex: schemas.Ptr(prevContentIndex),
					Item:                     doneItem,
				})

				// Mark this output index as completed
				state.CompletedOutputIndices[prevOutputIndex] = true
			}
			// Clear reasoning content indices after closing them
			clear(state.ReasoningContentIndices)

			// Close any open text blocks before starting tool calls
			// This ensures all text content is closed before tool calls begin
			for prevContentIndex, prevOutputIndex := range state.ContentIndexToOutputIndex {
				// Skip reasoning blocks (already handled above)
				if state.ReasoningContentIndices[prevContentIndex] {
					continue
				}

				// Skip already completed output indices
				if state.CompletedOutputIndices[prevOutputIndex] {
					continue
				}

				// Check if this is a text block (not a tool call)
				prevToolCallID := state.ToolCallIDs[prevOutputIndex]
				if prevToolCallID != "" {
					continue // This is a tool call, skip it for now
				}

				// This is a text block - close it
				prevItemID := state.ItemIDs[prevOutputIndex]
				if prevItemID == "" {
					continue
				}

				responses = appendBedrockTextDoneEvents(responses, state, prevOutputIndex, prevContentIndex, sequenceNumber)
			}

			// Close any open tool call blocks before starting a new one (Anthropic completes each block before starting next)
			for prevContentIndex, prevOutputIndex := range state.ContentIndexToOutputIndex {
				// Skip reasoning blocks (already handled above)
				if state.ReasoningContentIndices[prevContentIndex] {
					continue
				}

				// Skip already completed output indices
				if state.CompletedOutputIndices[prevOutputIndex] {
					continue
				}

				// Check if this is a tool call
				prevToolCallID := state.ToolCallIDs[prevOutputIndex]
				if prevToolCallID == "" {
					continue // Not a tool call
				}

				prevItemID := state.ItemIDs[prevOutputIndex]
				prevToolName := state.ToolCallNames[prevOutputIndex]
				accumulatedArgs := state.ToolArgumentBuffers[prevOutputIndex]
				statusCompleted := "completed"

				if state.CodeInterpreterIndices[prevOutputIndex] {
					ciEvents := emitCodeInterpreterDoneEvents(prevOutputIndex, prevContentIndex, prevItemID, prevToolCallID, accumulatedArgs, sequenceNumber+len(responses))
					responses = append(responses, ciEvents...)
				} else if state.NovaGroundingIndices[prevOutputIndex] {
					citations := state.NovaGroundingCitations[prevOutputIndex]
					wsEvents := emitNovaGroundingDoneEvents(prevOutputIndex, prevContentIndex, prevItemID, citations, accumulatedArgs, sequenceNumber+len(responses))
					responses = append(responses, wsEvents...)
				} else {
					// Close a regular function_call block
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
						Type:                     schemas.ResponsesStreamResponseTypeContentPartDone,
						SequenceNumber:           sequenceNumber + len(responses),
						OutputIndex:              schemas.Ptr(prevOutputIndex),
						ContentIndex:             schemas.Ptr(prevContentIndex),
						BedrockContentBlockIndex: schemas.Ptr(prevContentIndex),
						ItemID:                   &prevItemID,
						Part:                     part,
					})

					if accumulatedArgs != "" {
						argsDoneResponse := &schemas.BifrostResponsesStreamResponse{
							Type:           schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone,
							SequenceNumber: sequenceNumber + len(responses),
							OutputIndex:    schemas.Ptr(prevOutputIndex),
							Arguments:      &accumulatedArgs,
						}
						if prevItemID != "" {
							argsDoneResponse.ItemID = &prevItemID
						}
						responses = append(responses, argsDoneResponse)
					}

					toolDoneItem := &schemas.ResponsesMessage{
						ID:     &prevItemID,
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						Status: &statusCompleted,
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    &prevToolCallID,
							Name:      &prevToolName,
							Arguments: &accumulatedArgs,
						},
					}
					responses = append(responses, &schemas.BifrostResponsesStreamResponse{
						Type:                     schemas.ResponsesStreamResponseTypeOutputItemDone,
						SequenceNumber:           sequenceNumber + len(responses),
						OutputIndex:              schemas.Ptr(prevOutputIndex),
						ContentIndex:             schemas.Ptr(prevContentIndex),
						BedrockContentBlockIndex: schemas.Ptr(prevContentIndex),
						ItemID:                   &prevItemID,
						Item:                     toolDoneItem,
					})
				}

				// Mark this output index as completed
				state.CompletedOutputIndices[prevOutputIndex] = true
			}

			// Create new output index for this tool use
			outputIndex := state.CurrentOutputIndex
			state.ContentIndexToOutputIndex[contentBlockIndex] = outputIndex
			state.CurrentOutputIndex++

			toolUseID := chunk.Start.ToolUse.ToolUseID
			toolName := bedrockRestoreToolName(state.Ctx, chunk.Start.ToolUse.Name)
			state.ItemIDs[outputIndex] = toolUseID
			state.ToolCallIDs[outputIndex] = toolUseID
			state.ToolCallNames[outputIndex] = toolName

			// Initialize argument buffer
			state.ToolArgumentBuffers[outputIndex] = ""

			statusInProgress := "in_progress"

			if toolName == "nova_code_interpreter" {
				// Emit output_item.added then code_interpreter_call.in_progress
				state.CodeInterpreterIndices[outputIndex] = true
				item := &schemas.ResponsesMessage{
					ID:     &toolUseID,
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeCodeInterpreterCall),
					Status: &statusInProgress,
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						ResponsesCodeInterpreterToolCall: &schemas.ResponsesCodeInterpreterToolCall{
							ContainerID: toolUseID,
							Outputs:     []schemas.ResponsesCodeInterpreterOutput{},
						},
					},
				}
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:                     schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber:           sequenceNumber + len(responses),
					OutputIndex:              schemas.Ptr(outputIndex),
					ContentIndex:             schemas.Ptr(contentBlockIndex),
					BedrockContentBlockIndex: schemas.Ptr(contentBlockIndex),
					Item:                     item,
				})
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:                     schemas.ResponsesStreamResponseTypeCodeInterpreterCallInProgress,
					SequenceNumber:           sequenceNumber + len(responses),
					OutputIndex:              schemas.Ptr(outputIndex),
					ContentIndex:             schemas.Ptr(contentBlockIndex),
					BedrockContentBlockIndex: schemas.Ptr(contentBlockIndex),
					Item:                     item,
				})
			} else if toolName == string(BedrockSystemToolNovaGrounding) {
				state.NovaGroundingIndices[outputIndex] = true
				state.NovaGroundingCitations[outputIndex] = nil
				item := &schemas.ResponsesMessage{
					ID:     &toolUseID,
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
					Status: &statusInProgress,
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: &toolUseID,
						Action: &schemas.ResponsesToolMessageActionStruct{
							ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
								Type: "search",
							},
						},
					},
				}
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:                     schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber:           sequenceNumber + len(responses),
					OutputIndex:              schemas.Ptr(outputIndex),
					ContentIndex:             schemas.Ptr(contentBlockIndex),
					BedrockContentBlockIndex: schemas.Ptr(contentBlockIndex),
					Item:                     item,
				})
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeWebSearchCallInProgress,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ItemID:         &toolUseID,
				})
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeWebSearchCallSearching,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ItemID:         &toolUseID,
				})
			} else {
				item := &schemas.ResponsesMessage{
					ID:     &toolUseID,
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
					Status: &statusInProgress,
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID:    &toolUseID,
						Name:      &toolName,
						Arguments: schemas.Ptr(""),
					},
				}
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:                     schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber:           sequenceNumber + len(responses),
					OutputIndex:              schemas.Ptr(outputIndex),
					ContentIndex:             schemas.Ptr(contentBlockIndex),
					BedrockContentBlockIndex: schemas.Ptr(contentBlockIndex),
					Item:                     item,
				})
			}

			return responses, nil, false
		}
		// Text content start is handled by Role event, so we can ignore Start for text

	case chunk.ContentBlockIndex != nil && chunk.Delta != nil:
		// Handle contentBlockDelta event
		contentBlockIndex := *chunk.ContentBlockIndex
		outputIndex, exists := state.ContentIndexToOutputIndex[contentBlockIndex]
		if exists && state.CompletedOutputIndices[outputIndex] {
			return nil, nil, false
		}
		var responses []*schemas.BifrostResponsesStreamResponse
		var annotation *schemas.ResponsesOutputMessageContentTextAnnotation
		if chunk.Delta.Citation != nil {
			annotation = chunk.Delta.Citation.toBifrostAnnotation()
			if annotation == nil {
				return nil, nil, false
			}
		}
		if !exists {
			isTextBlock := chunk.Delta.Text != nil || annotation != nil
			// Check if this is a new content block that should close previous reasoning blocks

			// If this is a text delta with a new content block index, close any open reasoning blocks
			if isTextBlock && contentBlockIndex > 0 {
				for _, prevContentIndex := range sortedReasoningContentIndices(make([]int, 0, 8), state.ReasoningContentIndices) {
					if prevContentIndex < contentBlockIndex {
						prevOutputIndex, prevExists := state.ContentIndexToOutputIndex[prevContentIndex]
						if !prevExists {
							continue
						}

						itemID := state.ItemIDs[prevOutputIndex]

						// For reasoning items, content_index is always 0
						reasoningContentIndex := 0

						// Emit reasoning_summary_text.done with the text accumulated for this block
						reasoningText := takeBedrockReasoningText(state, prevOutputIndex)
						reasoningDoneResponse := &schemas.BifrostResponsesStreamResponse{
							Type:                     schemas.ResponsesStreamResponseTypeReasoningSummaryTextDone,
							SequenceNumber:           sequenceNumber + len(responses),
							OutputIndex:              schemas.Ptr(prevOutputIndex),
							ContentIndex:             &reasoningContentIndex,
							BedrockContentBlockIndex: schemas.Ptr(prevContentIndex),
							SummaryIndex:             schemas.Ptr(bedrockReasoningSummaryIndex),
							Text:                     &reasoningText,
						}
						if itemID != "" {
							reasoningDoneResponse.ItemID = &itemID
						}
						responses = append(responses, reasoningDoneResponse)

						// Emit content_part.done for reasoning
						part := &schemas.ResponsesMessageContentBlock{
							Type: schemas.ResponsesOutputMessageContentTypeReasoning,
							Text: &reasoningText,
						}
						partDoneResponse := &schemas.BifrostResponsesStreamResponse{
							Type:                     schemas.ResponsesStreamResponseTypeContentPartDone,
							SequenceNumber:           sequenceNumber + len(responses),
							OutputIndex:              schemas.Ptr(prevOutputIndex),
							ContentIndex:             &reasoningContentIndex,
							BedrockContentBlockIndex: schemas.Ptr(prevContentIndex),
							Part:                     part,
						}
						if itemID != "" {
							partDoneResponse.ItemID = &itemID
						}
						responses = append(responses, partDoneResponse)

						// Emit output_item.done for reasoning
						statusCompleted := "completed"
						messageType := schemas.ResponsesMessageTypeReasoning
						role := schemas.ResponsesInputMessageRoleAssistant
						reasoningSummary, reasoningReplayToken := takeBedrockReasoningSummary(state, prevOutputIndex)
						if reasoningText != "" {
							reasoningSummary = append(reasoningSummary, schemas.ResponsesReasoningSummary{
								Type: schemas.ResponsesReasoningContentBlockTypeSummaryText,
								Text: reasoningText,
							})
						}
						doneItem := &schemas.ResponsesMessage{
							Type:   &messageType,
							Role:   &role,
							Status: &statusCompleted,
							ResponsesReasoning: &schemas.ResponsesReasoning{
								Summary:          reasoningSummary,
								EncryptedContent: reasoningReplayToken,
							},
						}
						if itemID != "" {
							doneItem.ID = &itemID
						}
						responses = append(responses, &schemas.BifrostResponsesStreamResponse{
							Type:                     schemas.ResponsesStreamResponseTypeOutputItemDone,
							SequenceNumber:           sequenceNumber + len(responses),
							OutputIndex:              schemas.Ptr(prevOutputIndex),
							ContentIndex:             &reasoningContentIndex,
							BedrockContentBlockIndex: schemas.Ptr(prevContentIndex),
							Item:                     doneItem,
						})

						// Clear the reasoning content index tracking
						delete(state.ReasoningContentIndices, prevContentIndex)

						// Mark this output index as completed
						state.CompletedOutputIndices[prevOutputIndex] = true
					}
				}
			}

			// Create new output index for this content block
			outputIndex = state.CurrentOutputIndex
			state.CurrentOutputIndex++
			state.ContentIndexToOutputIndex[contentBlockIndex] = outputIndex

			// If this is a text delta for a new content block, create the text item
			if isTextBlock {
				// Generate stable ID for text item
				var itemID string
				if state.MessageID == nil {
					itemID = fmt.Sprintf("item_%d", outputIndex)
				} else {
					itemID = fmt.Sprintf("msg_%s_item_%d", *state.MessageID, outputIndex)
				}
				state.ItemIDs[outputIndex] = itemID

				// Create text item
				messageType := schemas.ResponsesMessageTypeMessage
				role := schemas.ResponsesInputMessageRoleAssistant
				item := &schemas.ResponsesMessage{
					ID:   &itemID,
					Type: &messageType,
					Role: &role,
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{}, // Empty blocks slice for mutation support
					},
				}

				// Emit output_item.added for text
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:                     schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber:           sequenceNumber + len(responses),
					OutputIndex:              schemas.Ptr(outputIndex),
					ContentIndex:             &contentBlockIndex,
					BedrockContentBlockIndex: schemas.Ptr(contentBlockIndex),
					Item:                     item,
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
					Type:                     schemas.ResponsesStreamResponseTypeContentPartAdded,
					SequenceNumber:           sequenceNumber + len(responses),
					OutputIndex:              schemas.Ptr(outputIndex),
					ContentIndex:             &contentBlockIndex,
					BedrockContentBlockIndex: schemas.Ptr(contentBlockIndex),
					ItemID:                   &itemID,
					Part:                     part,
				})
			}
		}

		switch {
		case chunk.Delta.Text != nil:
			// Handle text delta
			text := *chunk.Delta.Text
			if text != "" {
				// Accumulate text for done events
				if state.TextBuffers[outputIndex] == nil {
					state.TextBuffers[outputIndex] = &strings.Builder{}
				}
				state.TextBuffers[outputIndex].WriteString(text)
				itemID := state.ItemIDs[outputIndex]
				response := &schemas.BifrostResponsesStreamResponse{
					Type:                     schemas.ResponsesStreamResponseTypeOutputTextDelta,
					SequenceNumber:           sequenceNumber + len(responses),
					OutputIndex:              schemas.Ptr(outputIndex),
					ContentIndex:             &contentBlockIndex,
					BedrockContentBlockIndex: schemas.Ptr(contentBlockIndex),
					Delta:                    &text,
					LogProbs:                 []schemas.ResponsesOutputMessageContentTextLogProb{},
				}
				if itemID != "" {
					response.ItemID = &itemID
				}
				responses = append(responses, response)
			}

			return responses, nil, false

		case annotation != nil:
			if annotation.URL != nil && state.NovaGroundingIndices[outputIndex] {
				state.NovaGroundingCitations[outputIndex] = append(state.NovaGroundingCitations[outputIndex],
					schemas.ResponsesWebSearchToolCallActionSearchSource{Type: "url", URL: *annotation.URL, Title: annotation.Title})
			} else {
				if state.TextAnnotations == nil {
					state.TextAnnotations = make(map[int][]schemas.ResponsesOutputMessageContentTextAnnotation)
				}
				// Retain a copy: the annotation.added event below owns the original.
				state.TextAnnotations[outputIndex] = append(state.TextAnnotations[outputIndex], schemas.DeepCopyResponsesOutputMessageContentTextAnnotation(*annotation))
			}
			annotationIndex := state.AnnotationIndices[outputIndex]
			state.AnnotationIndices[outputIndex]++
			response := &schemas.BifrostResponsesStreamResponse{
				Type:                     schemas.ResponsesStreamResponseTypeOutputTextAnnotationAdded,
				SequenceNumber:           sequenceNumber + len(responses),
				OutputIndex:              schemas.Ptr(outputIndex),
				ContentIndex:             &contentBlockIndex,
				BedrockContentBlockIndex: schemas.Ptr(contentBlockIndex),
				AnnotationIndex:          &annotationIndex,
				Annotation:               annotation,
			}
			if itemID := state.ItemIDs[outputIndex]; itemID != "" {
				response.ItemID = &itemID
			}
			return append(responses, response), nil, false

		case chunk.Delta.ToolUse != nil:
			// Handle tool use delta - function call arguments or code interpreter code
			toolUseDelta := chunk.Delta.ToolUse

			if toolUseDelta.Input != "" {
				state.ToolArgumentBuffers[outputIndex] += toolUseDelta.Input

				itemID := state.ItemIDs[outputIndex]

				var response *schemas.BifrostResponsesStreamResponse
				if state.CodeInterpreterIndices[outputIndex] {
					// Each nova_code_interpreter delta is a complete JSON object {"snippet":"..."}.
					codeDelta := providerUtils.GetJSONField([]byte(toolUseDelta.Input), "snippet").String()
					response = &schemas.BifrostResponsesStreamResponse{
						Type:                     schemas.ResponsesStreamResponseTypeCodeInterpreterCallCodeDelta,
						SequenceNumber:           sequenceNumber,
						OutputIndex:              schemas.Ptr(outputIndex),
						ContentIndex:             &contentBlockIndex,
						BedrockContentBlockIndex: schemas.Ptr(contentBlockIndex),
						Delta:                    &codeDelta,
					}
				} else {
					response = &schemas.BifrostResponsesStreamResponse{
						Type:                     schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta,
						SequenceNumber:           sequenceNumber,
						OutputIndex:              schemas.Ptr(outputIndex),
						ContentIndex:             &contentBlockIndex,
						BedrockContentBlockIndex: schemas.Ptr(contentBlockIndex),
						Delta:                    &toolUseDelta.Input,
					}
				}
				if itemID != "" {
					response.ItemID = &itemID
				}
				return []*schemas.BifrostResponsesStreamResponse{response}, nil, false
			}

		case chunk.Delta.ReasoningContent != nil:
			// Handle reasoning content delta
			reasoningDelta := chunk.Delta.ReasoningContent

			// Check if this is the first reasoning delta for this content block
			if !state.ReasoningContentIndices[contentBlockIndex] {
				// First reasoning delta - emit output_item.added and content_part.added
				var responses []*schemas.BifrostResponsesStreamResponse

				// Generate stable ID for reasoning item
				var itemID string
				if state.MessageID == nil {
					itemID = fmt.Sprintf("reasoning_%d", outputIndex)
				} else {
					itemID = fmt.Sprintf("msg_%s_reasoning_%d", *state.MessageID, outputIndex)
				}
				state.ItemIDs[outputIndex] = itemID

				// Create reasoning item
				messageType := schemas.ResponsesMessageTypeReasoning
				role := schemas.ResponsesInputMessageRoleAssistant
				item := &schemas.ResponsesMessage{
					ID:   &itemID,
					Type: &messageType,
					Role: &role,
					ResponsesReasoning: &schemas.ResponsesReasoning{
						Summary: []schemas.ResponsesReasoningSummary{},
					},
				}

				// Preserve the replay token if present. Anthropic sends a signature,
				// OpenAI and xAI send an opaque redactedContent blob; both ride on
				// EncryptedContent and the shape decides how it is emitted back.
				if reasoningDelta.Signature != nil {
					item.ResponsesReasoning.EncryptedContent = reasoningDelta.Signature
				} else if reasoningDelta.RedactedContent != nil {
					item.ResponsesReasoning.EncryptedContent = reasoningDelta.RedactedContent
				}
				recordBedrockReasoningSignature(state, outputIndex, reasoningDelta)

				// Track that this content index is a reasoning block
				state.ReasoningContentIndices[contentBlockIndex] = true

				// Emit output_item.added
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:                     schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber:           sequenceNumber,
					OutputIndex:              schemas.Ptr(outputIndex),
					ContentIndex:             &contentBlockIndex,
					BedrockContentBlockIndex: schemas.Ptr(contentBlockIndex),
					Item:                     item,
				})

				// Emit content_part.added with empty reasoning_text part
				emptyText := ""
				part := &schemas.ResponsesMessageContentBlock{
					Type: schemas.ResponsesOutputMessageContentTypeReasoning,
					Text: &emptyText,
				}
				// Preserve signature in the content part if present
				if reasoningDelta.Signature != nil {
					part.Signature = reasoningDelta.Signature
				}
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:                     schemas.ResponsesStreamResponseTypeContentPartAdded,
					SequenceNumber:           sequenceNumber + len(responses),
					OutputIndex:              schemas.Ptr(outputIndex),
					ContentIndex:             &contentBlockIndex,
					BedrockContentBlockIndex: schemas.Ptr(contentBlockIndex),
					ItemID:                   &itemID,
					Part:                     part,
				})

				// If there's text content, also emit the delta
				if reasoningDelta.Text != nil && *reasoningDelta.Text != "" {
					accumulateBedrockReasoningText(state, outputIndex, *reasoningDelta.Text)
					deltaResponse := &schemas.BifrostResponsesStreamResponse{
						Type:                     schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta,
						SequenceNumber:           sequenceNumber + len(responses),
						OutputIndex:              schemas.Ptr(outputIndex),
						ContentIndex:             &contentBlockIndex,
						BedrockContentBlockIndex: schemas.Ptr(contentBlockIndex),
						SummaryIndex:             schemas.Ptr(bedrockReasoningSummaryIndex),
						Delta:                    reasoningDelta.Text,
						ItemID:                   &itemID,
					}
					responses = append(responses, deltaResponse)
				}

				return responses, nil, false
			} else {
				// Subsequent reasoning deltas - just emit the delta
				if reasoningDelta.Text != nil && *reasoningDelta.Text != "" {
					accumulateBedrockReasoningText(state, outputIndex, *reasoningDelta.Text)
					itemID := state.ItemIDs[outputIndex]
					response := &schemas.BifrostResponsesStreamResponse{
						Type:                     schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta,
						SequenceNumber:           sequenceNumber,
						OutputIndex:              schemas.Ptr(outputIndex),
						ContentIndex:             &contentBlockIndex,
						BedrockContentBlockIndex: schemas.Ptr(contentBlockIndex),
						SummaryIndex:             schemas.Ptr(bedrockReasoningSummaryIndex),
						Delta:                    reasoningDelta.Text,
					}
					if itemID != "" {
						response.ItemID = &itemID
					}
					return []*schemas.BifrostResponsesStreamResponse{response}, nil, false
				}

				// Handle signature deltas
				if reasoningDelta.Signature != nil {
					recordBedrockReasoningSignature(state, outputIndex, reasoningDelta)
					itemID := state.ItemIDs[outputIndex]
					response := &schemas.BifrostResponsesStreamResponse{
						Type:                     schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta,
						SequenceNumber:           sequenceNumber,
						OutputIndex:              schemas.Ptr(outputIndex),
						ContentIndex:             &contentBlockIndex,
						BedrockContentBlockIndex: schemas.Ptr(contentBlockIndex),
						SummaryIndex:             schemas.Ptr(bedrockReasoningSummaryIndex),
						Signature:                reasoningDelta.Signature, // Use signature field instead of delta
					}
					if itemID != "" {
						response.ItemID = &itemID
					}
					return []*schemas.BifrostResponsesStreamResponse{response}, nil, false
				}
			}
		}

	case chunk.ContentBlockStop && chunk.ContentBlockIndex != nil:
		contentIndex := *chunk.ContentBlockIndex
		outputIndex, exists := state.ContentIndexToOutputIndex[contentIndex]
		if exists && !state.CompletedOutputIndices[outputIndex] && !state.ReasoningContentIndices[contentIndex] &&
			state.ToolCallIDs[outputIndex] == "" && state.ItemIDs[outputIndex] != "" {
			return appendBedrockTextDoneEvents(nil, state, outputIndex, contentIndex, sequenceNumber), nil, false
		}
		// Reasoning and tool blocks retain their existing close paths.

	case chunk.StopReason != nil:
		// Stop reason - track it for the final response
		stopReason := convertBedrockStopReason(*chunk.StopReason)
		state.StopReason = &stopReason
		if bedrockStopReasonIsLossy(*chunk.StopReason) {
			state.NativeStopReason = *chunk.StopReason
		}
		// The event payload buffer is reused by the stream decoder, so the fields are copied.
		if fields := nonNullRawJSON(chunk.AdditionalModelResponseFields); fields != nil {
			state.ModelResponseFields = bytes.Clone(fields)
		}
		// Items should be closed explicitly when content blocks end
		return nil, nil, false
	}

	return nil, nil, false
}

// emitCodeInterpreterDoneEvents extracts the code from accumulated JSON args and emits
// code_interpreter_call.code.done + code_interpreter_call.completed + output_item.done in sequence.
func emitCodeInterpreterDoneEvents(outputIndex, contentIndex int, itemID, containerID, accumulatedArgs string, baseSequenceNumber int) []*schemas.BifrostResponsesStreamResponse {
	code := providerUtils.GetJSONField([]byte(accumulatedArgs), "snippet").String()
	statusCompleted := "completed"
	codeDone := &schemas.BifrostResponsesStreamResponse{
		Type:                     schemas.ResponsesStreamResponseTypeCodeInterpreterCallCodeDone,
		SequenceNumber:           baseSequenceNumber,
		OutputIndex:              schemas.Ptr(outputIndex),
		ContentIndex:             &contentIndex,
		BedrockContentBlockIndex: schemas.Ptr(contentIndex),
		ItemID:                   &itemID,
		Delta:                    &code,
	}
	doneItem := &schemas.ResponsesMessage{
		ID:     &itemID,
		Type:   schemas.Ptr(schemas.ResponsesMessageTypeCodeInterpreterCall),
		Status: &statusCompleted,
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			ResponsesCodeInterpreterToolCall: &schemas.ResponsesCodeInterpreterToolCall{
				Code:        &code,
				ContainerID: containerID,
				Outputs:     []schemas.ResponsesCodeInterpreterOutput{},
			},
		},
	}
	completed := &schemas.BifrostResponsesStreamResponse{
		Type:                     schemas.ResponsesStreamResponseTypeCodeInterpreterCallCompleted,
		SequenceNumber:           baseSequenceNumber + 1,
		OutputIndex:              schemas.Ptr(outputIndex),
		ContentIndex:             &contentIndex,
		BedrockContentBlockIndex: schemas.Ptr(contentIndex),
		ItemID:                   &itemID,
		Item:                     doneItem,
	}
	outputDone := &schemas.BifrostResponsesStreamResponse{
		Type:                     schemas.ResponsesStreamResponseTypeOutputItemDone,
		SequenceNumber:           baseSequenceNumber + 2,
		OutputIndex:              schemas.Ptr(outputIndex),
		ContentIndex:             &contentIndex,
		BedrockContentBlockIndex: schemas.Ptr(contentIndex),
		ItemID:                   &itemID,
		Item:                     doneItem,
	}
	return []*schemas.BifrostResponsesStreamResponse{codeDone, completed, outputDone}
}

// emitNovaGroundingDoneEvents emits web_search_call.completed + output_item.done for a nova_grounding block.
// accumulatedArgs holds the raw toolUse input JSON (e.g. `{"query":"..."}`) from the block's deltas.
func emitNovaGroundingDoneEvents(outputIndex, contentIndex int, itemID string, citations []schemas.ResponsesWebSearchToolCallActionSearchSource, accumulatedArgs string, baseSequenceNumber int) []*schemas.BifrostResponsesStreamResponse {
	statusCompleted := "completed"
	action := &schemas.ResponsesWebSearchToolCallAction{
		Type:    "search",
		Sources: citations,
	}
	// Extract the search query from the accumulated toolUse input.
	if q := providerUtils.GetJSONField([]byte(accumulatedArgs), "query").String(); q != "" {
		action.Query = &q
		action.Queries = []string{q}
	}
	doneItem := &schemas.ResponsesMessage{
		ID:     &itemID,
		Type:   schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
		Status: &statusCompleted,
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID: &itemID,
			Action: &schemas.ResponsesToolMessageActionStruct{
				ResponsesWebSearchToolCallAction: action,
			},
		},
	}
	return []*schemas.BifrostResponsesStreamResponse{
		{
			Type:           schemas.ResponsesStreamResponseTypeWebSearchCallCompleted,
			SequenceNumber: baseSequenceNumber,
			OutputIndex:    schemas.Ptr(outputIndex),
			ItemID:         &itemID,
		},
		{
			Type:                     schemas.ResponsesStreamResponseTypeOutputItemDone,
			SequenceNumber:           baseSequenceNumber + 1,
			OutputIndex:              schemas.Ptr(outputIndex),
			ContentIndex:             &contentIndex,
			BedrockContentBlockIndex: schemas.Ptr(contentIndex),
			ItemID:                   &itemID,
			Item:                     doneItem,
		},
	}
}

// copyBedrockAnnotations gives each done event its own annotations, so a post-hook edit to
// one event cannot reach another or the retained response.completed output.
func copyBedrockAnnotations(annotations []schemas.ResponsesOutputMessageContentTextAnnotation) []schemas.ResponsesOutputMessageContentTextAnnotation {
	out := make([]schemas.ResponsesOutputMessageContentTextAnnotation, len(annotations))
	for i := range annotations {
		out[i] = schemas.DeepCopyResponsesOutputMessageContentTextAnnotation(annotations[i])
	}
	return out
}

// ownedBedrockAnnotations hands the retained annotations to output_item.done: they are already
// copies owned by the state and are deleted once the item closes, so no second copy is needed.
func ownedBedrockAnnotations(annotations []schemas.ResponsesOutputMessageContentTextAnnotation) []schemas.ResponsesOutputMessageContentTextAnnotation {
	if annotations == nil {
		return []schemas.ResponsesOutputMessageContentTextAnnotation{}
	}
	return annotations
}

// appendBedrockTextDoneEvents closes text and citations at a block stop, tool start, or EOF.
func appendBedrockTextDoneEvents(responses []*schemas.BifrostResponsesStreamResponse, state *BedrockResponsesStreamState, outputIndex, contentIndex, sequenceNumber int) []*schemas.BifrostResponsesStreamResponse {
	annotations := state.TextAnnotations[outputIndex]
	itemID := state.ItemIDs[outputIndex]
	text := ""
	if buf := state.TextBuffers[outputIndex]; buf != nil {
		text = buf.String()
	}
	responses = append(responses, &schemas.BifrostResponsesStreamResponse{
		Type:                     schemas.ResponsesStreamResponseTypeOutputTextDone,
		SequenceNumber:           sequenceNumber + len(responses),
		OutputIndex:              &outputIndex,
		ContentIndex:             &contentIndex,
		BedrockContentBlockIndex: schemas.Ptr(contentIndex),
		ItemID:                   &itemID,
		Text:                     &text,
		LogProbs:                 []schemas.ResponsesOutputMessageContentTextLogProb{},
	})
	part := &schemas.ResponsesMessageContentBlock{
		Type: schemas.ResponsesOutputMessageContentTypeText,
		Text: schemas.Ptr(text),
		ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
			Annotations: copyBedrockAnnotations(annotations),
			LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
		},
	}
	responses = append(responses, &schemas.BifrostResponsesStreamResponse{
		Type:                     schemas.ResponsesStreamResponseTypeContentPartDone,
		SequenceNumber:           sequenceNumber + len(responses),
		OutputIndex:              &outputIndex,
		ContentIndex:             &contentIndex,
		BedrockContentBlockIndex: schemas.Ptr(contentIndex),
		ItemID:                   &itemID,
		Part:                     part,
	})
	contentBlocks := []schemas.ResponsesMessageContentBlock{}
	if text != "" || len(annotations) > 0 {
		contentBlocks = append(contentBlocks, schemas.ResponsesMessageContentBlock{
			Type: schemas.ResponsesOutputMessageContentTypeText,
			Text: schemas.Ptr(text),
			ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
				Annotations: ownedBedrockAnnotations(annotations),
				LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
			},
		})
	}
	responses = append(responses, &schemas.BifrostResponsesStreamResponse{
		Type:                     schemas.ResponsesStreamResponseTypeOutputItemDone,
		SequenceNumber:           sequenceNumber + len(responses),
		OutputIndex:              &outputIndex,
		ContentIndex:             &contentIndex,
		BedrockContentBlockIndex: schemas.Ptr(contentIndex),
		Item: &schemas.ResponsesMessage{
			ID:      &itemID,
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
			Status:  schemas.Ptr("completed"),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: contentBlocks},
		},
	})
	delete(state.TextAnnotations, outputIndex)
	delete(state.TextBuffers, outputIndex)
	state.CompletedOutputIndices[outputIndex] = true
	return responses
}

// FinalizeBedrockStream finalizes the stream by closing any open items and emitting completed event
func FinalizeBedrockStream(state *BedrockResponsesStreamState, sequenceNumber int, usage *schemas.ResponsesResponseUsage, trace *BedrockConverseTrace) []*schemas.BifrostResponsesStreamResponse {
	var responses []*schemas.BifrostResponsesStreamResponse

	// Synthesize lifecycle events if Bedrock never sent a messageStart
	if !state.HasEmittedCreated {
		if state.MessageID == nil {
			messageID := fmt.Sprintf("msg_%d", state.CreatedAt)
			state.MessageID = &messageID
		}
		createdResponse := &schemas.BifrostResponsesResponse{
			ID:        state.MessageID,
			CreatedAt: state.CreatedAt,
			Usage:     usage,
		}
		if state.Model != nil {
			createdResponse.Model = *state.Model
		}
		responses = append(responses, &schemas.BifrostResponsesStreamResponse{
			Type:           schemas.ResponsesStreamResponseTypeCreated,
			SequenceNumber: sequenceNumber + len(responses),
			Response:       createdResponse,
		})
		state.HasEmittedCreated = true
	}

	if !state.HasEmittedInProgress {
		inProgressResponse := &schemas.BifrostResponsesResponse{
			ID:        state.MessageID,
			CreatedAt: state.CreatedAt,
		}
		if state.Model != nil {
			inProgressResponse.Model = *state.Model
		}
		responses = append(responses, &schemas.BifrostResponsesStreamResponse{
			Type:           schemas.ResponsesStreamResponseTypeInProgress,
			SequenceNumber: sequenceNumber + len(responses),
			Response:       inProgressResponse,
		})
		state.HasEmittedInProgress = true
	}

	// Close any open items (text items and tool calls)
	for contentIndex, outputIndex := range state.ContentIndexToOutputIndex {
		// Skip reasoning blocks
		if state.ReasoningContentIndices[contentIndex] {
			continue
		}

		// Skip already completed output indices
		if state.CompletedOutputIndices[outputIndex] {
			continue
		}

		itemID := state.ItemIDs[outputIndex]
		if itemID == "" {
			continue
		}

		// Check if this is a tool call by looking at the tool call IDs
		toolCallID := state.ToolCallIDs[outputIndex]
		isToolCall := toolCallID != ""

		if isToolCall {
			toolName := state.ToolCallNames[outputIndex]
			accumulatedArgs := state.ToolArgumentBuffers[outputIndex]
			statusCompleted := "completed"

			if state.CodeInterpreterIndices[outputIndex] {
				ciEvents := emitCodeInterpreterDoneEvents(outputIndex, contentIndex, itemID, toolCallID, accumulatedArgs, sequenceNumber+len(responses))
				responses = append(responses, ciEvents...)
			} else if state.NovaGroundingIndices[outputIndex] {
				citations := state.NovaGroundingCitations[outputIndex]
				wsEvents := emitNovaGroundingDoneEvents(outputIndex, contentIndex, itemID, citations, accumulatedArgs, sequenceNumber+len(responses))
				responses = append(responses, wsEvents...)
			} else {
				// Close a regular function_call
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
					Type:                     schemas.ResponsesStreamResponseTypeContentPartDone,
					SequenceNumber:           sequenceNumber + len(responses),
					OutputIndex:              schemas.Ptr(outputIndex),
					ContentIndex:             &contentIndex,
					BedrockContentBlockIndex: schemas.Ptr(contentIndex),
					ItemID:                   &itemID,
					Part:                     part,
				})

				if accumulatedArgs != "" {
					response := &schemas.BifrostResponsesStreamResponse{
						Type:           schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone,
						SequenceNumber: sequenceNumber + len(responses),
						OutputIndex:    schemas.Ptr(outputIndex),
						Arguments:      &accumulatedArgs,
					}
					if itemID != "" {
						response.ItemID = &itemID
					}
					responses = append(responses, response)
				}

				doneItem := &schemas.ResponsesMessage{
					ID:     &itemID,
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
					Status: &statusCompleted,
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID:    &toolCallID,
						Name:      &toolName,
						Arguments: &accumulatedArgs,
					},
				}
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:                     schemas.ResponsesStreamResponseTypeOutputItemDone,
					SequenceNumber:           sequenceNumber + len(responses),
					OutputIndex:              schemas.Ptr(outputIndex),
					ContentIndex:             &contentIndex,
					BedrockContentBlockIndex: schemas.Ptr(contentIndex),
					ItemID:                   &itemID,
					Item:                     doneItem,
				})
			} // end else (regular function call)
		} else {
			responses = appendBedrockTextDoneEvents(responses, state, outputIndex, contentIndex, sequenceNumber)
		}

		// Mark this output index as completed
		state.CompletedOutputIndices[outputIndex] = true
	}

	// Close any open reasoning items
	for _, contentIndex := range sortedReasoningContentIndices(make([]int, 0, 8), state.ReasoningContentIndices) {
		outputIndex, exists := state.ContentIndexToOutputIndex[contentIndex]
		if !exists {
			continue
		}

		// Skip already completed output indices
		if state.CompletedOutputIndices[outputIndex] {
			continue
		}

		itemID := state.ItemIDs[outputIndex]

		// For reasoning items, content_index is always 0 (reasoning content is the first and only content part)
		reasoningContentIndex := 0

		// Emit reasoning_summary_text.done with the text accumulated for this block
		reasoningText := takeBedrockReasoningText(state, outputIndex)
		reasoningDoneResponse := &schemas.BifrostResponsesStreamResponse{
			Type:                     schemas.ResponsesStreamResponseTypeReasoningSummaryTextDone,
			SequenceNumber:           sequenceNumber + len(responses),
			OutputIndex:              schemas.Ptr(outputIndex),
			ContentIndex:             &reasoningContentIndex,
			BedrockContentBlockIndex: schemas.Ptr(contentIndex),
			SummaryIndex:             schemas.Ptr(bedrockReasoningSummaryIndex),
			Text:                     &reasoningText,
		}
		if itemID != "" {
			reasoningDoneResponse.ItemID = &itemID
		}
		responses = append(responses, reasoningDoneResponse)

		// Emit content_part.done for reasoning
		part := &schemas.ResponsesMessageContentBlock{
			Type: schemas.ResponsesOutputMessageContentTypeReasoning,
			Text: &reasoningText,
		}
		partDoneResponse := &schemas.BifrostResponsesStreamResponse{
			Type:                     schemas.ResponsesStreamResponseTypeContentPartDone,
			SequenceNumber:           sequenceNumber + len(responses),
			OutputIndex:              schemas.Ptr(outputIndex),
			ContentIndex:             &reasoningContentIndex,
			BedrockContentBlockIndex: schemas.Ptr(contentIndex),
			Part:                     part,
		}
		if itemID != "" {
			partDoneResponse.ItemID = &itemID
		}
		responses = append(responses, partDoneResponse)

		// Emit output_item.done for reasoning
		statusCompleted := "completed"
		messageType := schemas.ResponsesMessageTypeReasoning
		role := schemas.ResponsesInputMessageRoleAssistant
		reasoningSummary, reasoningReplayToken := takeBedrockReasoningSummary(state, outputIndex)
		if reasoningText != "" {
			reasoningSummary = append(reasoningSummary, schemas.ResponsesReasoningSummary{
				Type: schemas.ResponsesReasoningContentBlockTypeSummaryText,
				Text: reasoningText,
			})
		}
		doneItem := &schemas.ResponsesMessage{
			Type:   &messageType,
			Role:   &role,
			Status: &statusCompleted,
			ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary:          reasoningSummary,
				EncryptedContent: reasoningReplayToken,
			},
		}
		if itemID != "" {
			doneItem.ID = &itemID
		}
		responses = append(responses, &schemas.BifrostResponsesStreamResponse{
			Type:                     schemas.ResponsesStreamResponseTypeOutputItemDone,
			SequenceNumber:           sequenceNumber + len(responses),
			OutputIndex:              schemas.Ptr(outputIndex),
			ContentIndex:             &reasoningContentIndex,
			BedrockContentBlockIndex: schemas.Ptr(contentIndex),
			Item:                     doneItem,
		})

		// Mark this output index as completed
		state.CompletedOutputIndices[outputIndex] = true
	}

	// Note: Tool calls are already closed in the first loop above.
	// This section is intentionally left empty to avoid duplicate events.

	if usage.InputTokensDetails != nil {
		usage.InputTokens = usage.InputTokens + usage.InputTokensDetails.CachedReadTokens + usage.InputTokensDetails.CachedWriteTokens
	}

	// Capture the items this function just closed, alongside those recorded as they
	// closed mid-stream, so the Output array below covers the whole turn.
	recordBedrockOutputItems(state, responses)

	// Emit response.completed
	response := &schemas.BifrostResponsesResponse{
		ID:        state.MessageID,
		CreatedAt: state.CreatedAt,
		Usage:     usage,
	}

	// Populate the Output array from the accumulated items. OpenAI's Responses
	// contract requires response.completed to carry the full output, and clients
	// (notably the OpenAI Agents SDK) build the finished turn from it rather than
	// from the deltas. Walk output indices in order so the array matches the order
	// the items were streamed in.
	if len(state.OutputItems) > 0 {
		response.Output = make([]schemas.ResponsesMessage, 0, len(state.OutputItems))
		for i := 0; i < state.CurrentOutputIndex; i++ {
			if item, exists := state.OutputItems[i]; exists && item != nil {
				response.Output = append(response.Output, *item)
			}
		}
	}

	if trace != nil {
		response.ProviderExtraFields = map[string]interface{}{
			"trace": trace,
		}
	}
	response.ProviderExtraFields = withBedrockNativeStopFields(response.ProviderExtraFields, state.NativeStopReason, state.ModelResponseFields)
	if state.NativeStopReason != "" {
		response.StopSequence = bedrockMatchedStopSequence(state.ModelResponseFields)
	}

	if state.Model != nil {
		response.Model = *state.Model
	}
	if state.StopReason != nil {
		stopReason := *state.StopReason
		// If only the SO tool was consumed (no real tool calls in state), downgrade tool_calls → stop.
		if stopReason == string(schemas.BifrostFinishReasonToolCalls) && state.UsedStructuredOutputTool {
			hasRealToolCall := false
			for _, toolCallID := range state.ToolCallIDs {
				if toolCallID != "" {
					hasRealToolCall = true
					break
				}
			}
			if !hasRealToolCall {
				stopReason = string(schemas.BifrostFinishReasonStop)
			}
		}
		response.StopReason = &stopReason
	} else {
		// Infer stop reason based on whether tool calls are present
		hasToolCalls := false
		for _, toolCallID := range state.ToolCallIDs {
			if toolCallID != "" {
				hasToolCalls = true
				break
			}
		}
		if hasToolCalls {
			response.StopReason = schemas.Ptr("tool_calls")
		} else {
			response.StopReason = schemas.Ptr("stop")
		}
	}

	// Set Status/IncompleteDetails and the terminal event type per OpenAI's
	// Responses-API contract, matching the non-streaming switch above so
	// unmapped reasons leave Status unset on both paths.
	terminalEventType := schemas.ResponsesStreamResponseTypeCompleted
	if response.StopReason != nil {
		switch *response.StopReason {
		case string(schemas.BifrostFinishReasonLength):
			terminalEventType = schemas.ResponsesStreamResponseTypeIncomplete
			response.Status = schemas.Ptr(schemas.ResponsesResponseStatusIncomplete)
			response.IncompleteDetails = &schemas.ResponsesResponseIncompleteDetails{
				Reason: schemas.ResponsesResponseIncompleteReasonMaxOutputTokens,
			}
		case bedrockStopReasonContentFilter, bedrockStopReasonGuardrailIntervened:
			terminalEventType = schemas.ResponsesStreamResponseTypeIncomplete
			response.Status = schemas.Ptr(schemas.ResponsesResponseStatusIncomplete)
			response.IncompleteDetails = &schemas.ResponsesResponseIncompleteDetails{
				Reason: schemas.ResponsesResponseIncompleteReasonContentFilter,
			}
		case string(schemas.BifrostFinishReasonStop), string(schemas.BifrostFinishReasonToolCalls):
			if response.Status == nil {
				response.Status = schemas.Ptr(schemas.ResponsesResponseStatusCompleted)
			}
		}
	}

	responses = append(responses, &schemas.BifrostResponsesStreamResponse{
		Type:           terminalEventType,
		SequenceNumber: sequenceNumber + len(responses),
		Response:       response,
	})

	return responses
}

// buildBedrockTokenUsage maps Responses usage to Bedrock usage. Cached tokens are folded
// into InputTokens upstream, so they are copied into the cache fields and subtracted back
// out of InputTokens. Shared by the streaming and non-streaming converters to keep them in sync.
func buildBedrockTokenUsage(usage *schemas.ResponsesResponseUsage) *BedrockTokenUsage {
	if usage == nil {
		return nil
	}
	out := &BedrockTokenUsage{
		InputTokens:  usage.InputTokens,
		OutputTokens: usage.OutputTokens,
		TotalTokens:  usage.TotalTokens,
	}
	if usage.InputTokensDetails != nil {
		if usage.InputTokensDetails.CachedReadTokens > 0 {
			out.CacheReadInputTokens = usage.InputTokensDetails.CachedReadTokens
			out.InputTokens -= usage.InputTokensDetails.CachedReadTokens
		}
		if usage.InputTokensDetails.CachedWriteTokens > 0 {
			out.CacheWriteInputTokens = usage.InputTokensDetails.CachedWriteTokens
			if d := usage.InputTokensDetails.CachedWriteTokenDetails; d != nil {
				var cacheDetails []BedrockCacheWriteDetails
				if d.CachedWriteTokens5m > 0 {
					cacheDetails = append(cacheDetails, BedrockCacheWriteDetails{InputTokens: d.CachedWriteTokens5m, TTL: BedrockCacheWriteTTL5m})
				}
				if d.CachedWriteTokens1h > 0 {
					cacheDetails = append(cacheDetails, BedrockCacheWriteDetails{InputTokens: d.CachedWriteTokens1h, TTL: BedrockCacheWriteTTL1h})
				}
				out.CacheDetails = &cacheDetails
			}
			out.InputTokens -= usage.InputTokensDetails.CachedWriteTokens
		}
	}
	return out
}

// isTextlessReasoningItem reports a reasoning item with no text (e.g. Gemini's signature-only item), which opens no Converse block.
func isTextlessReasoningItem(item *schemas.ResponsesMessage) bool {
	if item == nil || item.Type == nil || *item.Type != schemas.ResponsesMessageTypeReasoning {
		return false
	}
	if r := item.ResponsesReasoning; r != nil {
		if len(r.Summary) > 0 && r.EncryptedContent != nil && *r.EncryptedContent != "" {
			return false
		}
		for _, s := range r.Summary {
			if s.Text != "" {
				return false
			}
		}
	}
	if item.Content != nil {
		if item.Content.ContentStr != nil && *item.Content.ContentStr != "" {
			return false
		}
		for _, b := range item.Content.ContentBlocks {
			if b.Text != nil && *b.Text != "" {
				return false
			}
		}
	}
	return true
}

type bedrockConverseStreamStateKeyType struct{}

var bedrockConverseStreamStateKey = bedrockConverseStreamStateKeyType{}

// bedrockConverseStreamStates holds per-stream block index and delta tracking outside
// BifrostContext (AGENTS.md: stream-sized maps must live in a top-level manager, not ctx).
// Entries are keyed by RequestID (with an opaque handle fallback for ctx without RequestID)
// and removed on terminal events, stream errors, StreamConfig.Cleanup, or owner cancellation.
var (
	bedrockConverseStreamStates    sync.Map // string -> *bedrockConverseStreamState
	bedrockConverseStreamStateSeq  atomic.Uint64
	bedrockConverseStreamLastSweep atomic.Int64
)

const bedrockConverseStreamSweepInterval = time.Second

// bedrockConverseStreamState assigns unique sequential Converse contentBlockIndex values
// per stream item/content block, tracks web_search_call start indices by item identity
// (ignoring content index shifts between start and done), and records whether a tool block
// already received an input delta.
type bedrockConverseStreamState struct {
	owner                 *schemas.BifrostContext
	stopCleanup           func() bool
	cleanupCancelled      bool
	mu                    sync.Mutex
	blockIndices          map[string]int
	webSearchStartIndices map[string]int
	pendingWebSearch      map[string]string
	nextBlockIndex        int
	sawToolInputDelta     map[int]bool
}

func (s *bedrockConverseStreamState) setStopCleanup(fn func() bool) {
	if s == nil || fn == nil {
		return
	}
	s.mu.Lock()
	if s.cleanupCancelled {
		s.mu.Unlock()
		fn()
		return
	}
	s.stopCleanup = fn
	s.mu.Unlock()
}

func (s *bedrockConverseStreamState) cancelCleanup() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.cleanupCancelled = true
	fn := s.stopCleanup
	s.stopCleanup = nil
	s.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func sweepFinishedBedrockConverseStreamStates() {
	now := time.Now().UnixNano()
	last := bedrockConverseStreamLastSweep.Load()
	if now-last < int64(bedrockConverseStreamSweepInterval) ||
		!bedrockConverseStreamLastSweep.CompareAndSwap(last, now) {
		return
	}
	bedrockConverseStreamStates.Range(func(key, value any) bool {
		state, _ := value.(*bedrockConverseStreamState)
		if state == nil || state.owner == nil || state.owner.Err() != nil {
			if bedrockConverseStreamStates.CompareAndDelete(key, value) && state != nil {
				state.cancelCleanup()
			}
		}
		return true
	})
}

func bedrockConverseStreamKey(ctx *schemas.BifrostContext) string {
	if ctx == nil {
		return ""
	}
	if key, ok := ctx.Value(bedrockConverseStreamStateKey).(string); ok && key != "" {
		return key
	}
	if reqID, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string); ok && reqID != "" {
		return reqID
	}
	return ""
}

func getOrCreateBedrockConverseStreamState(ctx *schemas.BifrostContext) *bedrockConverseStreamState {
	if ctx == nil {
		return nil
	}
	root := ctx.Root()
	key := bedrockConverseStreamKey(ctx)
	if key != "" {
		if existing, ok := bedrockConverseStreamStates.Load(key); ok {
			if state, ok := existing.(*bedrockConverseStreamState); ok && state != nil && state.owner == root {
				return state
			}
			// RequestID belongs to a different root context (e.g. sub-request); allocate a distinct handle.
			key = ""
		}
	}
	if key == "" {
		key = "bedrock-converse-stream-" + strconv.FormatUint(bedrockConverseStreamStateSeq.Add(1), 10)
	}
	ctx.SetValue(bedrockConverseStreamStateKey, key)

	state := &bedrockConverseStreamState{
		owner:                 root,
		blockIndices:          make(map[string]int),
		webSearchStartIndices: make(map[string]int),
		pendingWebSearch:      make(map[string]string),
		sawToolInputDelta:     make(map[int]bool),
	}
	actual, loaded := bedrockConverseStreamStates.LoadOrStore(key, state)
	if loaded {
		if existing, ok := actual.(*bedrockConverseStreamState); ok && existing != nil && existing.owner == root {
			return existing
		}
		// Collision with another root; store under a fresh handle.
		key = "bedrock-converse-stream-" + strconv.FormatUint(bedrockConverseStreamStateSeq.Add(1), 10)
		ctx.SetValue(bedrockConverseStreamStateKey, key)
		bedrockConverseStreamStates.Store(key, state)
	}
	if root != nil {
		finalKey := key
		state.setStopCleanup(context.AfterFunc(root, func() {
			bedrockConverseStreamStates.CompareAndDelete(finalKey, state)
		}))
	}
	sweepFinishedBedrockConverseStreamStates()
	return state
}

// ReleaseBedrockConverseStreamState drops the per-stream block index state for ctx.
// Safe to call multiple times or with nil ctx; called on terminal events, stream errors,
// and StreamConfig.Cleanup.
func ReleaseBedrockConverseStreamState(ctx *schemas.BifrostContext) {
	if ctx == nil {
		return
	}
	key := bedrockConverseStreamKey(ctx)
	if key == "" {
		return
	}
	root := ctx.Root()
	if existing, ok := bedrockConverseStreamStates.Load(key); ok {
		if state, ok := existing.(*bedrockConverseStreamState); ok && state != nil && state.owner == root {
			if bedrockConverseStreamStates.CompareAndDelete(key, existing) {
				state.cancelCleanup()
			}
		}
	}
}

func bedrockConverseBlockKey(bifrostResp *schemas.BifrostResponsesStreamResponse) string {
	contentIdx := 0
	if bifrostResp.ContentIndex != nil {
		contentIdx = *bifrostResp.ContentIndex
	}
	if bifrostResp.OutputIndex != nil {
		return fmt.Sprintf("out:%d:%d", *bifrostResp.OutputIndex, contentIdx)
	}
	if bifrostResp.ItemID != nil && *bifrostResp.ItemID != "" {
		return fmt.Sprintf("item:%s:%d", *bifrostResp.ItemID, contentIdx)
	}
	if bifrostResp.Item != nil && bifrostResp.Item.ID != nil && *bifrostResp.Item.ID != "" {
		return fmt.Sprintf("item:%s:%d", *bifrostResp.Item.ID, contentIdx)
	}
	return fmt.Sprintf("bare:%d", contentIdx)
}

func bedrockConverseWebSearchItemKey(bifrostResp *schemas.BifrostResponsesStreamResponse) string {
	if bifrostResp == nil {
		return ""
	}
	var toolUseID string
	if bifrostResp.Item != nil {
		if bifrostResp.Item.ResponsesToolMessage != nil && bifrostResp.Item.ResponsesToolMessage.CallID != nil && *bifrostResp.Item.ResponsesToolMessage.CallID != "" {
			toolUseID = *bifrostResp.Item.ResponsesToolMessage.CallID
		} else if bifrostResp.Item.ID != nil && *bifrostResp.Item.ID != "" {
			toolUseID = *bifrostResp.Item.ID
		}
	}
	if toolUseID == "" && bifrostResp.ItemID != nil && *bifrostResp.ItemID != "" {
		toolUseID = *bifrostResp.ItemID
	}
	if toolUseID == "" {
		return ""
	}
	if bifrostResp.OutputIndex != nil {
		return fmt.Sprintf("out:%d:ws:%s", *bifrostResp.OutputIndex, toolUseID)
	}
	return fmt.Sprintf("ws:%s", toolUseID)
}

func (s *bedrockConverseStreamState) blockIndexFor(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if idx, ok := s.blockIndices[key]; ok {
		return idx
	}
	idx := s.nextBlockIndex
	s.blockIndices[key] = idx
	s.nextBlockIndex++
	return idx
}

func (s *bedrockConverseStreamState) recordWebSearchStartIndex(itemKey string, idx int) {
	if s == nil || itemKey == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.webSearchStartIndices[itemKey] = idx
}

func (s *bedrockConverseStreamState) webSearchStartIndexFor(itemKey string) (int, bool) {
	if s == nil || itemKey == "" {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx, ok := s.webSearchStartIndices[itemKey]
	return idx, ok
}

func (s *bedrockConverseStreamState) recordPendingWebSearch(itemKey, blockKey, toolUseID string) {
	if s == nil || toolUseID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingWebSearch == nil {
		s.pendingWebSearch = make(map[string]string)
	}
	if itemKey != "" {
		s.pendingWebSearch[itemKey] = toolUseID
	}
	if blockKey != "" {
		s.pendingWebSearch[blockKey] = toolUseID
	}
}

func (s *bedrockConverseStreamState) takePendingWebSearch(itemKey, blockKey string) (string, bool) {
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pendingWebSearch) == 0 {
		return "", false
	}
	var toolUseID string
	var ok bool
	if itemKey != "" {
		toolUseID, ok = s.pendingWebSearch[itemKey]
	}
	if !ok && blockKey != "" {
		toolUseID, ok = s.pendingWebSearch[blockKey]
	}
	if ok {
		if itemKey != "" {
			delete(s.pendingWebSearch, itemKey)
		}
		if blockKey != "" {
			delete(s.pendingWebSearch, blockKey)
		}
	}
	return toolUseID, ok
}

func (s *bedrockConverseStreamState) markToolInputDelta(blockIndex int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sawToolInputDelta[blockIndex] = true
}

func (s *bedrockConverseStreamState) hasToolInputDelta(blockIndex int) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sawToolInputDelta[blockIndex]
}

func resolveBedrockConverseContentBlockIndex(state *bedrockConverseStreamState, bifrostResp *schemas.BifrostResponsesStreamResponse) int {
	if state != nil {
		return state.blockIndexFor(bedrockConverseBlockKey(bifrostResp))
	}
	if bifrostResp.ContentIndex != nil {
		return *bifrostResp.ContentIndex
	}
	return 0
}

// ToBedrockConverseStreamResponse converts a Bifrost Responses stream response to Bedrock streaming format.
// Returns a BedrockStreamEvent that represents the streaming event in Bedrock's format.
func ToBedrockConverseStreamResponse(bifrostResp *schemas.BifrostResponsesStreamResponse) (*BedrockStreamEvent, error) {
	return ToBedrockConverseStreamResponseWithContext(nil, bifrostResp)
}

// ToBedrockConverseStreamResponseWithContext converts a Bifrost Responses stream response to
// Bedrock streaming format while preserving per-stream block index allocation and tool input
// delta tracking across events in ctx.
func ToBedrockConverseStreamResponseWithContext(ctx *schemas.BifrostContext, bifrostResp *schemas.BifrostResponsesStreamResponse) (*BedrockStreamEvent, error) {
	if bifrostResp == nil {
		return nil, fmt.Errorf("bifrost stream response is nil")
	}

	state := getOrCreateBedrockConverseStreamState(ctx)
	event := &BedrockStreamEvent{}

	switch bifrostResp.Type {
	case schemas.ResponsesStreamResponseTypeCreated:
		// Message start - emit role event
		// Always set role for message start event
		role := "assistant"
		event.Role = &role

	case schemas.ResponsesStreamResponseTypeInProgress:
		// In progress - no-op for Bedrock (it doesn't have an explicit in_progress event)
		// Return nil to skip this event
		return nil, nil

	case schemas.ResponsesStreamResponseTypeOutputItemAdded:
		// Content block start — handles nova_grounding (web_search_call), function calls, and text items.
		if bifrostResp.Item != nil {
			// web_search_call (nova_grounding): prefer CallID when present, fall back to Item.ID
			// for native OpenAI web_search_call items that omit call_id.
			if bifrostResp.Item.Type != nil && *bifrostResp.Item.Type == schemas.ResponsesMessageTypeWebSearchCall {
				var toolUseID string
				if bifrostResp.Item.ResponsesToolMessage != nil && bifrostResp.Item.ResponsesToolMessage.CallID != nil {
					toolUseID = *bifrostResp.Item.ResponsesToolMessage.CallID
				} else if bifrostResp.Item.ID != nil {
					toolUseID = *bifrostResp.Item.ID
				}
				if toolUseID == "" {
					return nil, nil
				}
				var wsAction *schemas.ResponsesWebSearchToolCallAction
				if bifrostResp.Item.ResponsesToolMessage != nil && bifrostResp.Item.ResponsesToolMessage.Action != nil {
					wsAction = bifrostResp.Item.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction
				}
				if wsAction == nil {
					// Action is absent at added: defer opening until a query-bearing event arrives.
					state.recordPendingWebSearch(bedrockConverseWebSearchItemKey(bifrostResp), bedrockConverseBlockKey(bifrostResp), toolUseID)
					return nil, nil
				}
				hasQuery := wsAction.Query != nil && *wsAction.Query != ""
				if wsAction.Type != "search" && !hasQuery {
					// URL-only, queryless actions (e.g. open_page) never emit a {"query":...} delta.
					return nil, nil
				}
				contentBlockIndex := resolveBedrockConverseContentBlockIndex(state, bifrostResp)
				state.recordWebSearchStartIndex(bedrockConverseWebSearchItemKey(bifrostResp), contentBlockIndex)
				event.ContentBlockIndex = &contentBlockIndex
				event.Start = &BedrockContentBlockStart{
					ToolUse: &BedrockToolUseStart{
						ToolUseID: toolUseID,
						Name:      string(BedrockSystemToolNovaGrounding),
					},
				}
			} else if bifrostResp.Item.ResponsesToolMessage != nil && bifrostResp.Item.ResponsesToolMessage.Name != nil && bifrostResp.Item.ResponsesToolMessage.CallID != nil {
				// Regular function call
				contentBlockIndex := resolveBedrockConverseContentBlockIndex(state, bifrostResp)
				event.ContentBlockIndex = &contentBlockIndex
				event.Start = &BedrockContentBlockStart{
					ToolUse: &BedrockToolUseStart{
						ToolUseID: *bifrostResp.Item.ResponsesToolMessage.CallID,
						Name:      *bifrostResp.Item.ResponsesToolMessage.Name,
					},
				}
			} else if bifrostResp.Item.Content != nil || (bifrostResp.Item.Type != nil && *bifrostResp.Item.Type == schemas.ResponsesMessageTypeMessage) {
				// Text item added - Bedrock doesn't have an explicit text start event, so we skip it
				return nil, nil
			} else {
				return nil, nil
			}
		}

	case schemas.ResponsesStreamResponseTypeOutputTextAnnotationAdded:
		if bifrostResp.Annotation != nil {
			citation := bedrockCitationFromAnnotation(*bifrostResp.Annotation)
			if citation == nil {
				return nil, nil
			}
			contentBlockIndex := resolveBedrockConverseContentBlockIndex(state, bifrostResp)
			event.ContentBlockIndex = &contentBlockIndex
			event.Delta = &BedrockContentBlockDelta{
				Citation: citation,
			}
		} else {
			return nil, nil
		}

	case schemas.ResponsesStreamResponseTypeWebSearchCallInProgress,
		schemas.ResponsesStreamResponseTypeWebSearchCallSearching,
		schemas.ResponsesStreamResponseTypeWebSearchCallCompleted,
		schemas.ResponsesStreamResponseTypeWebSearchCallResultsAdded,
		schemas.ResponsesStreamResponseTypeWebSearchCallResultsCompleted:
		// No Bedrock equivalent for these status events — skip.
		return nil, nil

	case schemas.ResponsesStreamResponseTypeCodeInterpreterCallInProgress:
		// nova_code_interpreter → contentBlockStart
		if bifrostResp.Item != nil && bifrostResp.Item.ResponsesToolMessage != nil &&
			bifrostResp.Item.ResponsesToolMessage.ResponsesCodeInterpreterToolCall != nil {
			toolUseID := bifrostResp.Item.ResponsesToolMessage.ResponsesCodeInterpreterToolCall.ContainerID
			if toolUseID == "" && bifrostResp.Item.ID != nil {
				toolUseID = *bifrostResp.Item.ID
			}
			contentBlockIndex := resolveBedrockConverseContentBlockIndex(state, bifrostResp)
			event.ContentBlockIndex = &contentBlockIndex
			event.Start = &BedrockContentBlockStart{
				ToolUse: &BedrockToolUseStart{
					ToolUseID: toolUseID,
					Name:      string(BedrockSystemToolNovaCodeInterpreter),
				},
			}
		} else {
			return nil, nil
		}

	case schemas.ResponsesStreamResponseTypeCodeInterpreterCallCodeDelta:
		// nova_code_interpreter toolUse delta — wrap snippet back into {"snippet":"..."} JSON
		if bifrostResp.Delta != nil && *bifrostResp.Delta != "" {
			contentBlockIndex := resolveBedrockConverseContentBlockIndex(state, bifrostResp)
			inputJSON, _ := json.Marshal(map[string]string{"snippet": *bifrostResp.Delta})
			event.ContentBlockIndex = &contentBlockIndex
			event.Delta = &BedrockContentBlockDelta{
				ToolUse: &BedrockToolUseDelta{
					Input: string(inputJSON),
				},
			}
		} else {
			return nil, nil
		}

	case schemas.ResponsesStreamResponseTypeCodeInterpreterCallCodeDone,
		schemas.ResponsesStreamResponseTypeCodeInterpreterCallCompleted,
		schemas.ResponsesStreamResponseTypeCodeInterpreterCallInterpreting:
		// No Bedrock equivalent — skip.
		return nil, nil

	case schemas.ResponsesStreamResponseTypeOutputTextDelta:
		// Text delta
		if bifrostResp.Delta != nil && *bifrostResp.Delta != "" {
			contentBlockIndex := resolveBedrockConverseContentBlockIndex(state, bifrostResp)
			event.ContentBlockIndex = &contentBlockIndex
			event.Delta = &BedrockContentBlockDelta{
				Text: bifrostResp.Delta,
			}
		} else {
			// Skip empty deltas
			return nil, nil
		}

	case schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta:
		// Tool use delta (function call arguments)
		if bifrostResp.Delta != nil {
			contentBlockIndex := resolveBedrockConverseContentBlockIndex(state, bifrostResp)
			if *bifrostResp.Delta != "" {
				itemKey := bedrockConverseWebSearchItemKey(bifrostResp)
				blockKey := bedrockConverseBlockKey(bifrostResp)
				if toolUseID, ok := state.takePendingWebSearch(itemKey, blockKey); ok {
					state.recordWebSearchStartIndex(itemKey, contentBlockIndex)
					event.Start = &BedrockContentBlockStart{
						ToolUse: &BedrockToolUseStart{
							ToolUseID: toolUseID,
							Name:      string(BedrockSystemToolNovaGrounding),
						},
					}
				}
			}
			state.markToolInputDelta(contentBlockIndex)
			event.ContentBlockIndex = &contentBlockIndex
			event.Delta = &BedrockContentBlockDelta{
				ToolUse: &BedrockToolUseDelta{
					Input: *bifrostResp.Delta,
				},
			}
		}

	case schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta:
		// Reasoning content delta
		// Check if this is a signature delta or text delta
		if bifrostResp.Signature != nil {
			// This is a signature delta
			contentBlockIndex := resolveBedrockConverseContentBlockIndex(state, bifrostResp)
			event.ContentBlockIndex = &contentBlockIndex
			event.Delta = &BedrockContentBlockDelta{
				ReasoningContent: &BedrockReasoningContentText{
					Signature: bifrostResp.Signature,
				},
			}
		} else if bifrostResp.Delta != nil && *bifrostResp.Delta != "" {
			// This is reasoning text delta
			contentBlockIndex := resolveBedrockConverseContentBlockIndex(state, bifrostResp)
			event.ContentBlockIndex = &contentBlockIndex
			event.Delta = &BedrockContentBlockDelta{
				ReasoningContent: &BedrockReasoningContentText{
					Text: bifrostResp.Delta,
				},
			}
		} else {
			// Skip empty deltas
			return nil, nil
		}

	case schemas.ResponsesStreamResponseTypeOutputTextDone,
		schemas.ResponsesStreamResponseTypeContentPartDone,
		schemas.ResponsesStreamResponseTypeReasoningSummaryTextDone:
		// Content block done - the contentBlockStop is emitted on OutputItemDone,
		// matching the invoke path
		return nil, nil

	case schemas.ResponsesStreamResponseTypeOutputItemDone:
		// Item done - emit contentBlockStop. Bedrock terminates every content block
		// with a contentBlockStop event carrying the block's index; consumers that
		// assemble the message on block boundaries never finalize a block without it.
		if bifrostResp.ContentIndex == nil && isTextlessReasoningItem(bifrostResp.Item) {
			return nil, nil
		}
		var contentBlockIndex int
		isWebSearch := bifrostResp.Item != nil && bifrostResp.Item.Type != nil &&
			*bifrostResp.Item.Type == schemas.ResponsesMessageTypeWebSearchCall
		if isWebSearch {
			itemKey := bedrockConverseWebSearchItemKey(bifrostResp)
			blockKey := bedrockConverseBlockKey(bifrostResp)
			startIdx, hasStart := state.webSearchStartIndexFor(itemKey)
			if !hasStart {
				var wsAction *schemas.ResponsesWebSearchToolCallAction
				if bifrostResp.Item.ResponsesToolMessage != nil &&
					bifrostResp.Item.ResponsesToolMessage.Action != nil {
					wsAction = bifrostResp.Item.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction
				}
				hasQuery := wsAction != nil && wsAction.Query != nil && *wsAction.Query != ""
				isNativeSearch := bifrostResp.BedrockContentBlockIndex != nil && wsAction != nil && wsAction.Type == "search"
				if !hasQuery && !isNativeSearch {
					// No tool block was opened and no query arrived (e.g. open_page).
					state.takePendingWebSearch(itemKey, blockKey)
					return nil, nil
				}
				contentBlockIndex = resolveBedrockConverseContentBlockIndex(state, bifrostResp)
				if pendingToolUseID, wasPending := state.takePendingWebSearch(itemKey, blockKey); wasPending {
					state.recordWebSearchStartIndex(itemKey, contentBlockIndex)
					event.Start = &BedrockContentBlockStart{
						ToolUse: &BedrockToolUseStart{
							ToolUseID: pendingToolUseID,
							Name:      string(BedrockSystemToolNovaGrounding),
						},
					}
				}
			} else {
				contentBlockIndex = startIdx
			}
		} else {
			contentBlockIndex = resolveBedrockConverseContentBlockIndex(state, bifrostResp)
		}
		event.ContentBlockIndex = &contentBlockIndex
		event.ContentBlockStop = true

		// Native OpenAI web_search_call items carry the completed search query on
		// output_item.done with no prior argument-delta events; emit the {"query":...}
		// toolUse input delta before contentBlockStop unless an argument delta was
		// already streamed for this block (native Bedrock path).
		if isWebSearch &&
			!state.hasToolInputDelta(contentBlockIndex) &&
			(state != nil || bifrostResp.BedrockContentBlockIndex == nil) {
			hasToolUseID := (bifrostResp.Item.ResponsesToolMessage != nil &&
				bifrostResp.Item.ResponsesToolMessage.CallID != nil &&
				*bifrostResp.Item.ResponsesToolMessage.CallID != "") ||
				(bifrostResp.Item.ID != nil && *bifrostResp.Item.ID != "")
			if hasToolUseID && bifrostResp.Item.ResponsesToolMessage != nil &&
				bifrostResp.Item.ResponsesToolMessage.Action != nil &&
				bifrostResp.Item.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction != nil {
				if q := bifrostResp.Item.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction.Query; q != nil && *q != "" {
					if inputBytes, err := json.Marshal(map[string]string{"query": *q}); err == nil {
						event.Delta = &BedrockContentBlockDelta{
							ToolUse: &BedrockToolUseDelta{
								Input: string(inputBytes),
							},
						}
					}
				}
			}
		}

	// response.incomplete is terminal too: a truncated or filtered turn must still close
	// with messageStop, or the client never sees the stop reason or usage.
	case schemas.ResponsesStreamResponseTypeCompleted, schemas.ResponsesStreamResponseTypeIncomplete:
		defer ReleaseBedrockConverseStreamState(ctx)
		// Message stop - always set stopReason
		stopReason := "end_turn"
		if bifrostResp.Response != nil {
			// Recognized incomplete details win: an explicit stop reason may be provider-specific
			// (Anthropic "refusal") and not a valid Converse stopReason.
			var detailsReason string
			var detailsOK bool
			if d := bifrostResp.Response.IncompleteDetails; d != nil {
				detailsReason, detailsOK = bedrockStopReasonFromIncompleteDetails(d)
			}
			if detailsOK {
				stopReason = detailsReason
			} else if bifrostResp.Response.StopReason != nil {
				stopReason = convertBifrostToBedrockStopReason(*bifrostResp.Response.StopReason)
			}
			stopReason = restoreBedrockNativeStopReason(stopReason, bifrostResp.Response)
			event.AdditionalModelResponseFields = extractBedrockAdditionalModelResponseFields(bifrostResp.Response.ProviderExtraFields)
		}
		event.StopReason = &stopReason

		// Add usage if available
		if bifrostResp.Response != nil {
			event.Usage = buildBedrockTokenUsage(bifrostResp.Response.Usage)
		}
		// metrics is required on the Converse metadata event; final chunk latency is the stream total.
		event.Metrics = &BedrockConverseMetrics{LatencyMs: bifrostResp.ExtraFields.Latency}

		// Restore guardrail trace from provider extra fields
		if bifrostResp.Response != nil && bifrostResp.Response.ProviderExtraFields != nil {
			event.Trace = extractBedrockTrace(bifrostResp.Response.ProviderExtraFields["trace"])
		}

	case schemas.ResponsesStreamResponseTypeError:
		// Error - errors are handled separately by the router via BifrostError in the stream chunk
		// Return nil to skip this chunk
		return nil, nil

	default:
		// Unknown type - skip
		return nil, nil
	}

	if event.ContentBlockIndex != nil && bifrostResp.BedrockContentBlockIndex != nil {
		event.ContentBlockIndex = bifrostResp.BedrockContentBlockIndex
	}
	return event, nil
}

// BedrockEncodedEvent represents a single event ready for encoding to AWS Event Stream
type BedrockEncodedEvent struct {
	EventType string
	Payload   interface{}
}

// BedrockInvokeStreamChunkEvent represents the chunk event for invoke-with-response-stream
type BedrockInvokeStreamChunkEvent struct {
	Bytes []byte `json:"bytes"`
}

// withInvokeGuardrailOutcome merges the guardrail action and trace into the chunk's JSON, which
// is where InvokeModelWithResponseStream reports them: SDK clients decode only
// event["chunk"]["bytes"], so a field beside bytes would never reach them. A chunk that cannot
// take the fields is returned unchanged.
func withInvokeGuardrailOutcome(chunk []byte, action string, trace json.RawMessage) []byte {
	out := bytes.Clone(chunk)
	if action != "" {
		updated, err := providerUtils.SetRawJSONField(out, "amazon-bedrock-guardrailAction", []byte(strconv.Quote(action)))
		if err != nil {
			return chunk
		}
		out = updated
	}
	if len(trace) > 0 {
		updated, err := providerUtils.SetRawJSONField(out, "amazon-bedrock-trace", trace)
		if err != nil {
			return chunk
		}
		out = updated
	}
	return out
}

// ToEncodedEvents converts the flat BedrockStreamEvent into a sequence of specific events
func (event *BedrockStreamEvent) ToEncodedEvents() []BedrockEncodedEvent {
	var events []BedrockEncodedEvent

	for i, rawChunk := range event.InvokeModelRawChunks {
		// InvokeModelWithResponseStream reports the guardrail outcome once, inside the
		// last chunk, so it rides on the final frame of the terminal event only.
		if i == len(event.InvokeModelRawChunks)-1 {
			rawChunk = withInvokeGuardrailOutcome(rawChunk, event.InvokeModelGuardrailAction, event.InvokeModelTrace)
		}
		events = append(events, BedrockEncodedEvent{
			EventType: "chunk",
			Payload:   BedrockInvokeStreamChunkEvent{Bytes: rawChunk},
		})
	}

	if event.Role != nil {
		events = append(events, BedrockEncodedEvent{
			EventType: "messageStart",
			Payload: BedrockMessageStartEvent{
				Role: *event.Role,
			},
		})
	}

	if event.Start != nil {
		events = append(events, BedrockEncodedEvent{
			EventType: "contentBlockStart",
			Payload: struct {
				Start             *BedrockContentBlockStart `json:"start"`
				ContentBlockIndex *int                      `json:"contentBlockIndex"`
			}{
				Start:             event.Start,
				ContentBlockIndex: event.ContentBlockIndex,
			},
		})
	}

	if event.Delta != nil {
		events = append(events, BedrockEncodedEvent{
			EventType: "contentBlockDelta",
			Payload: struct {
				Delta             *BedrockContentBlockDelta `json:"delta"`
				ContentBlockIndex *int                      `json:"contentBlockIndex"`
			}{
				Delta:             event.Delta,
				ContentBlockIndex: event.ContentBlockIndex,
			},
		})
	}

	if event.ContentBlockStop {
		events = append(events, BedrockEncodedEvent{
			EventType: "contentBlockStop",
			Payload: struct {
				ContentBlockIndex *int `json:"contentBlockIndex"`
			}{
				ContentBlockIndex: event.ContentBlockIndex,
			},
		})
	}

	if event.StopReason != nil {
		events = append(events, BedrockEncodedEvent{
			EventType: "messageStop",
			Payload: BedrockMessageStopEvent{
				StopReason:                    *event.StopReason,
				AdditionalModelResponseFields: event.AdditionalModelResponseFields,
			},
		})
	}

	if event.Usage != nil || event.Metrics != nil || event.Trace != nil {
		events = append(events, BedrockEncodedEvent{
			EventType: "metadata",
			Payload: BedrockMetadataEvent{
				Usage:   event.Usage,
				Metrics: event.Metrics,
				Trace:   event.Trace,
			},
		})
	}

	return events
}

// ToBifrostResponsesRequest converts a BedrockConverseRequest to Bifrost Responses Request format
func (request *BedrockConverseRequest) ToBifrostResponsesRequest(ctx *schemas.BifrostContext) (*schemas.BifrostResponsesRequest, error) {
	if request == nil {
		return nil, fmt.Errorf("bedrock request is nil")
	}

	// Extract provider from model ID (format: "bedrock/model-name")
	provider, model := schemas.ParseModelString(request.ModelID, "")

	bifrostReq := &schemas.BifrostResponsesRequest{
		Provider:  provider,
		Model:     model,
		Params:    &schemas.ResponsesParameters{},
		Fallbacks: schemas.ParseFallbacks(request.Fallbacks),
	}

	// Convert messages using the new conversion method
	if err := validateBedrockToolResultContent(request.Messages); err != nil {
		return nil, err
	}
	convertedMessages := ConvertBedrockMessagesToBifrostMessages(ctx, request.Messages, request.System, false)
	bifrostReq.Input = convertedMessages

	// Convert inference config to parameters
	if request.InferenceConfig != nil {
		if request.InferenceConfig.MaxTokens != nil {
			bifrostReq.Params.MaxOutputTokens = request.InferenceConfig.MaxTokens
		}
		if request.InferenceConfig.Temperature != nil {
			bifrostReq.Params.Temperature = request.InferenceConfig.Temperature
		}
		if request.InferenceConfig.TopP != nil {
			bifrostReq.Params.TopP = request.InferenceConfig.TopP
		}
		if len(request.InferenceConfig.StopSequences) > 0 {
			if bifrostReq.Params.ExtraParams == nil {
				bifrostReq.Params.ExtraParams = make(map[string]interface{})
			}
			bifrostReq.Params.ExtraParams["stop"] = request.InferenceConfig.StopSequences
		}
	}

	// Convert tool config
	if request.ToolConfig != nil && len(request.ToolConfig.Tools) > 0 {
		for _, tool := range request.ToolConfig.Tools {
			if tool.ToolSpec != nil {
				bifrostTool := schemas.ResponsesTool{
					Type:                  schemas.ResponsesToolTypeFunction,
					Name:                  &tool.ToolSpec.Name,
					Description:           tool.ToolSpec.Description,
					DeferLoading:          tool.ToolSpec.DeferLoading,
					EagerInputStreaming:   tool.ToolSpec.EagerInputStreaming,
					ResponsesToolFunction: &schemas.ResponsesToolFunction{Strict: tool.ToolSpec.Strict},
				}

				// Handle different types for InputSchema.JSON
				if len(tool.ToolSpec.InputSchema.JSON) > 0 {
					var params schemas.ToolFunctionParameters
					if err := sonic.Unmarshal(tool.ToolSpec.InputSchema.JSON, &params); err == nil {
						bifrostTool.ResponsesToolFunction.Parameters = &params
					} else {
						// Fallback: unmarshal as map and convert
						var paramsMap map[string]interface{}
						if err := sonic.Unmarshal(tool.ToolSpec.InputSchema.JSON, &paramsMap); err == nil {
							params := convertMapToToolFunctionParameters(paramsMap)
							bifrostTool.ResponsesToolFunction.Parameters = params
						}
					}
				}

				bifrostReq.Params.Tools = append(bifrostReq.Params.Tools, bifrostTool)
			} else if tool.AnthropicToolSearch != nil {
				// Rebuild the neutral tool_search tool carried across by the invoke
				// ingress. The variant lives on Name — that is what the Anthropic
				// egress converter reads to pick regex vs bm25 — so recover it from
				// the dated type when the client omitted the name.
				name := tool.AnthropicToolSearch.Name
				if name == "" {
					name = schemas.ToolSearchVariantName(tool.AnthropicToolSearch.Type)
				}
				toolSearch := schemas.ResponsesTool{Type: schemas.ResponsesToolTypeToolSearch}
				if name != "" {
					toolSearch.Name = &name
				}
				bifrostReq.Params.Tools = append(bifrostReq.Params.Tools, toolSearch)
			} else if tool.SystemTool != nil {
				// Nova system tools: nova_grounding → web_search, nova_code_interpreter → code_interpreter
				var toolType schemas.ResponsesToolType
				switch tool.SystemTool.Name {
				case BedrockSystemToolNovaGrounding:
					toolType = schemas.ResponsesToolTypeWebSearch
				case BedrockSystemToolNovaCodeInterpreter:
					toolType = schemas.ResponsesToolTypeCodeInterpreter
				default:
					continue
				}
				bifrostReq.Params.Tools = append(bifrostReq.Params.Tools, schemas.ResponsesTool{Type: toolType})
			} else if tool.CachePoint != nil && !schemas.IsNovaModelFamily(ctx, bifrostReq.Model) {
				// add cache control to last tool in tools array
				if len(bifrostReq.Params.Tools) > 0 {
					bifrostReq.Params.Tools[len(bifrostReq.Params.Tools)-1].CacheControl = &schemas.CacheControl{
						Type: schemas.CacheControlTypeEphemeral,
						TTL:  tool.CachePoint.TTL,
					}
				}
			}
		}
	}

	// Convert tool choice
	if request.ToolConfig != nil && request.ToolConfig.ToolChoice != nil {
		toolChoice := request.ToolConfig.ToolChoice
		if toolChoice.Auto != nil {
			autoStr := string(schemas.ResponsesToolChoiceTypeAuto)
			bifrostReq.Params.ToolChoice = &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStr: &autoStr,
			}
		} else if toolChoice.Any != nil {
			anyStr := string(schemas.ResponsesToolChoiceTypeAny)
			bifrostReq.Params.ToolChoice = &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStr: &anyStr,
			}
		} else if toolChoice.Tool != nil {
			bifrostReq.Params.ToolChoice = &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
					Type: schemas.ResponsesToolChoiceTypeFunction,
					Name: &toolChoice.Tool.Name,
				},
			}
		}
	}

	// Convert guardrail config to extra params
	if request.GuardrailConfig != nil {
		if bifrostReq.Params.ExtraParams == nil {
			bifrostReq.Params.ExtraParams = make(map[string]interface{})
		}

		guardrailMap := map[string]interface{}{
			"guardrailIdentifier": request.GuardrailConfig.GuardrailIdentifier,
			"guardrailVersion":    request.GuardrailConfig.GuardrailVersion,
		}
		if request.GuardrailConfig.Trace != nil {
			guardrailMap["trace"] = *request.GuardrailConfig.Trace
		}
		if request.GuardrailConfig.StreamProcessingMode != nil {
			guardrailMap["streamProcessingMode"] = *request.GuardrailConfig.StreamProcessingMode
		}
		if request.GuardrailConfig.TagSuffix != "" {
			guardrailMap["tagSuffix"] = request.GuardrailConfig.TagSuffix
		}
		bifrostReq.Params.ExtraParams["guardrailConfig"] = guardrailMap
	}

	// Convert additional model request fields to extra params
	if request.AdditionalModelRequestFields.Len() > 0 {
		// Handle Anthropic thinking/reasoning_config format
		reasoningConfig, ok := request.AdditionalModelRequestFields.Get("thinking")
		if !ok {
			reasoningConfig, ok = request.AdditionalModelRequestFields.Get("reasoning_config")
		}
		if ok {
			// May arrive as *OrderedMap (HTTP unmarshal) or map[string]interface{} (in-process)
			if reasoningConfigOrderedMap, ok := schemas.SafeExtractOrderedMap(reasoningConfig); ok && reasoningConfigOrderedMap != nil {
				reasoningConfigMap := reasoningConfigOrderedMap.ToMap()
				if typeStr, ok := schemas.SafeExtractString(reasoningConfigMap["type"]); ok {
					if typeStr == "enabled" || typeStr == "adaptive" {
						var summary *string
						if summaryValue, ok := extraParamStringPointer(request.ExtraParams["reasoning_summary"]); ok {
							summary = summaryValue
						}
						// Converse has no reasoning-summary field, so an OpenAI reasoning
						// model routed through the /bedrock drop-in would never be asked
						// for summaries and would return no reasoning text at all - and
						// Converse usage has no reasoning-token field to fall back on, so
						// the caller's reasoning_config would produce nothing observable.
						// The gemini drop-in defaults the same way for the same reason
						// (gemini/utils.go convertGenerationConfigToResponsesParameters).
						if summary == nil && schemas.IsOpenAIModelFamily(ctx, bifrostReq.Model) {
							summary = schemas.Ptr("auto")
						}
						var (
							effortStr string
							found     bool
						)
						// Check for native output_config.effort first.
						// output_config may be preserved as OrderedMap by the merge path.
						if outputConfig, ok := request.AdditionalModelRequestFields.Get("output_config"); ok {
							if outputConfigOrderedMap, ok := schemas.SafeExtractOrderedMap(outputConfig); ok && outputConfigOrderedMap != nil {
								if effortValue, exists := outputConfigOrderedMap.Get("effort"); exists {
									effortStr, found = schemas.SafeExtractString(effortValue)
								}
							} else if outputConfigMap, ok := outputConfig.(map[string]interface{}); ok {
								effortStr, found = schemas.SafeExtractString(outputConfigMap["effort"])
							}
						}
						if found {
							var maxTokens *int
							if budgetTokens, ok := schemas.SafeExtractInt(reasoningConfigMap["budget_tokens"]); ok {
								maxTokens = schemas.Ptr(budgetTokens)
							}
							bifrostReq.Params.Reasoning = &schemas.ResponsesParametersReasoning{
								Effort:    schemas.Ptr(effortStr),
								MaxTokens: maxTokens,
								Summary:   summary,
							}
						} else if maxTokens, ok := schemas.SafeExtractInt(reasoningConfigMap["budget_tokens"]); ok {
							// Fallback: convert budget_tokens to effort
							minBudgetTokens := 0
							defaultMaxTokens := providerUtils.GetMaxOutputTokensOrDefault(bifrostReq.Provider, bifrostReq.Model, DefaultCompletionMaxTokens)
							if request.InferenceConfig != nil && request.InferenceConfig.MaxTokens != nil {
								defaultMaxTokens = *request.InferenceConfig.MaxTokens
							}
							if schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) {
								minBudgetTokens = anthropic.MinimumReasoningMaxTokens
							}
							effort := providerUtils.GetReasoningEffortFromBudgetTokens(maxTokens, minBudgetTokens, defaultMaxTokens)
							bifrostReq.Params.Reasoning = &schemas.ResponsesParametersReasoning{
								Effort:    schemas.Ptr(effort),
								MaxTokens: schemas.Ptr(maxTokens),
								Summary:   summary,
							}
						} else {
							// Adaptive with no explicit effort — default to "high"
							bifrostReq.Params.Reasoning = &schemas.ResponsesParametersReasoning{
								Effort:  schemas.Ptr("high"),
								Summary: summary,
							}
						}
						bifrostReq.Params.Reasoning.BlockBinding = converseThinkingBlockBinding(reasoningConfigMap["block_binding"])
					} else if typeStr == "between_tools" {
						bifrostReq.Params.Reasoning = &schemas.ResponsesParametersReasoning{
							Type: schemas.Ptr("between_tools"),
						}
						if outputConfig, ok := request.AdditionalModelRequestFields.Get("output_config"); ok {
							var effortValue interface{}
							if outputConfigOrderedMap, ok := schemas.SafeExtractOrderedMap(outputConfig); ok && outputConfigOrderedMap != nil {
								effortValue, _ = outputConfigOrderedMap.Get("effort")
							} else if outputConfigMap, ok := outputConfig.(map[string]interface{}); ok {
								effortValue = outputConfigMap["effort"]
							}
							if effortStr, ok := schemas.SafeExtractString(effortValue); ok {
								bifrostReq.Params.Reasoning.Effort = schemas.Ptr(effortStr)
							}
						}
					} else {
						bifrostReq.Params.Reasoning = &schemas.ResponsesParametersReasoning{
							Effort: schemas.Ptr("none"),
						}
					}
				}
			}
		}

		// Handle Nova reasoningConfig format (camelCase)
		if novaReasoningConfig, ok := request.AdditionalModelRequestFields.Get("reasoningConfig"); ok {
			if novaReasoningConfigOrderedMap, ok := schemas.SafeExtractOrderedMap(novaReasoningConfig); ok && novaReasoningConfigOrderedMap != nil {
				novaReasoningConfigMap := novaReasoningConfigOrderedMap.ToMap()
				if typeStr, ok := schemas.SafeExtractString(novaReasoningConfigMap["type"]); ok {
					if typeStr == "enabled" {
						// Extract maxReasoningEffort from Nova format
						if effortStr, ok := schemas.SafeExtractString(novaReasoningConfigMap["maxReasoningEffort"]); ok {
							bifrostReq.Params.Reasoning = &schemas.ResponsesParametersReasoning{
								Effort: schemas.Ptr(effortStr),
							}
						}
					} else if typeStr == "disabled" {
						bifrostReq.Params.Reasoning = &schemas.ResponsesParametersReasoning{
							Effort: schemas.Ptr("none"),
						}
					}
				}
			}
		}

		// ConverseInput has no store field, so additionalModelRequestFields is the only place
		// a /bedrock drop-in caller can ask an OpenAI-compatible target not to store (#7720).
		if store, ok := request.AdditionalModelRequestFields.Get("store"); ok {
			if storeBool, ok := store.(bool); ok {
				bifrostReq.Params.Store = &storeBool
			}
		}

		// ConverseInput has no prompt_cache_options field either. Since #8334 a gpt-5.6
		// target stays in implicit mode, so this is the only way a /bedrock caller can ask
		// for breakpoint-only caching, or turn caching off with no cachePoint (#8554).
		if raw, ok := request.AdditionalModelRequestFields.Get("prompt_cache_options"); ok {
			if om, ok := schemas.SafeExtractOrderedMap(raw); ok && om != nil {
				var options schemas.PromptCacheOptions
				if mode, ok := om.Get("mode"); ok {
					if s, ok := schemas.SafeExtractString(mode); ok {
						options.Mode = new(s)
					}
				}
				if ttl, ok := om.Get("ttl"); ok {
					if s, ok := schemas.SafeExtractString(ttl); ok {
						options.TTL = new(s)
					}
				}
				if options.Mode != nil || options.TTL != nil {
					bifrostReq.Params.PromptCacheOptions = &options
				}
			}
		}

		// The Converse spelling of parallel_tool_calls for Claude; egress re-synthesizes it per target.
		if choice, ok := request.AdditionalModelRequestFields.Get("tool_choice"); ok {
			if om, ok := choice.(*schemas.OrderedMap); ok && om.Len() == 1 {
				if disable, ok := om.Get("disable_parallel_tool_use"); ok {
					if disableBool, ok := disable.(bool); ok {
						bifrostReq.Params.ParallelToolCalls = new(!disableBool)
					}
				}
			}
		}
	}

	if include, ok := extraParamStringSlice(request.ExtraParams["include"]); ok {
		bifrostReq.Params.Include = include
	}

	// Convert performance config to extra params
	if request.PerformanceConfig != nil {
		if bifrostReq.Params.ExtraParams == nil {
			bifrostReq.Params.ExtraParams = make(map[string]interface{})
		}

		perfConfigMap := map[string]interface{}{}
		if request.PerformanceConfig.Latency != nil {
			perfConfigMap["latency"] = *request.PerformanceConfig.Latency
		}
		if len(perfConfigMap) > 0 {
			bifrostReq.Params.ExtraParams["performanceConfig"] = perfConfigMap
		}
	}

	// Convert prompt variables to extra params
	if len(request.PromptVariables) > 0 {
		if bifrostReq.Params.ExtraParams == nil {
			bifrostReq.Params.ExtraParams = make(map[string]interface{})
		}

		promptVarsMap := make(map[string]interface{})
		for key, value := range request.PromptVariables {
			varMap := map[string]interface{}{}
			if value.Text != nil {
				varMap["text"] = *value.Text
			}
			if len(varMap) > 0 {
				promptVarsMap[key] = varMap
			}
		}
		if len(promptVarsMap) > 0 {
			bifrostReq.Params.ExtraParams["promptVariables"] = promptVarsMap
		}
	}

	// Convert request metadata to extra params
	if len(request.RequestMetadata) > 0 {
		if bifrostReq.Params.ExtraParams == nil {
			bifrostReq.Params.ExtraParams = make(map[string]interface{})
		}
		bifrostReq.Params.ExtraParams["requestMetadata"] = request.RequestMetadata
	}

	// An Anthropic-dialect InvokeModel body may carry a top-level cache_control (automatic
	// caching). Converse has no such field, so it rides ExtraParams to the egress converter,
	// which turns it into a trailing cachePoint (or restores it on an Anthropic fallback).
	if cc, ok := request.ExtraParams["cache_control"]; ok && cc != nil {
		if bifrostReq.Params.ExtraParams == nil {
			bifrostReq.Params.ExtraParams = make(map[string]interface{})
		}
		bifrostReq.Params.ExtraParams["cache_control"] = cc
	}

	// Claude Code's auto-mode classifier request (safeguards) has no Converse field either.
	// Carried opaque, it lets responsesUsesAnthropicInvokePath route a supported model to
	// InvokeModel, where the Anthropic builder restores it with the dangerous-tool-use beta.
	if extraParamsHasSafeguards(request.ExtraParams) {
		sg := request.ExtraParams["safeguards"]
		if bifrostReq.Params.ExtraParams == nil {
			bifrostReq.Params.ExtraParams = make(map[string]interface{})
		}
		bifrostReq.Params.ExtraParams["safeguards"] = sg
	}

	// Convert additional model request fields to extra params
	if request.AdditionalModelRequestFields.Len() > 0 {
		fieldsToForward := request.AdditionalModelRequestFields
		// Reasoning keys already consumed into Params.Reasoning get re-synthesized on
		// egress; forwarding them verbatim too puts two copies on the wire and Bedrock
		// rejects the collision (e.g. reasoning_config expands to thinking, clashing
		// with the emitted thinking). output_config is left in place — egress deep-merges it.
		if bifrostReq.Params.Reasoning != nil || bifrostReq.Params.ParallelToolCalls != nil {
			fieldsToForward = request.AdditionalModelRequestFields.Clone()
			if bifrostReq.Params.Reasoning != nil {
				fieldsToForward.Delete("thinking")
				fieldsToForward.Delete("reasoning_config")
				fieldsToForward.Delete("reasoningConfig")
			}
			if bifrostReq.Params.ParallelToolCalls != nil {
				fieldsToForward.Delete("tool_choice")
			}
		}
		if fieldsToForward.Len() > 0 {
			if bifrostReq.Params.ExtraParams == nil {
				bifrostReq.Params.ExtraParams = make(map[string]interface{})
			}
			bifrostReq.Params.ExtraParams["additionalModelRequestFieldPaths"] = fieldsToForward
		}
	}

	// Convert additional model response field paths to extra params
	if len(request.AdditionalModelResponseFieldPaths) > 0 {
		if bifrostReq.Params.ExtraParams == nil {
			bifrostReq.Params.ExtraParams = make(map[string]interface{})
		}
		bifrostReq.Params.ExtraParams["additionalModelResponseFieldPaths"] = request.AdditionalModelResponseFieldPaths
	}

	return bifrostReq, nil
}

// ToBedrockResponsesRequest converts a BifrostRequest (Responses structure) back to BedrockConverseRequest
func ToBedrockResponsesRequest(ctx *schemas.BifrostContext, bifrostReq *schemas.BifrostResponsesRequest) (*BedrockConverseRequest, error) {
	if bifrostReq == nil {
		return nil, fmt.Errorf("bifrost request is nil")
	}
	bifrostReq = bifrostReq.HoistPerMessageEffort()

	// capModel is the canonical model used only for Anthropic capability gating
	capModel := schemas.ResolveCanonicalModel(ctx, bifrostReq.Model)
	caps := schemas.ResolveModelCaps(bifrostReq.Provider, capModel)

	// Filter provider-unsupported tools (e.g. an `mcp` server tool that points
	// back at Bifrost's own gateway) instead of failing the whole request. This
	// mirrors the Chat path (bedrock/utils.go ValidateChatToolsForProvider) and
	// restores pre-v1.5.0 behavior: function/custom tools are always kept, so the
	// model still sees the tools Bifrost injected/executes; only tools Bedrock's
	// Converse API genuinely can't consume are dropped. The kept slice is used
	// locally below — bifrostReq.Params.Tools is never mutated.
	var keepTools []schemas.ResponsesTool
	var providerDroppedTools []string
	if bifrostReq.Params != nil && bifrostReq.Params.Tools != nil {
		keepTools, providerDroppedTools = anthropic.ValidateResponsesToolsForProvider(bifrostReq.Params.Tools, caps)
	}

	bedrockReq := &BedrockConverseRequest{
		ModelID: bifrostReq.Model,
	}

	// map bifrost messages to bedrock messages using the new conversion method
	if bifrostReq.Input != nil {
		input := providerUtils.ResponsesBreakpointsAsCacheControl(bifrostReq.Input, bifrostReq.Params, BedrockMaxCachePoints)
		if schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) &&
			!caps.SupportsAssistantPrefill(ctx.Value(schemas.BifrostContextKeySupportsAssistantPrefill) != false) {
			trimmed := len(input)
			for trimmed > 0 && input[trimmed-1].Role != nil && *input[trimmed-1].Role == schemas.ResponsesInputMessageRoleAssistant {
				trimmed--
			}
			input = input[:trimmed]
		}

		// Inline mid-conversation system reminders for every family. Bedrock's prompt cache is
		// prefix-based for every model that has one: explicit cachePoint for Claude and Nova,
		// implicit exact-prefix matching for OpenAI models on Converse. Hoisting a reminder
		// into `system` grows the prefix front on every turn and forces a full miss (seen in
		// the field with Claude Code against global.openai.gpt-5.6-luna, which appends a
		// role:"system" <total_tokens> reminder after each turn). Models without a cache only
		// gain chronological order. Response rendering still passes false.
		messages, systemMessages, err := ConvertBifrostMessagesToBedrockMessages(ctx, capModel, input, true)
		if err != nil {
			return nil, fmt.Errorf("failed to convert Responses messages: %w", err)
		}
		bedrockReq.Messages = messages
		if len(systemMessages) > 0 {
			// Instructions lead the system prompt, ahead of any system/developer input (OpenAI semantics)
			if bifrostReq.Params != nil && bifrostReq.Params.Instructions != nil && *bifrostReq.Params.Instructions != "" {
				systemMessages = append([]BedrockSystemMessage{{Text: bifrostReq.Params.Instructions}}, systemMessages...)
			}
			bedrockReq.System = systemMessages
		} else {
			if bifrostReq.Params != nil && bifrostReq.Params.Instructions != nil {
				// if no system messages, check if instructions are present
				bedrockReq.System = []BedrockSystemMessage{
					{
						Text: bifrostReq.Params.Instructions,
					},
				}
			}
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
	}

	var responsesStructuredOutputTool *BedrockTool
	if maxTokens := providerUtils.GetMaxOutputTokensOrDefault(caps.Provider(), caps.Model(), 0); maxTokens > 0 {
		bedrockReq.InferenceConfig = &BedrockInferenceConfig{MaxTokens: schemas.Ptr(maxTokens)}
	}

	// Map basic parameters to inference config
	if bifrostReq.Params != nil {
		inferenceConfig := bedrockReq.InferenceConfig
		if inferenceConfig == nil {
			inferenceConfig = &BedrockInferenceConfig{}
		}

		if bifrostReq.Params.MaxOutputTokens != nil {
			inferenceConfig.MaxTokens = clampMaxTokens(ctx, bifrostReq.Params.MaxOutputTokens, caps)
		}
		if bifrostReq.Params.Temperature != nil {
			inferenceConfig.Temperature = bifrostReq.Params.Temperature
		}
		if bifrostReq.Params.TopP != nil {
			inferenceConfig.TopP = bifrostReq.Params.TopP
		}
		if bifrostReq.Params.Reasoning != nil {
			if bedrockReq.AdditionalModelRequestFields == nil {
				bedrockReq.AdditionalModelRequestFields = schemas.NewOrderedMap()
			}
			if bifrostReq.Params.Reasoning.Type != nil && *bifrostReq.Params.Reasoning.Type == "between_tools" &&
				schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) {
				// A thinking type, independent of effort: the caller's effort is forwarded as-is.
				if thinking := anthropic.BetweenToolsThinking(caps, bifrostReq.Params.Reasoning.Effort); thinking != nil {
					bedrockReq.AdditionalModelRequestFields.Set("thinking", map[string]any{"type": thinking.Type})
				}
				if bifrostReq.Params.Reasoning.Effort != nil && *bifrostReq.Params.Reasoning.Effort != "none" &&
					caps.SupportsNativeEffort(anthropic.DefaultSupportsNativeEffort(caps.Model())) {
					setOutputConfigField(bedrockReq.AdditionalModelRequestFields, "effort", anthropic.MapBifrostEffortToAnthropic(*bifrostReq.Params.Reasoning.Effort))
				}
			} else if bifrostReq.Params.Reasoning.MaxTokens != nil {
				tokenBudget := *bifrostReq.Params.Reasoning.MaxTokens
				if *bifrostReq.Params.Reasoning.MaxTokens == -1 {
					// bedrock does not support dynamic reasoning budget like gemini
					// setting it to default max tokens
					tokenBudget = anthropic.MinimumReasoningMaxTokens
				}
				if schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) {
					if caps.AdaptiveOnlyThinking(anthropic.DefaultAdaptiveOnlyThinking(caps.Model())) {
						thinkingConfig := map[string]any{
							"type": "adaptive",
						}
						// Mirror the effort arm below: without an explicit display these
						// models emit no visible thinking blocks, so a caller who asked
						// for a reasoning budget would get a 200 carrying no reasoning.
						if bifrostReq.Params.Reasoning.Summary != nil {
							if *bifrostReq.Params.Reasoning.Summary == "none" {
								thinkingConfig["display"] = "omitted"
							} else {
								thinkingConfig["display"] = "summarized"
							}
						} else {
							thinkingConfig["display"] = "summarized"
						}
						bedrockReq.AdditionalModelRequestFields.Set("thinking", thinkingConfig)
						// Preserve a co-present effort — these models support effort,
						// and the budget is otherwise dropped.
						if bifrostReq.Params.Reasoning.Effort != nil && *bifrostReq.Params.Reasoning.Effort != "none" {
							setOutputConfigField(bedrockReq.AdditionalModelRequestFields, "effort", caps.NormalizeReasoningEffort(anthropic.MapBifrostEffortToAnthropic(*bifrostReq.Params.Reasoning.Effort), anthropic.DefaultEffortControl(caps.Model())))
						}
					} else {
						if tokenBudget < anthropic.MinimumReasoningMaxTokens {
							return nil, fmt.Errorf("reasoning.max_tokens must be >= %d for anthropic", anthropic.MinimumReasoningMaxTokens)
						}
						bedrockReq.AdditionalModelRequestFields.Set("thinking", map[string]any{
							"type":          "enabled",
							"budget_tokens": tokenBudget,
						})
					}
				} else if schemas.IsNovaModelFamily(ctx, bifrostReq.Model) {
					minBudgetTokens := MinimumReasoningMaxTokens
					modelDefaultMaxTokens := providerUtils.GetMaxOutputTokensOrDefault(bifrostReq.Provider, bifrostReq.Model, DefaultCompletionMaxTokens)
					defaultMaxTokens := modelDefaultMaxTokens
					if inferenceConfig.MaxTokens != nil {
						defaultMaxTokens = *inferenceConfig.MaxTokens
					} else {
						inferenceConfig.MaxTokens = schemas.Ptr(modelDefaultMaxTokens)
					}
					maxReasoningEffort := providerUtils.GetReasoningEffortFromBudgetTokens(tokenBudget, minBudgetTokens, defaultMaxTokens)
					typeStr := "enabled"
					switch maxReasoningEffort {
					case "high":
						inferenceConfig.MaxTokens = nil
						inferenceConfig.Temperature = nil
						inferenceConfig.TopP = nil
					case "minimal":
						maxReasoningEffort = "low"
					case "none":
						typeStr = "disabled"
					}

					config := map[string]any{
						"type": typeStr,
					}
					if typeStr != "disabled" {
						config["maxReasoningEffort"] = maxReasoningEffort
					}

					bedrockReq.AdditionalModelRequestFields.Set("reasoningConfig", config)
				} else if config := resolveConverseReasoningEffort(ctx, caps); config.field != "" {
					effort := bifrostReq.Params.Reasoning.Effort
					if config.field == schemas.FieldReasoningEffort && effort != nil && *effort == schemas.ReasoningEffortNone {
						// An explicit "none" must not be replaced by a budget-derived effort.
						config.set(bedrockReq.AdditionalModelRequestFields, caps, effort)
					} else {
						// Converse exposes no token budget for these models, so express the
						// budget as the effort it corresponds to.
						defaultMaxTokens := providerUtils.GetMaxOutputTokensOrDefault(bifrostReq.Provider, bifrostReq.Model, DefaultCompletionMaxTokens)
						if inferenceConfig.MaxTokens != nil {
							defaultMaxTokens = *inferenceConfig.MaxTokens
						}
						effort := providerUtils.GetReasoningEffortFromBudgetTokens(tokenBudget, MinimumReasoningMaxTokens, defaultMaxTokens)
						config.set(bedrockReq.AdditionalModelRequestFields, caps, &effort)
					}
				}
			} else {
				if bifrostReq.Params.Reasoning.Effort != nil && *bifrostReq.Params.Reasoning.Effort != "none" {
					if schemas.IsNovaModelFamily(ctx, bifrostReq.Model) {
						effort := *bifrostReq.Params.Reasoning.Effort
						typeStr := "enabled"
						switch effort {
						case "high", "xhigh", "max":
							// Nova's maxReasoningEffort enum tops out at "high"; clamp
							// xhigh/max and unset these fields at high effort.
							effort = "high"
							inferenceConfig.MaxTokens = nil
							inferenceConfig.Temperature = nil
							inferenceConfig.TopP = nil
						case "low", "medium":
							// no special handling needed for low and medium
						case "minimal":
							effort = "low"
						case "none":
							typeStr = "disabled"
						}

						config := map[string]any{
							"type": typeStr,
						}
						if typeStr != "disabled" {
							config["maxReasoningEffort"] = effort
						}

						bedrockReq.AdditionalModelRequestFields.Set("reasoningConfig", config)
					} else if schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) {
						if caps.SupportsAdaptiveThinking(anthropic.DefaultSupportsAdaptiveThinking(caps.Model())) {
							// Opus 4.6+: adaptive thinking + output_config.effort, snapped onto the model's ladder
							// (Opus 4.6 has no xhigh) as the Anthropic wire does in stripUnsupportedAnthropicFields.
							effort := caps.NormalizeReasoningEffort(anthropic.MapBifrostEffortToAnthropic(*bifrostReq.Params.Reasoning.Effort), anthropic.DefaultEffortControl(caps.Model()))
							thinkingConfig := map[string]any{
								"type": "adaptive",
							}
							// default to "summarized" for Opus 4.7+ where omitting is the provider default.
							if bifrostReq.Params.Reasoning.Summary != nil {
								if *bifrostReq.Params.Reasoning.Summary == "none" {
									thinkingConfig["display"] = "omitted"
								} else {
									thinkingConfig["display"] = "summarized"
								}
							} else if caps.AdaptiveOnlyThinking(anthropic.DefaultAdaptiveOnlyThinking(caps.Model())) {
								thinkingConfig["display"] = "summarized"
							}
							bedrockReq.AdditionalModelRequestFields.Set("thinking", thinkingConfig)
							setOutputConfigField(bedrockReq.AdditionalModelRequestFields, "effort", effort)
						} else {
							// Opus 4.5 and older Anthropic models: budget_tokens thinking
							modelDefaultMaxTokens := providerUtils.GetMaxOutputTokensOrDefault(bifrostReq.Provider, bifrostReq.Model, DefaultCompletionMaxTokens)
							defaultMaxTokens := modelDefaultMaxTokens
							if inferenceConfig.MaxTokens != nil {
								defaultMaxTokens = *inferenceConfig.MaxTokens
							} else {
								inferenceConfig.MaxTokens = schemas.Ptr(modelDefaultMaxTokens)
							}
							budgetTokens, err := providerUtils.GetBudgetTokensFromReasoningEffort(*bifrostReq.Params.Reasoning.Effort, anthropic.MinimumReasoningMaxTokens, defaultMaxTokens)
							if err != nil {
								return nil, err
							}
							bedrockReq.AdditionalModelRequestFields.Set("thinking", map[string]any{
								"type":          "enabled",
								"budget_tokens": budgetTokens,
							})
						}
					} else if config := resolveConverseReasoningEffort(ctx, caps); config.field != "" {
						config.set(bedrockReq.AdditionalModelRequestFields, caps, bifrostReq.Params.Reasoning.Effort)
					}
				} else {
					if schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) {
						if caps.CanDisableReasoning(anthropic.DefaultCanDisableReasoning(capModel)) {
							// Fable/Mythos reject thinking:{type:"disabled"}; omit it
							// entirely (adaptive thinking is always on for that family).
							bedrockReq.AdditionalModelRequestFields.Set("thinking", map[string]any{
								"type": "disabled",
							})
						}
					} else if schemas.IsNovaModelFamily(ctx, bifrostReq.Model) {
						bedrockReq.AdditionalModelRequestFields.Set("reasoningConfig", map[string]any{
							"type": "disabled",
						})
					} else if config := resolveConverseReasoningEffort(ctx, caps); config.field != "" {
						config.set(bedrockReq.AdditionalModelRequestFields, caps, bifrostReq.Params.Reasoning.Effort)
					}
				}
			}
		}
		if bifrostReq.Params.Text != nil {
			if outputConfig := responsesNativeOutputConfig(ctx, caps, bifrostReq.Model, bifrostReq.Params, bedrockReq.Messages); outputConfig != nil {
				bedrockReq.OutputConfig = outputConfig
			} else if bifrostReq.Params.Text.Format != nil {
				// Otherwise the synthetic `bf_so_*` tool is captured here and injected after
				// the normal tool/tool_choice conversion so its forced choice is not overwritten.
				responseFormatTool, _, err := convertTextFormatToTool(ctx, bifrostReq.Model, bifrostReq.Params.Text)
				if err != nil {
					return nil, err
				}
				if responseFormatTool != nil {
					responsesStructuredOutputTool = responseFormatTool
				}
			}
		}
		if bifrostReq.Params.ExtraParams != nil {
			bedrockReq.ExtraParams = withoutConverseOnlyParams(bifrostReq.Params.ExtraParams)
			if stop, ok := schemas.SafeExtractStringSlice(bifrostReq.Params.ExtraParams["stop"]); ok {
				delete(bedrockReq.ExtraParams, "stop")
				if !caps.FieldUnsupported(schemas.FieldStop, !converseAcceptsStopSequences(capModel)) {
					inferenceConfig.StopSequences = stop
				}
			}
			if err := applyBedrockExtraParams(bedrockReq.ExtraParams, bedrockReq); err != nil {
				return nil, err
			}
			if len(bedrockReq.ExtraParams) == 0 {
				bedrockReq.ExtraParams = nil
			}
		}
		// After the merge above, which replaces thinking whole when the caller sends one.
		var blockBinding *schemas.ReasoningBlockBinding
		if bifrostReq.Params.Reasoning != nil {
			blockBinding = bifrostReq.Params.Reasoning.BlockBinding
		}
		if blockBinding == nil {
			blockBinding = (*schemas.ReasoningBlockBinding)(anthropic.NativeThinkingBlockBinding(ctx))
		}
		applyBedrockThinkingBlockBinding(bedrockReq.AdditionalModelRequestFields, blockBinding)
		if bedrockReq.OutputConfig != nil {
			setNativeStructuredOutputStrict(ctx, bifrostReq.Model, bedrockReq)
		}

		bedrockReq.InferenceConfig = inferenceConfig

		bedrockReq.ServiceTier = bedrockServiceTierForModel(caps, bifrostReq.Params.ServiceTier)
	}

	// Convert tools (using the provider-filtered keepTools set computed above).
	var modelDroppedTools []string
	if len(keepTools) > 0 {
		var bedrockTools []BedrockTool
		isNova2 := schemas.IsNova2Model(capModel)
		strictGate := bedrockStrictGate{ctx: ctx, model: bifrostReq.Model}
		for _, tool := range keepTools {
			if tool.Type == schemas.ResponsesToolTypeWebSearch || tool.Type == schemas.ResponsesToolTypeWebSearchPreview || tool.Type == schemas.ResponsesToolTypeCodeInterpreter {
				// web_search and web_search_preview are both kept for Bedrock by
				// ValidateResponsesToolsForProvider (same case, same WebSearchNova
				// carve-out) — both must map to nova_grounding here too.
				systemToolName := BedrockSystemToolNovaGrounding
				if tool.Type == schemas.ResponsesToolTypeCodeInterpreter {
					systemToolName = BedrockSystemToolNovaCodeInterpreter
				}
				if bt := convertToNovaSystemTool(systemToolName, isNova2); bt != nil {
					bedrockTools = append(bedrockTools, *bt)
				} else {
					modelDroppedTools = append(modelDroppedTools, string(tool.Type))
				}
				continue
			}
			if tool.ResponsesToolFunction != nil {
				// Create the complete schema object that Bedrock expects
				var schemaObject interface{}
				if parameters := tool.ResponsesToolFunction.Parameters; parameters != nil {
					// Claude rejects oneOf/anyOf/allOf at the input_schema root.
					if (len(parameters.OneOf) > 0 || len(parameters.AnyOf) > 0 || len(parameters.AllOf) > 0) && schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) {
						var err error
						if parameters, err = anthropic.NormalizeAnthropicToolInputSchema(parameters); err != nil {
							return nil, err
						}
					} else {
						// Nova answers 424 and Kimi K2.5 invents arguments for a root union that carries
						// every parameter; a schema with root properties is sent as declared.
						parameters = schemas.FlattenRootCompositionIf(parameters, parameters.Properties.Len() == 0 &&
							!caps.SupportsRootSchemaComposition(schemas.ModelSupportsRootSchemaComposition(capModel)))
					}
					schemaObject = parameters
				} else {
					// Fallback to empty object schema if no parameters
					schemaObject = map[string]interface{}{
						"type":       "object",
						"properties": map[string]interface{}{},
					}
				}

				if tool.Name == nil || *tool.Name == "" {
					return nil, fmt.Errorf("responses tool is missing required name for Bedrock function conversion")
				}
				name := *tool.Name
				toolSpecName := bedrockAliasToolName(ctx, name)

				// Use the tool description if available, otherwise use a generic description.
				// Converse rejects an empty one, so "" counts as missing.
				description := "Function tool"
				if tool.Description != nil && *tool.Description != "" {
					description = *tool.Description
				}

				schemaObjectBytes, err := providerUtils.MarshalSorted(schemaObject)
				if err != nil {
					return nil, fmt.Errorf("failed to serialize tool schema %q: %w", name, err)
				}
				bedrockTool := BedrockTool{
					ToolSpec: &BedrockToolSpec{
						Name:        toolSpecName,
						Description: &description,
						InputSchema: BedrockToolInputSchema{
							JSON: json.RawMessage(schemaObjectBytes),
						},
						Strict: strictGate.forward(tool.ResponsesToolFunction.Strict),
					},
				}
				bedrockTools = append(bedrockTools, bedrockTool)

				if tool.CacheControl != nil && !schemas.IsNovaModelFamily(ctx, bifrostReq.Model) {
					bedrockTools = append(bedrockTools, BedrockTool{
						CachePoint: newBedrockCachePoint(tool.CacheControl.TTL),
					})
				}
			}
		}

		if len(bedrockTools) > 0 {
			bedrockReq.ToolConfig = &BedrockToolConfig{
				Tools: bedrockTools,
			}
		}
	}
	if dropped := append(append([]string{}, providerDroppedTools...), modelDroppedTools...); len(dropped) > 0 {
		ctx.SetValue(schemas.BifrostContextKeyDroppedUnsupportedTools, dropped)
	}

	var eagerFlags []*bool
	for _, tool := range keepTools {
		if tool.ResponsesToolFunction != nil {
			eagerFlags = append(eagerFlags, tool.EagerInputStreaming)
		}
	}
	applyBedrockFineGrainedToolStreaming(ctx, bedrockReq, bifrostReq.Model, caps, eagerFlags)

	// Convert tool choice
	if bifrostReq.Params != nil && bifrostReq.Params.ToolChoice != nil {
		bedrockToolChoice := convertResponsesToolChoice(*bifrostReq.Params.ToolChoice)
		if bedrockToolChoice != nil && bedrockToolChoice.Tool != nil && bedrockToolChoice.Tool.Name != "" {
			bedrockToolChoice.Tool.Name = bedrockAliasToolName(ctx, bedrockToolChoice.Tool.Name)
			// Reconcile the pinned tool against the converted (filtered) tool set.
			// Tools dropped by ValidateResponsesToolsForProvider above (e.g. an
			// unsupported `mcp` server tool) never reach bedrockReq.ToolConfig.Tools,
			// so a toolChoice.tool that names a dropped tool would make Bedrock
			// reject the request ("tool not found in toolConfig.tools"). Fall back
			// to Bedrock's default "auto" in that case. Mirrors the Chat path's
			// buildBedrockServerToolChoice reconciliation against its filtered set.
			pinPresent := false
			if bedrockReq.ToolConfig != nil {
				for _, t := range bedrockReq.ToolConfig.Tools {
					if t.ToolSpec != nil && t.ToolSpec.Name == bedrockToolChoice.Tool.Name {
						pinPresent = true
						break
					}
				}
			}
			if !pinPresent {
				bedrockToolChoice = nil
			}
		}
		// Per-model gate: Bedrock Converse rejects toolConfig.toolChoice.tool
		// on Meta Llama variants ("This model doesn't support the
		// toolConfig.toolChoice.tool field"). Drop the forced specific-tool
		// pin on Llama; the bound tool list is unaffected so the model can
		// still call the intended tool under Bedrock's default "auto"
		// behavior. See per-model support matrix at
		// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ToolChoice.html
		// (mirrors the gate in convertToolConfigFromFiltered for ChatCompletions).
		if bedrockToolChoice != nil && bedrockToolChoice.Tool != nil &&
			!caps.ToolChoiceStructSupported(!schemas.IsLlamaModelFamily(ctx, bifrostReq.Model)) {
			bedrockToolChoice = nil
		}
		// Fable 5.1+ rejects forced tool use outright; drop both spellings so
		// the model answers under Converse's default "auto".
		if bedrockToolChoice != nil && (bedrockToolChoice.Any != nil || bedrockToolChoice.Tool != nil) &&
			!caps.SupportsForcedToolChoice(schemas.DefaultSupportsForcedToolChoice(caps.Model())) {
			bedrockToolChoice = nil
		}
		// Only attach tool_choice when tools are actually present. Bedrock
		// Converse rejects a toolConfig that carries a toolChoice with an empty
		// tools list (e.g. the requested tools were all filtered/skipped, like
		// web_search on GLM) with "The provided request is not valid".
		if bedrockToolChoice != nil && bedrockReq.ToolConfig != nil && len(bedrockReq.ToolConfig.Tools) > 0 {
			bedrockReq.ToolConfig.ToolChoice = bedrockToolChoice
		}
	}

	// If text.format was converted to a synthetic tool, inject it after the normal
	// tool/tool_choice pass so it is not overwritten by the above conversion.
	if responsesStructuredOutputTool != nil {
		if bedrockReq.ToolConfig == nil {
			bedrockReq.ToolConfig = &BedrockToolConfig{}
		}
		bedrockReq.ToolConfig.Tools = append([]BedrockTool{*responsesStructuredOutputTool}, bedrockReq.ToolConfig.Tools...)
		// Force the model to use this specific tool, EXCEPT on Meta Llama where
		// Bedrock Converse rejects toolConfig.toolChoice.tool with HTTP 400
		// ("This model doesn't support the toolConfig.toolChoice.tool field").
		// With only the synthetic bf_so_* tool bound, omitting tool_choice
		// (Bedrock default = "auto") yields the same outcome on Llama because
		// there's exactly one tool the model can call. See the per-model
		// support matrix at
		// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ToolChoice.html
		// (mirrors the gate applied in convertChatParameters).
		thinkingEnabled := bifrostReq.Params.Reasoning != nil &&
			(bifrostReq.Params.Reasoning.MaxTokens != nil ||
				(bifrostReq.Params.Reasoning.Effort != nil && *bifrostReq.Params.Reasoning.Effort != "none"))
		// Fable 5.1+ rejects a forced tool_choice outright, so the synthetic tool
		// is left unpinned there too and reached under Converse's default "auto".
		if !caps.SyntheticSOToolChoiceOmitted(schemas.IsLlamaModelFamily(ctx, bifrostReq.Model)) && !thinkingEnabled &&
			caps.SupportsForcedToolChoice(schemas.DefaultSupportsForcedToolChoice(caps.Model())) {
			bedrockReq.ToolConfig.ToolChoice = &BedrockToolChoice{
				Tool: &BedrockToolChoiceTool{
					Name: responsesStructuredOutputTool.ToolSpec.Name,
				},
			}
		}
	}

	// Ensure tool config is present when tool content exists (similar to Chat Completions)
	ensureResponsesToolConfigForConversation(ctx, bifrostReq, bedrockReq)

	// Bedrock Converse has no typed toolChoice "none", and dropping toolConfig outright
	// would also drop the tool definitions that replaying earlier toolUse/toolResult
	// blocks needs. Claude on Converse reads Anthropic's native tool_choice through
	// additionalModelRequestFields, so carry the explicit "none" there and leave the
	// typed field unset. A synthetic structured-output tool is a forced choice of its
	// own, so that path is left alone.
	if bifrostReq.Params != nil && responsesStructuredOutputTool == nil &&
		toolChoiceIsNone(bifrostReq.Params.ToolChoice) && schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) {
		applyBedrockToolChoiceNone(bedrockReq)
	}

	// After the history rebuild, so the flag also covers tools rebuilt from it.
	if bifrostReq.Params != nil && bifrostReq.Params.ParallelToolCalls != nil && !*bifrostReq.Params.ParallelToolCalls &&
		schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) {
		if !toolChoiceIsNone(bifrostReq.Params.ToolChoice) {
			applyBedrockParallelToolUse(bedrockReq)
		}
	}

	if !caps.SupportsConverseToolResultImages(schemas.BedrockModelSupportsToolResultImages(capModel)) {
		hoistToolResultImages(bedrockReq)
	}

	if bifrostReq.Params != nil {
		if err := applyBedrockAutomaticCachePoint(bedrockReq, bedrockTopLevelCacheControl(bifrostReq.Params.ExtraParams)); err != nil {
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
		// Bedrock rejects a request carrying more than BedrockMaxCachePoints markers outright,
		// so trim the earliest rather than let the whole call fail. Runs last, after every
		// converter branch has contributed its markers.
		clampBedrockCachePoints(bedrockReq)
	}
	applyBedrockDropBlockRetry(ctx, bedrockReq, bifrostReq.Model)

	return bedrockReq, nil
}

// ToBifrostResponsesResponse converts BedrockConverseResponse to BifrostResponsesResponse
func (response *BedrockConverseResponse) ToBifrostResponsesResponse(ctx *schemas.BifrostContext) (*schemas.BifrostResponsesResponse, error) {
	if response == nil {
		return nil, fmt.Errorf("bedrock response is nil")
	}

	bifrostResp := &schemas.BifrostResponsesResponse{
		ID:        schemas.Ptr(uuid.New().String()),
		CreatedAt: int(time.Now().Unix()),
	}

	// Convert output message to Responses format using the new conversion method
	if response.Output != nil && response.Output.Message != nil {
		outputMessages := ConvertBedrockMessagesToBifrostMessages(ctx, []BedrockMessage{*response.Output.Message}, []BedrockSystemMessage{}, true)
		bifrostResp.Output = outputMessages
	}

	if response.Usage != nil {
		// Convert usage information
		bifrostResp.Usage = &schemas.ResponsesResponseUsage{
			InputTokens:  response.Usage.InputTokens,
			OutputTokens: response.Usage.OutputTokens,
			TotalTokens:  response.Usage.TotalTokens,
		}
		// Handle cached tokens if present
		if response.Usage.CacheReadInputTokens > 0 {
			if bifrostResp.Usage.InputTokensDetails == nil {
				bifrostResp.Usage.InputTokensDetails = &schemas.ResponsesResponseInputTokens{}
			}
			bifrostResp.Usage.InputTokensDetails.CachedReadTokens = response.Usage.CacheReadInputTokens
			bifrostResp.Usage.InputTokens = bifrostResp.Usage.InputTokens + response.Usage.CacheReadInputTokens
		}
		if response.Usage.CacheWriteInputTokens > 0 {
			if bifrostResp.Usage.InputTokensDetails == nil {
				bifrostResp.Usage.InputTokensDetails = &schemas.ResponsesResponseInputTokens{}
			}
			bifrostResp.Usage.InputTokensDetails.CachedWriteTokens = response.Usage.CacheWriteInputTokens
			if response.Usage.CacheDetails != nil {
				if bifrostResp.Usage.InputTokensDetails.CachedWriteTokenDetails == nil {
					bifrostResp.Usage.InputTokensDetails.CachedWriteTokenDetails = &schemas.ChatCachedWriteTokenDetails{}
				}
				for _, cacheDetail := range *response.Usage.CacheDetails {
					if cacheDetail.TTL == BedrockCacheWriteTTL5m {
						bifrostResp.Usage.InputTokensDetails.CachedWriteTokenDetails.CachedWriteTokens5m = cacheDetail.InputTokens
					}
					if cacheDetail.TTL == BedrockCacheWriteTTL1h {
						bifrostResp.Usage.InputTokensDetails.CachedWriteTokenDetails.CachedWriteTokens1h = cacheDetail.InputTokens
					}
				}
			}
			bifrostResp.Usage.InputTokens = bifrostResp.Usage.InputTokens + response.Usage.CacheWriteInputTokens
		}
	}

	if response.ServiceTier != nil && response.ServiceTier.Type != "" {
		tier := mapBedrockServiceTierToBifrost(response.ServiceTier.Type)
		bifrostResp.ServiceTier = &tier
	}

	if response.StopReason != "" {
		stopReason := convertBedrockStopReason(response.StopReason)
		if stopReason == string(schemas.BifrostFinishReasonToolCalls) {
			if toolName, hasSO := ctx.Value(schemas.BifrostContextKeyStructuredOutputToolName).(string); hasSO && toolName != "" {
				hasRealToolCall := false
				for _, msg := range bifrostResp.Output {
					if msg.Type == nil {
						continue
					}
					switch *msg.Type {
					case schemas.ResponsesMessageTypeFunctionCall,
						schemas.ResponsesMessageTypeWebSearchCall,
						schemas.ResponsesMessageTypeCodeInterpreterCall:
						hasRealToolCall = true
					}
					if hasRealToolCall {
						break
					}
				}
				if !hasRealToolCall {
					stopReason = string(schemas.BifrostFinishReasonStop)
				}
			}
		}
		bifrostResp.StopReason = &stopReason
		// Surface truncation/filtering via Status + IncompleteDetails per OpenAI's
		// Responses-API contract; without these, a content-filtered or truncated
		// turn is indistinguishable from a genuine empty completion.
		switch stopReason {
		case string(schemas.BifrostFinishReasonLength):
			bifrostResp.Status = schemas.Ptr(schemas.ResponsesResponseStatusIncomplete)
			bifrostResp.IncompleteDetails = &schemas.ResponsesResponseIncompleteDetails{
				Reason: schemas.ResponsesResponseIncompleteReasonMaxOutputTokens,
			}
		case bedrockStopReasonContentFilter, bedrockStopReasonGuardrailIntervened:
			bifrostResp.Status = schemas.Ptr(schemas.ResponsesResponseStatusIncomplete)
			bifrostResp.IncompleteDetails = &schemas.ResponsesResponseIncompleteDetails{
				Reason: schemas.ResponsesResponseIncompleteReasonContentFilter,
			}
		case string(schemas.BifrostFinishReasonStop), string(schemas.BifrostFinishReasonToolCalls):
			if bifrostResp.Status == nil {
				bifrostResp.Status = schemas.Ptr(schemas.ResponsesResponseStatusCompleted)
			}
		}
	}

	if response.Trace != nil {
		bifrostResp.ProviderExtraFields = map[string]interface{}{
			"trace": response.Trace,
		}
	}
	fields := nonNullRawJSON(response.AdditionalModelResponseFields)
	if fields != nil {
		fields = bytes.Clone(fields)
	}
	bifrostResp.ProviderExtraFields = withBedrockNativeStopFields(bifrostResp.ProviderExtraFields, response.StopReason, fields)
	if bedrockStopReasonIsLossy(response.StopReason) {
		bifrostResp.StopSequence = bedrockMatchedStopSequence(fields)
	}

	return bifrostResp, nil
}

// ToBedrockConverseResponse converts Bifrost Responses response to Bedrock Converse response
func ToBedrockConverseResponse(bifrostResp *schemas.BifrostResponsesResponse) (*BedrockConverseResponse, error) {
	return ToBedrockConverseResponseWithContext(nil, bifrostResp)
}

// ToBedrockConverseResponseWithContext is ToBedrockConverseResponse with the request
// context, which resolves a custom provider to the base provider it wraps when
// deciding whether reasoning signatures carry the upstream's reasoning item id.
func ToBedrockConverseResponseWithContext(bifrostCtx *schemas.BifrostContext, bifrostResp *schemas.BifrostResponsesResponse) (*BedrockConverseResponse, error) {
	if bifrostResp == nil {
		return nil, fmt.Errorf("bifrost response is nil")
	}

	bedrockResp := &BedrockConverseResponse{
		Output:  &BedrockConverseOutput{},
		Usage:   &BedrockTokenUsage{},
		Metrics: &BedrockConverseMetrics{},
	}

	var hasToolUse bool
	message := &BedrockMessage{
		Role:    BedrockMessageRoleAssistant,
		Content: []BedrockContentBlock{},
	}

	if len(bifrostResp.Output) > 0 {
		// Convert Bifrost messages back to Bedrock messages using the new conversion method.
		// Response-side conversion does not perform outbound fetches in practice (model output
		// blocks already carry inline data), so context.Background() is acceptable here.
		// Response output never contains mid-conversation system reminders, so disable inlining.
		// This renders a response back to a Converse client rather than replaying a request
		// to Bedrock, so reasoning must reflect what the upstream actually returned.
		ctx := context.WithValue(context.Background(), converseResponseRenderingKey{}, true)
		ctx = context.WithValue(ctx, converseForeignReasoningKey{}, converseReasoningIsForeign(bifrostResp.ExtraFields))
		if converseResponseEmbedsReasoningItemID(bifrostCtx, bifrostResp) {
			ctx = context.WithValue(ctx, converseEmbedReasoningItemIDKey{}, true)
		}
		bedrockMessages, _, err := ConvertBifrostMessagesToBedrockMessages(ctx, bifrostResp.Model, bifrostResp.Output, false)
		if err != nil {
			return nil, fmt.Errorf("failed to convert bifrost output messages: %w", err)
		}

		// Merge all content blocks from converted messages into a single message
		for _, bedrockMsg := range bedrockMessages {
			message.Content = append(message.Content, bedrockMsg.Content...)
		}

		for _, msg := range bifrostResp.Output {
			if msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeFunctionCall {
				hasToolUse = true
				break
			}
		}
	}

	bedrockResp.Output.Message = message

	// Derive stop reason: StopReason > IncompleteDetails > tool_use detection > end_turn
	stopReason := "end_turn"
	if bifrostResp.StopReason != nil {
		stopReason = convertBifrostToBedrockStopReason(*bifrostResp.StopReason)
	} else if bifrostResp.IncompleteDetails != nil {
		stopReason = bifrostResp.IncompleteDetails.Reason
	} else if hasToolUse {
		stopReason = "tool_use"
	}
	bedrockResp.StopReason = restoreBedrockNativeStopReason(stopReason, bifrostResp)
	bedrockResp.AdditionalModelResponseFields = extractBedrockAdditionalModelResponseFields(bifrostResp.ProviderExtraFields)

	// Convert usage stats
	if bedrockUsage := buildBedrockTokenUsage(bifrostResp.Usage); bedrockUsage != nil {
		bedrockResp.Usage = bedrockUsage
	}

	// Set metrics
	if bifrostResp.ExtraFields.Latency > 0 {
		bedrockResp.Metrics.LatencyMs = bifrostResp.ExtraFields.Latency
	}

	// Restore guardrail trace from provider extra fields
	if bifrostResp.ProviderExtraFields != nil {
		bedrockResp.Trace = extractBedrockTrace(bifrostResp.ProviderExtraFields["trace"])
	}

	return bedrockResp, nil
}

// Helper functions

// ProviderExtraFields keys under which a Converse response keeps the native fields the
// Bifrost schema folds or has no slot for, so the /bedrock converse egress can return them.
const (
	bedrockNativeStopReasonKey              = "stopReason"
	bedrockAdditionalModelResponseFieldsKey = "additionalModelResponseFields"
)

// bedrockStopReasonIsLossy reports whether a Converse stopReason does not survive the
// Bedrock -> Bifrost -> Bedrock mapping (stop_sequence folds into "stop", which maps back to end_turn).
func bedrockStopReasonIsLossy(native string) bool {
	return native != "" && convertBifrostToBedrockStopReason(convertBedrockStopReason(native)) != native
}

// nonNullRawJSON returns raw unless it is empty or the JSON literal null.
func nonNullRawJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return raw
}

// withBedrockNativeStopFields records a lossy native stopReason and the additionalModelResponseFields
// on extra, allocating the map only when there is something to keep.
func withBedrockNativeStopFields(extra map[string]interface{}, nativeStopReason string, fields json.RawMessage) map[string]interface{} {
	lossy := bedrockStopReasonIsLossy(nativeStopReason)
	if !lossy && fields == nil {
		return extra
	}
	if extra == nil {
		extra = make(map[string]interface{}, 2)
	}
	if lossy {
		extra[bedrockNativeStopReasonKey] = nativeStopReason
	}
	if fields != nil {
		extra[bedrockAdditionalModelResponseFieldsKey] = fields
	}
	return extra
}

// bedrockMatchedStopSequence reads the sequence Anthropic models report at
// additionalModelResponseFields.stop_sequence when the request asked for it.
func bedrockMatchedStopSequence(fields json.RawMessage) *string {
	if fields == nil {
		return nil
	}
	if v := providerUtils.GetJSONField(fields, "stop_sequence"); v.Type == gjson.String {
		return schemas.Ptr(v.String())
	}
	return nil
}

// restoreBedrockNativeStopReason returns the Converse stopReason for a response whose Bifrost
// stop reason maps to end_turn. A native reason kept by a Bedrock upstream wins when it still
// maps to the same Bifrost reason (so a plugin rewrite is not overridden); otherwise a matched
// stop sequence (Anthropic upstream) yields stop_sequence.
func restoreBedrockNativeStopReason(stopReason string, resp *schemas.BifrostResponsesResponse) string {
	if stopReason != "end_turn" || resp == nil {
		return stopReason
	}
	if native, ok := resp.ProviderExtraFields[bedrockNativeStopReasonKey].(string); ok && native != "" {
		if convertBifrostToBedrockStopReason(convertBedrockStopReason(native)) == stopReason {
			return native
		}
	}
	if resp.StopSequence != nil {
		return "stop_sequence"
	}
	return stopReason
}

// extractBedrockAdditionalModelResponseFields recovers the additionalModelResponseFields kept on
// ProviderExtraFields, from the in-memory raw JSON or a JSON-decoded value.
func extractBedrockAdditionalModelResponseFields(extra map[string]interface{}) json.RawMessage {
	switch v := extra[bedrockAdditionalModelResponseFieldsKey].(type) {
	case nil:
		return nil
	case json.RawMessage:
		return nonNullRawJSON(v)
	case []byte:
		return nonNullRawJSON(v)
	default:
		b, err := providerUtils.MarshalSorted(v)
		if err != nil {
			return nil
		}
		return nonNullRawJSON(b)
	}
}

// extractBedrockTrace recovers a *BedrockConverseTrace from ProviderExtraFields["trace"].
// It handles two cases:
//   - in-memory pointer (normal non-streaming path): direct type assertion
//   - map[string]interface{} (JSON-deserialized path, e.g. async job retrieval): marshal→unmarshal fallback
func extractBedrockTrace(v interface{}) *BedrockConverseTrace {
	if v == nil {
		return nil
	}
	if t, ok := v.(*BedrockConverseTrace); ok {
		return t
	}
	b, err := sonic.Marshal(v)
	if err != nil {
		return nil
	}
	var t BedrockConverseTrace
	if err := sonic.Unmarshal(b, &t); err != nil {
		return nil
	}
	return &t
}

// ensureResponsesToolConfigForConversation ensures toolConfig is present when tool content exists
func ensureResponsesToolConfigForConversation(ctx context.Context, bifrostReq *schemas.BifrostResponsesRequest, bedrockReq *BedrockConverseRequest) {
	if bedrockReq.ToolConfig != nil {
		return // Already has tool config
	}

	hasToolContent, tools := extractToolsFromResponsesConversationHistory(ctx, bifrostReq.Input, bifrostReq.Model)
	if hasToolContent && len(tools) > 0 {
		bedrockReq.ToolConfig = &BedrockToolConfig{Tools: tools}
	}
}

// extractToolsFromResponsesConversationHistory extracts tools from Responses conversation history
func extractToolsFromResponsesConversationHistory(ctx context.Context, messages []schemas.ResponsesMessage, model string) (bool, []BedrockTool) {
	var hasToolContent bool
	toolMap := make(map[string]*schemas.ResponsesTool) // Use map to deduplicate by name
	var toolNames []string                             // Insertion-order tracking for toolMap
	var hasNovaGrounding, hasNovaCodeInterpreter bool

	for _, msg := range messages {
		// Check if message contains tool use or tool result
		if msg.Type != nil {
			switch *msg.Type {
			case schemas.ResponsesMessageTypeFunctionCall, schemas.ResponsesMessageTypeFunctionCallOutput:
				hasToolContent = true
				// Try to infer tool definition from tool call/result
				if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.Name != nil {
					toolName := *msg.ResponsesToolMessage.Name
					if _, exists := toolMap[toolName]; !exists {
						toolNames = append(toolNames, toolName)
						// Create a minimal tool definition
						toolMap[toolName] = &schemas.ResponsesTool{
							Type: "function",
							Name: &toolName,
							ResponsesToolFunction: &schemas.ResponsesToolFunction{
								Parameters: &schemas.ToolFunctionParameters{
									Type:       "object",
									Properties: schemas.NewOrderedMap(),
								},
							},
						}
					}
				}
			case schemas.ResponsesMessageTypeWebSearchCall:
				hasToolContent = true
				hasNovaGrounding = true
			case schemas.ResponsesMessageTypeCodeInterpreterCall:
				hasToolContent = true
				hasNovaCodeInterpreter = true
			}
		}
	}

	// Convert function tool map to BedrockTool slice
	var tools []BedrockTool
	for _, toolName := range toolNames {
		tool := toolMap[toolName]
		if tool.Name != nil && tool.ResponsesToolFunction != nil {
			schemaObject := tool.ResponsesToolFunction.Parameters
			if schemaObject == nil {
				schemaObject = &schemas.ToolFunctionParameters{
					Type:       "object",
					Properties: schemas.NewOrderedMap(),
				}
			}

			description := "Function tool"
			if tool.Description != nil {
				description = *tool.Description
			}

			schemaObjectBytes2, _ := providerUtils.MarshalSorted(schemaObject)
			bedrockTool := BedrockTool{
				ToolSpec: &BedrockToolSpec{
					Name:        bedrockAliasToolName(ctx, *tool.Name),
					Description: &description,
					InputSchema: BedrockToolInputSchema{
						JSON: json.RawMessage(schemaObjectBytes2),
					},
				},
			}
			tools = append(tools, bedrockTool)
		}
	}

	// Append system tools found in history — only valid on Nova 2 models
	if schemas.IsNova2Model(model) {
		if hasNovaGrounding {
			tools = append(tools, BedrockTool{SystemTool: &BedrockSystemTool{Name: BedrockSystemToolNovaGrounding}})
		}
		if hasNovaCodeInterpreter {
			tools = append(tools, BedrockTool{SystemTool: &BedrockSystemTool{Name: BedrockSystemToolNovaCodeInterpreter}})
		}
	}

	return hasToolContent, tools
}

func convertResponsesToolChoice(toolChoice schemas.ResponsesToolChoice) *BedrockToolChoice {
	// Check if it's a string choice
	if toolChoice.ResponsesToolChoiceStr != nil {
		switch schemas.ResponsesToolChoiceType(*toolChoice.ResponsesToolChoiceStr) {
		case schemas.ResponsesToolChoiceTypeAuto:
			return &BedrockToolChoice{
				Auto: &BedrockToolChoiceAuto{},
			}
		case schemas.ResponsesToolChoiceTypeAny, schemas.ResponsesToolChoiceTypeRequired:
			return &BedrockToolChoice{
				Any: &BedrockToolChoiceAny{},
			}
		case schemas.ResponsesToolChoiceTypeNone:
			// Bedrock doesn't have explicit "none" - just don't include tools
			return nil
		}
	}

	// Check if it's a struct choice
	if toolChoice.ResponsesToolChoiceStruct != nil {
		switch toolChoice.ResponsesToolChoiceStruct.Type {
		case schemas.ResponsesToolChoiceTypeFunction:
			// Extract the actual function name from the struct
			if toolChoice.ResponsesToolChoiceStruct.Name != nil && *toolChoice.ResponsesToolChoiceStruct.Name != "" {
				return &BedrockToolChoice{
					Tool: &BedrockToolChoiceTool{
						Name: *toolChoice.ResponsesToolChoiceStruct.Name,
					},
				}
			}
			// If Name is nil or empty, return nil as we can't construct a valid tool choice
			return nil
		case schemas.ResponsesToolChoiceTypeAuto:
			return &BedrockToolChoice{
				Auto: &BedrockToolChoiceAuto{},
			}
		case schemas.ResponsesToolChoiceTypeAny, schemas.ResponsesToolChoiceTypeRequired:
			return &BedrockToolChoice{
				Any: &BedrockToolChoiceAny{},
			}
		case schemas.ResponsesToolChoiceTypeNone:
			return nil
		}
	}

	return nil
}

// ToolCallState represents the state of a single tool call in the conversion process
type ToolCallState string

const (
	// Tool call states
	ToolCallStateInitialized    ToolCallState = "initialized"     // Tool call message received
	ToolCallStateQueued         ToolCallState = "queued"          // Tool call queued for emission
	ToolCallStateEmitted        ToolCallState = "emitted"         // Tool call emitted in assistant message
	ToolCallStateAwaitingResult ToolCallState = "awaiting_result" // Waiting for tool result
	ToolCallStateCompleted      ToolCallState = "completed"       // Tool call + result complete
)

// ToolCall represents a tool call with its full lifecycle state
type ToolCall struct {
	CallID            string
	ToolName          string
	Arguments         string
	State             ToolCallState
	AssistantMsgIndex int // Index in final bedrockMessages where this call was emitted
	Result            *ToolResult
	CacheControl      *schemas.CacheControl
}

// ToolResult represents the result of a tool call
type ToolResult struct {
	CallID       string
	Content      []BedrockContentBlock
	Status       string
	Emitted      bool
	CacheControl *schemas.CacheControl
}

// ToolCallBatch tracks a group of tool calls that should be emitted together
type ToolCallBatch struct {
	ID                string               // Unique batch identifier
	ToolCalls         map[string]*ToolCall // Maps CallID to ToolCall
	State             ToolCallState
	AssistantMsgIndex int // Where this batch's assistant message is in bedrockMessages
}

// ToolCallStateManager manages the lifecycle of tool calls through conversion
type ToolCallStateManager struct {
	// All tool calls indexed by ID
	toolCalls map[string]*ToolCall

	// Current batch being accumulated
	currentBatch *ToolCallBatch
	batches      []*ToolCallBatch

	// Pending operations
	pendingToolCallIDs []string               // Tool calls waiting to be emitted, in registration order
	pendingResults     map[string]*ToolResult // Results waiting to be matched
	pendingResultIDs   []string               // Insertion-order tracking for pendingResults
}

// NewToolCallStateManager creates a new state manager
func NewToolCallStateManager() *ToolCallStateManager {
	return &ToolCallStateManager{
		toolCalls:      make(map[string]*ToolCall),
		pendingResults: make(map[string]*ToolResult),
	}
}

// RegisterToolCall registers a new tool call in the system
func (m *ToolCallStateManager) RegisterToolCall(callID, toolName, arguments string, cacheControl *schemas.CacheControl) {
	if m.toolCalls[callID] != nil {
		// Tool call already registered, skip
		return
	}

	toolCall := &ToolCall{
		CallID:            callID,
		ToolName:          toolName,
		Arguments:         arguments,
		State:             ToolCallStateInitialized,
		AssistantMsgIndex: -1,
		CacheControl:      cacheControl,
	}

	m.toolCalls[callID] = toolCall
	m.pendingToolCallIDs = append(m.pendingToolCallIDs, callID)
}

// RegisterToolResult registers a tool result
func (m *ToolCallStateManager) RegisterToolResult(callID string, content []BedrockContentBlock, status string, cacheControl *schemas.CacheControl) {
	// Attemp to deduplicate the result similar to tool call. Need to check in 2 places, since after moving
	// on from pendingResults into a completed toolCall, the same ID might come again.
	if _, ok := m.pendingResults[callID]; ok {
		return
	}

	if toolCall, exists := m.toolCalls[callID]; exists && toolCall.Result != nil {
		// Tool result already processed for this call ID, skip
		return
	}

	result := &ToolResult{
		CallID:       callID,
		Content:      content,
		Status:       status,
		Emitted:      false,
		CacheControl: cacheControl,
	}

	m.pendingResults[callID] = result
	m.pendingResultIDs = append(m.pendingResultIDs, callID)

	// If we have the corresponding tool call, attach the result
	if toolCall, exists := m.toolCalls[callID]; exists {
		toolCall.Result = result
		if toolCall.State == ToolCallStateEmitted {
			toolCall.State = ToolCallStateCompleted
		} else if toolCall.State == ToolCallStateAwaitingResult {
			toolCall.State = ToolCallStateCompleted
		}
	}
}

// EmitPendingToolCalls prepares all pending tool calls for emission as an assistant message
func (m *ToolCallStateManager) EmitPendingToolCalls() []string {
	if len(m.pendingToolCallIDs) == 0 {
		return nil
	}

	// Create a new batch for these tool calls
	batchID := fmt.Sprintf("batch_%d", len(m.batches))
	batch := &ToolCallBatch{
		ID:        batchID,
		ToolCalls: make(map[string]*ToolCall),
		State:     ToolCallStateQueued,
	}

	// Mark all pending tool calls as queued
	for _, callID := range m.pendingToolCallIDs {
		if toolCall, exists := m.toolCalls[callID]; exists {
			toolCall.State = ToolCallStateQueued
			batch.ToolCalls[callID] = toolCall
		}
	}

	m.batches = append(m.batches, batch)
	m.currentBatch = batch

	// Return the IDs that should be emitted
	emitIDs := make([]string, len(m.pendingToolCallIDs))
	copy(emitIDs, m.pendingToolCallIDs)
	m.pendingToolCallIDs = nil

	return emitIDs
}

// MarkToolCallsEmitted marks tool calls as having been emitted in an assistant message
func (m *ToolCallStateManager) MarkToolCallsEmitted(callIDs []string, assistantMsgIndex int) {
	for _, callID := range callIDs {
		if toolCall, exists := m.toolCalls[callID]; exists {
			toolCall.State = ToolCallStateEmitted
			toolCall.AssistantMsgIndex = assistantMsgIndex
		}
	}

	if m.currentBatch != nil {
		m.currentBatch.State = ToolCallStateEmitted
		m.currentBatch.AssistantMsgIndex = assistantMsgIndex
	}
}

// GetPendingResults returns all pending results that are ready to be emitted.
// Deprecated: use GetPendingResultsOrdered to guarantee deterministic ordering.
func (m *ToolCallStateManager) GetPendingResults() map[string]*ToolResult {
	return m.pendingResults
}

// GetPendingResultsOrdered returns pending result IDs in registration order.
// Callers must look up each ID in the map returned by GetPendingResults.
// Use this instead of iterating GetPendingResults directly to avoid the
// non-deterministic map iteration that causes Bedrock to reject requests.
func (m *ToolCallStateManager) GetPendingResultsOrdered() []string {
	ids := make([]string, 0, len(m.pendingResultIDs))
	for _, id := range m.pendingResultIDs {
		if _, ok := m.pendingResults[id]; ok {
			ids = append(ids, id)
		}
	}
	return ids
}

// MarkResultsEmitted marks results as having been emitted in a user message
func (m *ToolCallStateManager) MarkResultsEmitted(callIDs []string) {
	emitted := make(map[string]bool, len(callIDs))
	for _, callID := range callIDs {
		if result, exists := m.pendingResults[callID]; exists {
			result.Emitted = true
			delete(m.pendingResults, callID)
			emitted[callID] = true

			// Update tool call state
			if toolCall, exists := m.toolCalls[callID]; exists {
				toolCall.State = ToolCallStateCompleted
			}
		}
	}
	// Remove emitted IDs from the ordered tracking slice.
	filtered := m.pendingResultIDs[:0]
	for _, id := range m.pendingResultIDs {
		if !emitted[id] {
			filtered = append(filtered, id)
		}
	}
	m.pendingResultIDs = filtered
}

// HasPendingToolCalls checks if there are tool calls waiting to be emitted
func (m *ToolCallStateManager) HasPendingToolCalls() bool {
	return len(m.pendingToolCallIDs) > 0
}

// HasPendingResults checks if there are results waiting to be emitted
func (m *ToolCallStateManager) HasPendingResults() bool {
	return len(m.pendingResults) > 0
}

// ConvertBifrostMessagesToBedrockMessages converts an array of Bifrost ResponsesMessage to Bedrock message format
// This is the main conversion method from Bifrost to Bedrock - handles all message types and returns messages + system messages
// Uses a state machine to properly track and manage tool call lifecycles.
// The ctx is propagated to URL fetches inside content blocks. inlineSystemReminders selects the
// mid-conversation system-message handling: when true, only the leading run of system/developer
// messages is hoisted into the top-level `system` block and later (mid-conversation) ones are
// inlined in place; when false, every system/developer message is hoisted. Every request path
// passes true regardless of model family (see ToBedrockResponsesRequest); false is only used
// when rendering a stored response back into a Converse shape.
func ConvertBifrostMessagesToBedrockMessages(ctx context.Context, model string, bifrostMessages []schemas.ResponsesMessage, inlineSystemReminders bool) ([]BedrockMessage, []BedrockSystemMessage, error) {
	// Request-scoped document namer: the Converse API rejects duplicate
	// document names across the whole request, not just within one message
	// (#7003).
	docNamer := newBedrockDocNamer()

	// If only a single system message is present, convert it user message (since openai allows it)
	if len(bifrostMessages) == 1 && bifrostMessages[0].Role != nil && (*bifrostMessages[0].Role == schemas.ResponsesInputMessageRoleSystem || *bifrostMessages[0].Role == schemas.ResponsesInputMessageRoleDeveloper) {
		msg := bifrostMessages[0]
		msg.Role = schemas.Ptr(schemas.ResponsesInputMessageRoleUser)
		bedrockMsg, err := convertBifrostMessageToBedrockMessage(ctx, model, &msg, docNamer)
		if err != nil {
			return nil, nil, err
		}
		if bedrockMsg != nil && len(bedrockMsg.Content) > 0 {
			return []BedrockMessage{*bedrockMsg}, nil, nil
		}
	}

	// Bedrock's prompt cache is prefix-based, so growing the top-level `system` block invalidates
	// the cached conversation behind it. A mid-conversation role=system message (e.g. the reminders
	// Claude Code injects) hoisted into `system` collapses the cache to the tools/system floor every
	// time one appears. When inlineSystemReminders is set we instead keep only the leading run of
	// system/developer messages in `system` and inline later ones in place. This is the Bedrock
	// counterpart of the native Anthropic provider's mid-conversation system support
	// (SupportsMidConversationSystem) — Bedrock has no message-level system role, so the inlined
	// message is rendered as a user turn (see convertBifrostSystemReminderToBedrockUserMessage).
	// When false, every system/developer message is hoisted (response rendering only).

	var bedrockMessages []BedrockMessage
	var systemMessages []BedrockSystemMessage
	var pendingReasoningContentBlocks []BedrockContentBlock
	// pendingServerToolBlocks accumulates nova_grounding / nova_code_interpreter toolUse+toolResult
	// blocks that must be prepended to the next assistant text message (same-turn server-managed tools).
	var pendingServerToolBlocks []BedrockContentBlock

	// Set once the leading system prompt ends (first non-system message); gates inlineSystemReminders.
	seenNonSystemMessage := false
	// A reminder joining a user turn trims the breakpoint text it follows, on models that strip it.
	trimInlineJoin := schemas.ResolveModelCaps(schemas.Bedrock, model).StripsUserTurnTrailingWhitespace(anthropic.DefaultStripsUserTurnTrailingWhitespace(model))

	// Initialize the state manager for tracking tool calls and results
	stateManager := NewToolCallStateManager()

	// Helper to flush pending tool result blocks into user messages using state manager
	flushPendingToolResults := func() {
		// Emit any pending results from the state manager
		if stateManager.HasPendingResults() {
			pendingResults := stateManager.GetPendingResults()
			orderedIDs := stateManager.GetPendingResultsOrdered()
			var resultBlocks []BedrockContentBlock
			for _, callID := range orderedIDs {
				result := pendingResults[callID]
				resultBlocks = append(resultBlocks, BedrockContentBlock{
					ToolResult: &BedrockToolResult{
						ToolUseID: bedrockAliasToolUseID(callID),
						Content:   result.Content,
						Status:    schemas.Ptr(result.Status),
					},
				})
				if result.CacheControl != nil {
					resultBlocks = append(resultBlocks, BedrockContentBlock{
						CachePoint: newBedrockCachePoint(result.CacheControl.TTL),
					})
				}
			}

			if len(resultBlocks) > 0 {
				bedrockMessages = append(bedrockMessages, BedrockMessage{
					Role:    BedrockMessageRoleUser,
					Content: resultBlocks,
				})
				stateManager.MarkResultsEmitted(orderedIDs)
			}
		}
	}

	// settlePendingReasoning parks reasoning that no assistant item claimed onto the
	// assistant turn it was produced in, before a user turn is emitted after it.
	//
	// pendingReasoningContentBlocks is consumed by an assistant message or a tool-call
	// flush, and by nothing else -- so reasoning left over when a user turn arrives used
	// to survive the buffer and be prepended to the NEXT assistant message instead. That
	// happens whenever an assistant turn ends on a thinking block (adaptive thinking, a
	// max_tokens truncation, or a trailing block the ingress dropped), and it shifts
	// every later turn's reasoning one turn forward, silently. Bedrock refuses the
	// result once the turn it lands in is a tool continuation:
	//
	//	messages.N.content.M: `thinking` or `redacted_thinking` blocks in the latest
	//	assistant message cannot be modified. These blocks must remain as they were in
	//	the original response.
	//
	// Appending rather than prepending is deliberate: the blocks trail the content
	// already in that turn, which is where the client sent them.
	settlePendingReasoning := func() {
		if len(pendingReasoningContentBlocks) == 0 {
			return
		}
		if len(bedrockMessages) > 0 && bedrockMessages[len(bedrockMessages)-1].Role == BedrockMessageRoleAssistant {
			last := &bedrockMessages[len(bedrockMessages)-1]
			last.Content = append(last.Content, pendingReasoningContentBlocks...)
		}
		// With no assistant turn to return them to the blocks are dropped: reasoning
		// cannot ride a user turn, and inventing an assistant turn for it would put a
		// message on the wire the client never sent.
		pendingReasoningContentBlocks = nil
	}

	// Helper to flush pending tool call blocks into a single assistant message using state manager
	flushPendingToolCalls := func() {
		if stateManager.HasPendingToolCalls() {
			callIDs := stateManager.EmitPendingToolCalls()
			// Create assistant message with tool calls
			var contentBlocks []BedrockContentBlock

			// Prepend pending reasoning blocks first (Bedrock requires reasoning before tool_use)
			if len(pendingReasoningContentBlocks) > 0 {
				contentBlocks = append(contentBlocks, pendingReasoningContentBlocks...)
				pendingReasoningContentBlocks = nil
			}

			// Add tool use blocks
			for _, callID := range callIDs {
				if toolCall, exists := stateManager.toolCalls[callID]; exists {
					toolUseBlock := &BedrockContentBlock{
						ToolUse: &BedrockToolUse{
							ToolUseID: bedrockAliasToolUseID(toolCall.CallID),
							Name:      toolCall.ToolName,
						},
					}
					// Preserve original key ordering of tool arguments for prompt caching.
					var input json.RawMessage
					var buf bytes.Buffer
					if err := json.Compact(&buf, []byte(toolCall.Arguments)); err == nil {
						input = buf.Bytes()
					} else {
						input = json.RawMessage("{}")
					}
					toolUseBlock.ToolUse.Input = input
					contentBlocks = append(contentBlocks, *toolUseBlock)
					if toolCall.CacheControl != nil {
						contentBlocks = append(contentBlocks, BedrockContentBlock{
							CachePoint: newBedrockCachePoint(toolCall.CacheControl.TTL),
						})
					}
				}
			}

			if len(contentBlocks) > 0 {
				bedrockMessages = append(bedrockMessages, BedrockMessage{
					Role:    BedrockMessageRoleAssistant,
					Content: contentBlocks,
				})
				stateManager.MarkToolCallsEmitted(callIDs, len(bedrockMessages)-1)
			}
		}
	}

	for i, msg := range bifrostMessages {
		// Handle nil Type as regular message
		msgType := schemas.ResponsesMessageTypeMessage
		if msg.Type != nil {
			msgType = *msg.Type
		}

		// First non-system message closes the leading system-prompt run (see seenNonSystemMessage).
		isSystemMessage := msgType == schemas.ResponsesMessageTypeMessage && msg.Role != nil &&
			(*msg.Role == schemas.ResponsesInputMessageRoleSystem || *msg.Role == schemas.ResponsesInputMessageRoleDeveloper)
		if !isSystemMessage {
			seenNonSystemMessage = true
		}

		// Buffered reasoning belongs to the assistant turn that is still being built,
		// so the three item types that build one consume it themselves and are skipped
		// here: an assistant `message` prepends it to its own content, and
		// function_call / function_call_output prepend it to the toolUse message they
		// flush. Relocating it into the PREVIOUS assistant message for those types
		// moved an interleaved thinking block in front of the tool call it was produced
		// after -- a modification of a signed block that Bedrock rejects (issue #6342).
		//
		// Everything else (a user turn, a server-tool call, an unhandled type) has
		// nothing to attach the reasoning to going forward, so the historical fallback
		// still applies: fold it into the last assistant message rather than lose it.
		consumesPendingReasoning := msgType == schemas.ResponsesMessageTypeReasoning ||
			msgType == schemas.ResponsesMessageTypeFunctionCall ||
			msgType == schemas.ResponsesMessageTypeFunctionCallOutput ||
			(msgType == schemas.ResponsesMessageTypeMessage && msg.Role != nil &&
				*msg.Role == schemas.ResponsesInputMessageRoleAssistant)
		if !consumesPendingReasoning && len(pendingReasoningContentBlocks) > 0 {
			if len(bedrockMessages) > 0 && bedrockMessages[len(bedrockMessages)-1].Role == BedrockMessageRoleAssistant {
				// Prepend reasoning blocks to the last assistant message
				lastMsg := &bedrockMessages[len(bedrockMessages)-1]
				lastMsg.Content = append(pendingReasoningContentBlocks, lastMsg.Content...)
				pendingReasoningContentBlocks = nil
			}
		}

		switch msgType {
		case schemas.ResponsesMessageTypeFunctionCall:
			// Register tool call in state manager
			if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.CallID != nil {
				toolName := ""
				if msg.ResponsesToolMessage.Name != nil {
					toolName = bedrockAliasToolName(ctx, *msg.ResponsesToolMessage.Name)
				}
				arguments := ""
				if msg.ResponsesToolMessage.Arguments != nil {
					arguments = *msg.ResponsesToolMessage.Arguments
				}

				stateManager.RegisterToolCall(*msg.ResponsesToolMessage.CallID, toolName, arguments, msg.CacheControl)
			}

		case schemas.ResponsesMessageTypeFunctionCallOutput:
			// A tool result opens a user turn, so reasoning still buffered here belongs to
			// the assistant turn behind it, not to the next one (see settlePendingReasoning).
			//
			// Gated on there being no tool call waiting, because a pending call is itself
			// the claimant: the standard [thinking, tool_use] turn reaches this point with
			// both buffered, and the flush below prepends the reasoning to the tool-use
			// message it belongs in front of. Settling first stole it from that flush and
			// dropped it -- the previous message is the user turn that opened the loop --
			// which silently deleted the thinking block from every ordinary agent turn.
			if !stateManager.HasPendingToolCalls() {
				settlePendingReasoning()
			}

			// Register tool result in state manager
			if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.CallID != nil {
				resultContent := []BedrockContentBlock{}
				status := "success"
				if msg.Status != nil && *msg.Status != "" {
					// Converse accepts only success|error on toolResult.status
					// (docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ToolResultBlock.html).
					// "incomplete" is the canonical Responses status for a failed tool
					// result -- it is what the Anthropic ingress writes for is_error and
					// what this provider's own Converse ingress writes for status "error"
					// (see convertSingleBedrockMessageToBifrostMessages). Letting it fall
					// through to the default reported a failed tool call to the model as a
					// success, so Bedrock could not read back what Bedrock had written.
					switch *msg.Status {
					case "success", "error":
						status = *msg.Status
					case "incomplete":
						status = "error"
					default:
						// Default to success for unknown status values
						status = "success"
					}
				}

				// Convert result content to Bedrock format
				if msg.ResponsesToolMessage.Output != nil {
					if msg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr != nil {
						outputStr := *msg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr
						if blocks, ok := decodeBedrockToolResultEnvelope(outputStr); ok {
							resultContent = append(resultContent, blocks...)
						} else {
							resultContent = append(resultContent, tryParseJSONIntoContentBlock(outputStr))
						}
					} else if msg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks != nil {
						// Handle structured output blocks
						hadToolReference := false
						for _, block := range msg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks {
							if block.Text != nil {
								resultContent = append(resultContent, tryParseJSONIntoContentBlock(*block.Text))
							} else if block.Type == schemas.ResponsesInputMessageContentBlockTypeToolReference {
								hadToolReference = true
							} else if block.Type == schemas.ResponsesInputMessageContentBlockTypeImage &&
								block.ResponsesInputMessageContentBlockImage != nil &&
								block.ResponsesInputMessageContentBlockImage.ImageURL != nil {
								imageSource, err := convertImageToBedrockSource(ctx, model, *block.ResponsesInputMessageContentBlockImage.ImageURL)
								switch {
								case err == nil:
									resultContent = append(resultContent, BedrockContentBlock{Image: imageSource})
								case providerUtils.IsInvalidRequestError(err):
									// An s3:// reference this model cannot read is caller input that can
									// never succeed as written, so it is refused rather than dropped.
									// ImageSource is a union of bytes and s3Location
									// (docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ImageSource.html),
									// so dropping the block sends a tool result carrying no image member
									// at all and reports 200 for a request Bifrost already knows is wrong.
									// The three other convertImageToBedrockSource call sites return here;
									// this one is the outlier only because it predates the model gate.
									return nil, nil, fmt.Errorf("failed to convert image in responses tool result: %w", err)
								default:
									// A remote http(s) image that could not be fetched is transient and
									// outside the caller's control, so the tool result still goes out
									// without it. This is the only case the original drop was written for.
								}
							} else if block.Type == schemas.ResponsesInputMessageContentBlockTypeFile &&
								block.ResponsesInputMessageContentBlockFile != nil {
								file := block.ResponsesInputMessageContentBlockFile
								document, err := materializeBedrockDocument(
									ctx,
									model,
									file.FileData,
									file.FileURL,
									file.Filename,
									file.FileType,
									file.FileContent,
									block.Citations,
									bedrockDocumentSourceRequired,
								)
								if err != nil {
									return nil, nil, fmt.Errorf("bedrock: converting tool result document: %w", err)
								}
								if document != nil {
									// The Converse API rejects duplicate document
									// names within a request (#7003).
									document.Name = docNamer.name(document.Name)
									resultContent = append(resultContent, BedrockContentBlock{Document: document})
								}
							}
						}
						if hadToolReference && len(resultContent) == 0 {
							resultContent = append(resultContent, BedrockContentBlock{Text: schemas.Ptr("")})
						}
					}
				}

				stateManager.RegisterToolResult(*msg.ResponsesToolMessage.CallID, resultContent, status, msg.CacheControl)
			}

			// Check if next message is not a function call output - if so, flush tool calls and results
			isLastResultInSequence := true
			if i+1 < len(bifrostMessages) {
				nextMsg := bifrostMessages[i+1]
				nextMsgType := schemas.ResponsesMessageTypeMessage
				if nextMsg.Type != nil {
					nextMsgType = *nextMsg.Type
				}
				if nextMsgType == schemas.ResponsesMessageTypeFunctionCallOutput {
					isLastResultInSequence = false
				}
			}

			// If this is the last result in a sequence, flush tool calls and results together
			if isLastResultInSequence {
				// Emit pending tool calls first
				if stateManager.HasPendingToolCalls() {
					callIDs := stateManager.EmitPendingToolCalls()
					var contentBlocks []BedrockContentBlock

					// Prepend pending reasoning blocks first (Bedrock requires reasoning before tool_use)
					if len(pendingReasoningContentBlocks) > 0 {
						contentBlocks = append(contentBlocks, pendingReasoningContentBlocks...)
						pendingReasoningContentBlocks = nil
					}

					// Add tool use blocks
					for _, callID := range callIDs {
						if toolCall, exists := stateManager.toolCalls[callID]; exists {
							toolUseBlock := &BedrockContentBlock{
								ToolUse: &BedrockToolUse{
									ToolUseID: bedrockAliasToolUseID(toolCall.CallID),
									Name:      toolCall.ToolName,
								},
							}
							// Preserve original key ordering of tool arguments for prompt caching.
							var input json.RawMessage
							var buf bytes.Buffer
							if err := json.Compact(&buf, []byte(toolCall.Arguments)); err == nil {
								input = buf.Bytes()
							} else {
								input = json.RawMessage("{}")
							}
							toolUseBlock.ToolUse.Input = input
							contentBlocks = append(contentBlocks, *toolUseBlock)
							if toolCall.CacheControl != nil {
								contentBlocks = append(contentBlocks, BedrockContentBlock{
									CachePoint: newBedrockCachePoint(toolCall.CacheControl.TTL),
								})
							}
						}
					}

					if len(contentBlocks) > 0 {
						bedrockMessages = append(bedrockMessages, BedrockMessage{
							Role:    BedrockMessageRoleAssistant,
							Content: contentBlocks,
						})
						stateManager.MarkToolCallsEmitted(callIDs, len(bedrockMessages)-1)
					}
				}

				// Emit pending results after tool calls
				if stateManager.HasPendingResults() {
					pendingResults := stateManager.GetPendingResults()
					orderedIDs := stateManager.GetPendingResultsOrdered()
					var resultBlocks []BedrockContentBlock
					for _, callID := range orderedIDs {
						result := pendingResults[callID]
						resultBlocks = append(resultBlocks, BedrockContentBlock{
							ToolResult: &BedrockToolResult{
								ToolUseID: bedrockAliasToolUseID(callID),
								Content:   result.Content,
								Status:    schemas.Ptr(result.Status),
							},
						})
						if result.CacheControl != nil {
							resultBlocks = append(resultBlocks, BedrockContentBlock{
								CachePoint: newBedrockCachePoint(result.CacheControl.TTL),
							})
						}
					}

					if len(resultBlocks) > 0 {
						bedrockMessages = append(bedrockMessages, BedrockMessage{
							Role:    BedrockMessageRoleUser,
							Content: resultBlocks,
						})
						stateManager.MarkResultsEmitted(orderedIDs)
					}
				}
			}

		case schemas.ResponsesMessageTypeMessage:
			// Check if Role is present, skip message if not
			if msg.Role == nil {
				continue
			}

			// Extract role from the Responses message structure
			role := *msg.Role

			// Always flush pending tool calls and results before processing a new message
			// This ensures tool calls and results are properly paired.
			//
			// Routed through flushPendingToolCalls rather than a private copy of it:
			// the copy that used to live here was identical except that it did NOT
			// prepend pendingReasoningContentBlocks, so a turn ordered
			// [thinking, tool_use, text] -- which reaches this branch with a tool call
			// AND buffered reasoning pending at the same time -- emitted the tool use
			// in front of the signed reasoning block that preceded it upstream. That is
			// the same relocation of a replayed thinking block that issue #6342 is
			// about, just one flush site further along.
			flushPendingToolCalls()

			// A non-assistant message opens a new turn, so reasoning the flush above did
			// not claim belongs to the assistant turn behind it (see settlePendingReasoning).
			if role != schemas.ResponsesInputMessageRoleAssistant {
				settlePendingReasoning()
			}

			// Emit any pending results after tool calls
			if stateManager.HasPendingResults() {
				pendingResults := stateManager.GetPendingResults()
				orderedIDs := stateManager.GetPendingResultsOrdered()
				var resultBlocks []BedrockContentBlock
				for _, callID := range orderedIDs {
					result := pendingResults[callID]
					resultBlocks = append(resultBlocks, BedrockContentBlock{
						ToolResult: &BedrockToolResult{
							ToolUseID: bedrockAliasToolUseID(callID),
							Content:   result.Content,
							Status:    schemas.Ptr(result.Status),
						},
					})
					// Preserve the cache breakpoint Claude Code placed on this tool result.
					if result.CacheControl != nil {
						resultBlocks = append(resultBlocks, BedrockContentBlock{
							CachePoint: newBedrockCachePoint(result.CacheControl.TTL),
						})
					}
				}

				if len(resultBlocks) > 0 {
					bedrockMessages = append(bedrockMessages, BedrockMessage{
						Role:    BedrockMessageRoleUser,
						Content: resultBlocks,
					})
					stateManager.MarkResultsEmitted(orderedIDs)
				}
			}

			// Convert regular message
			if (role == schemas.ResponsesInputMessageRoleSystem || role == schemas.ResponsesInputMessageRoleDeveloper) &&
				(!inlineSystemReminders || !seenNonSystemMessage) {
				// Leading system prompt (or every system message in hoist-everything mode): hoist into `system`.
				systemMsgs := convertBifrostMessageToBedrockSystemMessages(&msg)
				systemMessages = append(systemMessages, systemMsgs...)
			} else if role == schemas.ResponsesInputMessageRoleSystem || role == schemas.ResponsesInputMessageRoleDeveloper {
				// Mid-conversation reminder: inline in place instead of hoisting (see inlineSystemReminders).
				bedrockMsg := convertBifrostSystemReminderToBedrockUserMessage(&msg)
				if bedrockMsg != nil {
					// The user turn it follows absorbs it at the same-role merge below.
					if n := len(bedrockMessages); n > 0 && bedrockMessages[n-1].Role == BedrockMessageRoleUser && trimInlineJoin {
						trimUserTurnTail(bedrockMessages[n-1].Content)
					}
					bedrockMessages = append(bedrockMessages, *bedrockMsg)
				}
			} else {
				// Convert user/assistant text message
				bedrockMsg, err := convertBifrostMessageToBedrockMessage(ctx, model, &msg, docNamer)
				if err != nil {
					return nil, nil, err
				}
				if bedrockMsg != nil {
					// Prepend buffered server-managed tool blocks (nova_grounding / nova_code_interpreter)
					// to the assistant message they belong to — they're part of the same turn.
					if bedrockMsg.Role == BedrockMessageRoleAssistant && len(pendingServerToolBlocks) > 0 {
						bedrockMsg.Content = append(pendingServerToolBlocks, bedrockMsg.Content...)
						pendingServerToolBlocks = nil
					}
					// Buffered reasoning belongs at the front of THIS assistant message,
					// not folded back into the previous one. Doing it here is what keeps
					// an interleaved turn in wire order once the tool-call batch before
					// it has already been flushed (see the reasoning case above).
					if bedrockMsg.Role == BedrockMessageRoleAssistant && len(pendingReasoningContentBlocks) > 0 {
						bedrockMsg.Content = append(pendingReasoningContentBlocks, bedrockMsg.Content...)
						pendingReasoningContentBlocks = nil
					}
					bedrockMessages = append(bedrockMessages, *bedrockMsg)
				}
			}

		case schemas.ResponsesMessageTypeReasoning:
			// A reasoning item arriving while tool calls are still buffered means the
			// model thought AFTER those calls (interleaved thinking). Emit them first so
			// the new reasoning lands behind them in the turn instead of being hoisted
			// in front of them. flushPendingToolCalls consumes whatever reasoning was
			// already pending, which is the reasoning that genuinely preceded the calls.
			flushPendingToolCalls()

			// Handle reasoning as content in next assistant message
			// For now, just add to pending content blocks
			var reasoningBlocks []BedrockContentBlock
			if isConverseResponseRendering(ctx) {
				reasoningBlocks = convertBifrostReasoningToConverseResponseReasoning(&msg, isConverseForeignReasoning(ctx), embedsConverseReasoningItemID(ctx))
			} else {
				requireSigned := converseRequiresSignedReasoning(model)
				reasoningBlocks = dropNonBlobRedactedContent(convertBifrostReasoningToBedrockReasoning(&msg, converseReasoningShape(model), requireSigned, !requireSigned))
			}
			if len(reasoningBlocks) > 0 {
				pendingReasoningContentBlocks = append(pendingReasoningContentBlocks, reasoningBlocks...)
			}

		case schemas.ResponsesMessageTypeWebSearchCall:
			// Convert web_search_call → nova_grounding toolUse + toolResult.
			// Prefer CallID when present; native OpenAI web_search_call items carry ID without call_id,
			// but only query-bearing items should fall back to msg.ID (skip queryless actions like open_page).
			hasQuery := msg.ResponsesToolMessage != nil &&
				msg.ResponsesToolMessage.Action != nil &&
				msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction != nil &&
				msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction.Query != nil &&
				*msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction.Query != ""
			var callID string
			if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.CallID != nil {
				callID = *msg.ResponsesToolMessage.CallID
			} else if msg.ID != nil && hasQuery {
				callID = *msg.ID
			} else {
				continue
			}
			// Build toolUse input from the search query (matches original Bedrock format).
			inputMap := map[string]string{}
			if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.Action != nil &&
				msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction != nil {
				action := msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction
				if action.Query != nil {
					inputMap["query"] = *action.Query
				}
			}
			inputBytes, _ := json.Marshal(inputMap)
			toolUseBlock := BedrockContentBlock{
				ToolUse: &BedrockToolUse{
					ToolUseID: bedrockAliasToolUseID(callID),
					Name:      string(BedrockSystemToolNovaGrounding),
					Input:     json.RawMessage(inputBytes),
					Type:      "server_tool_use",
				},
			}
			// Serialize sources as JSON for the toolResult content; preserve type and status.
			sourcesText := "[]"
			if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.Action != nil &&
				msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction != nil {
				action := msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction
				if len(action.Sources) > 0 {
					if b, err := json.Marshal(action.Sources); err == nil {
						sourcesText = string(b)
					}
				}
			}
			resultType := BedrockNovaGroundingResultType
			toolResultBlock := BedrockContentBlock{
				ToolResult: &BedrockToolResult{
					ToolUseID: bedrockAliasToolUseID(callID),
					Type:      &resultType,
					Status:    schemas.Ptr("success"),
					Content:   []BedrockContentBlock{{Text: &sourcesText}},
				},
			}
			pendingServerToolBlocks = append(pendingServerToolBlocks, toolUseBlock, toolResultBlock)

		case schemas.ResponsesMessageTypeCodeInterpreterCall:
			// Convert code_interpreter_call → nova_code_interpreter toolUse + toolResult.
			// Both blocks are buffered and prepended to the next assistant message.
			if msg.ResponsesToolMessage == nil || msg.ResponsesToolMessage.ResponsesCodeInterpreterToolCall == nil {
				continue
			}
			ci := msg.ResponsesToolMessage.ResponsesCodeInterpreterToolCall
			toolUseID := ci.ContainerID
			if toolUseID == "" && msg.ID != nil {
				toolUseID = *msg.ID
			}
			code := ""
			if ci.Code != nil {
				code = *ci.Code
			}
			inputBytes, _ := json.Marshal(map[string]string{"snippet": code})
			toolUseBlock := BedrockContentBlock{
				ToolUse: &BedrockToolUse{
					ToolUseID: bedrockAliasToolUseID(toolUseID),
					Name:      string(BedrockSystemToolNovaCodeInterpreter),
					Input:     json.RawMessage(inputBytes),
					Type:      "server_tool_use",
				},
			}
			// Build toolResult from outputs (stdout/stderr).
			var stdOut, stdErr string
			for _, output := range ci.Outputs {
				if output.ResponsesCodeInterpreterOutputLogs != nil {
					stdOut += output.ResponsesCodeInterpreterOutputLogs.Logs
				}
			}
			execResultBytes, _ := json.Marshal(struct {
				StdOut string `json:"stdOut"`
				StdErr string `json:"stdErr"`
			}{StdOut: stdOut, StdErr: stdErr})
			execResultStr := string(execResultBytes)
			resultType := BedrockNovaCodeInterpreterResultType
			toolResultBlock := BedrockContentBlock{
				ToolResult: &BedrockToolResult{
					ToolUseID: bedrockAliasToolUseID(toolUseID),
					Type:      &resultType,
					Content:   []BedrockContentBlock{{Text: &execResultStr}},
				},
			}
			pendingServerToolBlocks = append(pendingServerToolBlocks, toolUseBlock, toolResultBlock)
		}
	}

	// Flush any remaining server-managed tool blocks (no following assistant message).
	if len(pendingServerToolBlocks) > 0 {
		bedrockMessages = append(bedrockMessages, BedrockMessage{
			Role:    BedrockMessageRoleAssistant,
			Content: pendingServerToolBlocks,
		})
		pendingServerToolBlocks = nil
	}

	// Flush any remaining pending tool calls
	flushPendingToolCalls()

	// Flush any remaining pending tool results
	flushPendingToolResults()

	// For Bedrock compatibility, reasoning blocks must not be the final block in an assistant message
	// If we have pending reasoning blocks and the last message is an assistant message,
	// merge them into a single message with reasoning first
	if len(pendingReasoningContentBlocks) > 0 {
		if len(bedrockMessages) > 0 && bedrockMessages[len(bedrockMessages)-1].Role == BedrockMessageRoleAssistant {
			// Last message is an assistant message - prepend reasoning blocks to it
			lastMsg := &bedrockMessages[len(bedrockMessages)-1]
			lastMsg.Content = append(pendingReasoningContentBlocks, lastMsg.Content...)
			pendingReasoningContentBlocks = nil
		} else if isConverseResponseRendering(ctx) {
			// A response cut off mid-reasoning holds only reasoning; render it as returned.
			bedrockMessages = append(bedrockMessages, BedrockMessage{Role: BedrockMessageRoleAssistant, Content: pendingReasoningContentBlocks})
			pendingReasoningContentBlocks = nil
		}
		// A request has no assistant message to merge into, so the reasoning is discarded
		// (it cannot exist alone in Bedrock without violating the constraint)
	}

	// Merge consecutive messages with the same role
	// This ensures document blocks are in the same message as text blocks (Bedrock requirement)
	mergedMessages := []BedrockMessage{}
	for i := 0; i < len(bedrockMessages); i++ {
		currentMsg := bedrockMessages[i]

		// Merge any consecutive messages with the same role
		for i+1 < len(bedrockMessages) && bedrockMessages[i+1].Role == currentMsg.Role {
			i++
			currentMsg.Content = append(currentMsg.Content, bedrockMessages[i].Content...)
		}

		mergedMessages = append(mergedMessages, currentMsg)
	}
	bedrockMessages = mergedMessages

	// Merging rescues a document block that has a text sibling elsewhere in the
	// same role's turn, but a message that never had one (or whose only text
	// block was empty) is still document-only at this point. Insert a
	// placeholder so it still validates ("A text block must be included when
	// using documents").
	for i := range bedrockMessages {
		if !hasBedrockDocumentBlock(bedrockMessages[i].Content) {
			continue
		}
		content := bedrockMessages[i].Content
		filtered := content[:0]
		hasUsableText := false
		for _, b := range content {
			if b.Text != nil {
				if strings.TrimSpace(*b.Text) == "" {
					continue
				}
				hasUsableText = true
			}
			filtered = append(filtered, b)
		}
		content = filtered
		if !hasUsableText {
			at := leadingBedrockReasoningBlockCount(content)
			withPlaceholder := make([]BedrockContentBlock, 0, len(content)+1)
			withPlaceholder = append(withPlaceholder, content[:at]...)
			withPlaceholder = append(withPlaceholder, BedrockContentBlock{
				Text: schemas.Ptr(bedrockDocumentPlaceholderText),
			})
			withPlaceholder = append(withPlaceholder, content[at:]...)
			content = withPlaceholder
		}
		bedrockMessages[i].Content = content
	}

	return bedrockMessages, systemMessages, nil
}

// bedrockToolResultNeedsBlocks reports whether a tool result must be carried as structured
// output blocks. A lone text or json member stays a plain string, so the common case costs
// nothing extra; cache points are markers, not members.
func bedrockToolResultNeedsBlocks(content []BedrockContentBlock) bool {
	members := 0
	for _, c := range content {
		if c.CachePoint != nil {
			continue
		}
		if c.AnthropicToolReference != nil || c.Document != nil || c.Image != nil {
			return true
		}
		members++
	}
	return members > 1
}

// validateBedrockToolResultContent refuses a tool_result member the ingress cannot forward,
// so the caller gets a 400 instead of a 200 whose result silently lacks the member. A result
// holding a searchResult or video is carried whole by the envelope and is not checked.
func validateBedrockToolResultContent(messages []BedrockMessage) error {
	for mi := range messages {
		for _, block := range messages[mi].Content {
			if block.ToolResult == nil {
				continue
			}
			if slices.ContainsFunc(block.ToolResult.Content, func(c BedrockContentBlock) bool {
				return c.SearchResult != nil || c.Video != nil
			}) {
				continue
			}
			for ci, c := range block.ToolResult.Content {
				var problem string
				switch {
				case c.Text != nil, c.JSON != nil, c.CachePoint != nil, c.AnthropicToolReference != nil:
				case c.Image != nil:
					if c.Image.Source.Bytes == nil {
						problem = "an image must carry inline bytes"
					}
				case c.Document != nil:
					if src := c.Document.Source; src == nil || (src.Bytes == nil && src.Text == nil && src.URL == nil) {
						problem = "a document must carry inline bytes, text or a url"
					}
				default:
					problem = "only text, json, image and document blocks are supported"
				}
				if problem != "" {
					return providerUtils.InvalidRequestErrorf("messages[%d] tool_result content[%d]: %s", mi, ci, problem)
				}
			}
		}
	}
	return nil
}

// ConvertBedrockMessagesToBifrostMessages converts an array of Bedrock messages to Bifrost ResponsesMessage format
// This is the main conversion method from Bedrock to Bifrost - handles all message types and content blocks
func ConvertBedrockMessagesToBifrostMessages(ctx *schemas.BifrostContext, bedrockMessages []BedrockMessage, systemMessages []BedrockSystemMessage, isOutputMessage bool) []schemas.ResponsesMessage {
	var bifrostMessages []schemas.ResponsesMessage

	// Convert system messages first
	systemBifrostMsgs := convertBedrockSystemMessageToBifrostMessages(systemMessages)
	if len(systemBifrostMsgs) > 0 {
		bifrostMessages = append(bifrostMessages, systemBifrostMsgs...)
	}

	// Convert regular messages
	for _, msg := range bedrockMessages {
		convertedMessages := convertSingleBedrockMessageToBifrostMessages(ctx, &msg, isOutputMessage)
		bifrostMessages = append(bifrostMessages, convertedMessages...)
	}

	return bifrostMessages
}

// Helper functions for converting individual Bedrock message types

// convertBifrostMessageToBedrockSystemMessages converts a Bifrost system message to Bedrock system messages
func convertBifrostMessageToBedrockSystemMessages(msg *schemas.ResponsesMessage) []BedrockSystemMessage {
	var systemMessages []BedrockSystemMessage

	if msg.Content != nil {
		if msg.Content.ContentStr != nil {
			systemMessages = append(systemMessages, BedrockSystemMessage{
				Text: msg.Content.ContentStr,
			})
		} else if msg.Content.ContentBlocks != nil {
			for _, block := range msg.Content.ContentBlocks {
				if block.Text != nil {
					if block.GuardContent != nil {
						systemMessages = append(systemMessages, BedrockSystemMessage{
							GuardContent: newBedrockGuardContent(*block.Text, block.GuardContent.Qualifiers),
						})
					} else {
						systemMessages = append(systemMessages, BedrockSystemMessage{
							Text: block.Text,
						})
					}
					if block.CacheControl != nil {
						systemMessages = append(systemMessages, BedrockSystemMessage{
							CachePoint: newBedrockCachePoint(block.CacheControl.TTL),
						})
					}
				}
			}
		}
	}

	return systemMessages
}

// convertBifrostSystemReminderToBedrockUserMessage renders a mid-conversation role=system reminder
// as a user message (Bedrock has no message-level system role), wrapping each text block in the
// <system-reminder>\n...\n</system-reminder> envelope. No trailing newline: a cached block ending in
// whitespace stops matching once the content after it in the same turn changes.
// Returns nil for content that yields no text, so the caller skips the append.
func convertBifrostSystemReminderToBedrockUserMessage(msg *schemas.ResponsesMessage) *BedrockMessage {
	if msg.Content == nil {
		return nil
	}

	var contentBlocks []BedrockContentBlock
	wrap := func(text string) {
		wrapped := "<system-reminder>\n" + text + "\n</system-reminder>"
		contentBlocks = append(contentBlocks, BedrockContentBlock{Text: &wrapped})
	}
	// Only the LAST breakpoint in a reminder is emitted: an earlier cachePoint in the same message
	// closes over nothing the last one does not, while still consuming one of the four checkpoints
	// Bedrock allows per request. It closes over the block the caller marked, not the end of the
	// message: Claude Code drops a reminder trailing its breakpoint on the next turn, so a
	// cachePoint after that trailer writes a prefix no later request matches.
	var lastCacheControl *schemas.CacheControl
	marked := -1

	// Text-only by design: reminders never carry images.
	//
	// The breakpoint, by contrast, has to survive the inlining. A mid-conversation reminder
	// frequently carries the conversation-level cache anchor — Claude Code's third breakpoint,
	// after the two on the leading system prompt — and dropping it leaves both survivors inside
	// the `system` block, pinning the cacheable prefix at the system/tools floor so the entire
	// conversation body is re-read uncached on every turn. That is the exact collapse the
	// surrounding inlining exists to prevent.
	//
	// A breakpoint on this moving tail is not a wasted breakpoint: Bedrock matches the longest
	// cached prefix at or before each breakpoint, so one that advances a turn at a time extends
	// the cached prefix and costs a single write, which is how incremental conversation caching
	// is meant to work. Measured end to end in the harness — 49.8% → 99.9% hit rate on a warm
	// ~19K prompt. See tests/e2e/api/runners/lib/midconv-system-cache-parity.mjs and
	// midconvcachepoint_test.go.
	//
	// Models that don't support prompt caching are unaffected: stripCachePointsFromBedrockRequest
	// runs later in ToBedrockResponsesRequest and drops cachePoint-only content blocks outright.
	if msg.Content.ContentStr != nil {
		// The string form has nowhere to hang a per-block cache_control, so no breakpoint was
		// sent and none may be invented — that would burn a cache checkpoint the client never
		// asked for, against a cap Bedrock sets at 4 for Claude.
		wrap(*msg.Content.ContentStr)
	} else if msg.Content.ContentBlocks != nil {
		for _, block := range msg.Content.ContentBlocks {
			if block.Text != nil {
				wrap(*block.Text)
				if block.CacheControl != nil {
					lastCacheControl, marked = block.CacheControl, len(contentBlocks)-1
				}
			}
		}
	}

	if len(contentBlocks) == 0 {
		return nil
	}

	// Per Converse semantics a cachePoint element terminates the cacheable prefix rather than
	// opening one, so it follows the text it closes over — the same ordering every sibling call
	// site in this file already uses for tool_use and tool_result blocks.
	if marked >= 0 {
		contentBlocks = slices.Insert(contentBlocks, marked+1, BedrockContentBlock{
			CachePoint: newBedrockCachePoint(lastCacheControl.TTL),
		})
	}

	return &BedrockMessage{
		Role:    BedrockMessageRoleUser,
		Content: contentBlocks,
	}
}

// convertBifrostMessageToBedrockMessage converts a regular Bifrost message to Bedrock message.
// The ctx is propagated to URL fetches inside content blocks. A conversion failure
// (e.g. an image or document URL that can't be fetched) is returned rather than
// swallowed - dropping the message would send Bedrock a request missing the turn.
func convertBifrostMessageToBedrockMessage(ctx context.Context, model string, msg *schemas.ResponsesMessage, docNamer *bedrockDocNamer) (*BedrockMessage, error) {
	// Ensure Content is present
	if msg.Content == nil {
		return nil, nil
	}

	bedrockMsg := BedrockMessage{
		Role: BedrockMessageRole(*msg.Role),
	}

	// Convert content
	contentBlocks, err := convertBifrostResponsesMessageContentBlocksToBedrockContentBlocks(ctx, model, *msg.Content, docNamer)
	if err != nil {
		return nil, err
	}
	// Filtering unsupported reasoning can empty a turn. Match Chat conversion:
	// preserve the turn with a minimal text block, since Converse rejects null
	// or empty content arrays.
	if len(contentBlocks) == 0 && !isConverseResponseRendering(ctx) {
		contentBlocks = []BedrockContentBlock{{Text: schemas.Ptr(bedrockDocumentPlaceholderText)}}
	}
	bedrockMsg.Content = contentBlocks

	return &bedrockMsg, nil
}

// convertBedrockSystemMessageToBifrostMessages converts a Bedrock system message to Bifrost messages
func convertBedrockSystemMessageToBifrostMessages(systemMessages []BedrockSystemMessage) []schemas.ResponsesMessage {
	var bifrostMessages []schemas.ResponsesMessage

	for _, sysMsg := range systemMessages {
		if sysMsg.CachePoint != nil {
			// add it to last content block of last message
			if len(bifrostMessages) > 0 {
				lastMessage := &bifrostMessages[len(bifrostMessages)-1]
				if lastMessage.Content != nil && len(lastMessage.Content.ContentBlocks) > 0 {
					lastMessage.Content.ContentBlocks[len(lastMessage.Content.ContentBlocks)-1].CacheControl = &schemas.CacheControl{
						Type: schemas.CacheControlTypeEphemeral,
						TTL:  sysMsg.CachePoint.TTL,
					}
				}
			}
		}
		if sysMsg.Text != nil {
			systemRole := schemas.ResponsesInputMessageRoleSystem
			msgType := schemas.ResponsesMessageTypeMessage
			bifrostMessages = append(bifrostMessages, schemas.ResponsesMessage{
				Type: &msgType,
				Role: &systemRole,
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesInputMessageContentBlockTypeText,
							Text: sysMsg.Text,
						},
					},
				},
			})
		}
		if sysMsg.GuardContent != nil && sysMsg.GuardContent.Text != nil {
			// A guarded system entry keeps its text and carries the guard marker so the
			// egress rebuilds the guardContent entry (#7696).
			systemRole := schemas.ResponsesInputMessageRoleSystem
			msgType := schemas.ResponsesMessageTypeMessage
			text := sysMsg.GuardContent.Text.Text
			bifrostMessages = append(bifrostMessages, schemas.ResponsesMessage{
				Type: &msgType,
				Role: &systemRole,
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type:         schemas.ResponsesInputMessageContentBlockTypeText,
							Text:         &text,
							GuardContent: guardContentMarker(sysMsg.GuardContent),
						},
					},
				},
			})
		}

	}
	return bifrostMessages
}

// Helper to convert Bedrock role to Bifrost role
func convertBedrockRoleToBifrostRole(bedrockRole BedrockMessageRole) schemas.ResponsesMessageRoleType {
	switch bedrockRole {
	case BedrockMessageRoleUser:
		return schemas.ResponsesInputMessageRoleUser
	case BedrockMessageRoleAssistant:
		return schemas.ResponsesInputMessageRoleAssistant
	default:
		return schemas.ResponsesInputMessageRoleUser
	}
}

// Helper to create a text message
func createTextMessage(
	text *string,
	role schemas.ResponsesMessageRoleType,
	textBlockType schemas.ResponsesMessageContentBlockType,
	isOutputMessage bool,
) schemas.ResponsesMessage {
	contentBlock := schemas.ResponsesMessageContentBlock{
		Type: textBlockType,
		Text: text,
	}
	if textBlockType == schemas.ResponsesOutputMessageContentTypeText {
		contentBlock.ResponsesOutputMessageContentText = &schemas.ResponsesOutputMessageContentText{
			Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
			LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
		}
	}
	bifrostMsg := schemas.ResponsesMessage{
		Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Status: schemas.Ptr("completed"),
		Role:   &role,
		Content: &schemas.ResponsesMessageContent{
			ContentBlocks: []schemas.ResponsesMessageContentBlock{contentBlock},
		},
	}
	if isOutputMessage {
		bifrostMsg.ID = schemas.Ptr("msg_" + fmt.Sprintf("%d", time.Now().UnixNano()))
	}
	return bifrostMsg
}

// bedrockDocumentContentJSON renders custom document content as the neutral file_content array,
// [{"text":...,"type":"text"}] with sorted keys, without a fallible marshal step that could drop it.
func bedrockDocumentContentJSON(parts []BedrockDocumentContentBlock) json.RawMessage {
	// Each part takes {"text":,"type":"text"} (23 bytes) besides its quoted text; sizing the buffer from
	// the texts keeps the common case to one allocation.
	size := 2
	for _, part := range parts {
		size += 26
		if part.Text != nil {
			size += len(*part.Text)
		}
	}
	out := append(make([]byte, 0, size), '[')
	for i, part := range parts {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, '{')
		if part.Text != nil {
			out = append(out, `"text":`...)
			out = appendBedrockJSONString(out, *part.Text)
			out = append(out, ',')
		}
		out = append(out, `"type":"text"}`...)
	}
	return append(out, ']')
}

// appendBedrockJSONString appends s as a JSON string; invalid UTF-8 becomes U+FFFD, as in encoding/json.
func appendBedrockJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			dst = append(dst, '\\', byte(r))
		case r == '\n':
			dst = append(dst, '\\', 'n')
		case r == '\r':
			dst = append(dst, '\\', 'r')
		case r == '\t':
			dst = append(dst, '\\', 't')
		case r < 0x20:
			dst = fmt.Appendf(dst, `\u%04x`, r)
		default:
			dst = utf8.AppendRune(dst, r)
		}
	}
	return append(dst, '"')
}

// hasBedrockDocumentCitation reports whether any citation points into a document.
func hasBedrockDocumentCitation(citations []BedrockCitation) bool {
	for i := range citations {
		location := citations[i].Location
		if location.DocumentChunk != nil || location.DocumentChar != nil || location.DocumentPage != nil {
			return true
		}
	}
	return false
}

func (citation BedrockCitation) toBifrostAnnotation() *schemas.ResponsesOutputMessageContentTextAnnotation {
	annotation := &schemas.ResponsesOutputMessageContentTextAnnotation{}
	var location *BedrockDocumentCitationLocation
	switch {
	case citation.Location.Web != nil:
		annotation.Type = "url_citation"
		annotation.URL = &citation.Location.Web.URL
		annotation.Title = &citation.Location.Web.Domain
	case citation.Location.DocumentChunk != nil:
		location = citation.Location.DocumentChunk
		annotation.Type = "content_block_location"
		annotation.StartBlockIndex, annotation.EndBlockIndex = location.Start, location.End
	case citation.Location.DocumentChar != nil:
		location = citation.Location.DocumentChar
		annotation.Type = "char_location"
		annotation.StartCharIndex, annotation.EndCharIndex = location.Start, location.End
	case citation.Location.DocumentPage != nil:
		location = citation.Location.DocumentPage
		annotation.Type = "page_location"
		annotation.StartPageNumber, annotation.EndPageNumber = location.Start, location.End
	default:
		return nil
	}
	if location != nil {
		annotation.Index = location.DocumentIndex
		annotation.Filename = citation.Title
		annotation.Source = citation.Source
		for _, part := range citation.SourceContent {
			if part.Text != nil {
				annotation.SourceContent = append(annotation.SourceContent, *part.Text)
			}
		}
		if len(annotation.SourceContent) > 0 {
			annotation.Text = schemas.Ptr(strings.Join(annotation.SourceContent, ""))
		}
	}
	return annotation
}

func bedrockCitationFromAnnotation(annotation schemas.ResponsesOutputMessageContentTextAnnotation) *BedrockCitation {
	citation := &BedrockCitation{}
	switch annotation.Type {
	case "url_citation":
		if annotation.URL == nil {
			return nil
		}
		domain := ""
		if annotation.Title != nil {
			domain = *annotation.Title
		}
		citation.Location.Web = &BedrockWebCitationLocation{URL: *annotation.URL, Domain: domain}
		return citation
	case "content_block_location":
		citation.Location.DocumentChunk = &BedrockDocumentCitationLocation{DocumentIndex: annotation.Index, Start: annotation.StartBlockIndex, End: annotation.EndBlockIndex}
	case "char_location":
		citation.Location.DocumentChar = &BedrockDocumentCitationLocation{DocumentIndex: annotation.Index, Start: annotation.StartCharIndex, End: annotation.EndCharIndex}
	case "page_location":
		citation.Location.DocumentPage = &BedrockDocumentCitationLocation{DocumentIndex: annotation.Index, Start: annotation.StartPageNumber, End: annotation.EndPageNumber}
	default:
		return nil
	}
	citation.Title, citation.Source = annotation.Filename, annotation.Source
	for _, text := range annotation.SourceContent {
		citation.SourceContent = append(citation.SourceContent, BedrockDocumentContentBlock{Text: schemas.Ptr(text)})
	}
	if len(citation.SourceContent) == 0 && annotation.Text != nil {
		citation.SourceContent = []BedrockDocumentContentBlock{{Text: annotation.Text}}
	}
	return citation
}

// bedrockToolSearchArguments carries a replayed server_tool_use.input onto the neutral
// item's Arguments, so the InvokeModel serializer can echo the block back unchanged.
// An absent input stays nil and the rebuild falls back to {}.
func bedrockToolSearchArguments(input json.RawMessage) *string {
	if len(input) == 0 {
		return nil
	}
	return schemas.Ptr(string(input))
}

// converseReasoningItem gathers the replayed reasoning blocks of one upstream item.
type converseReasoningItem struct {
	id             *string // recovered from a marked signature or a wrapped blob; nil when none was
	blocks         []schemas.ResponsesMessageContentBlock
	redacted       *string // decoded redactedContent token
	signatureToken *string // token recovered from a marked signature
}

// converseReasoningItemFor returns items with the one a block recovering id
// belongs to last. A Converse reply is a single assistant message, so the blocks
// of every reasoning item the upstream returned arrive side by side; folding them
// into one item kept only the first id and token, and the upstream never saw the
// rest. A recovered id that differs from the current item's opens the next item.
// A block with no id (an unsigned follow-on summary block, a native Bedrock
// block) stays with the current item, and the current item adopts the first id it
// sees, since its text blocks precede its redactedContent blob.
func converseReasoningItemFor(items []converseReasoningItem, id *string) []converseReasoningItem {
	if len(items) == 0 {
		return append(items, converseReasoningItem{id: id})
	}
	current := &items[len(items)-1]
	switch {
	case id == nil:
	case current.id == nil:
		current.id = id
	case *current.id != *id:
		items = append(items, converseReasoningItem{id: id})
	}
	return items
}

// convertSingleBedrockMessageToBifrostMessages converts a single Bedrock message to Bifrost messages
func convertSingleBedrockMessageToBifrostMessages(ctx *schemas.BifrostContext, msg *BedrockMessage, isOutputMessage bool) []schemas.ResponsesMessage {
	var outputMessages []schemas.ResponsesMessage
	var reasoningItems []converseReasoningItem

	// Check if we have a structured output tool
	var structuredOutputToolName string
	if ctx != nil {
		if toolName, ok := ctx.Value(schemas.BifrostContextKeyStructuredOutputToolName).(string); ok {
			structuredOutputToolName = toolName
		}
	}

	// Pre-scan: build toolUseId → toolResult map for nova_code_interpreter_result blocks
	// so we can attach execution output when we encounter the matching toolUse block.
	novaCodeResults := make(map[string]*BedrockToolResult)
	for i := range msg.Content {
		r := msg.Content[i].ToolResult
		if r != nil && r.Type != nil && *r.Type == BedrockNovaCodeInterpreterResultType {
			novaCodeResults[r.ToolUseID] = r
		}
	}

	// Pre-scan: collect nova_grounding toolUseIDs and citation sources from citationsContent.
	// nova_grounding toolResults (paired with the toolUse) are skipped in the main loop;
	// citation URLs from text blocks are surfaced as sources on the web_search_call item.
	novaGroundingToolUseIDs := make(map[string]bool)
	var novaGroundingSources []schemas.ResponsesWebSearchToolCallActionSearchSource
	seenCitationURLs := make(map[string]bool)
	for i := range msg.Content {
		if msg.Content[i].ToolUse != nil && msg.Content[i].ToolUse.Name == string(BedrockSystemToolNovaGrounding) {
			novaGroundingToolUseIDs[msg.Content[i].ToolUse.ToolUseID] = true
		}
		if msg.Content[i].CitationsContent != nil {
			for _, citation := range msg.Content[i].CitationsContent.Citations {
				if citation.Location.Web != nil && !seenCitationURLs[citation.Location.Web.URL] {
					seenCitationURLs[citation.Location.Web.URL] = true
					domain := citation.Location.Web.Domain
					novaGroundingSources = append(novaGroundingSources, schemas.ResponsesWebSearchToolCallActionSearchSource{
						Type:  "url",
						URL:   citation.Location.Web.URL,
						Title: &domain,
					})
				}
			}
		}
	}

	// Pre-scan: pair replayed tool_search_tool_result blocks to the server_tool_use they
	// answer, so the tool_search_call item is emitted complete when the use block is hit.
	toolSearchResults := make(map[string][]string)
	for i := range msg.Content {
		if r := msg.Content[i].AnthropicToolSearchResult; r != nil {
			toolSearchResults[r.ToolUseID] = r.ToolReferences
		}
	}

	// lastTextOutputIdx tracks the index into outputMessages of the most recently appended
	// text message, so standalone citationsContent blocks can be attached to it as annotations.
	lastTextOutputIdx := -1

	for _, block := range msg.Content {
		// Skip nova_code_interpreter_result tool results — they are consumed via novaCodeResults above.
		if block.ToolResult != nil && block.ToolResult.Type != nil && *block.ToolResult.Type == BedrockNovaCodeInterpreterResultType {
			continue
		}
		// Skip nova_grounding tool results — server-managed, consumed by the pre-scan above.
		if block.ToolResult != nil && novaGroundingToolUseIDs[block.ToolResult.ToolUseID] {
			continue
		}

		// A replayed tool_search_tool_result is consumed by the pre-scan above; its
		// references are attached to the matching server_tool_use block.
		if block.AnthropicToolSearchResult != nil {
			continue
		}
		if block.AnthropicToolSearchUse != nil {
			// Rebuild the neutral tool_search_call so the pair survives the turn and the
			// egress converter can re-emit both blocks verbatim. Without this the replayed
			// search is dropped and the model is shown a turn where it called a tool it
			// never discovered.
			outputMessages = append(outputMessages, schemas.ResponsesMessage{
				ID:     schemas.Ptr(block.AnthropicToolSearchUse.ID),
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeToolSearchCall),
				Status: schemas.Ptr("completed"),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID:    schemas.Ptr(block.AnthropicToolSearchUse.ID),
					Name:      schemas.Ptr(block.AnthropicToolSearchUse.Name),
					Arguments: bedrockToolSearchArguments(block.AnthropicToolSearchUse.Input),
					ResponsesToolSearchCall: &schemas.ResponsesToolSearchCall{
						ToolReferences: toolSearchResults[block.AnthropicToolSearchUse.ID],
					},
				},
			})
			continue
		}

		if block.Text != nil {
			// Text content
			role := convertBedrockRoleToBifrostRole(msg.Role)

			// For assistant messages (previous model outputs), use output_text type
			// For user/system messages, use input_text type
			textBlockType := schemas.ResponsesInputMessageContentBlockTypeText
			if isOutputMessage || msg.Role == BedrockMessageRoleAssistant {
				textBlockType = schemas.ResponsesOutputMessageContentTypeText
			}

			bifrostMsg := createTextMessage(block.Text, role, textBlockType, isOutputMessage)
			if isOutputMessage {
				bifrostMsg.ID = schemas.Ptr("msg_" + fmt.Sprintf("%d", time.Now().UnixNano()))
			}
			outputMessages = append(outputMessages, bifrostMsg)
			// Track this message so standalone citationsContent blocks can be attached to it.
			lastTextOutputIdx = len(outputMessages) - 1

		} else if block.GuardContent != nil && block.GuardContent.Text != nil {
			// A selectively-guarded text block. It is carried as an ordinary text block with a
			// guard marker so the egress converter can rebuild the guardContent entry; dropping
			// it here (as this loop used to) silently disabled selective evaluation (#7696).
			role := convertBedrockRoleToBifrostRole(msg.Role)
			textBlockType := schemas.ResponsesInputMessageContentBlockTypeText
			if isOutputMessage || msg.Role == BedrockMessageRoleAssistant {
				textBlockType = schemas.ResponsesOutputMessageContentTypeText
			}
			text := block.GuardContent.Text.Text
			bifrostMsg := createTextMessage(&text, role, textBlockType, isOutputMessage)
			bifrostMsg.Content.ContentBlocks[0].GuardContent = guardContentMarker(block.GuardContent)
			outputMessages = append(outputMessages, bifrostMsg)
			lastTextOutputIdx = len(outputMessages) - 1

		} else if block.GuardContent != nil && block.GuardContent.Image != nil {
			// A selectively-guarded image: an ordinary image block carrying the guard marker.
			if block.GuardContent.Image.Source.Bytes == nil {
				continue
			}
			role := convertBedrockRoleToBifrostRole(msg.Role)
			dataURL := bedrockImageDataURL(block.GuardContent.Image.Format, *block.GuardContent.Image.Source.Bytes)
			bifrostMsg := schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role: &role,
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{{
						Type:                                   schemas.ResponsesInputMessageContentBlockTypeImage,
						ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: &dataURL},
						GuardContent:                           guardContentMarker(block.GuardContent),
					}},
				},
			}
			if isOutputMessage {
				bifrostMsg.ID = schemas.Ptr("msg_" + fmt.Sprintf("%d", time.Now().UnixNano()))
			}
			outputMessages = append(outputMessages, bifrostMsg)

		} else if block.CitationsContent != nil {
			// Document citations carry their generated text inside this block. Citations with
			// no generated text (legacy Nova web citations) still annotate the preceding text.
			texts := make([]string, 0, len(block.CitationsContent.Content))
			for _, part := range block.CitationsContent.Content {
				if part.Text != nil {
					texts = append(texts, *part.Text)
				}
			}
			text := strings.Join(texts, "")
			// A citation-only block with no text before it (a rendered citation-only item) gets
			// its own empty text item, so its document citations survive. Legacy Nova web
			// citations without preceding text are still dropped.
			if text != "" || (lastTextOutputIdx < 0 && hasBedrockDocumentCitation(block.CitationsContent.Citations)) {
				lastTextOutputIdx = len(outputMessages)
				outputMessages = append(outputMessages, createTextMessage(&text, convertBedrockRoleToBifrostRole(msg.Role), schemas.ResponsesOutputMessageContentTypeText, isOutputMessage))
			}
			if lastTextOutputIdx >= 0 {
				lastMsg := &outputMessages[lastTextOutputIdx]
				if lastMsg.Content != nil && len(lastMsg.Content.ContentBlocks) > 0 {
					cb := &lastMsg.Content.ContentBlocks[0]
					if cb.ResponsesOutputMessageContentText == nil {
						cb.ResponsesOutputMessageContentText = &schemas.ResponsesOutputMessageContentText{
							LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
							Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
						}
					}
					for _, citation := range block.CitationsContent.Citations {
						annotation := citation.toBifrostAnnotation()
						if annotation == nil {
							continue
						}
						cb.ResponsesOutputMessageContentText.Annotations = append(
							cb.ResponsesOutputMessageContentText.Annotations,
							*annotation,
						)
					}
				}
			}
		} else if block.ReasoningContent != nil {
			// Reasoning content - collected into reasoning messages, one per upstream item
			if block.ReasoningContent.ReasoningText != nil {
				// A signature Bifrost marked with the upstream's reasoning item id
				// carries an OpenAI-family encrypted token, which the upstream reads
				// only from encrypted_content and only under that id (#7730). An
				// unmarked signature (a native Bedrock one) passes through as-is.
				signature := block.ReasoningContent.ReasoningText.Signature
				var id *string
				var token string
				marked := false
				if signature != nil {
					if id, token, marked = providerUtils.ExtractReasoningItemID(*signature); marked {
						signature = &token
					}
				}
				reasoningItems = converseReasoningItemFor(reasoningItems, id)
				item := &reasoningItems[len(reasoningItems)-1]
				if marked && token != "" && item.signatureToken == nil {
					item.signatureToken = &token
				}
				item.blocks = append(item.blocks, schemas.ResponsesMessageContentBlock{
					Type:      schemas.ResponsesOutputMessageContentTypeReasoning,
					Text:      block.ReasoningContent.ReasoningText.Text,
					Signature: signature,
				})
			} else if block.ReasoningContent.RedactedContent != nil {
				// Opaque blob: carried on the reasoning message rather than as a
				// content block, since there is no prose for one to hold. A blob
				// Bifrost wrapped for a Converse client unwraps to the upstream's
				// own token and the item id it was bound to; native Bedrock blobs
				// pass through.
				id, token := decodeRedactedContentFromConverse(*block.ReasoningContent.RedactedContent)
				reasoningItems = converseReasoningItemFor(reasoningItems, id)
				reasoningItems[len(reasoningItems)-1].redacted = &token
			}
		} else if block.ToolUse != nil {
			// Tool use content
			// Create copies of the values to avoid range loop variable capture
			toolUseID := block.ToolUse.ToolUseID
			toolUseName := block.ToolUse.Name

			// Check if this is a structured output tool - if so, convert to text content
			if structuredOutputToolName != "" && toolUseName == structuredOutputToolName {
				// This is a structured output tool - convert to text message
				role := convertBedrockRoleToBifrostRole(msg.Role)

				// Marshal the tool input to JSON string
				var contentStr string
				if block.ToolUse.Input != nil {
					contentStr = string(block.ToolUse.Input)
				} else {
					contentStr = "{}"
				}

				bifrostMsg := createTextMessage(&contentStr, role, schemas.ResponsesOutputMessageContentTypeText, isOutputMessage)
				if isOutputMessage {
					bifrostMsg.ID = schemas.Ptr("msg_" + fmt.Sprintf("%d", time.Now().UnixNano()))
				}
				outputMessages = append(outputMessages, bifrostMsg)
			} else if toolUseName == "nova_code_interpreter" {
				// Nova code interpreter: build a code_interpreter_call message.
				// Bedrock returns the code under the "snippet" key in toolUse.input.
				var snippetInput []byte
				if block.ToolUse.Input != nil {
					snippetInput = block.ToolUse.Input
				}
				codeSnippet := providerUtils.GetJSONField(snippetInput, "snippet").String()

				// Build outputs from the paired toolResult (pre-scanned above).
				var ciOutputs []schemas.ResponsesCodeInterpreterOutput
				if result, ok := novaCodeResults[toolUseID]; ok {
					// Extract the JSON payload: {"stdOut":"...","stdErr":"...","exitCode":0,"isError":false}
					var execResult struct {
						StdOut string `json:"stdOut"`
						StdErr string `json:"stdErr"`
					}
					for _, c := range result.Content {
						if c.Text != nil {
							_ = json.Unmarshal([]byte(*c.Text), &execResult)
							break
						}
					}
					if execResult.StdOut != "" {
						ciOutputs = append(ciOutputs, schemas.ResponsesCodeInterpreterOutput{
							ResponsesCodeInterpreterOutputLogs: &schemas.ResponsesCodeInterpreterOutputLogs{
								Type: "logs",
								Logs: execResult.StdOut,
							},
						})
					}
					if execResult.StdErr != "" {
						ciOutputs = append(ciOutputs, schemas.ResponsesCodeInterpreterOutput{
							ResponsesCodeInterpreterOutputLogs: &schemas.ResponsesCodeInterpreterOutputLogs{
								Type: "logs",
								Logs: execResult.StdErr,
							},
						})
					}
				}
				if ciOutputs == nil {
					ciOutputs = []schemas.ResponsesCodeInterpreterOutput{}
				}

				ciMsg := schemas.ResponsesMessage{
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeCodeInterpreterCall),
					Status: schemas.Ptr("completed"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						ResponsesCodeInterpreterToolCall: &schemas.ResponsesCodeInterpreterToolCall{
							Code:        &codeSnippet,
							ContainerID: toolUseID,
							Outputs:     ciOutputs,
						},
					},
				}
				if isOutputMessage {
					ciMsg.ID = schemas.Ptr("msg_" + fmt.Sprintf("%d", time.Now().UnixNano()))
					role := schemas.ResponsesInputMessageRoleAssistant
					ciMsg.Role = &role
				}
				outputMessages = append(outputMessages, ciMsg)

			} else if toolUseName == string(BedrockSystemToolNovaGrounding) {
				// nova_grounding → web_search_call with query from toolUse.input and citations from text blocks.
				wsAction := &schemas.ResponsesWebSearchToolCallAction{
					Type:    "search",
					Sources: novaGroundingSources,
				}
				if block.ToolUse.Input != nil {
					if q := providerUtils.GetJSONField(block.ToolUse.Input, "query").String(); q != "" {
						wsAction.Query = &q
						wsAction.Queries = []string{q}
					}
				}
				wsMsg := schemas.ResponsesMessage{
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
					Status: schemas.Ptr("completed"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: &toolUseID,
						Action: &schemas.ResponsesToolMessageActionStruct{
							ResponsesWebSearchToolCallAction: wsAction,
						},
					},
				}
				if isOutputMessage {
					wsMsg.ID = schemas.Ptr("msg_" + fmt.Sprintf("%d", time.Now().UnixNano()))
					role := schemas.ResponsesInputMessageRoleAssistant
					wsMsg.Role = &role
				}
				outputMessages = append(outputMessages, wsMsg)
			} else {
				// Normal tool call message
				arguments := "{}"
				if block.ToolUse.Input != nil {
					arguments = string(block.ToolUse.Input)
				}
				restoredToolUseName := bedrockRestoreToolName(ctx, toolUseName)
				toolMsg := schemas.ResponsesMessage{
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
					Status: schemas.Ptr("completed"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID:    &toolUseID,
						Name:      &restoredToolUseName,
						Arguments: schemas.Ptr(arguments),
					},
				}
				if isOutputMessage {
					toolMsg.ID = schemas.Ptr("msg_" + fmt.Sprintf("%d", time.Now().UnixNano()))
					role := schemas.ResponsesInputMessageRoleAssistant
					toolMsg.Role = &role
				}
				outputMessages = append(outputMessages, toolMsg)
			}

		} else if block.Image != nil {
			// Image content
			role := convertBedrockRoleToBifrostRole(msg.Role)

			imageBlock := schemas.ResponsesMessageContentBlock{
				Type:                                   schemas.ResponsesInputMessageContentBlockTypeImage,
				ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{},
			}
			if block.Image.Source.Bytes == nil {
				continue
			}
			mediaType := "image/jpeg"
			switch block.Image.Format {
			case "png":
				mediaType = "image/png"
			case "gif":
				mediaType = "image/gif"
			case "webp":
				mediaType = "image/webp"
			}
			dataURL := *block.Image.Source.Bytes
			if !strings.HasPrefix(dataURL, "data:") {
				dataURL = fmt.Sprintf("data:%s;base64,%s", mediaType, dataURL)
			}
			imageBlock.ResponsesInputMessageContentBlockImage.ImageURL = &dataURL

			bifrostMsg := schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role: &role,
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{imageBlock},
				},
			}
			if isOutputMessage {
				bifrostMsg.ID = schemas.Ptr("msg_" + fmt.Sprintf("%d", time.Now().UnixNano()))
			}
			outputMessages = append(outputMessages, bifrostMsg)

		} else if block.Document != nil {
			// Document content
			role := convertBedrockRoleToBifrostRole(msg.Role)

			fileBlock := bedrockDocumentToFileBlock(block.Document)

			bifrostMsg := schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role: &role,
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{fileBlock},
				},
			}
			if isOutputMessage {
				bifrostMsg.ID = schemas.Ptr("msg_" + fmt.Sprintf("%d", time.Now().UnixNano()))
			}
			outputMessages = append(outputMessages, bifrostMsg)

		} else if block.ToolResult != nil {
			// Tool result content - typically not in assistant output but handled for completeness
			// Prefer JSON payloads without unmarshalling; fallback to text.
			// If the content contains a searchResult (or any other block Bifrost's intermediate
			// can't model natively), serialize the full content array into a sentinel envelope
			// so it round-trips losslessly via ToBedrockResponsesRequest.
			var resultContent string
			hasUnrepresentableBlock := false
			for _, c := range block.ToolResult.Content {
				if c.SearchResult != nil || c.Video != nil {
					hasUnrepresentableBlock = true
					break
				}
			}
			if hasUnrepresentableBlock {
				if envelope, err := encodeBedrockToolResultEnvelope(block.ToolResult.Content); err == nil {
					resultContent = envelope
				}
			}
			if resultContent == "" && len(block.ToolResult.Content) > 0 {
				// JSON first (no unmarshal; just one marshal to string when present)
				for _, c := range block.ToolResult.Content {
					if c.JSON != nil {
						resultContent = string(c.JSON)
						break
					}
				}
				// Fallback to first available text block
				if resultContent == "" {
					for _, c := range block.ToolResult.Content {
						if c.Text != nil {
							resultContent = *c.Text
							break
						}
					}
				}
			}

			// A result with more than one member, or with an image, document or tool_reference,
			// cannot be flattened to a string without silently dropping what the model was meant
			// to see, so it is carried member by member. A tool_reference comes only from the
			// InvokeModel ingress, whose UnmarshalJSON yields just text, image, document, tool_use
			// and tool_reference inside a tool_result. The envelope above is no fallback here: it
			// drops the json:"-" reference and only the Converse egress decodes it. A member this
			// loop cannot map was already refused by validateBedrockToolResultContent on the
			// request path; a response never reaches that check, so it is skipped here.
			var outputBlocks []schemas.ResponsesMessageContentBlock
			if !hasUnrepresentableBlock && bedrockToolResultNeedsBlocks(block.ToolResult.Content) {
				for _, c := range block.ToolResult.Content {
					if c.Document != nil {
						outputBlocks = append(outputBlocks, bedrockDocumentToFileBlock(c.Document))
					} else if c.AnthropicToolReference != nil {
						outputBlocks = append(outputBlocks, schemas.ResponsesMessageContentBlock{
							Type:     schemas.ResponsesInputMessageContentBlockTypeToolReference,
							ToolName: c.AnthropicToolReference,
						})
					} else if c.Text != nil {
						outputBlocks = append(outputBlocks, schemas.ResponsesMessageContentBlock{
							Type: schemas.ResponsesInputMessageContentBlockTypeText,
							Text: c.Text,
						})
					} else if c.JSON != nil {
						outputBlocks = append(outputBlocks, schemas.ResponsesMessageContentBlock{
							Type: schemas.ResponsesInputMessageContentBlockTypeText,
							Text: schemas.Ptr(string(c.JSON)),
						})
					} else if c.Image != nil && c.Image.Source.Bytes != nil {
						dataURL := bedrockImageDataURL(c.Image.Format, *c.Image.Source.Bytes)
						outputBlocks = append(outputBlocks, schemas.ResponsesMessageContentBlock{
							Type:                                   schemas.ResponsesInputMessageContentBlockTypeImage,
							ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: &dataURL},
						})
					}
				}
			}

			// Create a copy of the value to avoid range loop variable capture
			toolResultID := block.ToolResult.ToolUseID

			// A cache_control nested inside the tool_result's own content (independent of one on
			// the tool_result block itself, which the block.CachePoint sibling handler below
			// already covers) surfaces here as a standalone CachePoint block within Content.
			// Bifrost's canonical form has no per-nested-block cache granularity for tool results
			// (mirrors the single ToolResult.CacheControl field on the egress side), so fold it
			// into the message-level CacheControl, same as the sibling-CachePoint fallback below.
			var nestedCacheControl *schemas.CacheControl
			for _, c := range block.ToolResult.Content {
				if c.CachePoint != nil {
					nestedCacheControl = &schemas.CacheControl{
						Type: schemas.CacheControlTypeEphemeral,
						TTL:  c.CachePoint.TTL,
					}
					break
				}
			}

			resultMsg := schemas.ResponsesMessage{
				Type:         schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				CacheControl: nestedCacheControl,
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: &toolResultID,
					Output: &schemas.ResponsesToolMessageOutputStruct{
						ResponsesToolCallOutputStr: &resultContent,
					},
				},
			}
			if outputBlocks != nil {
				resultMsg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr = nil
				resultMsg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks = outputBlocks
			}
			// Anthropic's tool_result.is_error normalizes to Status "error" in invoke.go's
			// UnmarshalJSON; surface it the same way the native Anthropic provider does
			// (anthropic/responses.go) so a failed tool call isn't read back as a success.
			if block.ToolResult.Status != nil && *block.ToolResult.Status == "error" {
				resultMsg.Status = schemas.Ptr("incomplete")
			}
			if isOutputMessage {
				resultMsg.ID = schemas.Ptr("msg_" + fmt.Sprintf("%d", time.Now().UnixNano()))
				role := schemas.ResponsesInputMessageRoleAssistant
				resultMsg.Role = &role
				resultMsg.Content = &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesOutputMessageContentTypeText,
							Text: &resultContent,
						},
					},
				}
			}
			outputMessages = append(outputMessages, resultMsg)
		} else if block.CachePoint != nil {
			// Add cache control to last message
			if len(outputMessages) > 0 {
				lastMessage := &outputMessages[len(outputMessages)-1]
				// First try: set on last content block (for text/image messages)
				if lastMessage.Content != nil && len(lastMessage.Content.ContentBlocks) > 0 {
					lastMessage.Content.ContentBlocks[len(lastMessage.Content.ContentBlocks)-1].CacheControl = &schemas.CacheControl{
						Type: schemas.CacheControlTypeEphemeral,
						TTL:  block.CachePoint.TTL,
					}
				} else {
					// Fallback: set on message itself (for function_call/function_call_output)
					lastMessage.CacheControl = &schemas.CacheControl{
						Type: schemas.CacheControlTypeEphemeral,
						TTL:  block.CachePoint.TTL,
					}
				}
			}
		}
	}

	// Handle reasoning blocks - prepend the reasoning messages, in order, if we collected any
	if len(reasoningItems) > 0 {
		reasoningMessages := make([]schemas.ResponsesMessage, 0, len(reasoningItems)+len(outputMessages))
		for _, item := range reasoningItems {
			// The upstream binds encrypted content to the id it issued, so a recovered
			// id must win over a fresh one (#7729).
			id := item.id
			if id == nil {
				id = new("rs_" + fmt.Sprintf("%d", time.Now().UnixNano()))
			}
			// A redactedContent blob is the item's encrypted content proper; a token
			// recovered from a marked signature fills in when there is none.
			encryptedContent := item.redacted
			if encryptedContent == nil {
				encryptedContent = item.signatureToken
			}
			reasoningMessages = append(reasoningMessages, schemas.ResponsesMessage{
				ID:   id,
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary:          []schemas.ResponsesReasoningSummary{},
					EncryptedContent: encryptedContent,
				},
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: item.blocks,
				},
			})
		}
		outputMessages = append(reasoningMessages, outputMessages...)
	}

	return outputMessages
}

// convertBifrostReasoningToBedrockReasoning converts a Bifrost reasoning message to Bedrock reasoning blocks.
//
// Every block this emits MUST carry a non-nil Text. BedrockReasoningContentText.Text
// is `*string json:"text,omitempty"`, so a nil pointer does not serialise as
// `"text":null` -- the key disappears from the request entirely, and Bedrock Converse
// answers:
//
//	N validation errors detected: Value at 'messages.2.member.content.1.member.
//	reasoningContent.reasoningText.text' failed to satisfy constraint: Member must not be null
//
// once per replayed assistant turn. See reasoning_replay_test.go, which pins the
// invariant at both the struct and the serialised-wire level.
//
// requireSigned is converseRequiresSignedReasoning for the target model: when
// set, a reasoningText block with no signature is left out instead of emitted,
// because the model would reject it in every serialisation (#6624).
// converseResponseRenderingKey marks a ConvertBifrostMessagesToBedrockMessages call
// that renders a Bifrost response back to a Converse client. The request direction
// picks a reasoning shape per model family because Bedrock rejects blocks it did not
// sign; the response direction has no such constraint and must not drop reasoning
// the upstream returned (a native xai Grok summary has no encrypted content).
type converseResponseRenderingKey struct{}

func isConverseResponseRendering(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	rendering, _ := ctx.Value(converseResponseRenderingKey{}).(bool)
	return rendering
}

// converseForeignReasoningKey marks a response render whose reasoning a non-Bedrock
// upstream served, so its tokens are bound to their item ids whatever their alphabet.
type converseForeignReasoningKey struct{}

func isConverseForeignReasoning(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	foreign, _ := ctx.Value(converseForeignReasoningKey{}).(bool)
	return foreign
}

// converseReasoningIsForeign reports whether a provider other than Bedrock served the
// response. An unknown provider (a response built outside core routing) reports false
// and leaves encodeRedactedContentForConverse's canonical-base64 check to decide. A
// custom provider cannot be resolved to its base type without a context, so one built
// on Bedrock reports true; its blobs are then wrapped, which still round-trips.
func converseReasoningIsForeign(extra schemas.BifrostResponseExtraFields) bool {
	provider := extra.RoutingInfo.Provider
	if provider == "" {
		provider = extra.Provider //nolint:staticcheck // SA1019: set on frames built outside core routing
	}
	return provider != "" && provider != schemas.Bedrock
}

// converseEmbedReasoningItemIDKey marks a Converse response render whose reasoning
// came from an OpenAI-family upstream (see converseResponseEmbedsReasoningItemID).
type converseEmbedReasoningItemIDKey struct{}

func embedsConverseReasoningItemID(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	embed, _ := ctx.Value(converseEmbedReasoningItemIDKey{}).(bool)
	return embed
}

// converseResponseEmbedsReasoningItemID reports whether the reasoning in this
// response is bound to the upstream's reasoning item id. OpenAI and Azure reject an
// encrypted token replayed under any other id, and a reasoningText block has no
// field for it, so the id rides inside the signature as on the Anthropic route
// (#7730). Other upstreams are left alone: Bedrock verifies its own signatures.
func converseResponseEmbedsReasoningItemID(ctx *schemas.BifrostContext, resp *schemas.BifrostResponsesResponse) bool {
	provider := resp.ExtraFields.RoutingInfo.Provider
	if provider == "" {
		provider = resp.ExtraFields.Provider //nolint:staticcheck // SA1019: fallback when RoutingInfo was not populated
	}
	model := resp.ExtraFields.RoutingInfo.Model
	if model == "" {
		model = resp.Model
	}
	return providerUtils.ShouldEmbedReasoningItemID(ctx, provider, model)
}

// embedReasoningItemIDInConverseSignatures prefixes id onto every reasoningText
// signature. convertSingleBedrockMessageToBifrostMessages strips it on the next
// turn and restores the token as the item's encrypted content under that id.
func embedReasoningItemIDInConverseSignatures(id *string, blocks []BedrockContentBlock) {
	for i := range blocks {
		rc := blocks[i].ReasoningContent
		if rc == nil || rc.ReasoningText == nil || rc.ReasoningText.Signature == nil || *rc.ReasoningText.Signature == "" {
			continue
		}
		rc.ReasoningText.Signature = new(providerUtils.EmbedReasoningItemID(id, *rc.ReasoningText.Signature))
	}
}

// convertBifrostReasoningToConverseResponseReasoning renders reasoning for a client:
// exposed text becomes reasoningText (signed when a signature exists), while an
// encrypted-only block stays redactedContent. foreign (see converseReasoningIsForeign)
// wraps every redactedContent blob with its item id; embedID (see
// converseResponseEmbedsReasoningItemID) also carries the id inside every signature.
func convertBifrostReasoningToConverseResponseReasoning(msg *schemas.ResponsesMessage, foreign, embedID bool) []BedrockContentBlock {
	if msg == nil {
		return nil
	}
	blocks := encodeConverseRedactedBlocks(msg.ID, foreign, renderConverseResponseReasoning(msg))
	if embedID {
		embedReasoningItemIDInConverseSignatures(msg.ID, blocks)
	}
	return blocks
}

// encodeConverseRedactedBlocks makes every redactedContent a valid Converse blob,
// carrying the reasoning item id inside the ones it wraps. A foreign item with an id
// is always wrapped (see converseReasoningIsForeign). Only the client-facing render
// does this: replays to Bedrock carry Bedrock's own blob, which is already one.
func encodeConverseRedactedBlocks(id *string, foreign bool, blocks []BedrockContentBlock) []BedrockContentBlock {
	wrapAlways := foreign && id != nil && *id != ""
	for i := range blocks {
		if rc := blocks[i].ReasoningContent; rc != nil && rc.RedactedContent != nil {
			if wrapAlways {
				rc.RedactedContent = new(wrapRedactedContentForConverse(id, *rc.RedactedContent))
			} else {
				rc.RedactedContent = new(encodeRedactedContentForConverse(id, *rc.RedactedContent))
			}
		}
	}
	return blocks
}

func renderConverseResponseReasoning(msg *schemas.ResponsesMessage) []BedrockContentBlock {
	if msg == nil {
		return nil
	}
	if msg.Content != nil {
		// Converse ingress stores text blocks (with their own signatures) on
		// Content and a separate opaque block on EncryptedContent. Render both.
		// Isolate Content so summary signatures are not mistaken for opaque blocks.
		textBlocks := convertBifrostReasoningToBedrockReasoning(&schemas.ResponsesMessage{Content: msg.Content}, schemas.BedrockReasoningShapeText, false, false)
		if len(textBlocks) > 0 {
			return append(textBlocks, convertBifrostReasoningToBedrockReasoning(msg, schemas.BedrockReasoningShapeRedacted, false, false)...)
		}
	}
	if reasoningMessageHasText(msg) {
		return convertBifrostReasoningToBedrockReasoning(msg, schemas.BedrockReasoningShapeText, false, false)
	}
	return convertBifrostReasoningToBedrockReasoning(msg, schemas.BedrockReasoningShapeRedacted, false, false)
}

func reasoningMessageHasText(msg *schemas.ResponsesMessage) bool {
	if msg == nil {
		return false
	}
	if msg.Content != nil {
		for _, block := range msg.Content.ContentBlocks {
			if block.Type == schemas.ResponsesOutputMessageContentTypeReasoning && block.Text != nil && *block.Text != "" {
				return true
			}
		}
	}
	if msg.ResponsesReasoning != nil {
		for _, summary := range msg.ResponsesReasoning.Summary {
			if summary.Text != "" {
				return true
			}
		}
	}
	return false
}

// dropNonBlobRedactedContent removes upstream-bound redactedContent blocks whose token
// is not a Converse blob (see isConverseBlob). It filters in place only when one is found.
func dropNonBlobRedactedContent(blocks []BedrockContentBlock) []BedrockContentBlock {
	for i, block := range blocks {
		if block.ReasoningContent == nil || block.ReasoningContent.RedactedContent == nil || isConverseBlob(*block.ReasoningContent.RedactedContent) {
			continue
		}
		kept := blocks[:i:i]
		for _, rest := range blocks[i+1:] {
			if rest.ReasoningContent != nil && rest.ReasoningContent.RedactedContent != nil && !isConverseBlob(*rest.ReasoningContent.RedactedContent) {
				continue
			}
			kept = append(kept, rest)
		}
		return kept
	}
	return blocks
}

func convertBifrostReasoningToBedrockReasoning(msg *schemas.ResponsesMessage, shape schemas.BedrockReasoningShape, requireSigned, stripBlockSignatures bool) []BedrockContentBlock {
	if shape == schemas.BedrockReasoningShapeRedacted {
		var encrypted *string
		if msg.ResponsesReasoning != nil && msg.ResponsesReasoning.EncryptedContent != nil && *msg.ResponsesReasoning.EncryptedContent != "" {
			encrypted = msg.ResponsesReasoning.EncryptedContent
		}
		isBlob := encrypted != nil && isConverseBlob(*encrypted)
		var reasoningBlocks []BedrockContentBlock
		if requireSigned {
			// A model that also verifies signatures (Grok) answers with signed reasoningText,
			// on Content or, when streamed, as Summary plus the signature in EncryptedContent.
			// The text path replays it verbatim; a blob on the same item is not a signature.
			textMsg := *msg
			if isBlob {
				textMsg.ResponsesReasoning = nil
			}
			reasoningBlocks = convertBifrostReasoningToBedrockReasoning(&textMsg, schemas.BedrockReasoningShapeText, true, false)
		}
		// Unsigned text carries nothing these models can use. The blob replays as
		// redactedContent; a non-blob token too, unless it was read as a signature above.
		if encrypted != nil && (isBlob || !requireSigned) {
			reasoningBlocks = append(reasoningBlocks, BedrockContentBlock{
				ReasoningContent: &BedrockReasoningContent{RedactedContent: encrypted},
			})
		}
		return reasoningBlocks
	}

	var reasoningBlocks []BedrockContentBlock

	// Track whether the content blocks actually produced reasoning rather than
	// branching on Content being non-nil. A non-nil but empty ContentBlocks -- or
	// one holding only non-reasoning blocks -- must fall through to
	// ResponsesReasoning instead of shadowing it, otherwise the replayed reasoning
	// is silently dropped. Mirrors toBedrockInvokeAnthropicResponse in invoke.go,
	// which already guards this on the invoke path.
	emittedFromContentBlocks := false
	if msg.Content != nil {
		for _, block := range msg.Content.ContentBlocks {
			if block.Type == schemas.ResponsesOutputMessageContentTypeReasoning && block.Text != nil {
				signature := reasoningSignatureForBedrock(block.Signature)
				if stripBlockSignatures {
					signature = nil
				}
				if signature == nil && requireSigned {
					// Unsigned and unverifiable; skipped, and not counted as
					// emitted so the ResponsesReasoning fall-through below still
					// gets its chance to supply a signed summary.
					continue
				}
				reasoningBlocks = append(reasoningBlocks, BedrockContentBlock{
					ReasoningContent: &BedrockReasoningContent{
						ReasoningText: &BedrockReasoningContentText{
							Text:      block.Text,
							Signature: signature,
						},
					},
				})
				emittedFromContentBlocks = true
			}
		}
	}
	if emittedFromContentBlocks || msg.ResponsesReasoning == nil {
		return reasoningBlocks
	}

	// Routed through the helper rather than read directly, so the empty-string
	// guard matches every other signature site (see reasoningSignatureForBedrock).
	signature := reasoningSignatureForBedrock(msg.ResponsesReasoning.EncryptedContent)
	if signature == nil && requireSigned {
		// No signature anywhere on this item; nothing here can be replayed to
		// a model that verifies it (#6624).
		return reasoningBlocks
	}

	if len(msg.ResponsesReasoning.Summary) > 0 {
		for i, reasoningContent := range msg.ResponsesReasoning.Summary {
			if i > 0 && requireSigned {
				// Only the first entry carries the signature; the rest would be
				// unsigned blocks the model rejects.
				break
			}
			text := reasoningContent.Text
			block := BedrockContentBlock{
				ReasoningContent: &BedrockReasoningContent{
					ReasoningText: &BedrockReasoningContentText{Text: &text},
				},
			}
			// The signature goes on the first block only. Bedrock verifies it
			// against that block's text, so repeating one signature across several
			// summary entries would present it as signing text it never signed --
			// and dropping it entirely, as this branch used to, loses the replay
			// token the next turn needs.
			if i == 0 {
				block.ReasoningContent.ReasoningText.Signature = signature
			}
			reasoningBlocks = append(reasoningBlocks, block)
		}
		return reasoningBlocks
	}

	if signature != nil {
		// A signature with no accompanying thinking text. This is what the streaming
		// ingress path emits for a text-less reasoning block (an empty summary plus the
		// signature in encrypted_content), so it is what a client faithfully replaying a
		// streamed turn sends back.
		//
		// An empty Text is the only text available here -- the client never
		// received the prose to replay -- but an ABSENT one is not an option: it
		// is the difference between a request Bedrock evaluates and one it
		// rejects outright before reading a token.
		emptyText := ""
		reasoningBlocks = append(reasoningBlocks, BedrockContentBlock{
			ReasoningContent: &BedrockReasoningContent{
				ReasoningText: &BedrockReasoningContentText{
					Text:      &emptyText,
					Signature: signature,
				},
			},
		})
	}

	return reasoningBlocks
}

// convertBifrostResponsesMessageContentBlocksToBedrockContentBlocks converts Bifrost content to Bedrock content blocks.
// The ctx is propagated to URL fetches inside image blocks.
// citationOnlyBedrockBlock renders an empty text block's annotations as a citationsContent block
// when rendering a Converse response. Requests drop it: replaying a citation with no cited text
// to the model carries nothing.
func citationOnlyBedrockBlock(ctx context.Context, block schemas.ResponsesMessageContentBlock) *BedrockContentBlock {
	if !isConverseResponseRendering(ctx) || block.ResponsesOutputMessageContentText == nil {
		return nil
	}
	var cited *BedrockCitationsContent
	for _, annotation := range block.Annotations {
		if citation := bedrockCitationFromAnnotation(annotation); citation != nil {
			if cited == nil {
				cited = &BedrockCitationsContent{}
			}
			cited.Citations = append(cited.Citations, *citation)
		}
	}
	if cited == nil {
		return nil
	}
	return &BedrockContentBlock{CitationsContent: cited}
}

func convertBifrostResponsesMessageContentBlocksToBedrockContentBlocks(ctx context.Context, model string, content schemas.ResponsesMessageContent, docNamer *bedrockDocNamer) ([]BedrockContentBlock, error) {
	var blocks []BedrockContentBlock

	if content.ContentStr != nil {
		blocks = append(blocks, BedrockContentBlock{
			Text: content.ContentStr,
		})
	} else if content.ContentBlocks != nil {
		for _, block := range content.ContentBlocks {

			bedrockBlock := BedrockContentBlock{}
			switch block.Type {
			case schemas.ResponsesInputMessageContentBlockTypeText, schemas.ResponsesOutputMessageContentTypeText:
				if block.Text == nil || *block.Text == "" {
					// A citation-only item (a streamed block that carried a citation and no
					// text) renders as a content-less citationsContent block in a Converse
					// response; anything else empty is dropped, as before.
					if cited := citationOnlyBedrockBlock(ctx, block); cited != nil {
						blocks = append(blocks, *cited)
					}
					continue
				}
				if block.GuardContent != nil {
					// Selectively-guarded text renders as a guardContent entry, not a text block.
					bedrockBlock.GuardContent = newBedrockGuardContent(*block.Text, block.GuardContent.Qualifiers)
				} else {
					bedrockBlock.Text = block.Text
				}
			case schemas.ResponsesInputMessageContentBlockTypeImage:
				if block.ResponsesInputMessageContentBlockImage != nil && block.ResponsesInputMessageContentBlockImage.ImageURL != nil {
					imageSource, err := convertImageToBedrockSource(ctx, model, *block.ResponsesInputMessageContentBlockImage.ImageURL)
					if err != nil {
						return nil, fmt.Errorf("failed to convert image in responses content block: %w", err)
					}
					if block.GuardContent != nil {
						guard, err := newBedrockGuardImage(imageSource)
						if err != nil {
							return nil, err
						}
						bedrockBlock.GuardContent = guard
					} else {
						bedrockBlock.Image = imageSource
					}
				}
			case schemas.ResponsesOutputMessageContentTypeReasoning:
				// Redacted-shape models carry their blob on the reasoning message, so a
				// content block replays only to one that also verifies signatures (Grok),
				// through the signed-text handling below.
				if !isConverseResponseRendering(ctx) && converseReasoningShape(model) == schemas.BedrockReasoningShapeRedacted &&
					!converseRequiresSignedReasoning(model) {
					continue
				}
				if block.Text != nil {
					signature := reasoningSignatureForBedrock(block.Signature)
					if !isConverseResponseRendering(ctx) {
						requireSigned := converseRequiresSignedReasoning(model)
						if !requireSigned {
							// Only models that verify signatures accept the field.
							signature = nil
						}
						if signature == nil && requireSigned {
							// Unsigned thinking cannot be replayed to a model that
							// verifies signatures (#6624); drop the block, keep the turn.
							continue
						}
					}
					bedrockBlock.ReasoningContent = &BedrockReasoningContent{
						ReasoningText: &BedrockReasoningContentText{
							Text:      block.Text,
							Signature: signature,
						},
					}
				}
			case schemas.ResponsesOutputMessageContentTypeCompaction:
				// Convert compaction to text block for Bedrock (compaction is Anthropic-specific)
				if block.ResponsesOutputMessageContentCompaction != nil {
					bedrockBlock.Text = &block.ResponsesOutputMessageContentCompaction.Summary
				}
			case schemas.ResponsesOutputMessageContentTypeFallback:
				// Anthropic-only server-side fallback boundary marker; Bedrock doesn't
				// support the feature. Unlike compaction it carries no user content
				// (only from/to model names), so skip it entirely.
				continue
			case schemas.ResponsesInputMessageContentBlockTypeFile:
				if file := block.ResponsesInputMessageContentBlockFile; file != nil {
					document, err := materializeBedrockDocument(
						ctx,
						model,
						file.FileData,
						file.FileURL,
						file.Filename,
						file.FileType,
						file.FileContent,
						block.Citations,
						bedrockDocumentSourceRequired,
					)
					if err != nil {
						return nil, fmt.Errorf("failed to convert document in responses content block: %w", err)
					}
					// The Converse API rejects duplicate document names within a
					// request (#7003): disambiguate via the request-scoped namer.
					document.Name = docNamer.name(document.Name)
					bedrockBlock.Document = document
				}
			default:
				// Don't add anything for unknown types
				continue
			}

			// Document-cited text is one citationsContent union member, rather than
			// a text block followed by the web-only citation blocks used by Nova.
			if bedrockBlock.Text != nil && block.ResponsesOutputMessageContentText != nil {
				hasDocumentCitation := false
				for _, annotation := range block.Annotations {
					if annotation.Type == "char_location" || annotation.Type == "page_location" || annotation.Type == "content_block_location" {
						hasDocumentCitation = true
						break
					}
				}
				if hasDocumentCitation {
					cited := &BedrockCitationsContent{Content: []BedrockDocumentContentBlock{{Text: bedrockBlock.Text}}}
					for _, annotation := range block.Annotations {
						if citation := bedrockCitationFromAnnotation(annotation); citation != nil {
							cited.Citations = append(cited.Citations, *citation)
						}
					}
					bedrockBlock.Text = nil
					bedrockBlock.CitationsContent = cited
				}
			}

			// Only append if at least one required field is set
			if bedrockBlock.Text != nil ||
				bedrockBlock.Image != nil ||
				bedrockBlock.Document != nil ||
				bedrockBlock.ToolUse != nil ||
				bedrockBlock.ToolResult != nil ||
				bedrockBlock.ReasoningContent != nil ||
				bedrockBlock.CachePoint != nil ||
				bedrockBlock.JSON != nil ||
				bedrockBlock.GuardContent != nil ||
				bedrockBlock.CitationsContent != nil {
				blocks = append(blocks, bedrockBlock)
			}

			// Legacy Nova web citations remain separate from the preceding text block.
			if bedrockBlock.Text != nil && block.ResponsesOutputMessageContentText != nil {
				for _, annotation := range block.Annotations {
					if annotation.Type != "url_citation" {
						continue
					}
					if citation := bedrockCitationFromAnnotation(annotation); citation != nil {
						blocks = append(blocks, BedrockContentBlock{
							CitationsContent: &BedrockCitationsContent{Citations: []BedrockCitation{*citation}},
						})
					}
				}
			}

			if block.CacheControl != nil {
				blocks = append(blocks, BedrockContentBlock{
					CachePoint: newBedrockCachePoint(block.CacheControl.TTL),
				})
			}
		}
	}

	return blocks, nil
}

// bedrockDocumentToFileBlock converts a Converse document block into the neutral file content
// block. It is shared by top-level documents and documents nested in a tool_result.
func bedrockDocumentToFileBlock(doc *BedrockDocumentSource) schemas.ResponsesMessageContentBlock {
	fileBlock := schemas.ResponsesMessageContentBlock{
		Type:                                  schemas.ResponsesInputMessageContentBlockTypeFile,
		ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{},
	}

	// Set filename from document name
	if doc.Name != "" {
		fileBlock.ResponsesInputMessageContentBlockFile.Filename = &doc.Name
	}

	fileType := "application/pdf"
	// Set file type based on format
	if doc.Format != "" {
		switch doc.Format {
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
			fileType = "application/pdf" // Default to PDF
		}
		fileBlock.ResponsesInputMessageContentBlockFile.FileType = &fileType
	}

	// Convert document source data
	if doc.Source != nil {
		if doc.Source.URL != nil {
			// An Anthropic url source from the invoke ingress; the Converse egress fetches it.
			fileBlock.ResponsesInputMessageContentBlockFile.FileURL = doc.Source.URL
		} else if doc.Source.Text != nil {
			// Encode literal text so a leading "data:" is not parsed as a data URL.
			textMediaType := "text/plain"
			if doc.Format != "" {
				textMediaType = fileType
			}
			// Encoded into one buffer: the text can be large.
			prefix := "data:" + textMediaType + ";base64,"
			buf := make([]byte, len(prefix)+base64.StdEncoding.EncodedLen(len(*doc.Source.Text)))
			copy(buf, prefix)
			base64.StdEncoding.Encode(buf[len(prefix):], []byte(*doc.Source.Text))
			textDataURL := string(buf)
			fileBlock.ResponsesInputMessageContentBlockFile.FileData = &textDataURL
		} else if doc.Source.Bytes != nil {
			// Base64 encoded bytes (PDF)
			fileDataURL := *doc.Source.Bytes
			if !strings.HasPrefix(fileDataURL, "data:") {
				fileDataURL = fmt.Sprintf("data:%s;base64,%s", fileType, fileDataURL)
			}
			fileBlock.ResponsesInputMessageContentBlockFile.FileData = &fileDataURL
		} else if doc.Source.S3Location != nil {
			fileBlock.ResponsesInputMessageContentBlockFile.FileURL = &doc.Source.S3Location.URI
		} else if doc.Source.Content != nil {
			// Custom content: the document given as text blocks.
			fileBlock.ResponsesInputMessageContentBlockFile.FileContent = bedrockDocumentContentJSON(doc.Source.Content)
		}
	}
	if doc.Citations != nil {
		// One allocation for the struct and the flag it points to.
		citations := &struct {
			schemas.Citations
			enabled bool
		}{enabled: doc.Citations.Enabled}
		citations.Enabled = &citations.enabled
		fileBlock.Citations = &citations.Citations
	}
	return fileBlock
}
