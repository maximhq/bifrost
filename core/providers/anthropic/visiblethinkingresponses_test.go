package anthropic

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// visibleThinkingToolUseLifecycle returns the real Anthropic SSE shape of a
// response with extended thinking enabled: a thinking block (text deltas, then
// a signature delta) followed by a tool_use block.
func visibleThinkingToolUseLifecycle(thinkingParts []string, signature string) []*AnthropicStreamEvent {
	stopReason := AnthropicStopReasonToolUse
	events := []*AnthropicStreamEvent{
		{
			Type: AnthropicStreamEventTypeMessageStart,
			Message: &AnthropicMessageResponse{
				ID:    "msg_visible_stream",
				Model: "claude-sonnet-4-5-20250929",
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockStart,
			Index: schemas.Ptr(0),
			ContentBlock: &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeThinking,
			},
		},
	}
	for _, part := range thinkingParts {
		events = append(events, &AnthropicStreamEvent{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: schemas.Ptr(0),
			Delta: &AnthropicStreamDelta{
				Type:     AnthropicStreamDeltaTypeThinking,
				Thinking: schemas.Ptr(part),
			},
		})
	}
	if signature != "" {
		events = append(events, &AnthropicStreamEvent{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: schemas.Ptr(0),
			Delta: &AnthropicStreamDelta{
				Type:      AnthropicStreamDeltaTypeSignature,
				Signature: schemas.Ptr(signature),
			},
		})
	}
	events = append(events,
		&AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockStop, Index: schemas.Ptr(0)},
		&AnthropicStreamEvent{
			Type:  AnthropicStreamEventTypeContentBlockStart,
			Index: schemas.Ptr(1),
			ContentBlock: &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeToolUse,
				ID:   schemas.Ptr("toolu_01"),
				Name: schemas.Ptr("get_weather"),
			},
		},
		&AnthropicStreamEvent{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: schemas.Ptr(1),
			Delta: &AnthropicStreamDelta{
				Type:        AnthropicStreamDeltaTypeInputJSON,
				PartialJSON: schemas.Ptr(`{"location":"Paris"}`),
			},
		},
		&AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockStop, Index: schemas.Ptr(1)},
		&AnthropicStreamEvent{
			Type:  AnthropicStreamEventTypeMessageDelta,
			Delta: &AnthropicStreamDelta{StopReason: &stopReason},
		},
		&AnthropicStreamEvent{Type: AnthropicStreamEventTypeMessageStop},
	)
	return events
}

// reasoningTextBlock returns the reasoning_text content block of a reasoning
// item, or nil when the item has none.
func reasoningTextBlock(item *schemas.ResponsesMessage) *schemas.ResponsesMessageContentBlock {
	if item == nil || item.Content == nil {
		return nil
	}
	for i := range item.Content.ContentBlocks {
		if item.Content.ContentBlocks[i].Type == schemas.ResponsesOutputMessageContentTypeReasoning {
			return &item.Content.ContentBlocks[i]
		}
	}
	return nil
}

