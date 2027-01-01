package bedrock

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// encodeConverseStream runs each Bifrost stream event through the Converse stream
// converter and flattens the results into wire-ready encoded events, in order,
// the same way the HTTP transport does before AWS Event Stream encoding.
func encodeConverseStream(t *testing.T, chunks []*schemas.BifrostResponsesStreamResponse) []BedrockEncodedEvent {
	t.Helper()
	var events []BedrockEncodedEvent
	for i, chunk := range chunks {
		bedrockEvent, err := ToBedrockConverseStreamResponse(chunk)
		if err != nil {
			t.Fatalf("chunk %d (%s): unexpected error: %v", i, chunk.Type, err)
		}
		if bedrockEvent == nil {
			continue
		}
		events = append(events, bedrockEvent.ToEncodedEvents()...)
	}
	return events
}

func encodedEventTypes(events []BedrockEncodedEvent) []string {
	types := make([]string, 0, len(events))
	for _, event := range events {
		types = append(types, event.EventType)
	}
	return types
}

func contentBlockStopPayloads(t *testing.T, events []BedrockEncodedEvent) []string {
	t.Helper()
	var payloads []string
	for _, event := range events {
		if event.EventType != "contentBlockStop" {
			continue
		}
		data, err := sonic.Marshal(event.Payload)
		if err != nil {
			t.Fatalf("marshal contentBlockStop payload: %v", err)
		}
		payloads = append(payloads, string(data))
	}
	return payloads
}

// TestConverseStreamTextBlockEmitsContentBlockStop replays the stream lifecycle of a
// plain text response and asserts the Converse egress closes the text block with a
// contentBlockStop event before messageStop, as the Bedrock ConverseStream contract
// requires (issue #4262). Text blocks have no contentBlockStart (the ContentBlockStart
// union has no text member), so the block is opened implicitly by its first delta.
func TestConverseStreamTextBlockEmitsContentBlockStop(t *testing.T) {
	messageType := schemas.ResponsesMessageTypeMessage
	chunks := []*schemas.BifrostResponsesStreamResponse{
		{Type: schemas.ResponsesStreamResponseTypeCreated},
		{Type: schemas.ResponsesStreamResponseTypeInProgress},
		{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(0),
			Item:        &schemas.ResponsesMessage{Type: &messageType},
		},
		{
			Type:         schemas.ResponsesStreamResponseTypeOutputTextDelta,
			ContentIndex: schemas.Ptr(0),
			Delta:        schemas.Ptr("Hello"),
		},
		{
			Type:         schemas.ResponsesStreamResponseTypeOutputTextDelta,
			ContentIndex: schemas.Ptr(0),
			Delta:        schemas.Ptr(" world"),
		},
		{
			Type:         schemas.ResponsesStreamResponseTypeOutputTextDone,
			ContentIndex: schemas.Ptr(0),
			Text:         schemas.Ptr("Hello world"),
		},
		{
			Type:         schemas.ResponsesStreamResponseTypeContentPartDone,
			ContentIndex: schemas.Ptr(0),
		},
		{
			Type:         schemas.ResponsesStreamResponseTypeOutputItemDone,
			OutputIndex:  schemas.Ptr(0),
			ContentIndex: schemas.Ptr(0),
			Item:         &schemas.ResponsesMessage{Type: &messageType},
		},
		{
			Type: schemas.ResponsesStreamResponseTypeCompleted,
			Response: &schemas.BifrostResponsesResponse{
				Usage: &schemas.ResponsesResponseUsage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12},
			},
		},
	}

	events := encodeConverseStream(t, chunks)

	want := []string{"messageStart", "contentBlockDelta", "contentBlockDelta", "contentBlockStop", "messageStop", "metadata"}
	if got := encodedEventTypes(events); !reflect.DeepEqual(got, want) {
		t.Fatalf("event sequence mismatch:\n  want %v\n  got  %v", want, got)
	}

	stops := contentBlockStopPayloads(t, events)
	if len(stops) != 1 || stops[0] != `{"contentBlockIndex":0}` {
		t.Errorf(`contentBlockStop payloads: want [{"contentBlockIndex":0}], got %v`, stops)
	}
}

