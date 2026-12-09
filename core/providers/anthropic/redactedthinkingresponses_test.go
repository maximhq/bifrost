package anthropic

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// driveResponsesStream replays a sequence of Anthropic SSE events through
// ToBifrostResponsesStream against a fresh stream state and returns every
// Bifrost stream response emitted, in order.
func driveResponsesStream(t *testing.T, events []*AnthropicStreamEvent) []*schemas.BifrostResponsesStreamResponse {
	t.Helper()

	state := AcquireAnthropicResponsesStreamState()
	defer ReleaseAnthropicResponsesStreamState(state)

	var out []*schemas.BifrostResponsesStreamResponse
	seq := 0
	for _, event := range events {
		responses, err, _ := event.ToBifrostResponsesStream(context.Background(), seq, state)
		if err != nil {
			t.Fatalf("unexpected error converting %s: %v", event.Type, err)
		}
		out = append(out, responses...)
		seq += len(responses)
	}
	return out
}

// redactedThinkingLifecycle returns the real Anthropic SSE shape of a response
// whose only content block is a redacted_thinking block: the block arrives
// complete in content_block_start (no deltas follow).
func redactedThinkingLifecycle(data string) []*AnthropicStreamEvent {
	stopReason := AnthropicStopReasonEndTurn
	return []*AnthropicStreamEvent{
		{
			Type: AnthropicStreamEventTypeMessageStart,
			Message: &AnthropicMessageResponse{
				ID:    "msg_redacted_stream",
				Model: "claude-sonnet-4-5-20250929",
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockStart,
			Index: schemas.Ptr(0),
			ContentBlock: &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeRedactedThinking,
				Data: schemas.Ptr(data),
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockStop,
			Index: schemas.Ptr(0),
		},
		{
			Type:  AnthropicStreamEventTypeMessageDelta,
			Delta: &AnthropicStreamDelta{StopReason: &stopReason},
		},
		{
			Type: AnthropicStreamEventTypeMessageStop,
		},
	}
}

func findReasoningItemsWithEncryptedContent(responses []*schemas.BifrostResponsesStreamResponse, respType schemas.ResponsesStreamResponseType) []*schemas.ResponsesMessage {
	var items []*schemas.ResponsesMessage
	for _, r := range responses {
		if r.Type != respType || r.Item == nil {
			continue
		}
		if r.Item.Type == nil || *r.Item.Type != schemas.ResponsesMessageTypeReasoning {
			continue
		}
		if r.Item.ResponsesReasoning == nil || r.Item.ResponsesReasoning.EncryptedContent == nil {
			continue
		}
		items = append(items, r.Item)
	}
	return items
}

// TestToBifrostResponsesStream_RedactedThinkingLifecycle replays the streaming
// shape Anthropic uses for redacted thinking and asserts the encrypted payload
// survives into output_item.added, output_item.done, and response.completed.
// Without the redacted_thinking case in the content_block_start handler, the
// block contributes nothing to the converted stream.
func TestToBifrostResponsesStream_RedactedThinkingLifecycle(t *testing.T) {
	t.Parallel()

	const data = "EmwKAhgBEgy3vaFTgeKrzXhpwEr_TEST_PAYLOAD"
	responses := driveResponsesStream(t, redactedThinkingLifecycle(data))
	// encrypted_content carries Claude's data labelled as redacted thinking.
	encrypted := providerUtils.LabelClaudeReasoningToken(providerUtils.ReasoningTokenKindRedacted, data)

	// output_item.added carries the reasoning item with the encrypted payload
	added := findReasoningItemsWithEncryptedContent(responses, schemas.ResponsesStreamResponseTypeOutputItemAdded)
	if len(added) != 1 {
		t.Fatalf("want 1 output_item.added reasoning item with encrypted content, got %d", len(added))
	}
	if got := *added[0].ResponsesReasoning.EncryptedContent; got != encrypted {
		t.Errorf("output_item.added encrypted content = %q, want %q", got, encrypted)
	}
	if added[0].ID == nil || *added[0].ID == "" {
		t.Error("output_item.added reasoning item should carry a stable ID")
	}

	// content_block_stop emits the matching output_item.done
	done := findReasoningItemsWithEncryptedContent(responses, schemas.ResponsesStreamResponseTypeOutputItemDone)
	if len(done) != 1 {
		t.Fatalf("want 1 output_item.done reasoning item with encrypted content, got %d", len(done))
	}
	if got := *done[0].ResponsesReasoning.EncryptedContent; got != encrypted {
		t.Errorf("output_item.done encrypted content = %q, want %q", got, encrypted)
	}

	// response.completed carries the item in its Output array
	var completed *schemas.BifrostResponsesResponse
	for _, r := range responses {
		if r.Type == schemas.ResponsesStreamResponseTypeCompleted && r.Response != nil {
			completed = r.Response
		}
	}
	if completed == nil {
		t.Fatal("expected a response.completed event")
	}
	foundInOutput := false
	for _, item := range completed.Output {
		if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeReasoning &&
			item.ResponsesReasoning != nil &&
			item.ResponsesReasoning.EncryptedContent != nil &&
			*item.ResponsesReasoning.EncryptedContent == encrypted {
			foundInOutput = true
		}
	}
	if !foundInOutput {
		t.Errorf("response.completed output should contain the redacted reasoning item, got %d items", len(completed.Output))
	}
}

// TestToBifrostResponsesStream_RedactedThinkingWithoutDataSkipped mirrors the
// chat-surface guard: a redacted_thinking block with no data contributes
// nothing at all. That includes its content_block_stop, which otherwise falls
// into the generic done path and synthesizes an orphan output_item.done with
// an empty message shell.
func TestToBifrostResponsesStream_RedactedThinkingWithoutDataSkipped(t *testing.T) {
	t.Parallel()

	for name, data := range map[string]*string{
		"nil data":   nil,
		"empty data": schemas.Ptr(""),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			state := AcquireAnthropicResponsesStreamState()
			defer ReleaseAnthropicResponsesStreamState(state)

			start := &AnthropicStreamEvent{
				Type:  AnthropicStreamEventTypeContentBlockStart,
				Index: schemas.Ptr(0),
				ContentBlock: &AnthropicContentBlock{
					Type: AnthropicContentBlockTypeRedactedThinking,
					Data: data,
				},
			}
			responses, err, isLast := start.ToBifrostResponsesStream(context.Background(), 0, state)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if isLast {
				t.Error("should not be last chunk")
			}
			if len(responses) != 0 {
				t.Errorf("expected 0 responses for a redacted_thinking start without data, got %d", len(responses))
			}
			if len(state.OutputItems) != 0 {
				t.Errorf("expected no stored output items, got %d", len(state.OutputItems))
			}

			stop := &AnthropicStreamEvent{
				Type:  AnthropicStreamEventTypeContentBlockStop,
				Index: schemas.Ptr(0),
			}
			responses, err, _ = stop.ToBifrostResponsesStream(context.Background(), 0, state)
			if err != nil {
				t.Fatalf("unexpected error on stop: %v", err)
			}
			if len(responses) != 0 {
				t.Errorf("expected the data-less block's stop to emit nothing, got %d responses (orphan output_item.done)", len(responses))
			}
			if len(state.ContentIndexToBlockType) != 0 {
				t.Errorf("expected block-type tracking to be cleaned up on stop, got %d entries", len(state.ContentIndexToBlockType))
			}
			if state.CurrentOutputIndex != 0 {
				t.Errorf("expected no output index to be reserved for a data-less block, got CurrentOutputIndex=%d", state.CurrentOutputIndex)
			}

			// A following block must keep its position: the skipped block did not
			// shift output indices.
			textStart := &AnthropicStreamEvent{
				Type:  AnthropicStreamEventTypeContentBlockStart,
				Index: schemas.Ptr(1),
				ContentBlock: &AnthropicContentBlock{
					Type: AnthropicContentBlockTypeText,
					Text: schemas.Ptr(""),
				},
			}
			responses, err, _ = textStart.ToBifrostResponsesStream(context.Background(), 0, state)
			if err != nil {
				t.Fatalf("unexpected error on following text start: %v", err)
			}
			if len(responses) == 0 || responses[0].OutputIndex == nil || *responses[0].OutputIndex != 0 {
				t.Errorf("expected the following text block to take output index 0, got %+v", responses)
			}
		})
	}
}