// TestToBifrostResponsesStream_VisibleThinkingCompletion replays the streaming
// shape Anthropic uses for a visible thinking block and asserts the block's
// completion events carry the accumulated reasoning. Without the fold at
// content_block_stop, reasoning_summary_text.done carries an empty text,
// output_item.done degrades to an empty "message" shell that contradicts its
// own output_item.added, and response.completed omits the reasoning item.
func TestToBifrostResponsesStream_VisibleThinkingCompletion(t *testing.T) {
	t.Parallel()

	const fullText = "Let me figure out which tool to call."
	const signature = "sig-test-123"
	responses := driveResponsesStream(t, visibleThinkingToolUseLifecycle(
		[]string{"Let me figure out ", "which tool to call."}, signature))

	// reasoning_summary_text.done carries the full accumulated text
	var summaryDone *schemas.BifrostResponsesStreamResponse
	for _, r := range responses {
		if r.Type == schemas.ResponsesStreamResponseTypeReasoningSummaryTextDone {
			summaryDone = r
		}
	}
	if summaryDone == nil {
		t.Fatal("expected a reasoning_summary_text.done event")
	}
	if summaryDone.Text == nil || *summaryDone.Text != fullText {
		t.Errorf("reasoning_summary_text.done text = %v, want %q", summaryDone.Text, fullText)
	}

	// reasoning_summary_part.done for the reasoning block carries the completed part
	var partDone *schemas.BifrostResponsesStreamResponse
	for _, r := range responses {
		if r.Type == schemas.ResponsesStreamResponseTypeReasoningSummaryPartDone && r.OutputIndex != nil && *r.OutputIndex == 0 {
			partDone = r
		}
	}
	if partDone == nil {
		t.Fatal("expected a reasoning_summary_part.done event for the reasoning block")
	}
	if partDone.Part == nil || partDone.Part.Text == nil || *partDone.Part.Text != fullText {
		t.Errorf("reasoning_summary_part.done part text = %+v, want %q", partDone.Part, fullText)
	}

	// output_item.done for output index 0 is a reasoning item matching its
	// output_item.added, with the accumulated text and signature
	var itemDone *schemas.ResponsesMessage
	for _, r := range responses {
		if r.Type == schemas.ResponsesStreamResponseTypeOutputItemDone && r.OutputIndex != nil && *r.OutputIndex == 0 {
			itemDone = r.Item
		}
	}
	if itemDone == nil {
		t.Fatal("expected an output_item.done event for the reasoning block")
	}
	if itemDone.Type == nil {
		t.Fatal("output_item.done item type is nil, want reasoning")
	}
	if *itemDone.Type != schemas.ResponsesMessageTypeReasoning {
		t.Fatalf("output_item.done item type = %q, want reasoning", *itemDone.Type)
	}
	if itemDone.Content != nil {
		t.Errorf("output_item.done carries content %+v; signed thinking carries its text in summary only", itemDone.Content)
	}
	if r := itemDone.ResponsesReasoning; r == nil || len(r.Summary) != 1 || r.Summary[0].Text != fullText {
		t.Errorf("output_item.done summary = %+v, want the thinking text %q", r, fullText)
	}
	if r := itemDone.ResponsesReasoning; r == nil || r.EncryptedContent == nil ||
		*r.EncryptedContent != schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, signature) {
		t.Errorf("output_item.done encrypted_content = %+v, want the labelled signature %q", r, signature)
	}

	// response.completed carries the reasoning item before the function call
	var completed *schemas.BifrostResponsesResponse
	for _, r := range responses {
		if r.Type == schemas.ResponsesStreamResponseTypeCompleted && r.Response != nil {
			completed = r.Response
		}
	}
	if completed == nil {
		t.Fatal("expected a response.completed event")
	}
	if len(completed.Output) != 2 {
		t.Fatalf("response.completed output has %d items, want 2 (reasoning + function_call)", len(completed.Output))
	}
	first := completed.Output[0]
	if first.Type == nil {
		t.Fatal("response.completed output[0] type is nil, want reasoning")
	}
	if *first.Type != schemas.ResponsesMessageTypeReasoning {
		t.Fatalf("response.completed output[0] type = %q, want reasoning", *first.Type)
	}
	if r := first.ResponsesReasoning; first.Content != nil || r == nil || len(r.Summary) != 1 || r.Summary[0].Text != fullText {
		t.Errorf("response.completed reasoning item = %+v, want its text %q in summary only", first, fullText)
	}
	if second := completed.Output[1]; second.Type == nil || *second.Type != schemas.ResponsesMessageTypeFunctionCall {
		t.Errorf("response.completed output[1] type = %v, want function_call", second.Type)
	}
}

