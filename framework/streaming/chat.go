package streaming

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/modelcatalog"
)

// deepCopyChatStreamDelta creates a deep copy of ChatStreamResponseChoiceDelta
// to prevent shared data mutation between different chunks
func deepCopyChatStreamDelta(original *schemas.ChatStreamResponseChoiceDelta) *schemas.ChatStreamResponseChoiceDelta {
	if original == nil {
		return nil
	}

	copy := &schemas.ChatStreamResponseChoiceDelta{}

	if original.Role != nil {
		copyRole := *original.Role
		copy.Role = &copyRole
	}

	if original.Content != nil {
		copyContent := *original.Content
		copy.Content = &copyContent
	}

	if original.Refusal != nil {
		copyRefusal := *original.Refusal
		copy.Refusal = &copyRefusal
	}

	if original.Reasoning != nil {
		copyReasoning := *original.Reasoning
		copy.Reasoning = &copyReasoning
	}

	// Deep copy ReasoningDetails slice
	if original.ReasoningDetails != nil {
		copy.ReasoningDetails = make([]schemas.ChatReasoningDetails, len(original.ReasoningDetails))
		for i, rd := range original.ReasoningDetails {
			copyRd := schemas.ChatReasoningDetails{
				Index: rd.Index,
				Type:  rd.Type,
			}
			if rd.ID != nil {
				copyID := *rd.ID
				copyRd.ID = &copyID
			}
			if rd.Text != nil {
				copyText := *rd.Text
				copyRd.Text = &copyText
			}
			if rd.Signature != nil {
				copySig := *rd.Signature
				copyRd.Signature = &copySig
			}
			if rd.Summary != nil {
				copySummary := *rd.Summary
				copyRd.Summary = &copySummary
			}
			if rd.Data != nil {
				copyData := *rd.Data
				copyRd.Data = &copyData
			}
			copy.ReasoningDetails[i] = copyRd
		}
	}

	// Deep copy ToolCalls slice
	if original.ToolCalls != nil {
		copy.ToolCalls = make([]schemas.ChatAssistantMessageToolCall, len(original.ToolCalls))
		for i, tc := range original.ToolCalls {
			copyTc := schemas.ChatAssistantMessageToolCall{
				Index:    tc.Index,
				Function: tc.Function, // struct value, safe to copy directly
			}
			if tc.ID != nil {
				copyID := *tc.ID
				copyTc.ID = &copyID
			}
			if tc.Type != nil {
				copyType := *tc.Type
				copyTc.Type = &copyType
			}
			// Deep copy Function's Name pointer
			if tc.Function.Name != nil {
				copyName := *tc.Function.Name
				copyTc.Function.Name = &copyName
			}
			if tc.Custom != nil {
				copyCustom := *tc.Custom
				if tc.Custom.Name != nil {
					copyName := *tc.Custom.Name
					copyCustom.Name = &copyName
				}
				copyTc.Custom = &copyCustom
			}
			// Deep copy ExtraContent (json.RawMessage is a []byte)
			if len(tc.ExtraContent) > 0 {
				copyTc.ExtraContent = append(json.RawMessage(nil), tc.ExtraContent...)
			}
			copy.ToolCalls[i] = copyTc
		}
	}

	// Deep copy Annotations slice
	if original.Annotations != nil {
		copy.Annotations = make([]schemas.ChatAssistantMessageAnnotation, len(original.Annotations))
		for i, annotation := range original.Annotations {
			copyAnnotation := annotation
			if annotation.URLCitation.URL != nil {
				copyURL := *annotation.URLCitation.URL
				copyAnnotation.URLCitation.URL = &copyURL
			}
			if annotation.URLCitation.Text != nil {
				copyText := *annotation.URLCitation.Text
				copyAnnotation.URLCitation.Text = &copyText
			}
			if annotation.URLCitation.Type != nil {
				copyType := *annotation.URLCitation.Type
				copyAnnotation.URLCitation.Type = &copyType
			}
			copy.Annotations[i] = copyAnnotation
		}
	}

	// Deep copy Audio
	if original.Audio != nil {
		copy.Audio = &schemas.ChatAudioMessageAudio{
			ID:         original.Audio.ID,
			Data:       original.Audio.Data,
			ExpiresAt:  original.Audio.ExpiresAt,
			Transcript: original.Audio.Transcript,
		}
	}

	// Deep copy Images slice
	if original.Images != nil {
		copy.Images = make([]schemas.ChatAssistantMessageImage, len(original.Images))
		for i, image := range original.Images {
			copyImage := image
			if image.ImageURL.FileID != nil {
				copyFileID := *image.ImageURL.FileID
				copyImage.ImageURL.FileID = &copyFileID
			}
			if image.ImageURL.Detail != nil {
				copyDetail := *image.ImageURL.Detail
				copyImage.ImageURL.Detail = &copyDetail
			}
			copy.Images[i] = copyImage
		}
	}

	return copy
}