// TestToBifrostResponsesStream_MixedRedactedAndVisibleThinking streams a
// redacted block, a visible thinking block, and a text block in one response
// and asserts each keeps its own output item: the redacted payload lands on
// its own reasoning item and does not bleed into the visible reasoning or the
// text message.
func TestToBifrostResponsesStream_MixedRedactedAndVisibleThinking(t *testing.T) {
	t.Parallel()

	const encrypted = "ENC_MIXED_PAYLOAD"
	stopReason := AnthropicStopReasonEndTurn
	events := []*AnthropicStreamEvent{
		{
			Type: AnthropicStreamEventTypeMessageStart,
			Message: &AnthropicMessageResponse{
				ID:    "msg_mixed_stream",
				Model: "claude-sonnet-4-5-20250929",
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockStart,
			Index: schemas.Ptr(0),
			ContentBlock: &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeRedactedThinking,
				Data: schemas.Ptr(encrypted),
			},
		},
		{Type: AnthropicStreamEventTypeContentBlockStop, Index: schemas.Ptr(0)},
		{
			Type:  AnthropicStreamEventTypeContentBlockStart,
			Index: schemas.Ptr(1),
			ContentBlock: &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeThinking,
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: schemas.Ptr(1),
			Delta: &AnthropicStreamDelta{
				Type:     AnthropicStreamDeltaTypeThinking,
				Thinking: schemas.Ptr("visible reasoning"),
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: schemas.Ptr(1),
			Delta: &AnthropicStreamDelta{
				Type:      AnthropicStreamDeltaTypeSignature,
				Signature: schemas.Ptr("sig-1"),
			},
		},
		{Type: AnthropicStreamEventTypeContentBlockStop, Index: schemas.Ptr(1)},
		{
			Type:  AnthropicStreamEventTypeContentBlockStart,
			Index: schemas.Ptr(2),
			ContentBlock: &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeText,
				Text: schemas.Ptr(""),
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: schemas.Ptr(2),
			Delta: &AnthropicStreamDelta{
				Type: AnthropicStreamDeltaTypeText,
				Text: schemas.Ptr("final answer"),
			},
		},
		{Type: AnthropicStreamEventTypeContentBlockStop, Index: schemas.Ptr(2)},
		{
			Type:  AnthropicStreamEventTypeMessageDelta,
			Delta: &AnthropicStreamDelta{StopReason: &stopReason},
		},
		{Type: AnthropicStreamEventTypeMessageStop},
	}

	responses := driveResponsesStream(t, events)

	// Exactly one added reasoning item carries the encrypted payload, on its own output index.
	encryptedAdded := findReasoningItemsWithEncryptedContent(responses, schemas.ResponsesStreamResponseTypeOutputItemAdded)
	if len(encryptedAdded) != 1 {
		t.Fatalf("want exactly 1 added reasoning item with encrypted content, got %d", len(encryptedAdded))
	}
	if got, want := *encryptedAdded[0].ResponsesReasoning.EncryptedContent, providerUtils.LabelClaudeReasoningToken(providerUtils.ReasoningTokenKindRedacted, encrypted); got != want {
		t.Errorf("encrypted content = %q, want %q", got, want)
	}

	// The visible thinking block still produces its own reasoning item, without the payload.
	var visibleReasoningAdded int
	var addedOutputIndices []int
	for _, r := range responses {
		if r.Type != schemas.ResponsesStreamResponseTypeOutputItemAdded || r.Item == nil {
			continue
		}
		if r.OutputIndex != nil {
			addedOutputIndices = append(addedOutputIndices, *r.OutputIndex)
		}
		if r.Item.Type != nil && *r.Item.Type == schemas.ResponsesMessageTypeReasoning &&
			(r.Item.ResponsesReasoning == nil || r.Item.ResponsesReasoning.EncryptedContent == nil) {
			visibleReasoningAdded++
		}
	}
	if visibleReasoningAdded != 1 {
		t.Errorf("want exactly 1 added reasoning item without encrypted content (the visible one), got %d", visibleReasoningAdded)
	}

	// Every added item keeps a distinct output index.
	seen := map[int]bool{}
	for _, idx := range addedOutputIndices {
		if seen[idx] {
			t.Errorf("output index %d used by more than one output_item.added", idx)
		}
		seen[idx] = true
	}

	// The text delta still flows through untouched.
	textSeen := false
	for _, r := range responses {
		if r.Type == schemas.ResponsesStreamResponseTypeOutputTextDelta && r.Delta != nil && *r.Delta == "final answer" {
			textSeen = true
		}
	}
	if !textSeen {
		t.Error("expected the text block's output_text.delta to be emitted")
	}
}

// TestToAnthropicResponsesStreamResponse_RedactedThinkingEgress feeds the
// output_item.added event produced by the inbound converter back through the
// Bifrost→Anthropic stream converter and asserts the passthrough client gets a
// redacted_thinking content_block_start with the payload, closing the loop for
// the Anthropic integration route.
func TestToAnthropicResponsesStreamResponse_RedactedThinkingEgress(t *testing.T) {
	t.Parallel()

	const encrypted = "ENC_EGRESS_PAYLOAD"
	responses := driveResponsesStream(t, redactedThinkingLifecycle(encrypted))

	var addedEvent *schemas.BifrostResponsesStreamResponse
	for _, r := range responses {
		if r.Type == schemas.ResponsesStreamResponseTypeOutputItemAdded {
			addedEvent = r
			break
		}
	}
	if addedEvent == nil {
		t.Fatal("expected an output_item.added event to feed the egress converter")
	}

	ctx := schemas.NewBifrostContext(nil, time.Time{})
	frames := ToAnthropicResponsesStreamResponse(ctx, addedEvent)

	found := false
	for _, frame := range frames {
		if frame == nil || frame.ContentBlock == nil {
			continue
		}
		if frame.Type == AnthropicStreamEventTypeContentBlockStart &&
			frame.ContentBlock.Type == AnthropicContentBlockTypeRedactedThinking &&
			frame.ContentBlock.Data != nil && *frame.ContentBlock.Data == encrypted {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a content_block_start frame with a redacted_thinking block carrying the payload on the anthropic egress, got %d frames", len(frames))
	}
}

// assertRedactedThinkingPrecedesToolUse asserts the outgoing Anthropic request
// contains an assistant message whose first content block is the replayed
// redacted_thinking block, followed by the tool_use block, which is the shape
// Anthropic requires on multi-turn tool use with thinking.
func assertRedactedThinkingPrecedesToolUse(t *testing.T, req *AnthropicMessageRequest, encrypted string) {
	t.Helper()

	for _, msg := range req.Messages {
		if msg.Role != AnthropicMessageRoleAssistant {
			continue
		}
		toolUseIdx := -1
		redactedIdx := -1
		for i, block := range msg.Content.ContentBlocks {
			switch block.Type {
			case AnthropicContentBlockTypeToolUse:
				toolUseIdx = i
			case AnthropicContentBlockTypeRedactedThinking:
				if block.Data != nil && *block.Data == encrypted {
					redactedIdx = i
				}
			}
		}
		if toolUseIdx == -1 {
			continue
		}
		if redactedIdx == -1 {
			t.Fatalf("assistant message with tool_use has no redacted_thinking block carrying the payload: %+v", msg.Content.ContentBlocks)
		}
		if redactedIdx > toolUseIdx {
			t.Fatalf("redacted_thinking (idx %d) must precede tool_use (idx %d)", redactedIdx, toolUseIdx)
		}
		return
	}
	t.Fatalf("no assistant message with a tool_use block in the outgoing request (%d messages)", len(req.Messages))
}

func functionCallItem() schemas.ResponsesMessage {
	return schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID:    schemas.Ptr("toolu_replay_01"),
			Name:      schemas.Ptr("get_weather"),
			Arguments: schemas.Ptr(`{"city":"Paris"}`),
		},
	}
}