// TestToAnthropicResponsesRequest_ReplaysStreamedVisibleThinking closes the
// multi-turn loop for visible thinking: the completed reasoning item emitted
// on output_item.done is round-tripped through JSON the way a client echoes
// its history, then converted back into an Anthropic request. The replayed
// assistant turn must carry the thinking block, with its signature, before
// the tool_use block, so the reasoning survives in the echoed conversation
// instead of silently disappearing from the multi-turn history.
func TestToAnthropicResponsesRequest_ReplaysStreamedVisibleThinking(t *testing.T) {
	t.Parallel()

	const fullText = "Let me figure out which tool to call."
	const signature = "sig-test-123"
	responses := driveResponsesStream(t, visibleThinkingToolUseLifecycle(
		[]string{"Let me figure out ", "which tool to call."}, signature))

	var itemDone *schemas.ResponsesMessage
	for _, r := range responses {
		if r.Type == schemas.ResponsesStreamResponseTypeOutputItemDone && r.OutputIndex != nil && *r.OutputIndex == 0 {
			itemDone = r.Item
		}
	}
	if itemDone == nil {
		t.Fatal("expected an output_item.done event for the reasoning block")
	}

	// Client echo: the item leaves and re-enters Bifrost as JSON.
	wire, err := json.Marshal(itemDone)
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

	for _, msg := range out.Messages {
		if msg.Role != AnthropicMessageRoleAssistant {
			continue
		}
		thinkingIdx := -1
		toolUseIdx := -1
		for i, b := range msg.Content.ContentBlocks {
			switch b.Type {
			case AnthropicContentBlockTypeThinking:
				if b.Thinking != nil && *b.Thinking == fullText {
					thinkingIdx = i
					if b.Signature == nil || *b.Signature != signature {
						t.Errorf("replayed thinking block signature = %v, want %q", b.Signature, signature)
					}
				}
			case AnthropicContentBlockTypeToolUse:
				toolUseIdx = i
			}
		}
		if toolUseIdx == -1 {
			continue
		}
		if thinkingIdx == -1 {
			t.Fatalf("assistant message with tool_use has no thinking block carrying the reasoning: %+v", msg.Content.ContentBlocks)
		}
		if thinkingIdx > toolUseIdx {
			t.Fatalf("thinking (idx %d) must precede tool_use (idx %d)", thinkingIdx, toolUseIdx)
		}
		return
	}
	t.Fatalf("no assistant message with a tool_use block in the outgoing request (%d messages)", len(out.Messages))
}