// buildCompleteMessageFromChatStreamChunks builds a complete message from accumulated chunks.
func (a *Accumulator) buildCompleteMessageFromChatStreamChunks(chunks []*ChatStreamChunk) *schemas.ChatMessage {
	return BuildChatMessageFromChunks(chunks)
}

// recordChoice stores one choice of a stream event on the chunk. The first choice goes on the chunk itself and any
// further ones (an event carrying several choices) go in ExtraChoices, so the event stays a single chunk and its
// event-level fields such as usage and raw response are recorded once.
func (c *ChatStreamChunk) recordChoice(hasChoice bool, index int, delta *schemas.ChatStreamResponseChoiceDelta, finishReason *string, logProbs *schemas.BifrostLogProbs) {
	if !hasChoice {
		c.ChoiceIndex, c.Delta, c.FinishReason, c.LogProbs = index, delta, finishReason, logProbs
		return
	}
	c.ExtraChoices = append(c.ExtraChoices, ChatStreamChunk{
		ChunkIndex:   c.ChunkIndex,
		ChoiceIndex:  index,
		Delta:        delta,
		FinishReason: finishReason,
		LogProbs:     logProbs,
	})
}

// hasMultipleChoices reports whether a stream carries more than choice 0, which only happens when n>1.
func hasMultipleChoices(chunks []*ChatStreamChunk) bool {
	for _, chunk := range chunks {
		if chunk.ChoiceIndex != 0 || len(chunk.ExtraChoices) > 0 {
			return true
		}
	}
	return false
}

// buildChatChoiceOutputs assembles every choice of an n>1 stream on its own, in index order, so the content, tool
// calls, finish reason and logprobs of one choice never mix with another's. An event that carried no choice (a
// usage-only frame) belongs to none, so it never opens a choice of its own.
func buildChatChoiceOutputs(chunks []*ChatStreamChunk) []schemas.StreamChoiceOutput {
	chunksByChoice := make(map[int][]*ChatStreamChunk)
	for _, chunk := range chunks {
		if !chunk.NoChoice {
			chunksByChoice[chunk.ChoiceIndex] = append(chunksByChoice[chunk.ChoiceIndex], chunk)
		}
		for i := range chunk.ExtraChoices {
			extra := &chunk.ExtraChoices[i]
			chunksByChoice[extra.ChoiceIndex] = append(chunksByChoice[extra.ChoiceIndex], extra)
		}
	}
	outputs := make([]schemas.StreamChoiceOutput, 0, len(chunksByChoice))
	for _, index := range slices.Sorted(maps.Keys(chunksByChoice)) {
		choiceChunks := chunksByChoice[index]
		message := BuildChatMessageFromChunks(choiceChunks) // sorts choiceChunks by ChunkIndex
		outputs = append(outputs, schemas.StreamChoiceOutput{
			Index:        index,
			Message:      message,
			FinishReason: latestChatFinishReason(choiceChunks),
			LogProbs:     mergeChatLogProbs(choiceChunks),
		})
	}
	return outputs
}

// choiceZeroOutput returns the output of choice 0 from outputs sorted by index. When the stream has no choice 0 yet
// (a paused snapshot taken before it emitted anything) it returns an empty assistant message with no finish reason
// or logprobs, so the top-level output never borrows another choice's content.
func choiceZeroOutput(outputs []schemas.StreamChoiceOutput) schemas.StreamChoiceOutput {
	for _, output := range outputs {
		if output.Index == 0 {
			return output
		}
	}
	return schemas.StreamChoiceOutput{Message: BuildChatMessageFromChunks(nil)}
}