// TestConverseStreamToolUseBlockEmitsContentBlockStop covers a tool use block: the
// contentBlockStart(toolUse) opened at OutputItemAdded must be closed by a
// contentBlockStop carrying the same block index, before messageStop.
func TestConverseStreamToolUseBlockEmitsContentBlockStop(t *testing.T) {
	functionCallType := schemas.ResponsesMessageTypeFunctionCall
	toolItem := &schemas.ResponsesMessage{
		Type: &functionCallType,
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID: schemas.Ptr("call_1"),
			Name:   schemas.Ptr("get_weather"),
		},
	}
	chunks := []*schemas.BifrostResponsesStreamResponse{
		{Type: schemas.ResponsesStreamResponseTypeCreated},
		{
			Type:         schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex:  schemas.Ptr(1),
			ContentIndex: schemas.Ptr(1),
			Item:         toolItem,
		},
		{
			Type:         schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta,
			ContentIndex: schemas.Ptr(1),
			Delta:        schemas.Ptr(`{"location":"Paris"}`),
		},
		{
			Type:         schemas.ResponsesStreamResponseTypeOutputItemDone,
			OutputIndex:  schemas.Ptr(1),
			ContentIndex: schemas.Ptr(1),
			Item:         toolItem,
		},
		{
			Type: schemas.ResponsesStreamResponseTypeCompleted,
			Response: &schemas.BifrostResponsesResponse{
				Usage: &schemas.ResponsesResponseUsage{InputTokens: 15, OutputTokens: 8, TotalTokens: 23},
			},
		},
	}

	events := encodeConverseStream(t, chunks)

	want := []string{"messageStart", "contentBlockStart", "contentBlockDelta", "contentBlockStop", "messageStop", "metadata"}
	if got := encodedEventTypes(events); !reflect.DeepEqual(got, want) {
		t.Fatalf("event sequence mismatch:\n  want %v\n  got  %v", want, got)
	}

	stops := contentBlockStopPayloads(t, events)
	if len(stops) != 1 || stops[0] != `{"contentBlockIndex":1}` {
		t.Errorf(`contentBlockStop payloads: want [{"contentBlockIndex":1}], got %v`, stops)
	}
}

func TestConverseStreamToolUseSetsToolUseStopReason(t *testing.T) {
	functionCallType := schemas.ResponsesMessageTypeFunctionCall
	toolItem := &schemas.ResponsesMessage{
		Type: &functionCallType,
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID: schemas.Ptr("call_1"),
			Name:   schemas.Ptr("get_weather"),
		},
	}
	chunks := []*schemas.BifrostResponsesStreamResponse{
		{Type: schemas.ResponsesStreamResponseTypeCreated},
		{
			Type:         schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex:  schemas.Ptr(0),
			ContentIndex: schemas.Ptr(0),
			Item:         toolItem,
		},
		{
			Type:         schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta,
			ContentIndex: schemas.Ptr(0),
			Delta:        schemas.Ptr(`{"location":"Paris"}`),
		},
		{
			Type:         schemas.ResponsesStreamResponseTypeOutputItemDone,
			OutputIndex:  schemas.Ptr(0),
			ContentIndex: schemas.Ptr(0),
			Item:         toolItem,
		},
		{
			Type: schemas.ResponsesStreamResponseTypeCompleted,
			Response: &schemas.BifrostResponsesResponse{
				StopReason: schemas.Ptr(string(schemas.BifrostFinishReasonToolCalls)),
			},
		},
	}

	events := encodeConverseStream(t, chunks)
	for _, event := range events {
		if event.EventType != "messageStop" {
			continue
		}
		messageStop, ok := event.Payload.(BedrockMessageStopEvent)
		if !ok {
			t.Fatalf("messageStop payload has unexpected type %T", event.Payload)
		}
		if messageStop.StopReason != "tool_use" {
			t.Fatalf("messageStop stopReason: want %q, got %q", "tool_use", messageStop.StopReason)
		}
		return
	}

	t.Fatal("messageStop event not found")
}