// TestToBifrostResponsesStream_MultipleVisibleThinkingBlocks interleaves two
// thinking blocks around a tool_use block (the shape interleaved thinking
// produces) and asserts each completed reasoning item carries its own text
// and signature.
func TestToBifrostResponsesStream_MultipleVisibleThinkingBlocks(t *testing.T) {
	t.Parallel()

	stopReason := AnthropicStopReasonToolUse
	events := []*AnthropicStreamEvent{
		{
			Type: AnthropicStreamEventTypeMessageStart,
			Message: &AnthropicMessageResponse{
				ID:    "msg_interleaved_stream",
				Model: "claude-sonnet-4-5-20250929",
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockStart,
			Index: schemas.Ptr(0),
			ContentBlock: &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeThinking,
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: schemas.Ptr(0),
			Delta: &AnthropicStreamDelta{
				Type:     AnthropicStreamDeltaTypeThinking,
				Thinking: schemas.Ptr("first thought"),
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: schemas.Ptr(0),
			Delta: &AnthropicStreamDelta{
				Type:      AnthropicStreamDeltaTypeSignature,
				Signature: schemas.Ptr("sig-first"),
			},
		},
		{Type: AnthropicStreamEventTypeContentBlockStop, Index: schemas.Ptr(0)},
		{
			Type:  AnthropicStreamEventTypeContentBlockStart,
			Index: schemas.Ptr(1),
			ContentBlock: &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeToolUse,
				ID:   schemas.Ptr("toolu_01"),
				Name: schemas.Ptr("get_weather"),
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: schemas.Ptr(1),
			Delta: &AnthropicStreamDelta{
				Type:        AnthropicStreamDeltaTypeInputJSON,
				PartialJSON: schemas.Ptr(`{"location":"Paris"}`),
			},
		},
		{Type: AnthropicStreamEventTypeContentBlockStop, Index: schemas.Ptr(1)},
		{
			Type:  AnthropicStreamEventTypeContentBlockStart,
			Index: schemas.Ptr(2),
			ContentBlock: &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeThinking,
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: schemas.Ptr(2),
			Delta: &AnthropicStreamDelta{
				Type:     AnthropicStreamDeltaTypeThinking,
				Thinking: schemas.Ptr("second thought"),
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: schemas.Ptr(2),
			Delta: &AnthropicStreamDelta{
				Type:      AnthropicStreamDeltaTypeSignature,
				Signature: schemas.Ptr("sig-second"),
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

	var completed *schemas.BifrostResponsesResponse
	for _, r := range responses {
		if r.Type == schemas.ResponsesStreamResponseTypeCompleted && r.Response != nil {
			completed = r.Response
		}
	}
	if completed == nil {
		t.Fatal("expected a response.completed event")
	}
	if len(completed.Output) != 3 {
		t.Fatalf("response.completed output has %d items, want 3 (reasoning + function_call + reasoning)", len(completed.Output))
	}

	wantBlocks := []struct {
		text      string
		signature string
	}{
		{"first thought", "sig-first"},
		{"", ""}, // output index 1 is the function call
		{"second thought", "sig-second"},
	}
	for i, want := range wantBlocks {
		if want.text == "" {
			continue
		}
		item := completed.Output[i]
		if item.Type == nil {
			t.Fatalf("output[%d] type is nil, want reasoning", i)
		}
		if *item.Type != schemas.ResponsesMessageTypeReasoning {
			t.Fatalf("output[%d] type = %q, want reasoning", i, *item.Type)
		}
		if item.Content != nil {
			t.Errorf("output[%d] carries content %+v; signed thinking carries its text in summary only", i, item.Content)
		}
		if r := item.ResponsesReasoning; r == nil || len(r.Summary) != 1 || r.Summary[0].Text != want.text {
			t.Errorf("output[%d] summary = %+v, want the thinking text %q", i, r, want.text)
			continue
		}
		if r := item.ResponsesReasoning; r == nil || r.EncryptedContent == nil ||
			*r.EncryptedContent != schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, want.signature) {
			t.Errorf("output[%d] encrypted_content = %+v, want the labelled signature %q", i, r, want.signature)
		}
	}
}

// TestToBifrostResponsesStream_VisibleThinkingPrecedingMessageContentIndexZero pins
// that when a reasoning item precedes an assistant message (Anthropic thinking index 0,
// text index 1), the message item events rebase their content_index to 0 (#8323).
func TestToBifrostResponsesStream_VisibleThinkingPrecedingMessageContentIndexZero(t *testing.T) {
	t.Parallel()

	events := []*AnthropicStreamEvent{
		{
			Type: AnthropicStreamEventTypeMessageStart,
			Message: &AnthropicMessageResponse{
				ID:    "msg_thinking_text_stream",
				Model: "claude-sonnet-5-5",
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockStart,
			Index: schemas.Ptr(0),
			ContentBlock: &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeThinking,
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: schemas.Ptr(0),
			Delta: &AnthropicStreamDelta{
				Type:     AnthropicStreamDeltaTypeThinking,
				Thinking: schemas.Ptr("thinking text"),
			},
		},
		{Type: AnthropicStreamEventTypeContentBlockStop, Index: schemas.Ptr(0)},
		{
			Type:  AnthropicStreamEventTypeContentBlockStart,
			Index: schemas.Ptr(1),
			ContentBlock: &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeText,
				Text: schemas.Ptr(""),
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: schemas.Ptr(1),
			Delta: &AnthropicStreamDelta{
				Type: AnthropicStreamDeltaTypeText,
				Text: schemas.Ptr("answer text"),
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: schemas.Ptr(1),
			Delta: &AnthropicStreamDelta{
				Type: AnthropicStreamDeltaTypeCitations,
				Citation: &AnthropicTextCitation{
					Type:      "web_search_result_location",
					CitedText: "answer text",
					URL:       schemas.Ptr("https://example.com"),
					Title:     schemas.Ptr("Example"),
				},
			},
		},
		{Type: AnthropicStreamEventTypeContentBlockStop, Index: schemas.Ptr(1)},
		{
			Type:  AnthropicStreamEventTypeMessageDelta,
			Delta: &AnthropicStreamDelta{StopReason: schemas.Ptr(AnthropicStopReasonEndTurn)},
		},
		{Type: AnthropicStreamEventTypeMessageStop},
	}

	responses := driveResponsesStream(t, events)

	seen := map[schemas.ResponsesStreamResponseType]bool{
		schemas.ResponsesStreamResponseTypeContentPartAdded:          false,
		schemas.ResponsesStreamResponseTypeOutputTextDelta:           false,
		schemas.ResponsesStreamResponseTypeOutputTextAnnotationAdded: false,
		schemas.ResponsesStreamResponseTypeOutputTextDone:            false,
		schemas.ResponsesStreamResponseTypeContentPartDone:           false,
	}

	for _, r := range responses {
		if r.OutputIndex != nil && *r.OutputIndex == 1 {
			switch r.Type {
			case schemas.ResponsesStreamResponseTypeContentPartAdded,
				schemas.ResponsesStreamResponseTypeOutputTextDelta,
				schemas.ResponsesStreamResponseTypeOutputTextAnnotationAdded,
				schemas.ResponsesStreamResponseTypeOutputTextDone,
				schemas.ResponsesStreamResponseTypeContentPartDone:
				seen[r.Type] = true
				if r.ContentIndex == nil {
					t.Fatalf("%s output_index=1 has nil ContentIndex", r.Type)
				}
				if *r.ContentIndex != 0 {
					t.Errorf("%s output_index=1 has ContentIndex = %d, want 0", r.Type, *r.ContentIndex)
				}
			}
		}
	}

	for eventType, present := range seen {
		if !present {
			t.Errorf("output_index=1 is missing %s", eventType)
		}
	}
}

// TestToBifrostResponsesStream_VisibleThinkingWithoutSignature covers thinking
// blocks that never receive a signature delta: the completed reasoning item
// still carries the accumulated text, with no signature attached.
func TestToBifrostResponsesStream_VisibleThinkingWithoutSignature(t *testing.T) {
	t.Parallel()

	const fullText = "unsigned reasoning"
	responses := driveResponsesStream(t, visibleThinkingToolUseLifecycle([]string{fullText}, ""))

	var itemDone *schemas.ResponsesMessage
	for _, r := range responses {
		if r.Type == schemas.ResponsesStreamResponseTypeOutputItemDone && r.OutputIndex != nil && *r.OutputIndex == 0 {
			itemDone = r.Item
		}
	}
	if itemDone == nil {
		t.Fatal("expected an output_item.done event for the reasoning block")
	}
	if itemDone.Type == nil {
		t.Fatal("output_item.done item type is nil, want reasoning")
	}
	if *itemDone.Type != schemas.ResponsesMessageTypeReasoning {
		t.Fatalf("output_item.done item type = %q, want reasoning", *itemDone.Type)
	}
	block := reasoningTextBlock(itemDone)
	if block == nil || block.Text == nil || *block.Text != fullText {
		t.Fatalf("output_item.done reasoning text = %+v, want %q", block, fullText)
	}
	if block.Signature != nil {
		t.Errorf("output_item.done reasoning signature = %q, want none", *block.Signature)
	}
}

// requireReplayableClaudeReasoning checks the reasoning items of a Responses output as a
// client receives them. Pass-through clients replay content as it came; Codex, LangChain
// streaming and the AI SDK rebuild reasoning items from summary and encrypted_content only.
// So every reasoning item has a summary array and no string content, and each signed
// thinking block is an item of its own carrying its text in content and summary and its
// signature on the block and, labelled, in encrypted_content. thinking maps each signature
// to its block's text; redacted lists the redacted_thinking data in order.
func requireReplayableClaudeReasoning(t *testing.T, output []schemas.ResponsesMessage, thinking map[string]string, redacted []string) {
	t.Helper()
	raw, err := sonic.Marshal(output)
	require.NoError(t, err)
	seenThinking := map[string]bool{}
	var seenRedacted []string
	for _, item := range gjson.ParseBytes(raw).Array() {
		if item.Get("type").String() != "reasoning" {
			continue
		}
		require.True(t, item.Get("summary").IsArray(), "summary must be an array: %s", item.Raw)
		if content := item.Get("content"); content.Exists() {
			require.True(t, content.IsArray(), "content must be omitted or an array: %s", item.Raw)
		}
		kind, payload, ok := schemas.ClaudeReasoningToken(item.Get("encrypted_content").String())
		require.True(t, ok, "encrypted_content must carry the labelled Claude token: %s", item.Raw)
		if kind == schemas.ReasoningTokenKindRedacted {
			require.False(t, item.Get("content").Exists(), "redacted thinking has no content: %s", item.Raw)
			require.Empty(t, item.Get("summary").Array(), "%s", item.Raw)
			seenRedacted = append(seenRedacted, payload)
			continue
		}
		text, want := thinking[payload]
		require.True(t, want, "unexpected signature %q: %s", payload, item.Raw)
		// Claude's thinking text is a summary of its reasoning, never the raw chain of thought
		// that OpenAI's reasoning_text content carries: it goes in summary only.
		require.False(t, item.Get("content").Exists(), "signed thinking carries its text in summary only: %s", item.Raw)
		summary := item.Get("summary").Array()
		if text == "" {
			require.Empty(t, summary, "%s", item.Raw)
		} else {
			require.Len(t, summary, 1, "%s", item.Raw)
			require.Equal(t, "summary_text", summary[0].Get("type").String(), "%s", item.Raw)
			require.Equal(t, text, summary[0].Get("text").String(), "%s", item.Raw)
		}
		seenThinking[payload] = true
	}
	require.Len(t, seenThinking, len(thinking), "every signed thinking block needs its own item: %s", raw)
	require.Equal(t, redacted, seenRedacted, "%s", raw)
}

func TestToBifrostResponsesResponse_ClaudeThinkingCarriesEveryReplayField(t *testing.T) {
	t.Parallel()
	resp := &AnthropicMessageResponse{
		ID: "msg_1", Type: "message", Role: "assistant", Model: "claude-sonnet-5-5",
		Content: []AnthropicContentBlock{
			{Type: AnthropicContentBlockTypeThinking, Thinking: new("plan"), Signature: new("sig-a")},
			{Type: AnthropicContentBlockTypeRedactedThinking, Data: new("redacted-data")},
			{Type: AnthropicContentBlockTypeThinking, Thinking: new(""), Signature: new("sig-b")}, // display omitted
			{Type: AnthropicContentBlockTypeText, Text: new("Hi")},
		},
	}
	out := resp.ToBifrostResponsesResponse(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
	requireReplayableClaudeReasoning(t, out.Output, map[string]string{"sig-a": "plan", "sig-b": ""}, []string{"redacted-data"})
}

// openAIStreamAccumulate replays stream events the way the OpenAI SDKs' stream helpers
// (openai-node responses.stream()) accumulate them and returns the output they build. It
// fails the test where they would throw: an output_item.added off the end of the output, an
// event naming another item, a summary delta or part done before its part was added, a
// reasoning content part added past the end of the item's content, or a delta that is not
// a string.
func openAIStreamAccumulate(t *testing.T, responses []*schemas.BifrostResponsesStreamResponse) []map[string]any {
	t.Helper()
	var output []map[string]any
	item := func(event gjson.Result) map[string]any {
		index := int(event.Get("output_index").Int())
		require.Less(t, index, len(output), "missing output at index %d: %s", index, event.Raw)
		got := output[index]
		if id := event.Get("item_id"); id.Exists() {
			require.Equal(t, got["id"], id.String(), "event names another item: %s", event.Raw)
		}
		return got
	}
	for _, response := range responses {
		wire := response.WithDefaults()
		if wire == nil {
			continue
		}
		raw, err := sonic.Marshal(wire)
		require.NoError(t, err)
		event := gjson.ParseBytes(raw)
		switch event.Get("type").String() {
		case "response.output_item.added":
			require.Equal(t, int64(len(output)), event.Get("output_index").Int(), "missing output at index: %s", event.Raw)
			var added map[string]any
			require.NoError(t, json.Unmarshal([]byte(event.Get("item").Raw), &added))
			output = append(output, added)
		case "response.output_item.done":
			got := item(event)
			var done map[string]any
			require.NoError(t, json.Unmarshal([]byte(event.Get("item").Raw), &done))
			require.Equal(t, got["type"], done["type"], "%s", event.Raw)
			require.Equal(t, got["id"], done["id"], "%s", event.Raw)
			output[event.Get("output_index").Int()] = done
		case "response.reasoning_summary_part.added":
			got := item(event)
			summary, _ := got["summary"].([]any)
			require.Equal(t, int64(len(summary)), event.Get("summary_index").Int(), "missing content at index: %s", event.Raw)
			got["summary"] = append(summary, map[string]any{"type": "summary_text", "text": event.Get("part.text").String()})
		case "response.reasoning_summary_text.delta", "response.reasoning_summary_text.done", "response.reasoning_summary_part.done":
			got := item(event)
			summary, _ := got["summary"].([]any)
			index := int(event.Get("summary_index").Int())
			require.Less(t, index, len(summary), "missing content at index %d: %s", index, event.Raw)
			part := summary[index].(map[string]any)
			switch event.Get("type").String() {
			case "response.reasoning_summary_text.delta":
				require.Equal(t, gjson.String, event.Get("delta").Type, "delta must be a string: %s", event.Raw)
				part["text"] = part["text"].(string) + event.Get("delta").String()
			case "response.reasoning_summary_text.done":
				part["text"] = event.Get("text").String()
			default:
				part["text"] = event.Get("part.text").String()
			}
		case "response.content_part.added":
			got := item(event)
			if got["type"] == "reasoning" {
				content, _ := got["content"].([]any)
				require.Equal(t, int64(len(content)), event.Get("content_index").Int(), "missing content at index: %s", event.Raw)
				got["content"] = append(content, map[string]any{})
			}
		}
	}
	return output
}

// Claude's thinking streams as the OpenAI Responses events for a summarised reasoning item,
// so every OpenAI SDK stream helper can follow it: output_item.added, a summary part, its
// text deltas, the done events, and an output_item.done whose item carries every replay
// field. The signature still travels on its own delta, which Bifrost's other stream
// renderers (/anthropic, /bedrock) turn into signature_delta.
func TestToBifrostResponsesStream_ClaudeThinkingEventsFollowTheSpec(t *testing.T) {
	t.Parallel()
	thinking := func(index int, text, signature string) []*AnthropicStreamEvent {
		events := []*AnthropicStreamEvent{{Type: AnthropicStreamEventTypeContentBlockStart, Index: new(index), ContentBlock: &AnthropicContentBlock{Type: AnthropicContentBlockTypeThinking, Thinking: new("")}}}
		if text != "" {
			events = append(events, &AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockDelta, Index: new(index), Delta: &AnthropicStreamDelta{Type: AnthropicStreamDeltaTypeThinking, Thinking: new(text)}})
		}
		return append(events,
			&AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockDelta, Index: new(index), Delta: &AnthropicStreamDelta{Type: AnthropicStreamDeltaTypeSignature, Signature: new(signature)}},
			&AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockStop, Index: new(index)})
	}
	stop := AnthropicStopReasonToolUse
	events := []*AnthropicStreamEvent{{Type: AnthropicStreamEventTypeMessageStart, Message: &AnthropicMessageResponse{ID: "msg_spec", Model: "claude-sonnet-5-5"}}}
	events = append(events, thinking(0, "plan", "sig-a")...)
	events = append(events,
		&AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockStart, Index: new(1), ContentBlock: &AnthropicContentBlock{Type: AnthropicContentBlockTypeRedactedThinking, Data: new("redacted-data")}},
		&AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockStop, Index: new(1)})
	events = append(events, thinking(2, "", "sig-b")...) // display omitted
	events = append(events,
		&AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockStart, Index: new(3), ContentBlock: &AnthropicContentBlock{Type: AnthropicContentBlockTypeToolUse, ID: new("toolu_01"), Name: new("get_weather")}},
		&AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockDelta, Index: new(3), Delta: &AnthropicStreamDelta{Type: AnthropicStreamDeltaTypeInputJSON, PartialJSON: new(`{"city":"Paris"}`)}},
		&AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockStop, Index: new(3)},
		&AnthropicStreamEvent{Type: AnthropicStreamEventTypeMessageDelta, Delta: &AnthropicStreamDelta{StopReason: &stop}},
		&AnthropicStreamEvent{Type: AnthropicStreamEventTypeMessageStop})
	responses := driveResponsesStream(t, events)

	reasoningEvents := map[string][]schemas.ResponsesStreamResponseType{}
	var added, done []schemas.ResponsesMessage
	for _, r := range responses {
		if r.Item != nil && r.Item.Type != nil && *r.Item.Type == schemas.ResponsesMessageTypeReasoning {
			switch r.Type {
			case schemas.ResponsesStreamResponseTypeOutputItemAdded:
				added = append(added, *r.Item)
			case schemas.ResponsesStreamResponseTypeOutputItemDone:
				done = append(done, *r.Item)
			}
			reasoningEvents[*r.Item.ID] = append(reasoningEvents[*r.Item.ID], r.Type)
		} else if r.ItemID != nil && reasoningEvents[*r.ItemID] != nil {
			reasoningEvents[*r.ItemID] = append(reasoningEvents[*r.ItemID], r.Type)
		}
	}
	// What a client streams is each item's thinking text: its summary deltas add up to it.
	streamed := map[string]string{}
	for _, r := range responses {
		if r.Type == schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta && r.ItemID != nil && r.Delta != nil {
			streamed[*r.ItemID] += *r.Delta
		}
	}
	wantText := map[string]string{"sig-a": "plan", "sig-b": ""}
	for _, item := range done {
		if item.ResponsesReasoning == nil || item.ResponsesReasoning.EncryptedContent == nil {
			continue
		}
		if kind, signature, ok := schemas.ClaudeReasoningToken(*item.ResponsesReasoning.EncryptedContent); ok && kind == schemas.ReasoningTokenKindSignature {
			require.Equal(t, wantText[signature], streamed[*item.ID], "the summary deltas of %s build its thinking text", signature)
		}
	}
	thinkingSequence := []schemas.ResponsesStreamResponseType{
		schemas.ResponsesStreamResponseTypeOutputItemAdded,
		schemas.ResponsesStreamResponseTypeReasoningSummaryPartAdded,
		schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta, // the text, or the signature alone
		schemas.ResponsesStreamResponseTypeReasoningSummaryTextDone,
		schemas.ResponsesStreamResponseTypeReasoningSummaryPartDone,
		schemas.ResponsesStreamResponseTypeOutputItemDone,
	}
	withText := append(slices.Clone(thinkingSequence[:3]), thinkingSequence[2:]...) // text delta, then signature delta
	require.Len(t, reasoningEvents, 3)
	for id, sequence := range reasoningEvents {
		switch len(sequence) {
		case 2:
			require.Equal(t, []schemas.ResponsesStreamResponseType{schemas.ResponsesStreamResponseTypeOutputItemAdded, schemas.ResponsesStreamResponseTypeOutputItemDone}, sequence, "redacted item %s", id)
		case len(withText):
			require.Equal(t, withText, sequence, "item %s", id)
		default:
			require.Equal(t, thinkingSequence, sequence, "item %s", id)
		}
	}
	for _, item := range added {
		raw, err := sonic.Marshal(item)
		require.NoError(t, err)
		require.True(t, gjson.GetBytes(raw, "summary").IsArray(), "output_item.added: %s", raw)
	}
	requireReplayableClaudeReasoning(t, done, map[string]string{"sig-a": "plan", "sig-b": ""}, []string{"redacted-data"})

	output := openAIStreamAccumulate(t, responses)
	require.Len(t, output, 4)
	require.Equal(t, []any{map[string]any{"type": "summary_text", "text": "plan"}}, output[0]["summary"])
}

