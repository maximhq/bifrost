package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Vertex, Bedrock Mantle and Azure cannot use Anthropic's native structured output
// (output_config.format), so ToBifrostResponsesRequest turns the caller's json_schema
// into a forced tool call and the stream converter reassembles that tool call back
// into an assistant text message.
//
// The reassembly used to emit only output_item.added and output_item.done. Every
// consumer that reads the incremental events rather than the item snapshot -- the
// Gemini /genai stream converter, the OpenAI Responses SDK -- therefore saw a stream
// with no text in it at all:
//
//	POST /genai/v1beta/models/bedrock_mantle/anthropic.claude-opus-4-8:streamGenerateContent
//	  with generationConfig.response_schema
//	→ data: {"candidates":[{"content":{"role":"model"},"finishReason":"STOP"}], ...}
//
// The same request without a schema, and the same schema against native Anthropic,
// both stream text normally -- the tool-based path was the only one missing the
// content_part / output_text events.

const structuredOutputToolName = "bf_so_Greeting"

// structuredOutputToolStream is the Anthropic wire sequence for a turn whose only
// content block is the synthesized structured-output tool call.
func structuredOutputToolStream() []*AnthropicStreamEvent {
	index := 0
	return []*AnthropicStreamEvent{
		{
			Type: AnthropicStreamEventTypeContentBlockStart,
			// The item id is the tool_use id: this is a tool call on the wire, and
			// only Bifrost's converter knows it stands in for a text message.
			Index: &index,
			ContentBlock: &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeToolUse,
				ID:   schemas.Ptr("toolu_bdrk_01Su19x6xQrV44fPpJHzBhVm"),
				Name: schemas.Ptr(structuredOutputToolName),
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: &index,
			Delta: &AnthropicStreamDelta{
				Type:        AnthropicStreamDeltaTypeInputJSON,
				PartialJSON: schemas.Ptr(`{"text":`),
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: &index,
			Delta: &AnthropicStreamDelta{
				Type:        AnthropicStreamDeltaTypeInputJSON,
				PartialJSON: schemas.Ptr(`"hi"}`),
			},
		},
		{
			Type:  AnthropicStreamEventTypeContentBlockStop,
			Index: &index,
		},
	}
}

// collectStructuredOutputStream runs the wire sequence through the converter with the
// structured-output tool name registered, the way HandleAnthropicResponsesStreaming
// seeds it from BifrostContextKeyStructuredOutputToolName.
func collectStructuredOutputStream(t *testing.T) []*schemas.BifrostResponsesStreamResponse {
	t.Helper()

	state := AcquireAnthropicResponsesStreamState()
	defer ReleaseAnthropicResponsesStreamState(state)
	state.StructuredOutputToolName = structuredOutputToolName

	var emitted []*schemas.BifrostResponsesStreamResponse
	for _, event := range structuredOutputToolStream() {
		responses, bifrostErr, _ := event.ToBifrostResponsesStream(context.Background(), len(emitted), state)
		if bifrostErr != nil {
			t.Fatalf("converter returned an error for %s: %v", event.Type, bifrostErr)
		}
		emitted = append(emitted, responses...)
	}
	return emitted
}

func TestStructuredOutputToolStream_EmitsTextEvents(t *testing.T) {
	emitted := collectStructuredOutputStream(t)

	var types []schemas.ResponsesStreamResponseType
	for _, resp := range emitted {
		types = append(types, resp.Type)
	}

	// A message item must announce its content part and its text, not just the item.
	want := []schemas.ResponsesStreamResponseType{
		schemas.ResponsesStreamResponseTypeOutputItemAdded,
		schemas.ResponsesStreamResponseTypeContentPartAdded,
		schemas.ResponsesStreamResponseTypeOutputTextDelta,
		schemas.ResponsesStreamResponseTypeOutputTextDone,
		schemas.ResponsesStreamResponseTypeContentPartDone,
		schemas.ResponsesStreamResponseTypeOutputItemDone,
	}
	if len(types) != len(want) {
		t.Fatalf("expected %d events %v, got %d: %v", len(want), want, len(types), types)
	}
	for i, expected := range want {
		if types[i] != expected {
			t.Errorf("event %d: expected %s, got %s", i, expected, types[i])
		}
	}
}

func TestStructuredOutputToolStream_CarriesTheJSONInEveryTextEvent(t *testing.T) {
	const wantJSON = `{"text":"hi"}`

	byType := map[schemas.ResponsesStreamResponseType]*schemas.BifrostResponsesStreamResponse{}
	for _, resp := range collectStructuredOutputStream(t) {
		byType[resp.Type] = resp
	}

	// The delta carries the whole document in one event. The tool call's arguments
	// are only valid JSON once complete, so partial input_json_delta fragments are
	// not forwarded -- a consumer parsing each delta would choke on `{"text":`.
	delta := byType[schemas.ResponsesStreamResponseTypeOutputTextDelta]
	if delta == nil {
		t.Fatal("no output_text.delta emitted")
	}
	if delta.Delta == nil || *delta.Delta != wantJSON {
		t.Errorf("output_text.delta: expected %q, got %v", wantJSON, delta.Delta)
	}

	done := byType[schemas.ResponsesStreamResponseTypeOutputTextDone]
	if done == nil {
		t.Fatal("no output_text.done emitted")
	}
	if done.Text == nil || *done.Text != wantJSON {
		t.Errorf("output_text.done: expected %q, got %v", wantJSON, done.Text)
	}

	partDone := byType[schemas.ResponsesStreamResponseTypeContentPartDone]
	if partDone == nil || partDone.Part == nil {
		t.Fatal("no content_part.done with a part emitted")
	}
	if partDone.Part.Type != schemas.ResponsesOutputMessageContentTypeText {
		t.Errorf("content_part.done: expected an output_text part, got %s", partDone.Part.Type)
	}
	if partDone.Part.Text == nil || *partDone.Part.Text != wantJSON {
		t.Errorf("content_part.done: expected %q, got %v", wantJSON, partDone.Part.Text)
	}

	// content_part.added opens the part empty, matching the ordinary text path.
	partAdded := byType[schemas.ResponsesStreamResponseTypeContentPartAdded]
	if partAdded == nil || partAdded.Part == nil {
		t.Fatal("no content_part.added with a part emitted")
	}
	if partAdded.Part.Text == nil || *partAdded.Part.Text != "" {
		t.Errorf("content_part.added: expected an empty part, got %v", partAdded.Part.Text)
	}
}

func TestStructuredOutputToolStream_SharesOneItemIDAcrossEvents(t *testing.T) {
	emitted := collectStructuredOutputStream(t)

	// Every event for this item must name it, or a client cannot attach the text to
	// the message it announced. The item id is the tool_use id from the wire.
	const wantItemID = "toolu_bdrk_01Su19x6xQrV44fPpJHzBhVm"
	for _, resp := range emitted {
		switch resp.Type {
		case schemas.ResponsesStreamResponseTypeOutputItemAdded,
			schemas.ResponsesStreamResponseTypeOutputItemDone:
			if resp.Item == nil || resp.Item.ID == nil || *resp.Item.ID != wantItemID {
				t.Errorf("%s: expected item id %q, got %v", resp.Type, wantItemID, resp.Item)
			}
		default:
			if resp.ItemID == nil || *resp.ItemID != wantItemID {
				t.Errorf("%s: expected item_id %q, got %v", resp.Type, wantItemID, resp.ItemID)
			}
		}
	}
}

// An empty tool input still has to produce a parseable document; the converter
// substitutes "{}" rather than emitting an empty message.
func TestStructuredOutputToolStream_EmptyArgumentsBecomeEmptyObject(t *testing.T) {
	state := AcquireAnthropicResponsesStreamState()
	defer ReleaseAnthropicResponsesStreamState(state)
	state.StructuredOutputToolName = structuredOutputToolName

	index := 0
	events := []*AnthropicStreamEvent{
		{
			Type:  AnthropicStreamEventTypeContentBlockStart,
			Index: &index,
			ContentBlock: &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeToolUse,
				ID:   schemas.Ptr("toolu_empty"),
				Name: schemas.Ptr(structuredOutputToolName),
			},
		},
		{Type: AnthropicStreamEventTypeContentBlockStop, Index: &index},
	}

	var emitted []*schemas.BifrostResponsesStreamResponse
	for _, event := range events {
		responses, _, _ := event.ToBifrostResponsesStream(context.Background(), len(emitted), state)
		emitted = append(emitted, responses...)
	}

	for _, resp := range emitted {
		if resp.Type != schemas.ResponsesStreamResponseTypeOutputTextDelta {
			continue
		}
		if resp.Delta == nil || *resp.Delta != "{}" {
			t.Errorf("expected the empty-arguments delta to be {}, got %v", resp.Delta)
		}
		return
	}
	t.Fatal("no output_text.delta emitted for an empty structured-output tool call")
}