// TestToAnthropicResponsesRequest_ReplaysStreamedRedactedThinking closes the
// multi-turn loop: the reasoning item emitted by the streaming ingress is
// round-tripped through JSON the way a client echoes its history, then
// converted back into an Anthropic request. The replayed assistant turn must
// carry the redacted_thinking block before the tool_use block. The streamed
// item carries an empty (non-nil) summary list next to encrypted_content, so
// a nil-check on the summary list drops the payload from the request.
func TestToAnthropicResponsesRequest_ReplaysStreamedRedactedThinking(t *testing.T) {
	t.Parallel()

	const encrypted = "ENC_REPLAY_PAYLOAD"
	responses := driveResponsesStream(t, redactedThinkingLifecycle(encrypted))
	added := findReasoningItemsWithEncryptedContent(responses, schemas.ResponsesStreamResponseTypeOutputItemAdded)
	if len(added) != 1 {
		t.Fatalf("want 1 streamed reasoning item to replay, got %d", len(added))
	}

	// Client echo: the item leaves and re-enters Bifrost as JSON.
	wire, err := json.Marshal(added[0])
	if err != nil {
		t.Fatalf("marshal streamed item: %v", err)
	}
	var replayed schemas.ResponsesMessage
	if err := json.Unmarshal(wire, &replayed); err != nil {
		t.Fatalf("unmarshal client echo: %v", err)
	}

	req := &schemas.BifrostResponsesRequest{
		Model: "claude-sonnet-4-5-20250929",
		Input: []schemas.ResponsesMessage{replayed, functionCallItem()},
	}
	ctx := schemas.NewBifrostContext(nil, time.Time{})
	out, err := ToAnthropicResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	assertRedactedThinkingPrecedesToolUse(t, out, encrypted)
}