// mergeChatLogProbs joins the logprobs of the given chunks in order, or returns nil when none carry any.
func mergeChatLogProbs(chunks []*ChatStreamChunk) *schemas.BifrostLogProbs {
	var merged *schemas.BifrostLogProbs
	for _, chunk := range chunks {
		if chunk.LogProbs == nil {
			continue
		}
		if merged == nil {
			merged = &schemas.BifrostLogProbs{}
		}
		merged.Content = append(merged.Content, chunk.LogProbs.Content...)
		merged.Refusal = append(merged.Refusal, chunk.LogProbs.Refusal...)
		if text := chunk.LogProbs.TextCompletionLogProb; text != nil {
			// A text stream sends a choice's logprobs a fragment per chunk, so the fragments are joined like Content.
			if merged.TextCompletionLogProb == nil {
				merged.TextCompletionLogProb = &schemas.TextCompletionLogProb{}
			}
			merged.TextCompletionLogProb.TextOffset = append(merged.TextCompletionLogProb.TextOffset, text.TextOffset...)
			merged.TextCompletionLogProb.TokenLogProbs = append(merged.TextCompletionLogProb.TokenLogProbs, text.TokenLogProbs...)
			merged.TextCompletionLogProb.Tokens = append(merged.TextCompletionLogProb.Tokens, text.Tokens...)
			merged.TextCompletionLogProb.TopLogProbs = append(merged.TextCompletionLogProb.TopLogProbs, text.TopLogProbs...)
		}
	}
	return merged
}