// TestConverseStreamReasoningBlockEmitsContentBlockStop covers a reasoning block:
// reasoning deltas stream as contentBlockDelta(reasoningContent) and the block is
// closed by the contentBlockStop emitted on the reasoning item's OutputItemDone.
func TestConverseStreamReasoningBlockEmitsContentBlockStop(t *testing.T) {
	reasoningType := schemas.ResponsesMessageTypeReasoning
	chunks := []*schemas.BifrostResponsesStreamResponse{
		{
			Type:         schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta,
			ContentIndex: schemas.Ptr(0),
			Delta:        schemas.Ptr("thinking"),
		},
		{
			Type:         schemas.ResponsesStreamResponseTypeReasoningSummaryTextDone,
			ContentIndex: schemas.Ptr(0),
		},
		{
			Type:         schemas.ResponsesStreamResponseTypeOutputItemDone,
			OutputIndex:  schemas.Ptr(0),
			ContentIndex: schemas.Ptr(0),
			Item:         &schemas.ResponsesMessage{Type: &reasoningType},
		},
	}

	events := encodeConverseStream(t, chunks)

	want := []string{"contentBlockDelta", "contentBlockStop"}
	if got := encodedEventTypes(events); !reflect.DeepEqual(got, want) {
		t.Fatalf("event sequence mismatch:\n  want %v\n  got  %v", want, got)
	}

	stops := contentBlockStopPayloads(t, events)
	if len(stops) != 1 || stops[0] != `{"contentBlockIndex":0}` {
		t.Errorf(`contentBlockStop payloads: want [{"contentBlockIndex":0}], got %v`, stops)
	}
}

// Issue #7601: Anthropic, Gemini, OpenAI and Bedrock itself end a truncated or filtered
// Responses stream with response.incomplete. The Converse egress handled only
// response.completed, so that terminal was dropped: no messageStop, no stopReason, no
// usage. It must close the stream with the Bedrock-vocabulary stop reason instead.
func TestConverseStreamIncompleteEmitsMessageStop(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response *schemas.BifrostResponsesResponse
		want     string
	}{
		{"stop reason length", &schemas.BifrostResponsesResponse{
			StopReason:        schemas.Ptr("length"),
			IncompleteDetails: &schemas.ResponsesResponseIncompleteDetails{Reason: schemas.ResponsesResponseIncompleteReasonMaxOutputTokens},
		}, "max_tokens"},
		{"incomplete_details only: max_output_tokens", &schemas.BifrostResponsesResponse{
			IncompleteDetails: &schemas.ResponsesResponseIncompleteDetails{Reason: schemas.ResponsesResponseIncompleteReasonMaxOutputTokens},
		}, "max_tokens"},
		{"incomplete_details only: content_filter", &schemas.BifrostResponsesResponse{
			IncompleteDetails: &schemas.ResponsesResponseIncompleteDetails{Reason: schemas.ResponsesResponseIncompleteReasonContentFilter},
		}, "content_filtered"},
		// An Anthropic refusal carries both fields; Bedrock has no "refusal" stop reason.
		{"anthropic refusal: stop reason and content_filter details", &schemas.BifrostResponsesResponse{
			StopReason:        schemas.Ptr("refusal"),
			IncompleteDetails: &schemas.ResponsesResponseIncompleteDetails{Reason: schemas.ResponsesResponseIncompleteReasonContentFilter},
		}, "content_filtered"},
		{"anthropic refusal: stop reason only", &schemas.BifrostResponsesResponse{
			StopReason: schemas.Ptr("refusal"),
		}, "content_filtered"},
		// An unrecognized reason must never leak into messageStop; fall back to a valid value.
		{"unrecognized incomplete reason, no stop reason", &schemas.BifrostResponsesResponse{
			IncompleteDetails: &schemas.ResponsesResponseIncompleteDetails{Reason: "quota_exceeded"},
		}, "end_turn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event, err := ToBedrockConverseStreamResponse(&schemas.BifrostResponsesStreamResponse{
				Type:     schemas.ResponsesStreamResponseTypeIncomplete,
				Response: tc.response,
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if event == nil || event.StopReason == nil {
				t.Fatalf("response.incomplete produced no messageStop (event=%+v)", event)
			}
			if *event.StopReason != tc.want {
				t.Errorf("stopReason = %q, want %q", *event.StopReason, tc.want)
			}
		})
	}
}