// TestToAnthropicResponsesRequest_ReplaysRedactedItemWithEmptySummaryList pins
// the request-converter half of the fix in isolation, using the exact item
// shape the non-streaming converter produces for a redacted_thinking block
// (empty non-nil summary list plus encrypted_content).
func TestToAnthropicResponsesRequest_ReplaysRedactedItemWithEmptySummaryList(t *testing.T) {
	t.Parallel()

	const encrypted = "ENC_NONSTREAM_SHAPE"
	item := schemas.ResponsesMessage{
		ID:   schemas.Ptr("rs_nonstream_shape"),
		Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
		ResponsesReasoning: &schemas.ResponsesReasoning{
			Summary:          []schemas.ResponsesReasoningSummary{},
			EncryptedContent: schemas.Ptr(encrypted),
		},
	}

	req := &schemas.BifrostResponsesRequest{
		Model: "claude-sonnet-4-5-20250929",
		Input: []schemas.ResponsesMessage{item, functionCallItem()},
	}
	ctx := schemas.NewBifrostContext(nil, time.Time{})
	out, err := ToAnthropicResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("ToAnthropicResponsesRequest: %v", err)
	}
	assertRedactedThinkingPrecedesToolUse(t, out, encrypted)
}

// A redacted-only reasoning item that follows text is held until the next event: it goes out
// before any later content and is dropped when the response ends on it, so a client that reads
// the last block as the answer gets the text (#5820).
func TestToAnthropicResponsesStreamResponse_TrailingRedactedThinkingAfterText(t *testing.T) {
	t.Parallel()

	idx := 0
	next := func() *int { i := idx; idx++; return &i }
	text := func(id string) []*schemas.BifrostResponsesStreamResponse {
		oi := next()
		item := &schemas.ResponsesMessage{ID: schemas.Ptr(id), Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant)}
		return []*schemas.BifrostResponsesStreamResponse{
			{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: oi, ItemID: schemas.Ptr(id), Item: item},
			{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, OutputIndex: oi, ItemID: schemas.Ptr(id), ContentIndex: schemas.Ptr(0), Delta: schemas.Ptr("hello")},
			{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: oi, ItemID: schemas.Ptr(id), Item: item},
		}
	}
	signature := func(id string) []*schemas.BifrostResponsesStreamResponse {
		oi := next()
		item := &schemas.ResponsesMessage{ID: schemas.Ptr(id), Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: schemas.Ptr("sig-" + id)}}
		return []*schemas.BifrostResponsesStreamResponse{
			{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: oi, ItemID: schemas.Ptr(id), Item: item},
			{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: oi, ItemID: schemas.Ptr(id), Item: item},
		}
	}
	call := func(id string) []*schemas.BifrostResponsesStreamResponse {
		oi := next()
		item := &schemas.ResponsesMessage{ID: schemas.Ptr(id), Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr(id), Name: schemas.Ptr("get_time"), Arguments: schemas.Ptr("{}")}}
		return []*schemas.BifrostResponsesStreamResponse{
			{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: oi, ItemID: schemas.Ptr(id), Item: item},
			{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: oi, ItemID: schemas.Ptr(id), Item: item},
		}
	}
	end := func(typ schemas.ResponsesStreamResponseType) []*schemas.BifrostResponsesStreamResponse {
		return []*schemas.BifrostResponsesStreamResponse{{Type: typ, Response: &schemas.BifrostResponsesResponse{}}}
	}
	seq := func(parts ...[]*schemas.BifrostResponsesStreamResponse) []*schemas.BifrostResponsesStreamResponse {
		var all []*schemas.BifrostResponsesStreamResponse
		for _, p := range parts {
			all = append(all, p...)
		}
		return all
	}
	const (
		txt      = AnthropicContentBlockTypeText
		redacted = AnthropicContentBlockTypeRedactedThinking
		toolUse  = AnthropicContentBlockTypeToolUse
	)

	cases := []struct {
		name   string
		events func() []*schemas.BifrostResponsesStreamResponse
		want   []AnthropicContentBlockType
	}{
		{"completed after it drops it", func() []*schemas.BifrostResponsesStreamResponse {
			return seq(text("msg"), signature("rs"), end(schemas.ResponsesStreamResponseTypeCompleted))
		}, []AnthropicContentBlockType{txt}},
		{"late summary reopens a held signature as thinking", func() []*schemas.BifrostResponsesStreamResponse {
			msg := text("msg")
			pair := signature("rs")
			summary := &schemas.BifrostResponsesStreamResponse{
				Type:        schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta,
				OutputIndex: pair[0].OutputIndex, ItemID: pair[0].ItemID, Delta: schemas.Ptr("visible summary"),
			}
			return seq(msg, []*schemas.BifrostResponsesStreamResponse{pair[0], summary, pair[1]}, end(schemas.ResponsesStreamResponseTypeCompleted))
		}, []AnthropicContentBlockType{txt, redacted, AnthropicContentBlockTypeThinking}},
		{"ping keeps a trailing signature pending", func() []*schemas.BifrostResponsesStreamResponse {
			return seq(text("msg"), signature("rs"), end(schemas.ResponsesStreamResponseTypePing), end(schemas.ResponsesStreamResponseTypeCompleted))
		}, []AnthropicContentBlockType{txt}},
		{"message_delta keeps a trailing signature pending", func() []*schemas.BifrostResponsesStreamResponse {
			return seq(text("msg"), signature("rs"), end("message_delta"), end(schemas.ResponsesStreamResponseTypeCompleted))
		}, []AnthropicContentBlockType{txt}},
		{"a call after a ping still gets its signature", func() []*schemas.BifrostResponsesStreamResponse {
			return seq(text("msg"), signature("rs"), end(schemas.ResponsesStreamResponseTypePing), call("fc"), end(schemas.ResponsesStreamResponseTypeCompleted))
		}, []AnthropicContentBlockType{txt, redacted, toolUse}},
		{"all trailing signatures are dropped", func() []*schemas.BifrostResponsesStreamResponse {
			return seq(text("msg"), signature("a"), signature("b"), signature("c"), end(schemas.ResponsesStreamResponseTypeCompleted))
		}, []AnthropicContentBlockType{txt}},
		{"incomplete drops consecutive signatures", func() []*schemas.BifrostResponsesStreamResponse {
			return seq(text("msg"), signature("a"), signature("b"), end(schemas.ResponsesStreamResponseTypeIncomplete))
		}, []AnthropicContentBlockType{txt}},
		{"later text releases only the preceding signatures", func() []*schemas.BifrostResponsesStreamResponse {
			return seq(text("msg"), signature("a"), signature("b"), text("more"), signature("c"), signature("d"), end(schemas.ResponsesStreamResponseTypeCompleted))
		}, []AnthropicContentBlockType{txt, redacted, redacted, txt}},
		{"incomplete after it drops it", func() []*schemas.BifrostResponsesStreamResponse {
			return seq(text("msg"), signature("rs"), end(schemas.ResponsesStreamResponseTypeIncomplete))
		}, []AnthropicContentBlockType{txt}},
		{"a call after it keeps it, ahead of the call", func() []*schemas.BifrostResponsesStreamResponse {
			return seq(text("msg"), signature("rs"), call("fc"), end(schemas.ResponsesStreamResponseTypeCompleted))
		}, []AnthropicContentBlockType{txt, redacted, toolUse}},
		{"two in a row both go out before the call", func() []*schemas.BifrostResponsesStreamResponse {
			return seq(text("msg"), signature("rs1"), signature("rs2"), call("fc"), end(schemas.ResponsesStreamResponseTypeCompleted))
		}, []AnthropicContentBlockType{txt, redacted, redacted, toolUse}},
		{"no text before it is never held", func() []*schemas.BifrostResponsesStreamResponse {
			return seq(signature("rs"), end(schemas.ResponsesStreamResponseTypeCompleted))
		}, []AnthropicContentBlockType{redacted}},
	}
	for _, tc := range cases {
		idx = 0
		events := tc.events()
		ctx := schemas.NewBifrostContext(nil, time.Time{})
		ctx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
		var got []AnthropicContentBlockType
		for _, ev := range events {
			frames := ToAnthropicResponsesStreamResponse(ctx, ev)
			if ev.Type == schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta {
				if len(frames) == 0 {
					t.Fatalf("%s: missing summary frames", tc.name)
				}
				last := frames[len(frames)-1]
				if last == nil || last.Index == nil || *last.Index != len(tc.want)-1 || last.Delta == nil ||
					last.Delta.Type != AnthropicStreamDeltaTypeThinking || last.Delta.Thinking == nil || *last.Delta.Thinking != *ev.Delta {
					t.Fatalf("%s: expected summary text on the new thinking block, got %+v", tc.name, last)
				}
			}
			if ev.Type == schemas.ResponsesStreamResponseTypePing || ev.Type == "message_delta" {
				want := AnthropicStreamEventTypeMessageDelta
				if ev.Type == schemas.ResponsesStreamResponseTypePing {
					want = AnthropicStreamEventTypePing
				}
				if len(frames) != 1 || frames[0] == nil || frames[0].Type != want {
					t.Fatalf("%s: expected only %s to be forwarded, got %v", tc.name, want, frames)
				}
			}
			for _, frame := range frames {
				if frame == nil || frame.Type != AnthropicStreamEventTypeContentBlockStart {
					continue
				}
				if frame.Index == nil || *frame.Index != len(got) {
					t.Fatalf("%s: block index %v, want %d", tc.name, frame.Index, len(got))
				}
				got = append(got, frame.ContentBlock.Type)
			}
		}
		state := getOrCreateAnthropicToResponsesStreamState(ctx)
		if state.signatureRunID != nil {
			if _, retained := signatureRuns.Load(state.signatureRunID); retained {
				t.Errorf("%s: terminal event retained pending signatures", tc.name)
			}
		}
		if len(got) != len(tc.want) {
			t.Errorf("%s: blocks %v, want %v", tc.name, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("%s: blocks %v, want %v", tc.name, got, tc.want)
				break
			}
		}
	}
}