// TestStructuredOutputTool_KeepsFirstCall pins GH #11687: a model that calls the synthetic bf_so_*
// tool more than once in a turn must still give the client one JSON document, the first, on every
// path, and caller tool calls around it must stay as they are.
func TestStructuredOutputTool_KeepsFirstCall(t *testing.T) {
	const answer = `{"text":"first"}`
	type call struct{ name, input string }
	first, second := call{structuredOutputToolName, answer}, call{structuredOutputToolName, `{"text":"second"}`}
	caller := call{"lookup", `{"q":"x"}`}

	newCtx := func() *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyStructuredOutputToolName, structuredOutputToolName)
		return ctx
	}
	unary := func(t *testing.T, calls []call) *AnthropicMessageResponse {
		blocks := make([]string, len(calls))
		for i, c := range calls {
			blocks[i] = fmt.Sprintf(`{"type":"tool_use","id":"toolu_%d","name":%q,"input":%s}`, i, c.name, c.input)
		}
		var resp AnthropicMessageResponse
		require.NoError(t, json.Unmarshal(fmt.Appendf(nil, `{"id":"msg","type":"message","role":"assistant","model":"claude-sonnet-4-5","stop_reason":"tool_use","content":[%s],"usage":{"input_tokens":1,"output_tokens":1}}`, strings.Join(blocks, ",")), &resp))
		return &resp
	}
	sse := func(calls []call) string {
		var b strings.Builder
		event := func(kind, data string) { fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", kind, data) }
		event("message_start", `{"type":"message_start","message":{"id":"msg","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`)
		for i, c := range calls {
			event("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"toolu_%d","name":%q,"input":{}}}`, i, i, c.name))
			for _, part := range []string{c.input[:4], c.input[4:]} {
				event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%q}}`, i, part))
			}
			event("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i))
		}
		event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":5}}`)
		event("message_stop", `{"type":"message_stop"}`)
		return b.String()
	}
	body := []byte(`{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"stream":true}`)
	headers := map[string]string{"Accept": "text/event-stream", "Cache-Control": "no-cache"}

	cases := []struct {
		name   string
		calls  []call
		caller bool
	}{
		{"two synthetic calls", []call{first, second}, false},
		{"three synthetic calls", []call{first, second, second}, false},
		{"caller tool after the second call", []call{first, second, caller}, true},
		{"caller tool between the calls", []call{first, caller, second}, true},
	}
	for _, tc := range cases {
		wantArgs, wantFinish, wantItems := "", "stop", 1
		if tc.caller {
			wantArgs, wantFinish, wantItems = caller.input, "tool_calls", 2
		}
		t.Run(tc.name+"/chat", func(t *testing.T) {
			resp := unary(t, tc.calls).ToBifrostChatResponse(newCtx())
			require.Len(t, resp.Choices, 1)
			msg := resp.Choices[0].Message
			require.NotNil(t, msg.Content.ContentStr)
			args := ""
			if msg.ChatAssistantMessage != nil {
				for _, c := range msg.ToolCalls {
					args += c.Function.Arguments
				}
			}
			assert.Equal(t, answer, *msg.Content.ContentStr)
			assert.Equal(t, wantArgs, args)
			assert.Equal(t, wantFinish, *resp.Choices[0].FinishReason)
		})
		t.Run(tc.name+"/responses", func(t *testing.T) {
			resp := unary(t, tc.calls).ToBifrostResponsesResponse(newCtx())
			var texts []string
			args := ""
			for _, item := range resp.Output {
				if item.ResponsesToolMessage != nil && item.Arguments != nil {
					args += *item.Arguments
				}
				if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeMessage {
					for _, block := range item.Content.ContentBlocks {
						texts = append(texts, *block.Text)
					}
				}
			}
			assert.Equal(t, []string{answer}, texts)
			assert.Equal(t, wantArgs, args)
		})
		t.Run(tc.name+"/chat stream", func(t *testing.T) {
			srv := anthropicSSEServer(t, sse(tc.calls), false)
			defer srv.Close()
			client, _ := newAnthropicTestStreamingClient(8, 30*time.Second)
			stream, bifrostErr := HandleAnthropicChatCompletionStreaming(newCtx(), client, srv.URL, body, headers, nil, 30, nil,
				false, false, schemas.Vertex, truncationPassthroughPostHook, nil, nil, truncationTestLogger{}, nil)
			require.Nil(t, bifrostErr)
			var content, args, finish string
			for _, chunk := range collectTruncationChunks(t, stream) {
				require.Nil(t, chunk.BifrostError)
				if chunk.BifrostChatResponse == nil {
					continue
				}
				for _, choice := range chunk.BifrostChatResponse.Choices {
					if choice.FinishReason != nil {
						finish = *choice.FinishReason
					}
					if choice.ChatStreamResponseChoice == nil || choice.Delta == nil {
						continue
					}
					if choice.Delta.Content != nil {
						content += *choice.Delta.Content
					}
					for _, c := range choice.Delta.ToolCalls {
						args += c.Function.Arguments
					}
				}
			}
			assert.Equal(t, answer, content)
			assert.Equal(t, wantArgs, args)
			assert.Equal(t, wantFinish, finish)
		})
		t.Run(tc.name+"/responses stream", func(t *testing.T) {
			srv := anthropicSSEServer(t, sse(tc.calls), false)
			defer srv.Close()
			client, _ := newAnthropicTestStreamingClient(8, 30*time.Second)
			stream, bifrostErr := HandleAnthropicResponsesStream(newCtx(), client, srv.URL, body, headers, nil, 30, nil,
				false, false, schemas.Vertex, truncationPassthroughPostHook, nil, nil, truncationTestLogger{}, nil)
			require.Nil(t, bifrostErr)
			egressCtx := newCtx()
			var text, args string
			var added, done []int
			textBlocks := 0
			for _, chunk := range collectTruncationChunks(t, stream) {
				require.Nil(t, chunk.BifrostError)
				resp := chunk.BifrostResponsesStreamResponse
				if resp == nil {
					continue
				}
				switch resp.Type {
				case schemas.ResponsesStreamResponseTypeOutputItemAdded:
					added = append(added, *resp.OutputIndex)
				case schemas.ResponsesStreamResponseTypeOutputItemDone:
					done = append(done, *resp.OutputIndex)
				case schemas.ResponsesStreamResponseTypeOutputTextDelta:
					text += *resp.Delta
				case schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta:
					args += *resp.Delta
				}
				// the same stream as an /anthropic/v1/messages client sees it
				for _, ev := range ToAnthropicResponsesStreamResponse(egressCtx, resp) {
					if ev.Type == AnthropicStreamEventTypeContentBlockStart && ev.ContentBlock != nil && ev.ContentBlock.Type == AnthropicContentBlockTypeText {
						textBlocks++
					}
				}
			}
			// a dropped call must not leave a gap in the output indices
			wantIndices := []int{0, 1}[:wantItems]
			assert.Equal(t, answer, text)
			assert.Equal(t, wantArgs, args)
			assert.Equal(t, wantIndices, added, "output items opened")
			assert.Equal(t, wantIndices, done, "output items closed")
			assert.Equal(t, 1, textBlocks, "text blocks on /anthropic/v1/messages")
		})
	}
}