// driveConverseStopStream replays a ConverseStream text answer that ends with the given
// messageStop payload through the upstream converter, finalizes it, and returns the
// /bedrock converse-stream egress events.
func driveConverseStopStream(tb testing.TB, messageStop string) []BedrockEncodedEvent {
	tb.Helper()
	state := acquireBedrockResponsesStreamState()
	defer releaseBedrockResponsesStreamState(state)
	state.Model = schemas.Ptr("global.anthropic.claude-opus-4-7")

	var stopEvent BedrockStreamEvent
	if err := sonic.Unmarshal([]byte(messageStop), &stopEvent); err != nil {
		tb.Fatalf("decode messageStop: %v", err)
	}
	upstream := []*BedrockStreamEvent{
		{Role: schemas.Ptr("assistant")},
		{ContentBlockIndex: schemas.Ptr(0), Delta: &BedrockContentBlockDelta{Text: schemas.Ptr("one, two, ")}},
		{ContentBlockIndex: schemas.Ptr(0), ContentBlockStop: true},
		&stopEvent,
	}
	var chunks []*schemas.BifrostResponsesStreamResponse
	seq := 0
	for _, event := range upstream {
		responses, bErr, _ := event.ToBifrostResponsesStream(seq, state)
		if bErr != nil {
			tb.Fatalf("upstream event produced an error: %+v", bErr)
		}
		chunks = append(chunks, responses...)
		seq += len(responses)
	}
	usage := &schemas.ResponsesResponseUsage{InputTokens: 20, OutputTokens: 6, TotalTokens: 26}
	chunks = append(chunks, FinalizeBedrockStream(state, seq, usage, nil)...)

	var events []BedrockEncodedEvent
	for _, chunk := range chunks {
		bedrockEvent, err := ToBedrockConverseStreamResponse(chunk)
		if err != nil {
			tb.Fatalf("chunk %s: %v", chunk.Type, err)
		}
		if bedrockEvent != nil {
			events = append(events, bedrockEvent.ToEncodedEvents()...)
		}
	}
	return events
}

func messageStopPayload(t *testing.T, events []BedrockEncodedEvent) string {
	t.Helper()
	for _, event := range events {
		if event.EventType == "messageStop" {
			data, err := sonic.Marshal(event.Payload)
			if err != nil {
				t.Fatalf("marshal messageStop: %v", err)
			}
			return string(data)
		}
	}
	t.Fatalf("no messageStop event in %v", encodedEventTypes(events))
	return ""
}