func BenchmarkHoldTrailingSignature(b *testing.B) {
	item := &schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
		ResponsesReasoning: &schemas.ResponsesReasoning{EncryptedContent: schemas.Ptr("sig")}}
	add := &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, Item: item, ItemID: schemas.Ptr("rs")}
	done := &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, Item: item, ItemID: add.ItemID}
	end := &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted}
	for name, count := range map[string]int{"none": 0, "single": 1, "double": 2} {
		b.Run(name, func(b *testing.B) {
			state := &anthropicToResponsesStreamState{emittedText: true}
			for b.Loop() {
				for i := 0; i < count; i++ {
					state.holdTrailingSignature(add)
					state.holdTrailingSignature(done)
				}
				state.holdTrailingSignature(end)
			}
		})
	}
}

// Claude tokens travel labelled in encrypted_content (see
// providerUtils.ReasoningTokenLabelPrefix). A request to Anthropic's API, InvokeModel,
// Vertex or Azure gets each as the block it came from, with Claude's own value; the
// /anthropic response gives a client Claude's own value too, and the next turn labels it
// again. Unlabelled values, from histories older than labels, go out byte for byte.
func TestClaudeTokenLabelsOnAnthropicRequests(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	data := "EtADCnwIFBgCKkDredactedThinkingPayload+/="
	signature := "CAQSyQUKEggUEAEYAjgBQgh0aGlua2luZxIMsignature"
	redacted := providerUtils.LabelClaudeReasoningToken(providerUtils.ReasoningTokenKindRedacted, data)
	signed := providerUtils.LabelClaudeReasoningToken(providerUtils.ReasoningTokenKindSignature, signature)
	user := func(text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: new(text)}}
	}
	reasoning := func(encrypted string, summary ...string) schemas.ResponsesMessage {
		entries := []schemas.ResponsesReasoningSummary{}
		for _, text := range summary {
			entries = append(entries, schemas.ResponsesReasoningSummary{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: text})
		}
		return schemas.ResponsesMessage{ID: new("rs_1"), Type: new(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{Summary: entries, EncryptedContent: &encrypted}}
	}
	answer := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleAssistant),
		Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{Type: schemas.ResponsesOutputMessageContentTypeText, Text: new("Hi")},
		}}}

	for name, tc := range map[string]struct {
		item schemas.ResponsesMessage
		want string
	}{
		"labelled redacted data":             {reasoning(redacted), `[{"type":"redacted_thinking","data":"` + data + `"},{"type":"text","text":"Hi"}]`},
		"labelled signature signs a summary": {reasoning(signed, "plan"), `[{"type":"thinking","thinking":"plan","signature":"` + signature + `"},{"type":"text","text":"Hi"}]`},
		"labelled signature with no summary": {reasoning(signed), `[{"type":"thinking","thinking":"","signature":"` + signature + `"},{"type":"text","text":"Hi"}]`},
		"unlabelled data is untouched":       {reasoning(data), `[{"type":"redacted_thinking","data":"` + data + `"},{"type":"text","text":"Hi"}]`},
		"another provider's token untouched": {reasoning("gAAAAABo_openai_token"), `[{"type":"redacted_thinking","data":"gAAAAABo_openai_token"},{"type":"text","text":"Hi"}]`},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := ToAnthropicResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
				Provider: schemas.Anthropic, Model: "claude-sonnet-4-6",
				Input:  []schemas.ResponsesMessage{user("hi"), tc.item, answer, user("again")},
				Params: &schemas.ResponsesParameters{MaxOutputTokens: new(2048), Reasoning: &schemas.ResponsesParametersReasoning{Effort: new("high")}},
			})
			if err != nil {
				t.Fatalf("ToAnthropicResponsesRequest: %v", err)
			}
			raw, _ := json.Marshal(out.Messages[1].Content.ContentBlocks)
			if string(raw) != tc.want {
				t.Fatalf("assistant turn = %s, want %s", raw, tc.want)
			}
		})
	}

	for _, model := range []string{"bedrock/global.anthropic.claude-sonnet-5-5", "claude-sonnet-5-5"} {
		t.Run("the /anthropic response gives Claude's data and the next turn labels it again: "+model, func(t *testing.T) {
			resp := ToAnthropicResponsesResponse(ctx, &schemas.BifrostResponsesResponse{
				Output: []schemas.ResponsesMessage{reasoning(redacted), answer},
			})
			if len(resp.Content) == 0 || resp.Content[0].Type != AnthropicContentBlockTypeRedactedThinking || resp.Content[0].Data == nil || *resp.Content[0].Data != data {
				raw, _ := json.Marshal(resp.Content)
				t.Fatalf("content = %s, want redacted_thinking data %q", raw, data)
			}

			// The client sends the block back unchanged.
			next := &AnthropicMessageRequest{
				Model:     model,
				MaxTokens: 2048,
				Messages: []AnthropicMessage{
					{Role: AnthropicMessageRoleUser, Content: AnthropicContent{ContentStr: new("hi")}},
					{Role: AnthropicMessageRoleAssistant, Content: AnthropicContent{ContentBlocks: resp.Content}},
					{Role: AnthropicMessageRoleUser, Content: AnthropicContent{ContentStr: new("again")}},
				},
			}
			breq := next.ToBifrostResponsesRequest(ctx)
			for _, msg := range breq.Input {
				if msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeReasoning {
					if msg.ResponsesReasoning == nil || msg.ResponsesReasoning.EncryptedContent == nil || *msg.ResponsesReasoning.EncryptedContent != redacted {
						raw, _ := json.Marshal(msg)
						t.Fatalf("replayed reasoning item = %s, want encrypted_content %q", raw, redacted)
					}
					return
				}
			}
			t.Fatal("the replayed redacted_thinking block was lost")
		})
	}
}