// BuildChatMessageFromChunks assembles the complete assistant message from a stream's chat chunks
// (content, refusal, reasoning, reasoning details, audio, images, annotations and tool calls). It sorts
// chunks in place by ChunkIndex and holds no state, so callers that rebuild a stream outside the
// Accumulator (e.g. from a recorded passthrough body) get the same result the live path produces.
// Uses strings.Builder for O(n) accumulation instead of O(n²) string concatenation.
func BuildChatMessageFromChunks(chunks []*ChatStreamChunk) *schemas.ChatMessage {
	completeMessage := &schemas.ChatMessage{
		Role:    schemas.ChatMessageRoleAssistant,
		Content: &schemas.ChatMessageContent{},
	}
	sort.Slice(chunks, func(i, j int) bool {
		return chunks[i].ChunkIndex < chunks[j].ChunkIndex
	})

	// Builders for O(n) accumulation of large text fields
	var contentBuilder strings.Builder
	var refusalBuilder strings.Builder
	var reasoningBuilder strings.Builder
	var audioDataBuilder strings.Builder
	var audioTranscriptBuilder strings.Builder
	hasContent, hasRefusal, hasReasoning := false, false, false
	var annotations []schemas.ChatAssistantMessageAnnotation
	var images []schemas.ChatAssistantMessageImage

	// Reasoning details builders keyed by detail index
	type rdAccum struct {
		text, summary, data          strings.Builder
		hasText, hasSummary, hasData bool
		typ                          schemas.BifrostReasoningDetailsType
		id, signature                *string
	}
	var rdAccums map[int]*rdAccum

	// Tool call argument builders keyed by delta index
	type tcAccum struct {
		id           *string
		typ          *string
		name         *string
		args         strings.Builder
		custom       *strings.Builder // input of a custom tool call
		extraContent json.RawMessage
	}
	var tcAccums map[uint16]*tcAccum

	for _, chunk := range chunks {
		if chunk == nil || chunk.Delta == nil {
			continue
		}
		// Handle role (usually in first chunk)
		if chunk.Delta.Role != nil {
			completeMessage.Role = schemas.ChatMessageRole(*chunk.Delta.Role)
		}
		// Append content delta
		if chunk.Delta.Content != nil && *chunk.Delta.Content != "" {
			contentBuilder.WriteString(*chunk.Delta.Content)
			hasContent = true
		}
		// Handle refusal delta
		if chunk.Delta.Refusal != nil && *chunk.Delta.Refusal != "" {
			refusalBuilder.WriteString(*chunk.Delta.Refusal)
			hasRefusal = true
		}
		// Handle reasoning delta
		if chunk.Delta.Reasoning != nil && *chunk.Delta.Reasoning != "" {
			reasoningBuilder.WriteString(*chunk.Delta.Reasoning)
			hasReasoning = true
		}
		// Handle reasoning details delta
		for _, rd := range chunk.Delta.ReasoningDetails {
			if rdAccums == nil {
				rdAccums = make(map[int]*rdAccum)
			}
			acc, ok := rdAccums[rd.Index]
			if !ok {
				acc = &rdAccum{typ: rd.Type}
				rdAccums[rd.Index] = acc
			}
			if rd.Text != nil && *rd.Text != "" {
				acc.text.WriteString(*rd.Text)
				acc.hasText = true
			}
			if rd.Summary != nil && *rd.Summary != "" {
				acc.summary.WriteString(*rd.Summary)
				acc.hasSummary = true
			}
			if rd.Data != nil && *rd.Data != "" {
				acc.data.WriteString(*rd.Data)
				acc.hasData = true
			}
			if rd.Signature != nil {
				sigCopy := *rd.Signature
				acc.signature = &sigCopy
			}
			if rd.Type != "" {
				acc.typ = rd.Type
			}
			if rd.ID != nil {
				idCopy := *rd.ID
				acc.id = &idCopy
			}
		}
		// Collect annotations and images (arrive whole per chunk, not incrementally)
		annotations = append(annotations, chunk.Delta.Annotations...)
		images = append(images, chunk.Delta.Images...)
		// Handle audio data
		if chunk.Delta.Audio != nil {
			if completeMessage.ChatAssistantMessage == nil {
				completeMessage.ChatAssistantMessage = &schemas.ChatAssistantMessage{}
			}
			if completeMessage.ChatAssistantMessage.Audio == nil {
				completeMessage.ChatAssistantMessage.Audio = &schemas.ChatAudioMessageAudio{}
			}
			if chunk.Delta.Audio.Data != "" {
				audioDataBuilder.WriteString(chunk.Delta.Audio.Data)
			}
			if chunk.Delta.Audio.Transcript != "" {
				audioTranscriptBuilder.WriteString(chunk.Delta.Audio.Transcript)
			}
			if chunk.Delta.Audio.ID != "" {
				completeMessage.ChatAssistantMessage.Audio.ID = chunk.Delta.Audio.ID
			}
			if chunk.Delta.Audio.ExpiresAt != 0 {
				completeMessage.ChatAssistantMessage.Audio.ExpiresAt = chunk.Delta.Audio.ExpiresAt
			}
		}
		// Accumulate tool calls by index
		for _, deltaToolCall := range chunk.Delta.ToolCalls {
			if tcAccums == nil {
				tcAccums = make(map[uint16]*tcAccum)
			}
			idx := deltaToolCall.Index
			acc, ok := tcAccums[idx]
			if !ok {
				acc = &tcAccum{}
				tcAccums[idx] = acc
			}
			if deltaToolCall.ID != nil {
				v := *deltaToolCall.ID
				acc.id = &v
			}
			if deltaToolCall.Type != nil {
				t := *deltaToolCall.Type
				acc.typ = &t
			}
			if deltaToolCall.Function.Name != nil {
				n := *deltaToolCall.Function.Name
				acc.name = &n
			}
			if args := deltaToolCall.Function.Arguments; args != "" {
				acc.args.WriteString(args)
			}
			if custom := deltaToolCall.Custom; custom != nil {
				if acc.custom == nil {
					acc.custom = &strings.Builder{}
				}
				if custom.Name != nil {
					n := *custom.Name
					acc.name = &n
				}
				acc.custom.WriteString(custom.Input)
			}
			if len(deltaToolCall.ExtraContent) > 0 {
				acc.extraContent = make(json.RawMessage, len(deltaToolCall.ExtraContent))
				copy(acc.extraContent, deltaToolCall.ExtraContent)
			}
		}
	}

	// Finalize content
	if hasContent {
		str := contentBuilder.String()
		completeMessage.Content.ContentStr = &str
	}

	// Finalize refusal
	if hasRefusal {
		if completeMessage.ChatAssistantMessage == nil {
			completeMessage.ChatAssistantMessage = &schemas.ChatAssistantMessage{}
		}
		str := refusalBuilder.String()
		completeMessage.ChatAssistantMessage.Refusal = &str
	}

	// Finalize reasoning
	if hasReasoning {
		if completeMessage.ChatAssistantMessage == nil {
			completeMessage.ChatAssistantMessage = &schemas.ChatAssistantMessage{}
		}
		str := reasoningBuilder.String()
		completeMessage.ChatAssistantMessage.Reasoning = &str
	}

	// Finalize reasoning details
	if len(rdAccums) > 0 {
		if completeMessage.ChatAssistantMessage == nil {
			completeMessage.ChatAssistantMessage = &schemas.ChatAssistantMessage{}
		}
		// Sort by index for deterministic output
		indices := make([]int, 0, len(rdAccums))
		for idx := range rdAccums {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for _, idx := range indices {
			acc := rdAccums[idx]
			rd := schemas.ChatReasoningDetails{
				Index:     idx,
				Type:      acc.typ,
				ID:        acc.id,
				Signature: acc.signature,
			}
			if acc.hasText {
				str := acc.text.String()
				rd.Text = &str
			}
			if acc.hasSummary {
				str := acc.summary.String()
				rd.Summary = &str
			}
			if acc.hasData {
				str := acc.data.String()
				rd.Data = &str
			}
			completeMessage.ChatAssistantMessage.ReasoningDetails = append(
				completeMessage.ChatAssistantMessage.ReasoningDetails, rd)
		}
	}

	// Finalize annotations
	if len(annotations) > 0 {
		if completeMessage.ChatAssistantMessage == nil {
			completeMessage.ChatAssistantMessage = &schemas.ChatAssistantMessage{}
		}
		completeMessage.ChatAssistantMessage.Annotations = annotations
	}

	// Finalize images
	if len(images) > 0 {
		if completeMessage.ChatAssistantMessage == nil {
			completeMessage.ChatAssistantMessage = &schemas.ChatAssistantMessage{}
		}
		completeMessage.ChatAssistantMessage.Images = images
	}

	// Finalize audio
	if completeMessage.ChatAssistantMessage != nil && completeMessage.ChatAssistantMessage.Audio != nil {
		completeMessage.ChatAssistantMessage.Audio.Data = audioDataBuilder.String()
		completeMessage.ChatAssistantMessage.Audio.Transcript = audioTranscriptBuilder.String()
	}

	// Finalize tool calls — sort by original index for deterministic output
	if len(tcAccums) > 0 {
		if completeMessage.ChatAssistantMessage == nil {
			completeMessage.ChatAssistantMessage = &schemas.ChatAssistantMessage{}
		}
		tcIndices := make([]int, 0, len(tcAccums))
		for idx := range tcAccums {
			tcIndices = append(tcIndices, int(idx))
		}
		sort.Ints(tcIndices)
		toolCalls := make([]schemas.ChatAssistantMessageToolCall, 0, len(tcIndices))
		for _, idx := range tcIndices {
			acc := tcAccums[uint16(idx)]
			tc := schemas.ChatAssistantMessageToolCall{
				Index: uint16(idx),
				ID:    acc.id,
				Type:  acc.typ,
				Function: schemas.ChatAssistantMessageToolCallFunction{
					Name:      acc.name,
					Arguments: acc.args.String(),
				},
			}
			if acc.custom != nil {
				tc.Function = schemas.ChatAssistantMessageToolCallFunction{}
				tc.Custom = &schemas.ChatAssistantMessageToolCallCustom{Name: acc.name, Input: acc.custom.String()}
			}
			if len(acc.extraContent) > 0 {
				tc.ExtraContent = acc.extraContent
			}
			toolCalls = append(toolCalls, tc)
		}
		completeMessage.ChatAssistantMessage.ToolCalls = toolCalls
	}

	return completeMessage
}

// processAccumulatedChunks processes all accumulated chunks in order
func (a *Accumulator) processAccumulatedChatStreamingChunks(requestID string, respErr *schemas.BifrostError, isFinalChunk bool) (*AccumulatedData, error) {
	accumulator := a.getOrCreateStreamAccumulator(requestID)
	// Lock the accumulator
	accumulator.mu.Lock()
	defer accumulator.mu.Unlock()
	// Note: Cleanup is handled by CleanupStreamAccumulator when refcount reaches 0
	// This is called from completeDeferredSpan after streaming ends

	// Calculate Time to First Token (TTFT) in milliseconds
	var ttft int64
	if !accumulator.StartTimestamp.IsZero() && !accumulator.FirstChunkTimestamp.IsZero() {
		ttft = accumulator.FirstChunkTimestamp.Sub(accumulator.StartTimestamp).Nanoseconds() / 1e6
	}

	// Initialize accumulated data
	data := &AccumulatedData{
		RequestID:        requestID,
		Status:           "success",
		Stream:           true,
		StartTimestamp:   accumulator.StartTimestamp,
		EndTimestamp:     accumulator.FinalTimestamp,
		Latency:          0,
		TimeToFirstToken: ttft,
		OutputMessage:    nil,
		ToolCalls:        nil,
		ErrorDetails:     nil,
		TokenUsage:       nil,
		CacheDebug:       nil,
		Cost:             nil,
	}
	// Build complete message from accumulated chunks. With n>1 every choice is built on its own and the
	// top-level output describes choice 0 (empty while choice 0 has not emitted), the same way a non-streamed
	// response is logged.
	var completeMessage *schemas.ChatMessage
	var choiceZero schemas.StreamChoiceOutput
	if hasMultipleChoices(accumulator.ChatStreamChunks) {
		data.OutputChoices = buildChatChoiceOutputs(accumulator.ChatStreamChunks)
		choiceZero = choiceZeroOutput(data.OutputChoices)
		completeMessage = choiceZero.Message
	} else {
		completeMessage = a.buildCompleteMessageFromChatStreamChunks(accumulator.ChatStreamChunks)
	}
	if !isFinalChunk {
		data.OutputMessage = completeMessage
		return data, nil
	}
	// Update database with complete message
	data.Status = "success"
	if respErr != nil {
		data.Status = "error"
	}
	if accumulator.StartTimestamp.IsZero() || accumulator.FinalTimestamp.IsZero() {
		data.Latency = 0
	} else {
		data.Latency = accumulator.FinalTimestamp.Sub(accumulator.StartTimestamp).Nanoseconds() / 1e6
	}
	data.EndTimestamp = accumulator.FinalTimestamp
	data.OutputMessage = completeMessage
	if data.OutputMessage.ChatAssistantMessage != nil && data.OutputMessage.ChatAssistantMessage.ToolCalls != nil {
		data.ToolCalls = data.OutputMessage.ChatAssistantMessage.ToolCalls
	}
	data.ErrorDetails = respErr
	// Update metadata from the chunk with highest index (contains TokenUsage, Cost, FinishReason)
	if lastChunk := accumulator.getLastChatChunkLocked(); lastChunk != nil {
		if lastChunk.TokenUsage != nil {
			data.TokenUsage = lastChunk.TokenUsage
		}
		if lastChunk.SemanticCacheDebug != nil {
			data.CacheDebug = lastChunk.SemanticCacheDebug
		}
		if lastChunk.GuardrailDebug != nil {
			data.GuardrailDebug = lastChunk.GuardrailDebug
		}
		if lastChunk.Cost != nil {
			data.Cost = lastChunk.Cost
		}
		data.FinishReason = lastChunk.FinishReason
	}
	// service_tier can arrive before a trailing usage-only or synthetic terminal
	// chunk, so retain the newest non-nil value rather than reading only the
	// highest-index chunk.
	tierChunkIndex := -1
	stopChunkIndex := -1
	for _, streamChunk := range accumulator.ChatStreamChunks {
		if streamChunk.ServiceTier != nil && streamChunk.ChunkIndex > tierChunkIndex {
			data.ServiceTier = streamChunk.ServiceTier
			tierChunkIndex = streamChunk.ChunkIndex
		}
		// Stop metadata rides the terminal chunk, which a usage-only tail can follow.
		if (streamChunk.StopSequence != nil || streamChunk.StopDetails != nil) && streamChunk.ChunkIndex > stopChunkIndex {
			data.StopSequence, data.StopDetails = streamChunk.StopSequence, streamChunk.StopDetails
			stopChunkIndex = streamChunk.ChunkIndex
		}
	}
	// The highest-index chunk can carry a nil finish_reason (a usage-only chunk,
	// or the synthetic terminal chunk the OpenAI-compatible handler appends after
	// forwarding finish_reason on a content chunk). Fall back to the newest chunk
	// that actually carries one so the accumulated response used for logging and
	// plugins keeps it.
	if data.FinishReason == nil {
		data.FinishReason = accumulator.getChatFinishReasonLocked()
	}
	if len(data.OutputChoices) > 0 {
		// The highest-index chunk may belong to any choice, so take choice 0's own values.
		data.FinishReason = choiceZero.FinishReason
		data.LogProbs = choiceZero.LogProbs
	} else {
		data.LogProbs = mergeChatLogProbs(accumulator.ChatStreamChunks)
	}
	// Accumulate raw response using strings.Builder to avoid O(n^2) string concatenation
	if len(accumulator.ChatStreamChunks) > 0 {
		// Sort chunks by chunk index
		sort.Slice(accumulator.ChatStreamChunks, func(i, j int) bool {
			return accumulator.ChatStreamChunks[i].ChunkIndex < accumulator.ChatStreamChunks[j].ChunkIndex
		})
		var rawBuilder strings.Builder
		for _, chunk := range accumulator.ChatStreamChunks {
			if chunk.RawResponse != nil {
				if rawBuilder.Len() > 0 {
					rawBuilder.WriteString("\n\n")
				}
				rawBuilder.WriteString(*chunk.RawResponse)
				// Every frame comes from one provider stream, so the first declared format describes them all.
				if data.RawResponseFormat == "" {
					data.RawResponseFormat = chunk.RawResponseFormat
				}
			}
		}
		if rawBuilder.Len() > 0 {
			s := rawBuilder.String()
			data.RawResponse = &s
		}
	}
	return data, nil
}

// processChatStreamingResponse processes a chat streaming response
func (a *Accumulator) processChatStreamingResponse(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*ProcessedStreamResponse, error) {
	a.logger.Debug("[streaming] processing chat streaming response")
	// Extract accumulator ID from context
	requestID, ok := getAccumulatorID(ctx)
	if !ok || requestID == "" {
		// Log error but don't fail the request
		return nil, fmt.Errorf("accumulator-id not found in context or is empty")
	}
	requestType, provider, model, resolvedModel := bifrost.GetResponseFields(result, bifrostErr)

	streamType := StreamTypeChat
	if requestType == schemas.TextCompletionStreamRequest {
		streamType = StreamTypeText
	}

	isFinalChunk := bifrost.IsFinalChunk(ctx)
	chunk := a.getChatStreamChunk()
	chunk.Timestamp = time.Now()
	chunk.ErrorDetails = bifrostErr
	if bifrostErr != nil {
		chunk.FinishReason = bifrost.Ptr("error")
	} else if result != nil && result.TextCompletionResponse != nil {
		chunk.ChunkIndex = result.TextCompletionResponse.ExtraFields.ChunkIndex
		// Handle text completion response directly
		hasChoice := false
		for _, choice := range result.TextCompletionResponse.Choices {
			if choice.TextCompletionResponseChoice == nil {
				continue
			}
			delta := &schemas.ChatStreamResponseChoiceDelta{Content: choice.TextCompletionResponseChoice.Text}
			chunk.recordChoice(hasChoice, choice.Index, delta, choice.FinishReason, choice.LogProbs)
			hasChoice = true
		}
		chunk.NoChoice = !hasChoice
		// Extract token usage
		if result.TextCompletionResponse.Usage != nil && result.TextCompletionResponse.Usage.TotalTokens > 0 {
			chunk.TokenUsage = result.TextCompletionResponse.Usage
		}
		if result.TextCompletionResponse.ExtraFields.RawResponse != nil {
			chunk.RawResponse = bifrost.Ptr(fmt.Sprintf("%v", result.TextCompletionResponse.ExtraFields.RawResponse))
			chunk.RawResponseFormat = result.TextCompletionResponse.ExtraFields.RawResponseFormat
		}
		if isFinalChunk {
			if a.pricingManager != nil {
				cost := a.pricingManager.CalculateCost(result, modelcatalog.PricingLookupScopesFromContext(ctx, string(result.GetExtraFields().Provider)))
				chunk.Cost = bifrost.Ptr(cost)
			}
			chunk.SemanticCacheDebug = result.GetExtraFields().CacheDebug
			chunk.GuardrailDebug = result.GetExtraFields().GuardrailDebug
		}
	} else if result != nil && result.ChatResponse != nil {
		chunk.ChunkIndex = result.ChatResponse.ExtraFields.ChunkIndex
		// Extract delta and other information
		hasChoice := false
		for _, choice := range result.ChatResponse.Choices {
			if choice.ChatStreamResponseChoice == nil {
				continue
			}
			if choice.Index == 0 {
				chunk.StopSequence, chunk.StopDetails = choice.StopSequence, choice.StopDetails
			}
			// Deep copy delta to prevent shared data mutation between chunks
			delta := deepCopyChatStreamDelta(choice.ChatStreamResponseChoice.Delta)
			chunk.recordChoice(hasChoice, choice.Index, delta, choice.FinishReason, choice.LogProbs)
			hasChoice = true
		}
		chunk.NoChoice = !hasChoice
		// Extract token usage
		if result.ChatResponse.Usage != nil && result.ChatResponse.Usage.TotalTokens > 0 {
			chunk.TokenUsage = result.ChatResponse.Usage
		}
		if result.ChatResponse.ServiceTier != nil {
			chunk.ServiceTier = new(schemas.BifrostServiceTier(*result.ChatResponse.ServiceTier))
		}
		if result.ChatResponse.ExtraFields.RawResponse != nil {
			chunk.RawResponse = bifrost.Ptr(fmt.Sprintf("%v", result.ChatResponse.ExtraFields.RawResponse))
			chunk.RawResponseFormat = result.ChatResponse.ExtraFields.RawResponseFormat
		}
		if isFinalChunk {
			if a.pricingManager != nil {
				cost := a.pricingManager.CalculateCost(result, modelcatalog.PricingLookupScopesFromContext(ctx, string(result.GetExtraFields().Provider)))
				chunk.Cost = bifrost.Ptr(cost)
			}
			chunk.SemanticCacheDebug = result.GetExtraFields().CacheDebug
			chunk.GuardrailDebug = result.GetExtraFields().GuardrailDebug
		}
	}
	if addErr := a.addChatStreamChunk(requestID, streamType, chunk, isFinalChunk); addErr != nil {
		return nil, fmt.Errorf("failed to add stream chunk for request %s: %w", requestID, addErr)
	}
	// If this is the final chunk, process accumulated chunks
	// Always return data on final chunk - multiple plugins may need the result
	if isFinalChunk {
		// Get the accumulator and mark as complete (idempotent)
		accumulator := a.getOrCreateStreamAccumulator(requestID)
		accumulator.mu.Lock()
		if !accumulator.IsComplete {
			accumulator.IsComplete = true
		}
		accumulator.mu.Unlock()

		// Always process and return data on final chunk
		// Multiple plugins can call this - the processing is idempotent
		data, processErr := a.processAccumulatedChatStreamingChunks(requestID, bifrostErr, isFinalChunk)
		if processErr != nil {
			a.logger.Error("failed to process accumulated chunks for request %s: %v", requestID, processErr)
			return nil, processErr
		}
		var rawRequest interface{}
		if result != nil {
			if result.ChatResponse != nil && result.ChatResponse.ExtraFields.RawRequest != nil {
				rawRequest = result.ChatResponse.ExtraFields.RawRequest
			} else if result.TextCompletionResponse != nil && result.TextCompletionResponse.ExtraFields.RawRequest != nil {
				rawRequest = result.TextCompletionResponse.ExtraFields.RawRequest
			}
		}
		return &ProcessedStreamResponse{
			RequestID:      requestID,
			StreamType:     streamType,
			Provider:       provider,
			RequestedModel: model,
			ResolvedModel:  resolvedModel,
			RoutingInfo:    bifrost.GetResponseRoutingInfo(result, bifrostErr),
			Data:           data,
			RawRequest:     &rawRequest,
		}, nil
	}
	// Non-final chunk: skip expensive rebuild since no consumer uses intermediate data.
	// Both logging and maxim plugins return early when !isFinalChunk.
	return &ProcessedStreamResponse{
		RequestID:      requestID,
		StreamType:     streamType,
		Provider:       provider,
		RequestedModel: model,
		ResolvedModel:  resolvedModel,
		RoutingInfo:    bifrost.GetResponseRoutingInfo(result, bifrostErr),
		Data:           nil,
	}, nil
}