// TestClaudeSignatureNeverDependsOnInclude pins that a Claude thinking item carries its
// labelled signature whether or not the request asked for
// include: ["reasoning.encrypted_content"]. OpenAI gates encrypted reasoning on it, but the
// Claude signature is required to replay the turn, and the AI SDK sends no include for a
// model id it does not know as OpenAI's.
func TestClaudeSignatureNeverDependsOnInclude(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"thinking","thinking":"plan","signature":"sig-a"},{"type":"text","text":"Hi"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer ts.Close()
	user := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: new("q")}}
	for name, params := range map[string]*schemas.ResponsesParameters{
		"no parameters":             nil,
		"no include":                {},
		"include without reasoning": {Include: []string{"web_search_call.action.sources"}},
		"include with reasoning":    {Include: []string{"reasoning.encrypted_content"}},
	} {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		resp, bErr := newTruncationTestProvider(ts.URL).Responses(ctx, schemas.Key{}, &schemas.BifrostResponsesRequest{
			Provider: schemas.Anthropic, Model: "claude-sonnet-5-5", Input: []schemas.ResponsesMessage{user}, Params: params})
		require.Nil(t, bErr, name)
		require.NotEmpty(t, resp.Output, name)
		reasoning := resp.Output[0].ResponsesReasoning
		require.NotNil(t, reasoning, name)
		require.NotNil(t, reasoning.EncryptedContent, "%s: the signature must not depend on include", name)
		require.Equal(t, schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, "sig-a"), *reasoning.EncryptedContent, name)
	}
}