// BenchmarkClaudeRedactedThinkingRoundTrip measures an Anthropic turn converted for /v1/responses
// and /v1/chat/completions and built back into the next Anthropic request, and the same turn
// streamed: one signed thinking block, and the same turn with two redacted thinking blocks.
// Inputs are wire shapes, so the same benchmark runs on a gateway without labels.
func BenchmarkClaudeRedactedThinkingRoundTrip(b *testing.B) {
	const model = "claude-sonnet-5-5"
	const sig = "CAQSyQUKEggUEAEYAjgBQgh0aGlua2luZxIMsignature"
	const dataA, dataB = "EqQBCkYIBxgCKkCfirstRedactedThinkingPayload+/=", "Eu4CCnwIBRgCKkDsecondRedactedThinkingPayload=="
	thinking := `{"type":"thinking","thinking":"plan","signature":"` + sig + `"}`
	thinkingStream := func(index string) []string {
		return []string{
			`{"type":"content_block_start","index":` + index + `,"content_block":{"type":"thinking","thinking":""}}`,
			`{"type":"content_block_delta","index":` + index + `,"delta":{"type":"thinking_delta","thinking":"plan"}}`,
			`{"type":"content_block_delta","index":` + index + `,"delta":{"type":"signature_delta","signature":"` + sig + `"}}`,
			`{"type":"content_block_stop","index":` + index + `}`,
		}
	}
	redactedStream := func(index, data string) []string {
		return []string{
			`{"type":"content_block_start","index":` + index + `,"content_block":{"type":"redacted_thinking","data":"` + data + `"}}`,
			`{"type":"content_block_stop","index":` + index + `}`,
		}
	}
	textStream := func(index string) []string {
		return []string{
			`{"type":"content_block_start","index":` + index + `,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":` + index + `,"delta":{"type":"text_delta","text":"Hi"}}`,
			`{"type":"content_block_stop","index":` + index + `}`,
		}
	}
	start := `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"usage":{"input_tokens":10,"output_tokens":1}}}`
	end := []string{`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`, `{"type":"message_stop"}`}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	user := func(text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: new(text)}}
	}
	chatUser := func(text string) schemas.ChatMessage {
		return schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new(text)}}
	}
	for _, turn := range []struct {
		name   string
		blocks string
		stream []string
	}{
		{"thinking", thinking + `,{"type":"text","text":"Hi"}`,
			append(append(append([]string{start}, thinkingStream("0")...), textStream("1")...), end...)},
		{"with redacted", `{"type":"redacted_thinking","data":"` + dataA + `"},` + thinking + `,{"type":"redacted_thinking","data":"` + dataB + `"},{"type":"text","text":"Hi"}`,
			append(append(append(append(append([]string{start}, redactedStream("0", dataA)...), thinkingStream("1")...), redactedStream("2", dataB)...), textStream("3")...), end...)},
	} {
		var reply AnthropicMessageResponse
		if err := json.Unmarshal([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[`+turn.blocks+`],`+
			`"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":20}}`), &reply); err != nil {
			b.Fatal(err)
		}
		var stream []*AnthropicStreamEvent
		for _, line := range turn.stream {
			var event AnthropicStreamEvent
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				b.Fatal(err)
			}
			stream = append(stream, &event)
		}
		b.Run(turn.name+"/reply to responses and back", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				resp := reply.ToBifrostResponsesResponse(ctx)
				input := append(append([]schemas.ResponsesMessage{user("q")}, resp.Output...), user("next"))
				req := &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: model, Input: input,
					Params: &schemas.ResponsesParameters{MaxOutputTokens: new(1024)}}
				if _, err := ToAnthropicResponsesRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(turn.name+"/reply to chat and back", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				resp := reply.ToBifrostChatResponse(ctx)
				req := &schemas.BifrostChatRequest{Provider: schemas.Anthropic, Model: model,
					Input:  []schemas.ChatMessage{chatUser("q"), *resp.Choices[0].Message, chatUser("next")},
					Params: &schemas.ChatParameters{MaxCompletionTokens: new(1024)}}
				if _, err := ToAnthropicChatRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(turn.name+"/stream to responses", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				state := AcquireAnthropicResponsesStreamState()
				seq := 0
				for _, event := range stream {
					events, bErr, _ := event.ToBifrostResponsesStream(ctx, seq, state)
					if bErr != nil {
						b.Fatal(bErr.Error.Message)
					}
					seq += len(events)
				}
				ReleaseAnthropicResponsesStreamState(state)
			}
		})
		b.Run(turn.name+"/stream to chat", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				state := NewAnthropicStreamState()
				for _, event := range stream {
					if _, bErr, _ := event.ToBifrostChatCompletionStream(ctx, "", state); bErr != nil {
						b.Fatal(bErr.Error.Message)
					}
				}
			}
		})
	}
}