// TestConverseStreamStopSequenceRoundTrip pins that converse-stream returns the native
// stopReason and additionalModelResponseFields from Bedrock's messageStop event instead of
// folding stop_sequence into end_turn and dropping the fields.
func TestConverseStreamStopSequenceRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name        string
		messageStop string
		want        string
	}{
		{"stop_sequence with fields", `{"stopReason":"stop_sequence","additionalModelResponseFields":{"stop_sequence":"three"}}`, `{"stopReason":"stop_sequence","additionalModelResponseFields":{"stop_sequence":"three"}}`},
		{"stop_sequence without fields", `{"stopReason":"stop_sequence"}`, `{"stopReason":"stop_sequence"}`},
		{"end_turn unchanged", `{"stopReason":"end_turn"}`, `{"stopReason":"end_turn"}`},
		{"end_turn with fields", `{"stopReason":"end_turn","additionalModelResponseFields":{"stop_sequence":null}}`, `{"stopReason":"end_turn","additionalModelResponseFields":{"stop_sequence":null}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := messageStopPayload(t, driveConverseStopStream(t, tc.messageStop))
			if got != tc.want {
				t.Errorf("messageStop = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestConverseStreamAnthropicStopSequence pins that a stop-sequence finish from an
// Anthropic upstream (StopReason "stop" plus StopSequence) reaches converse-stream as stop_sequence.
func TestConverseStreamAnthropicStopSequence(t *testing.T) {
	event, err := ToBedrockConverseStreamResponse(&schemas.BifrostResponsesStreamResponse{
		Type:     schemas.ResponsesStreamResponseTypeCompleted,
		Response: &schemas.BifrostResponsesResponse{StopReason: schemas.Ptr("stop"), StopSequence: schemas.Ptr("three")},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event == nil || event.StopReason == nil || *event.StopReason != "stop_sequence" {
		t.Fatalf("stopReason = %v, want stop_sequence", event)
	}
}

// TestConverseStreamGuardrailStopReason pins that a Bedrock guardrail block keeps its
// native stopReason on converse-stream. The finalizer folds guardrail_intervened
// and content_filtered into the same content_filter incomplete details, so the details alone
// cannot tell them apart; the explicit stop reason has to win for the guardrail case, as it
// does on non-streaming /converse.
func TestConverseStreamGuardrailStopReason(t *testing.T) {
	t.Run("upstream round trip", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			messageStop string
			want        string
		}{
			{"guardrail_intervened", `{"stopReason":"guardrail_intervened"}`, `{"stopReason":"guardrail_intervened"}`},
			{"content_filtered", `{"stopReason":"content_filtered"}`, `{"stopReason":"content_filtered"}`},
			{"max_tokens", `{"stopReason":"max_tokens"}`, `{"stopReason":"max_tokens"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := messageStopPayload(t, driveConverseStopStream(t, tc.messageStop))
				if got != tc.want {
					t.Errorf("messageStop = %s, want %s", got, tc.want)
				}
			})
		}
	})

	contentFilter := &schemas.ResponsesResponseIncompleteDetails{Reason: schemas.ResponsesResponseIncompleteReasonContentFilter}
	for _, tc := range []struct {
		name     string
		response *schemas.BifrostResponsesResponse
		want     string
	}{
		{"guardrail_intervened with content_filter details", &schemas.BifrostResponsesResponse{
			StopReason:        schemas.Ptr("guardrail_intervened"),
			IncompleteDetails: contentFilter,
		}, "guardrail_intervened"},
		{"guardrail_intervened without details", &schemas.BifrostResponsesResponse{
			StopReason: schemas.Ptr("guardrail_intervened"),
		}, "guardrail_intervened"},
		{"content_filter with content_filter details", &schemas.BifrostResponsesResponse{
			StopReason:        schemas.Ptr("content_filter"),
			IncompleteDetails: contentFilter,
		}, "content_filtered"},
		// Max-output truncation details still win over a stale guardrail reason.
		{"guardrail_intervened with max_output_tokens details", &schemas.BifrostResponsesResponse{
			StopReason:        schemas.Ptr("guardrail_intervened"),
			IncompleteDetails: &schemas.ResponsesResponseIncompleteDetails{Reason: schemas.ResponsesResponseIncompleteReasonMaxOutputTokens},
		}, "max_tokens"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event, err := ToBedrockConverseStreamResponse(&schemas.BifrostResponsesStreamResponse{
				Type:     schemas.ResponsesStreamResponseTypeIncomplete,
				Response: tc.response,
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if event == nil || event.StopReason == nil {
				t.Fatalf("response.incomplete produced no messageStop (event=%+v)", event)
			}
			if *event.StopReason != tc.want {
				t.Errorf("stopReason = %q, want %q", *event.StopReason, tc.want)
			}
		})
	}

	// Nova invoke-with-response-stream shares the converse-stream encoder, so the guardrail
	// reason has to survive that route too.
	t.Run("nova invoke stream", func(t *testing.T) {
		_, payload, err := ToBedrockInvokeMessagesStreamResponse(testBedrockCtx(), &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeIncomplete,
			Response: &schemas.BifrostResponsesResponse{
				Model:             "amazon.nova-pro-v1:0",
				StopReason:        schemas.Ptr("guardrail_intervened"),
				IncompleteDetails: contentFilter,
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		event, ok := payload.(*BedrockStreamEvent)
		if !ok || event == nil || event.StopReason == nil {
			t.Fatalf("response.incomplete produced no messageStop (payload=%+v)", payload)
		}
		if *event.StopReason != "guardrail_intervened" {
			t.Errorf("stopReason = %q, want %q", *event.StopReason, "guardrail_intervened")
		}
	})
}

// BenchmarkConverseStreamEndTurn measures a short end_turn ConverseStream from upstream
// events to converse-stream egress events.
func BenchmarkConverseStreamEndTurn(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		driveConverseStopStream(b, `{"stopReason":"end_turn"}`)
	}
}

// TestConverseStreamMetadataCarriesMetrics asserts the closing metadata event always
// carries metrics.latencyMs, which the ConverseStream contract marks as required.
func TestConverseStreamMetadataCarriesMetrics(t *testing.T) {
	for _, tc := range []struct {
		name      string
		eventType schemas.ResponsesStreamResponseType
		latency   int64
		want      string
	}{
		{"completed with latency", schemas.ResponsesStreamResponseTypeCompleted, 607, `"metrics":{"latencyMs":607}`},
		{"incomplete with latency", schemas.ResponsesStreamResponseTypeIncomplete, 42, `"metrics":{"latencyMs":42}`},
		{"completed without latency", schemas.ResponsesStreamResponseTypeCompleted, 0, `"metrics":{"latencyMs":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := encodeConverseStream(t, []*schemas.BifrostResponsesStreamResponse{{
				Type: tc.eventType,
				Response: &schemas.BifrostResponsesResponse{
					Usage: &schemas.ResponsesResponseUsage{InputTokens: 4, OutputTokens: 46, TotalTokens: 50},
				},
				ExtraFields: schemas.BifrostResponseExtraFields{Latency: tc.latency},
			}})
			var metadata string
			for _, event := range events {
				if event.EventType == "metadata" {
					data, err := sonic.Marshal(event.Payload)
					if err != nil {
						t.Fatalf("marshal metadata payload: %v", err)
					}
					metadata = string(data)
				}
			}
			if metadata == "" {
				t.Fatalf("no metadata event emitted; got %v", encodedEventTypes(events))
			}
			if !strings.Contains(metadata, tc.want) {
				t.Fatalf("metadata payload %s missing %s", metadata, tc.want)
			}
		})
	}
}

// TestConverseStreamSignatureOnlyReasoningItemEmitsNoStop replays Gemini's stream: a text
// message followed by a signature-only reasoning item that streams no text. No Converse
// block is opened for that item, so it must not emit a second contentBlockStop for index 0.
func TestConverseStreamSignatureOnlyReasoningItemEmitsNoStop(t *testing.T) {
	messageType := schemas.ResponsesMessageTypeMessage
	reasoningType := schemas.ResponsesMessageTypeReasoning
	signature := "c2lnbmF0dXJl"
	signatureOnly := func() *schemas.ResponsesMessage {
		return &schemas.ResponsesMessage{
			Type: &reasoningType,
			ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary:          []schemas.ResponsesReasoningSummary{},
				EncryptedContent: &signature,
			},
		}
	}
	chunks := []*schemas.BifrostResponsesStreamResponse{
		{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(0), Item: &schemas.ResponsesMessage{Type: &messageType}},
		{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, OutputIndex: schemas.Ptr(0), ContentIndex: schemas.Ptr(0), Delta: schemas.Ptr("Mars")},
		{Type: schemas.ResponsesStreamResponseTypeOutputTextDone, OutputIndex: schemas.Ptr(0), ContentIndex: schemas.Ptr(0)},
		{Type: schemas.ResponsesStreamResponseTypeContentPartDone, OutputIndex: schemas.Ptr(0), ContentIndex: schemas.Ptr(0)},
		{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: schemas.Ptr(0), Item: &schemas.ResponsesMessage{Type: &messageType}},
		{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(1), Item: signatureOnly()},
		{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: schemas.Ptr(1), Item: signatureOnly()},
		{Type: schemas.ResponsesStreamResponseTypeCompleted, Response: &schemas.BifrostResponsesResponse{
			Usage: &schemas.ResponsesResponseUsage{InputTokens: 5, OutputTokens: 1, TotalTokens: 6},
		}},
	}

	events := encodeConverseStream(t, chunks)

	want := []string{"contentBlockDelta", "contentBlockStop", "messageStop", "metadata"}
	if got := encodedEventTypes(events); !reflect.DeepEqual(got, want) {
		t.Fatalf("event sequence mismatch:\n  want %v\n  got  %v", want, got)
	}
}

// TestConverseStreamEmptySummarySignatureReasoningItemEmitsStop replays a Gemini Interactions
// thought whose only summary part is empty but which streams a signature delta. The delta opens
// a Converse block, so the item's done must still close it with a contentBlockStop.
func TestConverseStreamEmptySummarySignatureReasoningItemEmitsStop(t *testing.T) {
	reasoningType := schemas.ResponsesMessageTypeReasoning
	signature := "c2lnbmF0dXJl"
	item := func() *schemas.ResponsesMessage {
		return &schemas.ResponsesMessage{
			Type: &reasoningType,
			ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary:          []schemas.ResponsesReasoningSummary{{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: ""}},
				EncryptedContent: &signature,
			},
		}
	}
	chunks := []*schemas.BifrostResponsesStreamResponse{
		{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: schemas.Ptr(0), Item: item()},
		{Type: schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta, OutputIndex: schemas.Ptr(0), SummaryIndex: schemas.Ptr(0), Delta: schemas.Ptr("")},
		{Type: schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta, OutputIndex: schemas.Ptr(0), SummaryIndex: schemas.Ptr(0), Signature: &signature},
		{Type: schemas.ResponsesStreamResponseTypeReasoningSummaryTextDone, OutputIndex: schemas.Ptr(0), SummaryIndex: schemas.Ptr(0)},
		{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: schemas.Ptr(0), Item: item()},
		{Type: schemas.ResponsesStreamResponseTypeCompleted, Response: &schemas.BifrostResponsesResponse{
			Usage: &schemas.ResponsesResponseUsage{InputTokens: 5, OutputTokens: 1, TotalTokens: 6},
		}},
	}

	events := encodeConverseStream(t, chunks)

	want := []string{"contentBlockDelta", "contentBlockStop", "messageStop", "metadata"}
	if got := encodedEventTypes(events); !reflect.DeepEqual(got, want) {
		t.Fatalf("event sequence mismatch:\n  want %v\n  got  %v", want, got)
	}
}

// The Converse chat stream passes the native stopReason through and puts the matched sequence
// from messageStop's additionalModelResponseFields on the final chunk. Real ConverseStream omits
// those fields even when asked, so that case must report the reason without a sequence.
func TestConverseChatStreamCarriesStopSequence(t *testing.T) {
	tests := []struct {
		name        string
		messageStop string
		wantSeq     *string
	}{
		{"documented fields", `{"stopReason":"stop_sequence","additionalModelResponseFields":{"stop_sequence":"5"}}`, schemas.Ptr("5")},
		{"fields omitted as AWS sends today", `{"stopReason":"stop_sequence"}`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
				w.WriteHeader(http.StatusOK)
				writeEventStreamEvent(t, w, "messageStart", []byte(`{"role":"assistant"}`))
				writeEventStreamEvent(t, w, "contentBlockDelta", []byte(`{"delta":{"text":"1 2 3 4 "},"contentBlockIndex":0}`))
				writeEventStreamEvent(t, w, "contentBlockStop", []byte(`{"contentBlockIndex":0}`))
				writeEventStreamEvent(t, w, "messageStop", []byte(tt.messageStop))
				writeEventStreamEvent(t, w, "metadata", []byte(`{"usage":{"inputTokens":5,"outputTokens":4,"totalTokens":9},"metrics":{"latencyMs":10}}`))
			}))
			defer ts.Close()

			provider := newTestProviderWithServer(t, ts)
			req := testChatRequest()
			req.Model = testConverseStreamModel
			stream, bifrostErr := provider.ChatCompletionStream(testBedrockCtx(), noopPostHookRunner, nil, testBedrockKey(), req)
			require.Nil(t, bifrostErr)

			var final *schemas.BifrostChatResponse
			for chunk := range stream {
				require.Nil(t, chunk.BifrostError)
				if chunk.BifrostChatResponse != nil {
					final = chunk.BifrostChatResponse
				}
			}
			require.NotNil(t, final)
			require.Len(t, final.Choices, 1)
			require.NotNil(t, final.Choices[0].FinishReason)
			require.Equal(t, "stop", *final.Choices[0].FinishReason)
			require.Equal(t, tt.wantSeq, final.Choices[0].StopSequence)
		})
	}
}

// converseRedactedTurnEvents streams a Claude turn of redacted thinking, signed thinking,
// redacted thinking and text through the Bedrock ingress, and returns every Bifrost event it
// produced in order: what a Converse-stream or InvokeModel-stream client is rendered from.
func converseRedactedTurnEvents(t testing.TB) []*schemas.BifrostResponsesStreamResponse {
	t.Helper()
	state := NewBedrockResponsesStreamState()
	state.Model = new(claudeConverseModel)
	var out []*schemas.BifrostResponsesStreamResponse
	seq := 0
	emit := func(chunk *BedrockStreamEvent) {
		responses, bErr, _ := chunk.ToBifrostResponsesStream(seq, state)
		require.Nil(t, bErr)
		out = append(out, responses...)
		seq += len(responses)
	}
	reasoning := func(index int, delta BedrockReasoningContentText) {
		emit(&BedrockStreamEvent{ContentBlockIndex: new(index), Delta: &BedrockContentBlockDelta{ReasoningContent: &delta}})
	}
	emit(&BedrockStreamEvent{Role: new("assistant")})
	reasoning(0, BedrockReasoningContentText{RedactedContent: new(claudeRedactedBlob1)})
	emit(&BedrockStreamEvent{ContentBlockIndex: new(0), ContentBlockStop: true})
	reasoning(1, BedrockReasoningContentText{Text: new("plan")})
	reasoning(1, BedrockReasoningContentText{Signature: new(claudeThinkingSig)})
	emit(&BedrockStreamEvent{ContentBlockIndex: new(1), ContentBlockStop: true})
	reasoning(2, BedrockReasoningContentText{RedactedContent: new(claudeRedactedBlob2)})
	emit(&BedrockStreamEvent{ContentBlockIndex: new(2), ContentBlockStop: true})
	emit(&BedrockStreamEvent{ContentBlockIndex: new(3), Delta: &BedrockContentBlockDelta{Text: new("Hi")}})
	emit(&BedrockStreamEvent{ContentBlockIndex: new(3), ContentBlockStop: true})
	emit(&BedrockStreamEvent{StopReason: new("end_turn")})
	return append(out, FinalizeBedrockStream(state, seq, &schemas.ResponsesResponseUsage{}, nil)...)
}

// A Converse-stream client closes each content block by its index. Bifrost opened every
// reasoning block at its own index but closed them all at 0, so blocks 1 and 2 never closed.
func TestConverseStreamReasoningBlocksCloseAtTheirOwnIndex(t *testing.T) {
	events := encodeConverseStream(t, converseRedactedTurnEvents(t))
	opened, stops := map[int]bool{}, map[int]int{}
	for _, event := range events {
		data, err := sonic.Marshal(event.Payload)
		require.NoError(t, err)
		var payload struct {
			ContentBlockIndex *int `json:"contentBlockIndex"`
		}
		require.NoError(t, sonic.Unmarshal(data, &payload))
		switch event.EventType {
		case "contentBlockStart", "contentBlockDelta":
			require.NotNil(t, payload.ContentBlockIndex, "%s", data)
			require.Zero(t, stops[*payload.ContentBlockIndex], "block %d has events after its stop: %s", *payload.ContentBlockIndex, data)
			opened[*payload.ContentBlockIndex] = true
		case "contentBlockStop":
			require.NotNil(t, payload.ContentBlockIndex, "%s", data)
			require.True(t, opened[*payload.ContentBlockIndex], "stop for block %d, which never opened: %s", *payload.ContentBlockIndex, data)
			stops[*payload.ContentBlockIndex]++
		}
	}
	require.Equal(t, map[int]bool{0: true, 1: true, 2: true, 3: true}, opened)
	require.Equal(t, map[int]int{0: 1, 1: 1, 2: 1, 3: 1}, stops, "each block closes once, at the index it opened at")
}

// BenchmarkConverseStreamRedactedTurn is the Converse stream ingress over a turn of redacted,
// signed and redacted thinking plus text, through finalize.
func BenchmarkConverseStreamRedactedTurn(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = converseRedactedTurnEvents(b)
	}
}
