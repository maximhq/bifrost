package anthropic

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

func TestChatStopReasonRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		reason AnthropicStopReason
		finish string
	}{
		{AnthropicStopReasonRefusal, "content_filter"},
		{AnthropicStopReasonPauseTurn, "stop"},
		{AnthropicStopReasonModelContextWindowExceeded, "length"},
	} {
		t.Run(string(tc.reason), func(t *testing.T) {
			input := &AnthropicMessageResponse{StopReason: tc.reason, Content: []AnthropicContentBlock{}}
			if tc.reason == AnthropicStopReasonRefusal {
				input.StopDetails = &AnthropicStopDetails{Type: "refusal", Explanation: schemas.Ptr("Declined")}
			}
			converted := input.ToBifrostChatResponse(nil)
			choice := converted.Choices[0]
			if choice.FinishReason == nil || *choice.FinishReason != tc.finish {
				t.Fatalf("finish reason = %v, want %q", choice.FinishReason, tc.finish)
			}
			if tc.reason == AnthropicStopReasonRefusal && (choice.Message.ChatAssistantMessage == nil || choice.Message.Refusal == nil || *choice.Message.Refusal != "Declined") {
				t.Fatal("refusal explanation was not preserved")
			}
			back := ToAnthropicChatResponse(converted)
			if back.StopReason != tc.reason {
				t.Fatalf("round trip reason = %q, want %q", back.StopReason, tc.reason)
			}
			if tc.reason == AnthropicStopReasonRefusal && (back.StopDetails == nil || back.StopDetails.Explanation == nil || *back.StopDetails.Explanation != "Declined") {
				t.Fatal("round trip lost refusal explanation")
			}
		})
	}
}

func TestChatRefusalWithoutExplanation(t *testing.T) {
	response := (&AnthropicMessageResponse{StopReason: AnthropicStopReasonRefusal}).ToBifrostChatResponse(nil)
	message := response.Choices[0].Message
	if message.ChatAssistantMessage != nil && message.Refusal != nil {
		t.Fatalf("unexpected fabricated refusal: %q", *message.Refusal)
	}
	back := ToAnthropicChatResponse(response)
	if back.StopDetails == nil || back.StopDetails.Explanation != nil {
		t.Fatalf("unexpected stop details: %+v", back.StopDetails)
	}
}

func TestChatEgressRespectsChangedFinishReason(t *testing.T) {
	converted := (&AnthropicMessageResponse{StopReason: AnthropicStopReasonPauseTurn}).ToBifrostChatResponse(nil)
	converted.Choices[0].FinishReason = schemas.Ptr("length")
	if got := ToAnthropicChatResponse(converted).StopReason; got != AnthropicStopReasonMaxTokens {
		t.Fatalf("changed finish reason converted to %q, want max_tokens", got)
	}
}

func TestChatStreamStopReasonRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		reason  AnthropicStopReason
		finish  string
		details string
	}{
		{AnthropicStopReasonRefusal, "content_filter", `,"stop_details":{"type":"refusal","explanation":"Declined"}`},
		{AnthropicStopReasonPauseTurn, "stop", ""},
		{AnthropicStopReasonModelContextWindowExceeded, "length", ""},
		{AnthropicStopReasonRefusal, "content_filter", ""},
	} {
		t.Run(fmt.Sprintf("%s/%t", tc.reason, tc.details != ""), func(t *testing.T) {
			wire := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg\",\"model\":\"claude\",\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
				fmt.Sprintf("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":%q%s},\"usage\":{\"output_tokens\":1}}\n\n", tc.reason, tc.details) +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
			srv := anthropicSSEServer(t, wire, false)
			defer srv.Close()
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			client, _ := newAnthropicTestStreamingClient(8, 30*time.Second)
			stream, err := HandleAnthropicChatCompletionStreaming(ctx, client, srv.URL, []byte(`{}`), map[string]string{}, nil, 30, nil, false, false, schemas.Anthropic, truncationPassthroughPostHook, nil, nil, truncationTestLogger{}, nil)
			if err != nil {
				t.Fatalf("stream setup: %+v", err)
			}
			var final *schemas.BifrostChatResponse
			for _, chunk := range collectTruncationChunks(t, stream) {
				if chunk.BifrostError != nil {
					t.Fatalf("stream error: %+v", chunk.BifrostError)
				}
				if chunk.BifrostChatResponse != nil && len(chunk.BifrostChatResponse.Choices) > 0 && chunk.BifrostChatResponse.Choices[0].FinishReason != nil {
					final = chunk.BifrostChatResponse
				}
			}
			if final == nil || *final.Choices[0].FinishReason != tc.finish {
				t.Fatalf("final = %+v, want %s", final, tc.finish)
			}
			refusal := final.Choices[0].Delta.Refusal
			if tc.details != "" && (refusal == nil || *refusal != "Declined") {
				t.Fatalf("refusal = %v", refusal)
			}
			if tc.details == "" && refusal != nil {
				t.Fatalf("unexpected refusal = %q", *refusal)
			}
			if wire := ToAnthropicChatStreamResponse(final); !strings.Contains(wire, `"stop_reason":"`+string(tc.reason)+`"`) {
				t.Fatalf("round trip: %s", wire)
			}
		})
	}
}
